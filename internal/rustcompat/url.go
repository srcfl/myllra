package rustcompat

import (
	"errors"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// URL is what url::Url::parse (the WHATWG URL standard) made of an absolute URL: enough to tell
// whether it parses, which scheme and host it names, and where a request to it goes.
type URL struct {
	// Scheme is in lower case.
	Scheme string
	// HasHost is url's host().is_some().
	HasHost bool
	// Userinfo is what came before the last @ of the authority, as written.
	Userinfo string
	// Host is the host as the standard writes it: a domain in lower case, an IPv4 address in
	// dotted form, or an IPv6 address in brackets.
	Host string
	// Port is the port, or "" when there is none or it is the scheme's default.
	Port string
	// Rest is the path, query and fragment; for a special scheme the path starts with / and
	// its backslashes are slashes.
	Rest string
}

// URL parse errors, worded as the url crate's ParseError.
var (
	ErrEmptyHost           = errors.New("empty host")
	ErrIdna                = errors.New("invalid international domain name")
	ErrInvalidPort         = errors.New("invalid port number")
	ErrInvalidIPv4         = errors.New("invalid IPv4 address")
	ErrInvalidIPv6         = errors.New("invalid IPv6 address")
	ErrInvalidDomainChar   = errors.New("invalid domain character")
	ErrRelativeWithoutBase = errors.New("relative URL without a base")
)

var specialPorts = map[string]string{"http": "80", "https": "443", "ws": "80", "wss": "443", "ftp": "21", "file": ""}

// String writes the URL back, as a request to it would go out.
func (u URL) String() string {
	var b strings.Builder
	b.WriteString(u.Scheme)
	b.WriteByte(':')
	if u.HasHost {
		b.WriteString("//")
		if u.Userinfo != "" {
			b.WriteString(u.Userinfo)
			b.WriteByte('@')
		}
		b.WriteString(u.Host)
		if u.Port != "" {
			b.WriteByte(':')
			b.WriteString(u.Port)
		}
	}
	b.WriteString(u.Rest)
	return b.String()
}

// ParseURL parses raw as url::Url::parse does with no base, and fails where it fails, with its
// error. Domain names that are not ASCII are checked only for the characters URLs forbid: the
// url crate ran them through all of UTS 46, which takes tables this build does not carry.
func ParseURL(raw string) (URL, error) {
	input := strings.TrimFunc(raw, func(r rune) bool { return r <= 0x20 })
	input = strings.Map(func(r rune) rune {
		if r == '\t' || r == '\n' || r == '\r' {
			return -1
		}
		return r
	}, input)

	scheme, rest, ok := splitScheme(input)
	if !ok {
		return URL{}, ErrRelativeWithoutBase
	}
	scheme = strings.ToLower(scheme)
	u := URL{Scheme: scheme}
	defaultPort, special := specialPorts[scheme]
	switch {
	case scheme == "file":
		// file://host/path, or a path with no host at all.
		if len(rest) < 2 || !strings.ContainsRune(`/\`, rune(rest[0])) || !strings.ContainsRune(`/\`, rune(rest[1])) {
			u.Rest = specialPath(rest)
			return u, nil
		}
		rest = rest[2:]
	case special:
		rest = strings.TrimLeft(rest, `/\`)
	default:
		after, slashes := strings.CutPrefix(rest, "//")
		if !slashes {
			// A path with no authority, such as mailto:x: nothing in it can fail.
			u.Rest = rest
			return u, nil
		}
		rest = after
	}

	end := strings.IndexFunc(rest, func(r rune) bool {
		return r == '/' || r == '?' || r == '#' || (special && r == '\\')
	})
	if end < 0 {
		end = len(rest)
	}
	authority, tail := rest[:end], rest[end:]
	hostport := authority
	if at := strings.LastIndexByte(authority, '@'); at >= 0 {
		u.Userinfo = authority[:at]
		hostport = authority[at+1:]
		if at == 0 && hostport == "" && tail != "" {
			return URL{}, ErrEmptyHost
		}
	}
	// The host is read before the port, so a bad host is the error even when the port is bad
	// too.
	hostText, portText, hasPort := splitHostPort(hostport)
	host, err := parseHost(hostText, scheme, special)
	if err != nil {
		return URL{}, err
	}
	// A file URL with an empty host has none.
	u.HasHost = !(scheme == "file" && host == "")
	u.Host = host
	if hasPort {
		port, err := parsePort(portText)
		if err != nil {
			return URL{}, err
		}
		if port != defaultPort || !special {
			u.Port = port
		}
	}
	if special {
		if path, query, found := strings.Cut(tail, "?"); found && !strings.Contains(path, "#") {
			u.Rest = specialPath(path) + "?" + query
		} else if path, frag, found := strings.Cut(tail, "#"); found {
			u.Rest = specialPath(path) + "#" + frag
		} else {
			u.Rest = specialPath(tail)
		}
	} else {
		u.Rest = tail
	}
	return u, nil
}

// splitScheme reads `scheme:` at the start of s: a letter, then letters, digits, + - and .
func splitScheme(s string) (scheme, rest string, ok bool) {
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case isASCIIAlpha(c):
		case i > 0 && (isASCIIDigit(c) || c == '+' || c == '-' || c == '.'):
		case i > 0 && c == ':':
			return s[:i], s[i+1:], true
		default:
			return "", "", false
		}
	}
	return "", "", false
}

// specialPath is the path of a special URL: backslashes read as slashes, . and .. segments
// resolved, and never empty.
func specialPath(p string) string {
	segments := strings.Split(strings.TrimPrefix(strings.ReplaceAll(p, `\`, "/"), "/"), "/")
	out := make([]string, 0, len(segments))
	for i, s := range segments {
		last := i == len(segments)-1
		switch strings.ToLower(s) {
		case "..", ".%2e", "%2e.", "%2e%2e":
			if len(out) > 0 {
				out = out[:len(out)-1]
			}
			if last {
				out = append(out, "")
			}
		case ".", "%2e":
			if last {
				out = append(out, "")
			}
		default:
			out = append(out, s)
		}
	}
	return "/" + strings.Join(out, "/")
}

// splitHostPort splits at the first colon that is not inside brackets.
func splitHostPort(s string) (host, port string, hasPort bool) {
	inBrackets := false
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '[':
			inBrackets = true
		case ']':
			inBrackets = false
		case ':':
			if !inBrackets {
				return s[:i], s[i+1:], true
			}
		}
	}
	return s, "", false
}

func parsePort(s string) (string, error) {
	if s == "" {
		return "", nil
	}
	n := 0
	for i := 0; i < len(s); i++ {
		if !isASCIIDigit(s[i]) {
			return "", ErrInvalidPort
		}
		n = n*10 + int(s[i]-'0')
		if n > 65535 {
			return "", ErrInvalidPort
		}
	}
	return strconv.Itoa(n), nil
}

func parseHost(s, scheme string, special bool) (string, error) {
	if strings.HasPrefix(s, "[") {
		if !strings.HasSuffix(s, "]") {
			return "", ErrInvalidIPv6
		}
		addr, ok := parseIPv6(s[1 : len(s)-1])
		if !ok {
			return "", ErrInvalidIPv6
		}
		return "[" + formatIPv6(addr) + "]", nil
	}
	if !special {
		// An opaque host: anything but the characters a host may never hold.
		if strings.ContainsFunc(s, func(r rune) bool { return r != '%' && forbiddenHost(r) }) {
			return "", ErrInvalidDomainChar
		}
		return s, nil
	}
	if s == "" {
		if scheme == "file" {
			return "", nil
		}
		return "", ErrEmptyHost
	}
	domain := Lossy(percentDecode(s))
	ascii, err := domainToASCII(domain)
	if err != nil {
		return "", err
	}
	if ascii == "" {
		if scheme == "file" {
			return "", nil
		}
		return "", ErrEmptyHost
	}
	if endsInNumber(ascii) {
		ip, ok := parseIPv4(ascii)
		if !ok {
			return "", ErrInvalidIPv4
		}
		return strconv.Itoa(int(ip>>24)) + "." + strconv.Itoa(int(ip>>16&0xff)) + "." +
			strconv.Itoa(int(ip>>8&0xff)) + "." + strconv.Itoa(int(ip&0xff)), nil
	}
	if scheme == "file" && ascii == "localhost" {
		return "", nil
	}
	return ascii, nil
}

func percentDecode(s string) []byte {
	out := make([]byte, 0, len(s))
	for i := 0; i < len(s); i++ {
		if s[i] == '%' && i+2 < len(s) && isHex(s[i+1]) && isHex(s[i+2]) {
			v, _ := strconv.ParseUint(s[i+1:i+3], 16, 8)
			out = append(out, byte(v))
			i += 2
			continue
		}
		out = append(out, s[i])
	}
	return out
}

// forbiddenHost is a forbidden host code point of the URL standard.
func forbiddenHost(r rune) bool {
	switch r {
	case 0, '\t', '\n', '\r', ' ', '#', '/', ':', '<', '>', '?', '@', '[', '\\', ']', '^', '|':
		return true
	}
	return false
}

// forbiddenDomain is a forbidden domain code point: the host ones, C0 controls, % and DEL.
func forbiddenDomain(r rune) bool {
	return forbiddenHost(r) || r <= 0x1f || r == '%' || r == 0x7f
}

// domainToASCII is idna::domain_to_ascii_cow with the URL deny list, for what the bridge
// meets: ASCII names in lower case, xn-- labels that must decode, and other names checked for
// characters no domain may hold.
func domainToASCII(domain string) (string, error) {
	if strings.ContainsFunc(domain, forbiddenDomain) {
		return "", ErrIdna
	}
	ascii := true
	for i := 0; i < len(domain); i++ {
		if domain[i] >= utf8.RuneSelf {
			ascii = false
			break
		}
	}
	if !ascii {
		for _, r := range domain {
			if r == utf8.RuneError || unicode.IsControl(r) || unicode.Is(unicode.Zs, r) ||
				unicode.In(r, unicode.Co, unicode.Cs) {
				return "", ErrIdna
			}
		}
		return strings.ToLower(domain), nil
	}
	lower := strings.ToLower(domain)
	for _, label := range strings.Split(lower, ".") {
		encoded, ok := strings.CutPrefix(label, "xn--")
		if !ok {
			continue
		}
		decoded, ok := punycodeDecode(encoded)
		if !ok || decoded == "" || !hasNonASCII(decoded) {
			return "", ErrIdna
		}
		for _, r := range decoded {
			if unicode.IsControl(r) || unicode.IsUpper(r) || forbiddenDomain(r) || r == '.' ||
				unicode.Is(unicode.Zs, r) {
				return "", ErrIdna
			}
		}
	}
	return lower, nil
}

func hasNonASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= utf8.RuneSelf {
			return true
		}
	}
	return false
}

// punycodeDecode is RFC 3492's decoder for one label without its xn-- prefix.
func punycodeDecode(s string) (string, bool) {
	const (
		base, tMin, tMax, skew, damp = 36, 1, 26, 38, 700
		initialBias, initialN        = 72, 128
	)
	var out []rune
	if i := strings.LastIndexByte(s, '-'); i >= 0 {
		for _, c := range []byte(s[:i]) {
			if c >= utf8.RuneSelf {
				return "", false
			}
			out = append(out, rune(c))
		}
		s = s[i+1:]
		if i > 0 && s == "" {
			// Only basic code points: a label that needed no encoding.
			return string(out), true
		}
	}
	n, bias, i := initialN, initialBias, 0
	for pos := 0; pos < len(s); {
		oldi, w := i, 1
		for k := base; ; k += base {
			if pos >= len(s) {
				return "", false
			}
			c := s[pos]
			pos++
			var digit int
			switch {
			case c >= '0' && c <= '9':
				digit = int(c-'0') + 26
			case c >= 'a' && c <= 'z':
				digit = int(c - 'a')
			case c >= 'A' && c <= 'Z':
				digit = int(c - 'A')
			default:
				return "", false
			}
			if digit > (1<<31-1-i)/w {
				return "", false
			}
			i += digit * w
			t := k - bias
			if t < tMin {
				t = tMin
			} else if t > tMax {
				t = tMax
			}
			if digit < t {
				break
			}
			if w > (1<<31-1)/(base-t) {
				return "", false
			}
			w *= base - t
		}
		count := len(out) + 1
		delta := i - oldi
		if oldi == 0 {
			delta /= damp
		} else {
			delta /= 2
		}
		delta += delta / count
		k := 0
		for delta > ((base-tMin)*tMax)/2 {
			delta /= base - tMin
			k += base
		}
		bias = k + (base-tMin+1)*delta/(delta+skew)
		if i/count > 1<<31-1-n {
			return "", false
		}
		n += i / count
		i %= count
		if n > unicode.MaxRune || (n >= 0xD800 && n <= 0xDFFF) {
			return "", false
		}
		out = append(out[:i], append([]rune{rune(n)}, out[i:]...)...)
		i++
	}
	return string(out), true
}

// endsInNumber is the URL standard's "ends in a number" for a host.
func endsInNumber(host string) bool {
	parts := strings.Split(host, ".")
	last := parts[len(parts)-1]
	if last == "" {
		if len(parts) == 1 {
			return false
		}
		last = parts[len(parts)-2]
	}
	if last != "" && strings.IndexFunc(last, func(r rune) bool { return r < '0' || r > '9' }) < 0 {
		return true
	}
	_, ok, _ := parseIPv4Number(last)
	return ok
}

// parseIPv4Number reads one part of an IPv4 address: decimal, 0x hex or 0 octal. fits is false
// for a number past 32 bits, which is still a number.
func parseIPv4Number(s string) (n uint32, ok, fits bool) {
	if s == "" {
		return 0, false, false
	}
	radix := 10
	switch {
	case strings.HasPrefix(s, "0x") || strings.HasPrefix(s, "0X"):
		s, radix = s[2:], 16
	case len(s) >= 2 && s[0] == '0':
		s, radix = s[1:], 8
	}
	if s == "" {
		return 0, true, true
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		valid := false
		switch radix {
		case 8:
			valid = c >= '0' && c <= '7'
		case 10:
			valid = isASCIIDigit(c)
		case 16:
			valid = isHex(c)
		}
		if !valid {
			return 0, false, false
		}
	}
	v, err := strconv.ParseUint(s, radix, 32)
	if err != nil {
		return 0, true, false
	}
	return uint32(v), true, true
}

func parseIPv4(host string) (uint32, bool) {
	parts := strings.Split(host, ".")
	if parts[len(parts)-1] == "" {
		parts = parts[:len(parts)-1]
	}
	if len(parts) > 4 || len(parts) == 0 {
		return 0, false
	}
	numbers := make([]uint32, 0, len(parts))
	for _, part := range parts {
		n, ok, fits := parseIPv4Number(part)
		if !ok || !fits {
			return 0, false
		}
		numbers = append(numbers, n)
	}
	ip := numbers[len(numbers)-1]
	numbers = numbers[:len(numbers)-1]
	if uint64(ip) > uint64(^uint32(0))>>(8*len(numbers)) {
		return 0, false
	}
	for i, n := range numbers {
		if n > 255 {
			return 0, false
		}
		ip += n << (8 * (3 - i))
	}
	return ip, true
}

// parseIPv6 is the URL standard's IPv6 parser.
func parseIPv6(s string) ([8]uint16, bool) {
	var addr [8]uint16
	piece, compress, p := 0, -1, 0
	at := func(i int) int {
		if i < len(s) {
			return int(s[i])
		}
		return -1
	}
	if at(p) == ':' {
		if at(p+1) != ':' {
			return addr, false
		}
		p += 2
		piece++
		compress = piece
	}
	for at(p) != -1 {
		if piece == 8 {
			return addr, false
		}
		if at(p) == ':' {
			if compress != -1 {
				return addr, false
			}
			p++
			piece++
			compress = piece
			continue
		}
		value, length := 0, 0
		for length < 4 && at(p) != -1 && isHex(byte(at(p))) {
			d, _ := strconv.ParseUint(string(rune(at(p))), 16, 8)
			value = value*16 + int(d)
			p++
			length++
		}
		if at(p) == '.' {
			if length == 0 {
				return addr, false
			}
			p -= length
			if piece > 6 {
				return addr, false
			}
			seen := 0
			for at(p) != -1 {
				v := -1
				if seen > 0 {
					if at(p) == '.' && seen < 4 {
						p++
					} else {
						return addr, false
					}
				}
				if at(p) == -1 || !isASCIIDigit(byte(at(p))) {
					return addr, false
				}
				for at(p) != -1 && isASCIIDigit(byte(at(p))) {
					d := at(p) - '0'
					switch v {
					case -1:
						v = d
					case 0:
						return addr, false
					default:
						v = v*10 + d
					}
					if v > 255 {
						return addr, false
					}
					p++
				}
				addr[piece] = addr[piece]*0x100 + uint16(v)
				seen++
				if seen == 2 || seen == 4 {
					piece++
				}
			}
			if seen != 4 {
				return addr, false
			}
			break
		} else if at(p) == ':' {
			p++
			if at(p) == -1 {
				return addr, false
			}
		} else if at(p) != -1 {
			return addr, false
		}
		addr[piece] = uint16(value)
		piece++
	}
	if compress != -1 {
		swaps := piece - compress
		piece = 7
		for piece != 0 && swaps > 0 {
			addr[piece], addr[compress+swaps-1] = addr[compress+swaps-1], addr[piece]
			piece--
			swaps--
		}
	} else if piece != 8 {
		return addr, false
	}
	return addr, true
}

// formatIPv6 writes an address as the URL standard does: lower-case hex, the first longest run
// of two or more zero pieces as ::.
func formatIPv6(addr [8]uint16) string {
	start, length := -1, 1
	for i := 0; i < 8; {
		if addr[i] != 0 {
			i++
			continue
		}
		j := i
		for j < 8 && addr[j] == 0 {
			j++
		}
		if j-i > length {
			start, length = i, j-i
		}
		i = j
	}
	var b strings.Builder
	for i := 0; i < 8; i++ {
		if i == start {
			b.WriteString("::")
			i += length - 1
			continue
		}
		if i > 0 && i != start+length {
			b.WriteByte(':')
		}
		b.WriteString(strconv.FormatUint(uint64(addr[i]), 16))
	}
	return b.String()
}

func isASCIIAlpha(c byte) bool { return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') }
func isASCIIDigit(c byte) bool { return c >= '0' && c <= '9' }
func isHex(c byte) bool {
	return isASCIIDigit(c) || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
}
