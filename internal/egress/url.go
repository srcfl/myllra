package egress

import (
	"errors"
	"net/netip"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// This file is the part of the WHATWG URL Standard's basic URL parser that CheckURL needs, as the
// Rust url crate (2.5) implements it: an address someone gives the server is stored as the crate
// wrote it (Url::to_string), and a refused one is answered with the crate's ParseError text. Go's
// net/url follows RFC 3986 instead and differs in what it takes and how it writes it, so it
// cannot stand in.
//
// What it covers exactly: schemes, the authority (user info, host, port), IPv4 hosts in every
// form the standard takes (0x7f.1 is 127.0.0.1), IPv6 hosts, ASCII domains, percent-decoding of
// the host, and the path (with . and .. segments), query and fragment of http and https, with
// their percent-encode sets. Where it approximates: a host with non-ASCII characters is
// lowercased and Punycode-encoded without the full UTS #46 mapping and normalization tables
// (fullwidth ASCII and the ideographic full stops are mapped, and the code points it ignores,
// such as the soft hyphen, are dropped), and an xn-- label is checked by
// decoding it and a few rules, not against those tables. Such hosts are rare in a webhook
// address, and the approximation only decides how one is written or whether it is refused.

// The url crate's ParseError texts, as its Display writes them.
var (
	errEmptyHost      = errors.New("empty host")
	errIDNA           = errors.New("invalid international domain name")
	errInvalidPort    = errors.New("invalid port number")
	errInvalidIPv4    = errors.New("invalid IPv4 address")
	errInvalidIPv6    = errors.New("invalid IPv6 address")
	errInvalidDomain  = errors.New("invalid domain character")
	errRelativeNoBase = errors.New("relative URL without a base")
)

// parsedURL is what the parser made of an address: the parts CheckURL looks at, and for http and
// https the address as the standard writes it.
type parsedURL struct {
	scheme string
	// credentials: the address has a user name or a password.
	credentials bool
	// host is the host as written: a domain, a dotted IPv4 address, or an IPv6 address in
	// brackets; empty when the address has none.
	host string
	// ip is the host's address when it is an IPv4 or IPv6 address.
	ip netip.Addr
	// port is the port as written, empty when none or the scheme's default.
	port string
	// path, query (with its ?) and fragment (with its #), percent-encoded: only for special
	// schemes.
	path, query, fragment string
}

// href is the whole address as the url crate writes it. Only CheckURL's successes reach it, and
// they never hold credentials.
func (u *parsedURL) href() string {
	var b strings.Builder
	b.WriteString(u.scheme)
	b.WriteString("://")
	b.WriteString(u.host)
	if u.port != "" {
		b.WriteByte(':')
		b.WriteString(u.port)
	}
	b.WriteString(u.path)
	b.WriteString(u.query)
	b.WriteString(u.fragment)
	return b.String()
}

// specialPorts are the special schemes and their default ports; file is special too, apart.
var specialPorts = map[string]string{"http": "80", "https": "443", "ws": "80", "wss": "443", "ftp": "21"}

// parseURL is the basic URL parser with no base URL.
func parseURL(input string) (*parsedURL, error) {
	// Leading and trailing C0 controls and spaces go, then every tab and newline wherever it is.
	s := strings.TrimFunc(input, func(r rune) bool { return r <= ' ' })
	if strings.ContainsAny(s, "\t\n\r") {
		s = strings.Map(func(r rune) rune {
			if r == '\t' || r == '\n' || r == '\r' {
				return -1
			}
			return r
		}, s)
	}
	scheme, rest, ok := splitScheme(s)
	if !ok {
		return nil, errRelativeNoBase
	}
	u := &parsedURL{scheme: scheme}
	if scheme == "file" {
		return u, parseFileHost(rest)
	}
	if _, special := specialPorts[scheme]; special {
		// Special authority: any number of slashes and backslashes, or none.
		rest = strings.TrimLeft(rest, `/\`)
		return u, u.authority(rest, true)
	}
	if strings.HasPrefix(rest, "//") {
		return u, u.authority(rest[2:], false)
	}
	// A scheme with no authority, such as mailto:, always parses.
	return u, nil
}

// splitScheme reads the scheme, lowercased, and what follows its colon.
func splitScheme(s string) (scheme, rest string, ok bool) {
	if s == "" || !isASCIIAlpha(s[0]) {
		return "", "", false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case isASCIIAlpha(c) || isASCIIDigit(c) || c == '+' || c == '-' || c == '.':
		case c == ':':
			return strings.ToLower(s[:i]), s[i+1:], true
		default:
			return "", "", false
		}
	}
	return "", "", false
}

// authority reads user info, host and port, then, for a special scheme, the path, query and
// fragment.
func (u *parsedURL) authority(s string, special bool) error {
	stop := "/?#"
	if special {
		stop = `/?#\`
	}
	end := strings.IndexAny(s, stop)
	if end < 0 {
		end = len(s)
	}
	authorityWritten := false
	if at := strings.LastIndexByte(s[:end], '@'); at == 0 {
		// An @ with nothing before it is no user info, unless nothing follows it either.
		if len(s) > 1 && strings.IndexByte(stop, s[1]) >= 0 {
			return errEmptyHost
		}
		s = s[1:]
	} else if at > 0 {
		// A user info of one colon writes nothing; anything else is a user name or a password.
		u.credentials = s[:at] != ":"
		authorityWritten = u.credentials
		s = s[at+1:]
	}

	hostEnd := hostEnd(s, special)
	hostText, rest := s[:hostEnd], s[hostEnd:]
	var err error
	if special {
		if hostText == "" {
			return errEmptyHost
		}
		u.host, u.ip, err = parseHost(hostText)
	} else {
		u.host, u.ip, err = parseOpaqueHost(hostText)
	}
	if err != nil {
		return err
	}
	if u.host == "" && strings.HasPrefix(rest, ":") {
		return errEmptyHost
	}
	if strings.HasPrefix(rest, ":") {
		u.port, rest, err = parsePort(rest[1:], u.scheme, special)
		if err != nil {
			return err
		}
	}
	if u.host == "" && authorityWritten {
		return errEmptyHost
	}
	if special {
		u.pathQueryFragment(rest)
	}
	return nil
}

// hostEnd is where the host ends: at a colon outside brackets, a slash, ? or #, or for a special
// scheme a backslash.
func hostEnd(s string, special bool) int {
	inBrackets := false
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case ':':
			if !inBrackets {
				return i
			}
		case '\\':
			if special {
				return i
			}
		case '/', '?', '#':
			return i
		case '[':
			inBrackets = true
		case ']':
			inBrackets = false
		}
	}
	return len(s)
}

