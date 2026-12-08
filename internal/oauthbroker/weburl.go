package oauthbroker

import (
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// The part of the WHATWG URL Standard the broker needs, read and written the way the Rust build's
// url crate (2.5) reads and writes it. Redirect addresses go back out in Location headers, so
// their bytes matter: a host is lower-cased, a default port is dropped, a path's dot segments are
// taken out, and what a query, path or fragment may not hold is percent-encoded. Go's net/url
// does none of that the same way.
//
// One approximation: a host with characters outside ASCII is mapped by lower-casing and
// Punycode only, not by the full UTS 46 tables (no NFC, no disallowed-character list). Every
// ASCII host is read exactly as the url crate reads it.

// webURL is a parsed URL. Its parts are kept as the url crate serializes them.
type webURL struct {
	scheme  string
	special bool
	// authority is whether the serialization has "//" after the scheme.
	authority bool
	// username and password are percent-encoded; password is "" when there is none.
	username string
	password string
	// host is the serialized host ("" for none): a domain, a dotted IPv4 address or an IPv6
	// address in brackets.
	host string
	// port is -1 when there is none or it is the scheme's default.
	port int
	// opaque is a path that is not a list of segments ("mailto:x").
	opaque     bool
	opaquePath string
	segments   []string
	query      *string
	fragment   *string
}

// defaultPort is the url crate's default_port.
func defaultPort(scheme string) int {
	switch scheme {
	case "http", "ws":
		return 80
	case "https", "wss":
		return 443
	case "ftp":
		return 21
	}
	return -1
}

func isSpecialScheme(scheme string) bool {
	switch scheme {
	case "http", "https", "ws", "wss", "ftp", "file":
		return true
	}
	return false
}

// portOrKnownDefault is Url::port_or_known_default: -1 when neither is known.
func (u *webURL) portOrKnownDefault() int {
	if u.port >= 0 {
		return u.port
	}
	return defaultPort(u.scheme)
}

// path is Url::path.
func (u *webURL) path() string {
	if u.opaque {
		return u.opaquePath
	}
	if len(u.segments) == 0 {
		return ""
	}
	return "/" + strings.Join(u.segments, "/")
}

// String is the URL's serialization (Url::to_string).
func (u *webURL) String() string {
	var b strings.Builder
	b.WriteString(u.scheme)
	b.WriteByte(':')
	if u.authority {
		b.WriteString("//")
		if u.username != "" || u.password != "" {
			b.WriteString(u.username)
			if u.password != "" {
				b.WriteByte(':')
				b.WriteString(u.password)
			}
			b.WriteByte('@')
		}
		b.WriteString(u.host)
		if u.port >= 0 {
			b.WriteByte(':')
			b.WriteString(strconv.Itoa(u.port))
		}
	} else if !u.opaque && len(u.segments) > 1 && u.segments[0] == "" {
		// A path that starts with an empty segment would read back as a host.
		b.WriteString("/.")
	}
	b.WriteString(u.path())
	if u.query != nil {
		b.WriteByte('?')
		b.WriteString(*u.query)
	}
	if u.fragment != nil {
		b.WriteByte('#')
		b.WriteString(*u.fragment)
	}
	return b.String()
}

// appendPairs is query_pairs_mut().append_pair for each pair, in order.
func (u *webURL) appendPairs(pairs ...[2]string) {
	var q string
	if u.query != nil {
		q = *u.query
	}
	var b strings.Builder
	b.WriteString(q)
	for _, p := range pairs {
		if b.Len() > 0 {
			b.WriteByte('&')
		}
		b.WriteString(formEncode(p[0]))
		b.WriteByte('=')
		b.WriteString(formEncode(p[1]))
	}
	s := b.String()
	u.query = &s
}

// origin is Url::origin().ascii_serialization(), and false for an opaque origin.
func (u *webURL) origin() (string, bool) {
	switch u.scheme {
	case "blob":
		inner, ok := parseWebURL(u.path())
		if ok && (inner.scheme == "http" || inner.scheme == "https" || inner.scheme == "file") {
			return inner.origin()
		}
		return "", false
	case "ftp", "http", "https", "ws", "wss":
		port := u.portOrKnownDefault()
		if port == defaultPort(u.scheme) {
			return u.scheme + "://" + u.host, true
		}
		return u.scheme + "://" + u.host + ":" + strconv.Itoa(port), true
	}
	return "", false
}

// isC0OrSpace is c0_control_or_space.
func isC0OrSpace(c rune) bool { return c <= 0x20 }

// parseWebURL is Url::parse with no base. The bool is false where the url crate returns an error.
func parseWebURL(input string) (*webURL, bool) {
	s := strings.TrimFunc(input, isC0OrSpace)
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
		return nil, false
	}
	u := &webURL{scheme: scheme, special: isSpecialScheme(scheme), port: -1}
	switch {
	case scheme == "file":
		rest, ok = u.parseFile(rest)
	case u.special:
		rest = strings.TrimLeft(rest, `/\`)
		rest, ok = u.parseAuthority(rest)
	case strings.HasPrefix(rest, "//"):
		rest, ok = u.parseAuthority(rest[2:])
	case strings.HasPrefix(rest, "/"):
		u.segments, rest = parsePathSegments(rest[1:], false)
	default:
		u.opaque = true
		end := strings.IndexAny(rest, "?#")
		if end < 0 {
			end = len(rest)
		}
		u.opaquePath = percentEncode(rest[:end], encodeControls)
		rest = rest[end:]
	}
	if !ok {
		return nil, false
	}
	u.parseQueryAndFragment(rest)
	return u, true
}

// splitScheme reads the scheme, lower-cased, and what follows its colon.
func splitScheme(s string) (scheme, rest string, ok bool) {
	if s == "" || !isASCIIAlpha(s[0]) {
		return "", "", false
	}
	for i := 1; i < len(s); i++ {
		c := s[i]
		switch {
		case isASCIIAlpha(c), c >= '0' && c <= '9', c == '+', c == '-', c == '.':
		case c == ':':
			return strings.ToLower(s[:i]), s[i+1:], true
		default:
			return "", "", false
		}
	}
	return "", "", false
}

func isASCIIAlpha(c byte) bool { return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') }

// parseAuthority reads userinfo, host, port and path after "//".
func (u *webURL) parseAuthority(s string) (string, bool) {
	u.authority = true
	lastAt := -1
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '/' || c == '?' || c == '#' || (c == '\\' && u.special) {
			break
		}
		if c == '@' {
			lastAt = i
		}
	}
	switch {
	case lastAt == 0:
		if len(s) > 1 {
			c := s[1]
			if c == '/' || c == '?' || c == '#' || (u.special && c == '\\') {
				return "", false
			}
		}
		s = s[1:]
	case lastAt > 0:
		user, pass, hasColon := strings.Cut(s[:lastAt], ":")
		u.username = percentEncode(user, encodeUserinfo)
		if hasColon {
			u.password = percentEncode(pass, encodeUserinfo)
		}
		s = s[lastAt+1:]
	}
	hasUserinfo := u.username != "" || u.password != ""

	hostEnd := len(s)
	inBrackets := false
scan:
	for i := 0; i < len(s); i++ {
		switch c := s[i]; {
		case c == ':' && !inBrackets:
			hostEnd = i
			break scan
		case c == '\\' && u.special, c == '/', c == '?', c == '#':
			hostEnd = i
			break scan
		case c == '[':
			inBrackets = true
		case c == ']':
			inBrackets = false
		}
	}
	rawHost := s[:hostEnd]
	s = s[hostEnd:]
	if u.special && rawHost == "" {
		return "", false
	}
	var ok bool
	if u.special {
		u.host, ok = parseSpecialHost(rawHost)
	} else {
		u.host, ok = parseOpaqueHost(rawHost)
	}
	if !ok {
		return "", false
	}
	if u.host == "" && strings.HasPrefix(s, ":") {
		return "", false
	}
	if strings.HasPrefix(s, ":") {
		s, ok = u.parsePort(s[1:])
		if !ok {
			return "", false
		}
	}
	if u.host == "" && hasUserinfo {
		return "", false
	}
	return u.parsePathStart(s), true
}

// parsePort is Parser::parse_port in the URL parser's context.
func (u *webURL) parsePort(s string) (string, bool) {
	port := 0
	digits := false
	i := 0
	for ; i < len(s); i++ {
		c := s[i]
		if c >= '0' && c <= '9' {
			port = port*10 + int(c-'0')
			if port > 65535 {
				return "", false
			}
			digits = true
			continue
		}
		if c != '/' && c != '?' && c != '#' && !(c == '\\' && defaultPort(u.scheme) >= 0) {
			return "", false
		}
		break
	}
	if digits && port != defaultPort(u.scheme) {
		u.port = port
	}
	return s[i:], true
}

// parsePathStart is the path start state after a host.
func (u *webURL) parsePathStart(s string) string {
	if u.special {
		if strings.HasPrefix(s, "/") || strings.HasPrefix(s, `\`) {
			s = s[1:]
		}
		u.segments, s = parsePathSegments(s, true)
		return s
	}
	if s == "" || s[0] == '?' || s[0] == '#' {
		return s
	}
	u.segments, s = parsePathSegments(strings.TrimPrefix(s, "/"), false)
	return s
}

// parseFile reads what follows "file:" (no base URL).
func (u *webURL) parseFile(s string) (string, bool) {
	u.authority = true
	isSlash := func(c byte) bool { return c == '/' || c == '\\' }
	if len(s) >= 2 && isSlash(s[0]) && isSlash(s[1]) {
		s = s[2:]
		end := strings.IndexAny(s, `/\?#`)
		if end < 0 {
			end = len(s)
		}
		rawHost := s[:end]
		if !isWindowsDriveLetter(rawHost) {
			s = s[end:]
			if rawHost != "" {
				host, ok := parseSpecialHost(rawHost)
				if !ok {
					return "", false
				}
				if host != "localhost" {
					u.host = host
				}
			}
		}
	}
	if s != "" && isSlash(s[0]) {
		s = s[1:]
	}
	u.segments, s = parsePathSegments(s, true)
	return s, true
}

func isWindowsDriveLetter(s string) bool {
	return len(s) == 2 && isASCIIAlpha(s[0]) && (s[1] == ':' || s[1] == '|')
}

// parsePathSegments is the path state: segments up to a '?' or '#', with "." and ".." (also
// percent-encoded) taken out. It returns what is left.
func parsePathSegments(s string, special bool) ([]string, string) {
	segments := []string{}
	start := 0
	for i := 0; ; i++ {
		atEnd := i == len(s)
		var c byte
		if !atEnd {
			c = s[i]
		}
		slash := !atEnd && (c == '/' || (special && c == '\\'))
		if !atEnd && !slash && c != '?' && c != '#' {
			continue
		}
		buffer := percentEncode(s[start:i], encodePath)
		switch {
		case isDoubleDot(buffer):
			if len(segments) > 0 {
				segments = segments[:len(segments)-1]
			}
			if !slash {
				segments = append(segments, "")
			}
		case isSingleDot(buffer):
			if !slash {
				segments = append(segments, "")
			}
		default:
			segments = append(segments, buffer)
		}
		if !slash {
			return segments, s[i:]
		}
		start = i + 1
	}
}

func isSingleDot(s string) bool { return s == "." || strings.EqualFold(s, "%2e") }

func isDoubleDot(s string) bool {
	switch strings.ToLower(s) {
	case "..", ".%2e", "%2e.", "%2e%2e":
		return true
	}
	return false
}

// parseQueryAndFragment reads "?query" and "#fragment", whatever is left after the path.
func (u *webURL) parseQueryAndFragment(s string) {
	if strings.HasPrefix(s, "?") {
		end := strings.IndexByte(s, '#')
		if end < 0 {
			end = len(s)
		}
		set := encodeQuery
		if u.special {
			set = encodeSpecialQuery
		}
		q := percentEncode(s[1:end], set)
		u.query = &q
		s = s[end:]
	}
	if strings.HasPrefix(s, "#") {
		f := percentEncode(s[1:], encodeFragment)
		u.fragment = &f
	}
}

// ---- hosts ----

// parseOpaqueHost is Host::parse_opaque, for schemes that are not special.
func parseOpaqueHost(s string) (string, bool) {
	if strings.HasPrefix(s, "[") {
		if !strings.HasSuffix(s, "]") {
			return "", false
		}
		addr, ok := parseIPv6(s[1 : len(s)-1])
		if !ok {
			return "", false
		}
		return "[" + formatIPv6(addr) + "]", true
	}
	if strings.ContainsAny(s, "\x00\t\n\r #/:<>?@[\\]^|") {
		return "", false
	}
	return percentEncode(s, encodeControls), true
}

// parseSpecialHost is Host::parse: an IPv6 address in brackets, an IPv4 address, or a domain
// through domain-to-ASCII.
func parseSpecialHost(s string) (string, bool) {
	if strings.HasPrefix(s, "[") {
		if !strings.HasSuffix(s, "]") {
			return "", false
		}
		addr, ok := parseIPv6(s[1 : len(s)-1])
		if !ok {
			return "", false
		}
		return "[" + formatIPv6(addr) + "]", true
	}
	domain, ok := domainToASCII(percentDecode(s))
	if !ok || domain == "" {
		return "", false
	}
	if endsInANumber(domain) {
		v4, ok := parseIPv4(domain)
		if !ok {
			return "", false
		}
		return strconv.Itoa(int(v4>>24)) + "." + strconv.Itoa(int(v4>>16&0xff)) + "." +
			strconv.Itoa(int(v4>>8&0xff)) + "." + strconv.Itoa(int(v4&0xff)), true
	}
	return domain, true
}

// endsInANumber is the ends-in-a-number checker.
func endsInANumber(s string) bool {
	parts := strings.Split(s, ".")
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
	_, _, ok := parseIPv4Number(last)
	return ok
}

// parseIPv4Number is the IPv4 number parser: the value, whether it overflowed 32 bits, and
// whether it is a number at all.
func parseIPv4Number(s string) (uint32, bool, bool) {
	if s == "" {
		return 0, false, false
	}
	radix := 10
	switch {
	case strings.HasPrefix(s, "0x") || strings.HasPrefix(s, "0X"):
		s = s[2:]
		radix = 16
	case len(s) >= 2 && s[0] == '0':
		s = s[1:]
		radix = 8
	}
	if s == "" {
		return 0, false, true
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		var valid bool
		switch radix {
		case 8:
			valid = c >= '0' && c <= '7'
		case 10:
			valid = c >= '0' && c <= '9'
		default:
			valid = (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
		}
		if !valid {
			return 0, false, false
		}
	}
	n, err := strconv.ParseUint(s, radix, 32)
	if err != nil {
		return 0, true, true
	}
	return uint32(n), false, true
}

// parseIPv4 is the IPv4 parser.
func parseIPv4(s string) (uint32, bool) {
	parts := strings.Split(s, ".")
	if parts[len(parts)-1] == "" {
		parts = parts[:len(parts)-1]
	}
	if len(parts) > 4 || len(parts) == 0 {
		return 0, false
	}
	numbers := make([]uint32, 0, len(parts))
	for _, p := range parts {
		n, overflow, ok := parseIPv4Number(p)
		if !ok || overflow {
			return 0, false
		}
		numbers = append(numbers, n)
	}
	ipv4 := numbers[len(numbers)-1]
	numbers = numbers[:len(numbers)-1]
	if uint64(ipv4) > uint64(0xffffffff)>>(8*len(numbers)) {
		return 0, false
	}
	for _, n := range numbers {
		if n > 255 {
			return 0, false
		}
	}
	for i, n := range numbers {
		ipv4 += n << (8 * (3 - i))
	}
	return ipv4, true
}

// parseIPv6 is the IPv6 parser, as the url crate writes it.
func parseIPv6(s string) ([8]uint16, bool) {
	var pieces [8]uint16
	input := []byte(s)
	n := len(input)
	if n < 2 {
		return pieces, false
	}
	pointer, i := 0, 0
	compress := -1
	if input[0] == ':' {
		if input[1] != ':' {
			return pieces, false
		}
		i = 2
		pointer = 1
		compress = 1
	}
	isV4 := false
	for i < n {
		if pointer == 8 {
			return pieces, false
		}
		if input[i] == ':' {
			if compress >= 0 {
				return pieces, false
			}
			i++
			pointer++
			compress = pointer
			continue
		}
		start := i
		end := min(n, start+4)
		var value uint16
		for i < end {
			d, ok := hexDigit(input[i])
			if !ok {
				break
			}
			value = value*16 + uint16(d)
			i++
		}
		if i < n {
			switch input[i] {
			case '.':
				if i == start {
					return pieces, false
				}
				i = start
				if pointer > 6 {
					return pieces, false
				}
				isV4 = true
			case ':':
				i++
				if i == n {
					return pieces, false
				}
			default:
				return pieces, false
			}
		}
		if isV4 {
			break
		}
		pieces[pointer] = value
		pointer++
	}
	if isV4 {
		if pointer > 6 {
			return pieces, false
		}
		seen := 0
		for i < n {
			if seen > 0 {
				if seen < 4 && input[i] == '.' {
					i++
				} else {
					return pieces, false
				}
			}
			piece := -1
			for i < n && input[i] >= '0' && input[i] <= '9' {
				d := int(input[i] - '0')
				switch piece {
				case -1:
					piece = d
				case 0:
					return pieces, false
				default:
					piece = piece*10 + d
					if piece > 255 {
						return pieces, false
					}
				}
				i++
			}
			if piece < 0 {
				return pieces, false
			}
			pieces[pointer] = pieces[pointer]*0x100 + uint16(piece)
			seen++
			if seen == 2 || seen == 4 {
				pointer++
			}
		}
		if seen != 4 {
			return pieces, false
		}
	}
	if i < n {
		return pieces, false
	}
	if compress >= 0 {
		swaps := pointer - compress
		pointer = 7
		for swaps > 0 {
			pieces[pointer], pieces[compress+swaps-1] = pieces[compress+swaps-1], pieces[pointer]
			swaps--
			pointer--
		}
	} else if pointer != 8 {
		return pieces, false
	}
	return pieces, true
}

func hexDigit(c byte) (byte, bool) {
	switch {
	case c >= '0' && c <= '9':
		return c - '0', true
	case c >= 'a' && c <= 'f':
		return c - 'a' + 10, true
	case c >= 'A' && c <= 'F':
		return c - 'A' + 10, true
	}
	return 0, false
}

// formatIPv6 writes an address with its longest run of two or more zero pieces as "::".
func formatIPv6(p [8]uint16) string {
	bestStart, bestLen, start := -1, 0, -1
	for i := 0; i <= 8; i++ {
		if i < 8 && p[i] == 0 {
			if start < 0 {
				start = i
			}
			continue
		}
		if start >= 0 && i-start > bestLen {
			bestStart, bestLen = start, i-start
		}
		start = -1
	}
	if bestLen < 2 {
		bestStart = -1
	}
	var b strings.Builder
	for i := 0; i < 8; i++ {
		if i == bestStart {
			b.WriteByte(':')
			if i == 0 {
				b.WriteByte(':')
			}
			i += bestLen - 1
			if i == 7 {
				break
			}
			continue
		}
		b.WriteString(strconv.FormatUint(uint64(p[i]), 16))
		if i < 7 {
			b.WriteByte(':')
		}
	}
	return b.String()
}

// domainToASCII is domain-to-ASCII with the URL Standard's forbidden code points. ASCII labels
// are read exactly; see the note at the top of the file for the rest.
func domainToASCII(b []byte) (string, bool) {
	if !utf8.Valid(b) {
		return "", false
	}
	s := strings.Map(func(r rune) rune {
		switch r {
		case '。', '．', '｡':
			return '.'
		}
		return r
	}, string(b))
	labels := strings.Split(s, ".")
	for i, label := range labels {
		out, ok := labelToASCII(label)
		if !ok {
			return "", false
		}
		labels[i] = out
	}
	return strings.Join(labels, "."), true
}

// forbiddenDomainASCII is idna's AsciiDenyList::URL: glyphless characters and these.
func forbiddenDomainASCII(r rune) bool {
	return r <= 0x20 || r == 0x7f || strings.ContainsRune("%#/:<>?@[\\]^|", r)
}

func labelToASCII(label string) (string, bool) {
	ascii := true
	for i := 0; i < len(label); i++ {
		if label[i] >= 0x80 {
			ascii = false
			break
		}
	}
	if ascii {
		label = strings.ToLower(label)
		for _, r := range label {
			if forbiddenDomainASCII(r) {
				return "", false
			}
		}
		if strings.HasPrefix(label, "xn--") {
			rest := label[4:]
			if rest == "" || strings.HasSuffix(rest, "-") {
				return "", false
			}
			decoded, ok := punycodeDecode(rest)
			if !ok || len(decoded) == 0 {
				return "", false
			}
			for _, r := range decoded {
				if r < 0x80 && forbiddenDomainASCII(r) || unicode.IsControl(r) || unicode.IsSpace(r) ||
					unicode.ToLower(r) != r {
					return "", false
				}
			}
		}
		return label, true
	}
	mapped := make([]rune, 0, len(label))
	for _, r := range label {
		if r >= 0xFF01 && r <= 0xFF5E {
			r = r - 0xFF01 + 0x21
		}
		r = unicode.ToLower(r)
		if r < 0x80 && forbiddenDomainASCII(r) || unicode.IsControl(r) || unicode.IsSpace(r) ||
			unicode.Is(unicode.Zs, r) {
			return "", false
		}
		mapped = append(mapped, r)
	}
	allASCII := true
	for _, r := range mapped {
		if r >= 0x80 {
			allASCII = false
			break
		}
	}
	if allASCII {
		return labelToASCII(string(mapped))
	}
	return "xn--" + punycodeEncode(mapped), true
}

// Punycode (RFC 3492).
const (
	pcBase        = 36
	pcTMin        = 1
	pcTMax        = 26
	pcSkew        = 38
	pcDamp        = 700
	pcInitialBias = 72
	pcInitialN    = 128
)

func pcAdapt(delta, numPoints int, first bool) int {
	if first {
		delta /= pcDamp
	} else {
		delta /= 2
	}
	delta += delta / numPoints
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

func punycodeDecode(input string) ([]rune, bool) {
	var out []rune
	b := strings.LastIndexByte(input, '-')
	if b > 0 {
		for i := 0; i < b; i++ {
			if input[i] >= 0x80 {
				return nil, false
			}
			out = append(out, rune(input[i]))
		}
		input = input[b+1:]
	}
	n, i, bias := pcInitialN, 0, pcInitialBias
	for pos := 0; pos < len(input); {
		oldI, w := i, 1
		for k := pcBase; ; k += pcBase {
			if pos >= len(input) {
				return nil, false
			}
			c := input[pos]
			pos++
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
			i += digit * w
			if i > 0x10FFFF*4 {
				return nil, false
			}
			t := k - bias
			if t < pcTMin {
				t = pcTMin
			} else if t > pcTMax {
				t = pcTMax
			}
			if digit < t {
				break
			}
			w *= pcBase - t
		}
		bias = pcAdapt(i-oldI, len(out)+1, oldI == 0)
		n += i / (len(out) + 1)
		i %= len(out) + 1
		if n > unicode.MaxRune || (n >= 0xD800 && n <= 0xDFFF) {
			return nil, false
		}
		out = append(out, 0)
		copy(out[i+1:], out[i:])
		out[i] = rune(n)
		i++
	}
	return out, true
}

// ---- percent-encoding ----

// encodeSet says which ASCII bytes a part of a URL percent-encodes; every byte past ASCII is
// encoded too.
type encodeSet func(c byte) bool

func encodeControls(c byte) bool { return c < 0x20 || c == 0x7f }

func encodeFragment(c byte) bool {
	return encodeControls(c) || c == ' ' || c == '"' || c == '<' || c == '>' || c == '`'
}

func encodeQuery(c byte) bool {
	return encodeControls(c) || c == ' ' || c == '"' || c == '#' || c == '<' || c == '>'
}

func encodeSpecialQuery(c byte) bool { return encodeQuery(c) || c == '\'' }

func encodePath(c byte) bool {
	return encodeQuery(c) || c == '?' || c == '^' || c == '`' || c == '{' || c == '}'
}

func encodeUserinfo(c byte) bool {
	return encodePath(c) || strings.IndexByte("/:;=@[\\]|", c) >= 0
}

const upperHex = "0123456789ABCDEF"

func percentEncode(s string, set encodeSet) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 0x80 || set(c) {
			b.WriteByte('%')
			b.WriteByte(upperHex[c>>4])
			b.WriteByte(upperHex[c&15])
			continue
		}
		b.WriteByte(c)
	}
	return b.String()
}

// percentDecode decodes %XX; a '%' without two hex digits stays as it is.
func percentDecode(s string) []byte {
	out := make([]byte, 0, len(s))
	for i := 0; i < len(s); i++ {
		if s[i] == '%' && i+2 < len(s) {
			hi, ok1 := hexDigit(s[i+1])
			lo, ok2 := hexDigit(s[i+2])
			if ok1 && ok2 {
				out = append(out, hi<<4|lo)
				i += 2
				continue
			}
		}
		out = append(out, s[i])
	}
	return out
}