// parsePort reads the digits after the colon. The scheme's own port is left out.
func parsePort(s, scheme string, special bool) (port, rest string, err error) {
	var n uint32
	digits := 0
	i := 0
	for ; i < len(s); i++ {
		c := s[i]
		if isASCIIDigit(c) {
			n = n*10 + uint32(c-'0')
			if n > 65535 {
				return "", "", errInvalidPort
			}
			digits++
			continue
		}
		if c == '/' || c == '?' || c == '#' || (c == '\\' && special) {
			break
		}
		return "", "", errInvalidPort
	}
	if digits == 0 {
		return "", s[i:], nil
	}
	port = strconv.FormatUint(uint64(n), 10)
	if port == specialPorts[scheme] {
		port = ""
	}
	return port, s[i:], nil
}

// parseFileHost checks the host of a file: address, which is all that can fail in one.
func parseFileHost(rest string) error {
	if len(rest) < 2 || !isSlash(rest[0]) || !isSlash(rest[1]) {
		return nil
	}
	s := rest[2:]
	end := strings.IndexAny(s, `/\?#`)
	if end < 0 {
		end = len(s)
	}
	host := s[:end]
	if host == "" || (len(host) == 2 && isASCIIAlpha(host[0]) && (host[1] == ':' || host[1] == '|')) {
		return nil
	}
	_, _, err := parseHost(host)
	return err
}

func isSlash(c byte) bool { return c == '/' || c == '\\' }

// parseHost is the host parser for a special scheme: an IPv6 address in brackets, or a domain
// that is percent-decoded, mapped to ASCII, and read as an IPv4 address when it ends in a
// number.
func parseHost(s string) (string, netip.Addr, error) {
	if strings.HasPrefix(s, "[") {
		if !strings.HasSuffix(s, "]") {
			return "", netip.Addr{}, errInvalidIPv6
		}
		ip, err := parseIPv6(s[1 : len(s)-1])
		if err != nil {
			return "", netip.Addr{}, err
		}
		return "[" + formatIPv6(ip) + "]", ip, nil
	}
	domain, err := domainToASCII(percentDecode(s))
	if err != nil {
		return "", netip.Addr{}, err
	}
	if domain == "" {
		return "", netip.Addr{}, errEmptyHost
	}
	if endsInANumber(domain) {
		ip, err := parseIPv4(domain)
		if err != nil {
			return "", netip.Addr{}, err
		}
		return ip.String(), ip, nil
	}
	return domain, netip.Addr{}, nil
}

// parseOpaqueHost is the host parser for a scheme that is not special. Only whether it fails
// matters here.
func parseOpaqueHost(s string) (string, netip.Addr, error) {
	if strings.HasPrefix(s, "[") {
		if !strings.HasSuffix(s, "]") {
			return "", netip.Addr{}, errInvalidIPv6
		}
		ip, err := parseIPv6(s[1 : len(s)-1])
		if err != nil {
			return "", netip.Addr{}, err
		}
		return "[" + formatIPv6(ip) + "]", ip, nil
	}
	if strings.ContainsAny(s, "\x00\t\n\r #/:<>?@[\\]^|") {
		return "", netip.Addr{}, errInvalidDomain
	}
	return s, netip.Addr{}, nil
}

// percentDecode decodes each %XX; a % not followed by two hex digits stays.
func percentDecode(s string) []byte {
	out := make([]byte, 0, len(s))
	for i := 0; i < len(s); i++ {
		if s[i] == '%' && i+2 < len(s) && isHex(s[i+1]) && isHex(s[i+2]) {
			out = append(out, unhex(s[i+1])<<4|unhex(s[i+2]))
			i += 2
			continue
		}
		out = append(out, s[i])
	}
	return out
}

// endsInANumber is the standard's ends-in-a-number checker.
func endsInANumber(domain string) bool {
	parts := strings.Split(domain, ".")
	last := parts[len(parts)-1]
	if last == "" {
		if len(parts) == 1 {
			return false
		}
		last = parts[len(parts)-2]
	}
	if last != "" && strings.Trim(last, "0123456789") == "" {
		return true
	}
	_, ok := parseIPv4Number(last)
	return ok
}

// parseIPv4Number reads one part of an IPv4 address: decimal, 0x hex or 0 octal. ok is false for
// a part that is no number; a number too large for 32 bits gives ok true and fits false.
func parseIPv4Number(s string) (n uint64, ok bool) {
	if s == "" {
		return 0, false
	}
	base := 10
	switch {
	case strings.HasPrefix(s, "0x") || strings.HasPrefix(s, "0X"):
		s, base = s[2:], 16
	case len(s) >= 2 && s[0] == '0':
		s, base = s[1:], 8
	}
	if s == "" {
		return 0, true
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		valid := (base == 8 && c >= '0' && c <= '7') || (base == 10 && isASCIIDigit(c)) || (base == 16 && isHex(c))
		if !valid {
			return 0, false
		}
	}
	v, err := strconv.ParseUint(s, base, 32)
	if err != nil {
		return 1 << 32, true
	}
	return v, true
}

// parseIPv4 is the standard's IPv4 parser.
func parseIPv4(s string) (netip.Addr, error) {
	parts := strings.Split(s, ".")
	if parts[len(parts)-1] == "" {
		parts = parts[:len(parts)-1]
	}
	if len(parts) > 4 {
		return netip.Addr{}, errInvalidIPv4
	}
	numbers := make([]uint64, 0, len(parts))
	for _, p := range parts {
		n, ok := parseIPv4Number(p)
		if !ok || n > 0xffffffff {
			return netip.Addr{}, errInvalidIPv4
		}
		numbers = append(numbers, n)
	}
	ipv4 := numbers[len(numbers)-1]
	numbers = numbers[:len(numbers)-1]
	if ipv4 > uint64(0xffffffff)>>(8*len(numbers)) {
		return netip.Addr{}, errInvalidIPv4
	}
	for i, n := range numbers {
		if n > 255 {
			return netip.Addr{}, errInvalidIPv4
		}
		ipv4 += n << (8 * (3 - i))
	}
	return netip.AddrFrom4([4]byte{byte(ipv4 >> 24), byte(ipv4 >> 16), byte(ipv4 >> 8), byte(ipv4)}), nil
}

// parseIPv6 is the standard's IPv6 parser, which takes less than netip.ParseAddr (no zones) and
// some of what it takes differently.
func parseIPv6(s string) (netip.Addr, error) {
	var pieces [8]uint16
	piece, compress := 0, -1
	i, n := 0, len(s)
	if n < 2 {
		return netip.Addr{}, errInvalidIPv6
	}
	if s[0] == ':' {
		if s[1] != ':' {
			return netip.Addr{}, errInvalidIPv6
		}
		i, piece, compress = 2, 1, 1
	}
	isV4 := false
	for i < n {
		if piece == 8 {
			return netip.Addr{}, errInvalidIPv6
		}
		if s[i] == ':' {
			if compress >= 0 {
				return netip.Addr{}, errInvalidIPv6
			}
			i++
			piece++
			compress = piece
			continue
		}
		start := i
		end := min(n, start+4)
		var value uint16
		for i < end && isHex(s[i]) {
			value = value*16 + uint16(unhex(s[i]))
			i++
		}
		if i < n {
			switch s[i] {
			case '.':
				if i == start {
					return netip.Addr{}, errInvalidIPv6
				}
				i = start
				if piece > 6 {
					return netip.Addr{}, errInvalidIPv6
				}
				isV4 = true
			case ':':
				i++
				if i == n {
					return netip.Addr{}, errInvalidIPv6
				}
			default:
				return netip.Addr{}, errInvalidIPv6
			}
		}
		if isV4 {
			break
		}
		pieces[piece] = value
		piece++
	}
	if isV4 {
		if piece > 6 {
			return netip.Addr{}, errInvalidIPv6
		}
		seen := 0
		for i < n {
			if seen > 0 {
				if seen < 4 && s[i] == '.' {
					i++
				} else {
					return netip.Addr{}, errInvalidIPv6
				}
			}
			v := -1
			for i < n && isASCIIDigit(s[i]) {
				d := int(s[i] - '0')
				switch v {
				case -1:
					v = d
				case 0:
					return netip.Addr{}, errInvalidIPv6
				default:
					v = v*10 + d
					if v > 255 {
						return netip.Addr{}, errInvalidIPv6
					}
				}
				i++
			}
			if v < 0 {
				return netip.Addr{}, errInvalidIPv6
			}
			pieces[piece] = pieces[piece]*0x100 + uint16(v)
			seen++
			if seen == 2 || seen == 4 {
				piece++
			}
		}
		if seen != 4 {
			return netip.Addr{}, errInvalidIPv6
		}
	}
	if i < n {
		return netip.Addr{}, errInvalidIPv6
	}
	if compress >= 0 {
		swaps := piece - compress
		piece = 7
		for swaps > 0 {
			pieces[piece], pieces[compress+swaps-1] = pieces[compress+swaps-1], pieces[piece]
			swaps--
			piece--
		}
	} else if piece != 8 {
		return netip.Addr{}, errInvalidIPv6
	}
	var b [16]byte
	for k, p := range pieces {
		b[2*k], b[2*k+1] = byte(p>>8), byte(p)
	}
	return netip.AddrFrom16(b), nil
}

// formatIPv6 writes an IPv6 address as the standard does: lowercase hex, the longest run of two
// or more zero pieces (the first of equals) as ::, and never a dotted IPv4 tail, which netip
// writes for ::ffff:0:0/96.
func formatIPv6(ip netip.Addr) string {
	b := ip.As16()
	var pieces [8]uint16
	for k := range pieces {
		pieces[k] = uint16(b[2*k])<<8 | uint16(b[2*k+1])
	}
	start, length := -1, 0
	for k := 0; k < 8; {
		if pieces[k] != 0 {
			k++
			continue
		}
		run := k
		for k < 8 && pieces[k] == 0 {
			k++
		}
		if k-run > length {
			start, length = run, k-run
		}
	}
	if length < 2 {
		start = -1
	}
	var s strings.Builder
	for k := 0; k < 8; k++ {
		if k == start {
			s.WriteString("::")
			k += length - 1
			continue
		}
		if s.Len() > 0 && !strings.HasSuffix(s.String(), ":") {
			s.WriteByte(':')
		}
		s.WriteString(strconv.FormatUint(uint64(pieces[k]), 16))
	}
	return s.String()
}

// ---- domains --------------------------------------------------------------------------------

// deniedInDomain are the ASCII characters a domain may not hold (AsciiDenyList::URL): the
// controls, space and DEL, and the forbidden domain code points.
func deniedInDomain(c rune) bool {
	return c <= ' ' || c == 0x7f || strings.ContainsRune("%#/:<>?@[\\]^|", c)
}

// domainToASCII is UTS #46 ToASCII as the url crate calls it (no hyphen or length checks, the
// URL deny list); see the file comment for what it approximates.
func domainToASCII(b []byte) (string, error) {
	if !utf8.Valid(b) {
		return "", errIDNA
	}
	s := string(b)
	ascii := true
	for i := 0; i < len(s); i++ {
		if s[i] >= utf8.RuneSelf {
			ascii = false
			break
		}
	}
	if !ascii {
		// What UTS #46 ignores goes, the full stops it maps to '.' become dots, and fullwidth
		// ASCII becomes ASCII.
		s = strings.Map(func(r rune) rune {
			switch {
			case ignoredInDomain(r):
				return -1
			case r == 0x3002 || r == 0xff0e || r == 0xff61:
				return '.'
			case r >= 0xff01 && r <= 0xff5e:
				return r - 0xff01 + '!'
			}
			return r
		}, s)
	}
	labels := strings.Split(s, ".")
	for i, label := range labels {
		out, err := labelToASCII(label)
		if err != nil {
			return "", err
		}
		labels[i] = out
	}
	return strings.Join(labels, "."), nil
}

// ignoredInDomain are the code points UTS #46 maps to nothing: the soft hyphen, the combining
// grapheme joiner, the Mongolian and other variation selectors, the zero width space, the word
// joiner, the invisible plus and the byte order mark.
func ignoredInDomain(r rune) bool {
	switch {
	case r == 0x00ad, r == 0x034f, r >= 0x180b && r <= 0x180d, r == 0x180f, r == 0x200b,
		r == 0x2060, r == 0x2064, r >= 0xfe00 && r <= 0xfe0f, r == 0xfeff,
		r >= 0x1bca0 && r <= 0x1bca3, r >= 0xe0100 && r <= 0xe01ef:
		return true
	}
	return false
}

func labelToASCII(label string) (string, error) {
	isASCII := true
	for _, r := range label {
		if r >= utf8.RuneSelf {
			isASCII = false
			break
		}
	}
	if isASCII {
		lower := strings.ToLower(label)
		for _, r := range lower {
			if deniedInDomain(r) {
				return "", errIDNA
			}
		}
		if strings.HasPrefix(lower, "xn--") {
			if strings.HasSuffix(lower, "-") {
				return "", errIDNA
			}
			decoded, ok := punycodeDecode(lower[4:])
			if !ok || !validDecodedLabel(decoded) {
				return "", errIDNA
			}
		}
		return lower, nil
	}
	lower := []rune(strings.ToLower(label))
	for _, r := range lower {
		if r < utf8.RuneSelf && deniedInDomain(r) {
			return "", errIDNA
		}
		if r == utf8.RuneError || unicode.IsControl(r) {
			return "", errIDNA
		}
	}
	if len(lower) > 0 && unicode.Is(unicode.M, lower[0]) {
		return "", errIDNA
	}
	if strings.HasPrefix(string(lower), "xn--") {
		return "", errIDNA
	}
	return "xn--" + punycodeEncode(lower), nil
}

// validDecodedLabel is a short form of the checks UTS #46 makes of a label that came as xn--:
// it must not hold what mapping would change or refuse, and must not start with a mark.
func validDecodedLabel(label []rune) bool {
	if len(label) == 0 || unicode.Is(unicode.M, label[0]) {
		return false
	}
	for _, r := range label {
		if r == '.' || r == utf8.RuneError || unicode.IsControl(r) || unicode.ToLower(r) != r {
			return false
		}
		if r < utf8.RuneSelf && deniedInDomain(r) {
			return false
		}
		if r >= 0xff01 && r <= 0xff5e {
			return false
		}
	}
	return true
}

// Punycode (RFC 3492) parameters.
const (
	pcBase        = 36
	pcTMin        = 1
	pcTMax        = 26
	pcSkew        = 38
	pcDamp        = 700
	pcInitialBias = 72
	pcInitialN    = 128
)

func pcAdapt(delta, points int, first bool) int {
	if first {
		delta /= pcDamp
	} else {
		delta /= 2
	}
	delta += delta / points
	k := 0
	for delta > ((pcBase-pcTMin)*pcTMax)/2 {
		delta /= pcBase - pcTMin
		k += pcBase
	}
	return k + (pcBase-pcTMin+1)*delta/(delta+pcSkew)
}

func pcDigit(d int) byte {
	if d < 26 {
		return byte('a' + d)
	}
	return byte('0' + d - 26)
}

func punycodeEncode(input []rune) string {
	var out []byte
	for _, r := range input {
		if r < 0x80 {
			out = append(out, byte(r))
		}
	}
	basic := len(out)
	h := basic
	if basic > 0 {
		out = append(out, '-')
	}
	n, delta, bias := pcInitialN, 0, pcInitialBias
	for h < len(input) {
		m := int(^uint(0) >> 1)
		for _, r := range input {
			if int(r) >= n && int(r) < m {
				m = int(r)
			}
		}
		delta += (m - n) * (h + 1)
		n = m
		for _, r := range input {
			if int(r) < n {
				delta++
			}
			if int(r) == n {
				q := delta
				for k := pcBase; ; k += pcBase {
					t := k - bias
					if t < pcTMin {
						t = pcTMin
					} else if t > pcTMax {
						t = pcTMax
					}
					if q < t {
						break
					}
					out = append(out, pcDigit(t+(q-t)%(pcBase-t)))
					q = (q - t) / (pcBase - t)
				}
				out = append(out, pcDigit(q))
				bias = pcAdapt(delta, h+1, h == basic)
				delta = 0
				h++
			}
		}
		delta++
		n++
	}
	return string(out)
}

func punycodeDecode(s string) ([]rune, bool) {
	var out []rune
	if i := strings.LastIndexByte(s, '-'); i >= 0 {
		for _, c := range []byte(s[:i]) {
			if c >= 0x80 {
				return nil, false
			}
			out = append(out, rune(c))
		}
		s = s[i+1:]
	}
	n, i, bias := pcInitialN, 0, pcInitialBias
	for len(s) > 0 {
		oldI, w := i, 1
		for k := pcBase; ; k += pcBase {
			if len(s) == 0 {
				return nil, false
			}
			c := s[0]
			s = s[1:]
			var digit int
			switch {
			case c >= 'a' && c <= 'z':
				digit = int(c - 'a')
			case c >= 'A' && c <= 'Z':
				digit = int(c - 'A')
			case c >= '0' && c <= '9':
				digit = int(c-'0') + 26
			default:
				return nil, false
			}
			if digit > (1<<31-1-i)/w {
				return nil, false
			}
			i += digit * w
			t := k - bias
			if t < pcTMin {
				t = pcTMin
			} else if t > pcTMax {
				t = pcTMax
			}
			if digit < t {
				break
			}
			if w > (1<<31-1)/(pcBase-t) {
				return nil, false
			}
			w *= pcBase - t
		}
		count := len(out) + 1
		bias = pcAdapt(i-oldI, count, oldI == 0)
		if i/count > 0x10ffff-n {
			return nil, false
		}
		n += i / count
		i %= count
		if n > 0x10ffff || (n >= 0xd800 && n <= 0xdfff) {
			return nil, false
		}
		out = append(out[:i], append([]rune{rune(n)}, out[i:]...)...)
		i++
	}
	return out, true
}

// ---- path, query and fragment ---------------------------------------------------------------

// The percent-encode sets of the url crate, beyond the C0 controls, DEL and every non-ASCII
// byte, which all of them encode.
const (
	pathSet     = " \"#<>?^`{}"
	querySet    = " \"#<>'" // the special-query set
	fragmentSet = " \"<>`"
)

func percentEncode(b *strings.Builder, s, set string) {
	const hex = "0123456789ABCDEF"
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c < 0x20 || c >= 0x7f || strings.IndexByte(set, c) >= 0 {
			b.WriteByte('%')
			b.WriteByte(hex[c>>4])
			b.WriteByte(hex[c&15])
			continue
		}
		b.WriteByte(c)
	}
}

// pathQueryFragment reads what follows the host and port of a special scheme.
func (u *parsedURL) pathQueryFragment(s string) {
	pathEnd := strings.IndexAny(s, "?#")
	if pathEnd < 0 {
		pathEnd = len(s)
	}
	u.path = specialPath(s[:pathEnd])
	s = s[pathEnd:]
	if strings.HasPrefix(s, "?") {
		end := strings.IndexByte(s, '#')
		if end < 0 {
			end = len(s)
		}
		var b strings.Builder
		b.WriteByte('?')
		percentEncode(&b, s[1:end], querySet)
		u.query = b.String()
		s = s[end:]
	}
	if strings.HasPrefix(s, "#") {
		var b strings.Builder
		b.WriteByte('#')
		percentEncode(&b, s[1:], fragmentSet)
		u.fragment = b.String()
	}
}

// specialPath is the path state of a special URL: segments split at / or \, each
// percent-encoded, . and .. resolved. It always starts with a slash.
func specialPath(s string) string {
	if s != "" && isSlash(s[0]) {
		s = s[1:]
	}
	var segments []string
	for {
		end := strings.IndexAny(s, `/\`)
		last := end < 0
		if last {
			end = len(s)
		}
		var b strings.Builder
		percentEncode(&b, s[:end], pathSet)
		segment := b.String()
		switch {
		case isDoubleDot(segment):
			if len(segments) > 0 {
				segments = segments[:len(segments)-1]
			}
			if last {
				segments = append(segments, "")
			}
		case isSingleDot(segment):
			if last {
				segments = append(segments, "")
			}
		default:
			segments = append(segments, segment)
		}
		if last {
			break
		}
		s = s[end+1:]
	}
	return "/" + strings.Join(segments, "/")
}

func isSingleDot(s string) bool { return s == "." || strings.EqualFold(s, "%2e") }

func isDoubleDot(s string) bool {
	switch strings.ToLower(s) {
	case "..", ".%2e", "%2e.", "%2e%2e":
		return true
	}
	return false
}

func isASCIIAlpha(c byte) bool { return (c|0x20) >= 'a' && (c|0x20) <= 'z' }
func isASCIIDigit(c byte) bool { return c >= '0' && c <= '9' }
func isHex(c byte) bool {
	return isASCIIDigit(c) || ((c|0x20) >= 'a' && (c|0x20) <= 'f')
}
func unhex(c byte) byte {
	if isASCIIDigit(c) {
		return c - '0'
	}
	return (c | 0x20) - 'a' + 10
}
