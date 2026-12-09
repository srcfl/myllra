package mcp

import (
	"net/http"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/srcfl/myllra/internal/apierr"
	"github.com/srcfl/myllra/internal/jsonx"
)

// The Origin check of /mcp. A page in a browser may call /mcp only from the server's own origin,
// from an origin in MYLLRA_ALLOWED_ORIGINS, or from loopback when the server itself runs on
// loopback. The Rust build parsed each side with the url crate (the WHATWG URL standard) and
// compared the origins as that crate serializes them; webURL is a port of what that takes. The
// one difference: a host in Unicode is lower-cased and Punycode-encoded label by label, without
// the rest of UTS 46 (NFC, the mapping table, checks on xn-- labels), which only matters for a
// host written in an unusual form.

// originPolicy is which browser origins may call /mcp.
type originPolicy struct {
	// public is the server's own address; nil when it does not parse.
	public  *webURL
	allowed []allowedOrigin
}

// allowedOrigin is one entry of MYLLRA_ALLOWED_ORIGINS: an origin, or, when the entry is no URL,
// its text, which an Origin header must then equal (ASCII case aside).
type allowedOrigin struct {
	origin string
	text   string
	isURL  bool
}

func newOriginPolicy(publicURL string, allowed []string) originPolicy {
	var p originPolicy
	if u, ok := parseWebURL(publicURL); ok {
		p.public = &u
	}
	for _, a := range allowed {
		if u, ok := parseWebURL(a); ok {
			p.allowed = append(p.allowed, allowedOrigin{origin: u.origin, isURL: true})
		} else {
			p.allowed = append(p.allowed, allowedOrigin{text: strings.TrimSpace(a)})
		}
	}
	return p
}

// maxOriginBytes is the longest Origin header check reads. A real one is a scheme and a host
// name of at most 253 characters, percent-encoded at worst; a longer one is refused unread, since
// a host of percent-encoded non-ASCII is punycoded in time that grows with its square.
const maxOriginBytes = 2048

// check lets a request without Origin through. One that names another origin is 403, and so is
// one longer than maxOriginBytes.
func (p originPolicy) check(h http.Header) *apierr.Error {
	values := h.Values("Origin")
	if len(values) == 0 {
		return nil
	}
	raw := values[0]
	if len(raw) > maxOriginBytes || !isHeaderText(raw) {
		return apierr.Forbidden("Forbidden Origin header.")
	}
	incoming, ok := parseWebURL(raw)
	if !ok {
		return apierr.Forbidden("Forbidden Origin header.")
	}
	if p.public != nil {
		if p.public.origin == incoming.origin {
			return nil
		}
		if p.public.isLoopback() && incoming.isLoopback() {
			return nil
		}
	}
	for _, a := range p.allowed {
		if a.isURL && a.origin == incoming.origin || !a.isURL && equalFoldASCII(a.text, strings.TrimSpace(raw)) {
			return nil
		}
	}
	return apierr.Forbidden("Origin not allowed for /mcp.")
}

// isHeaderText is http's HeaderValue::to_str: visible ASCII and tabs only.
func isHeaderText(s string) bool {
	for i := 0; i < len(s); i++ {
		if c := s[i]; (c < 0x20 || c > 0x7e) && c != '\t' {
			return false
		}
	}
	return true
}

func equalFoldASCII(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := 0; i < len(a); i++ {
		if lowerASCII(a[i]) != lowerASCII(b[i]) {
			return false
		}
	}
	return true
}

func lowerASCII(c byte) byte {
	if 'A' <= c && c <= 'Z' {
		return c + ('a' - 'A')
	}
	return c
}

// webURL is what the Origin check needs of an absolute URL: its origin as the url crate's
// ascii_serialization writes it ("null" when it is opaque), and its host as host_str gives it.
type webURL struct {
	origin  string
	host    string
	hasHost bool
}

func (u webURL) isLoopback() bool {
	switch u.host {
	case "localhost", "127.0.0.1", "[::1]", "::1":
		return u.hasHost
	}
	return false
}

// defaultPorts are the special schemes other than file, with the port their origin leaves out.
var defaultPorts = map[string]int{"http": 80, "https": 443, "ws": 80, "wss": 443, "ftp": 21}

// parseWebURL parses input as an absolute URL, as url::Url::parse does; false where it fails.
func parseWebURL(input string) (webURL, bool) {
	s := stripTabsAndNewlines(trimC0AndSpace(input))
	scheme, rest, ok := cutScheme(s)
	if !ok {
		return webURL{}, false
	}
	if port, special := defaultPorts[scheme]; special {
		host, p, _, ok := parseAuthority(strings.TrimLeft(rest, `/\`), true)
		if !ok {
			return webURL{}, false
		}
		origin := scheme + "://" + host
		if p >= 0 && p != port {
			origin += ":" + strconv.Itoa(p)
		}
		return webURL{origin: origin, host: host, hasHost: true}, true
	}
	switch scheme {
	case "file":
		return parseFileURL(rest)
	case "blob":
		u, ok := parseOpaqueURL(rest)
		if !ok {
			return webURL{}, false
		}
		// A blob URL's origin is that of the URL in its path, when that is http or https.
		if !strings.HasPrefix(rest, "//") {
			path, _, _ := strings.Cut(rest, "?")
			path, _, _ = strings.Cut(path, "#")
			if inner, ok := parseWebURL(path); ok && (strings.HasPrefix(inner.origin, "http://") || strings.HasPrefix(inner.origin, "https://")) {
				u.origin = inner.origin
			}
		}
		return u, true
	}
	return parseOpaqueURL(rest)
}

// trimC0AndSpace drops C0 controls and spaces at both ends.
func trimC0AndSpace(s string) string {
	for len(s) > 0 && s[0] <= ' ' {
		s = s[1:]
	}
	for len(s) > 0 && s[len(s)-1] <= ' ' {
		s = s[:len(s)-1]
	}
	return s
}

// stripTabsAndNewlines drops every tab, line feed and carriage return, wherever it is.
func stripTabsAndNewlines(s string) string {
	if !strings.ContainsAny(s, "\t\n\r") {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if c := s[i]; c != '\t' && c != '\n' && c != '\r' {
			b.WriteByte(c)
		}
	}
	return b.String()
}

// cutScheme splits off the scheme, lower-cased, and the colon after it.
func cutScheme(s string) (scheme, rest string, ok bool) {
	if s == "" || !isAlphaASCII(s[0]) {
		return "", "", false
	}
	for i := 1; i < len(s); i++ {
		c := s[i]
		switch {
		case c == ':':
			return strings.ToLower(s[:i]), s[i+1:], true
		case isAlphaASCII(c), '0' <= c && c <= '9', c == '+', c == '-', c == '.':
		default:
			return "", "", false
		}
	}
	return "", "", false
}

func isAlphaASCII(c byte) bool { return 'A' <= c&^0x20 && c&^0x20 <= 'Z' }

// parseOpaqueURL is a URL of a scheme that is not special: with // its host is opaque, else it
// has none. Its origin is opaque.
func parseOpaqueURL(rest string) (webURL, bool) {
	u := webURL{origin: "null"}
	after, authority := strings.CutPrefix(rest, "//")
	if !authority {
		return u, true
	}
	host, _, credentials, ok := parseAuthority(after, false)
	if !ok || host == "" && credentials {
		return webURL{}, false
	}
	u.host, u.hasHost = host, host != ""
	return u, true
}

// parseFileURL is a file URL: a host only after two slashes, none for localhost or a drive
// letter, and an opaque origin.
func parseFileURL(rest string) (webURL, bool) {
	u := webURL{origin: "null"}
	if len(rest) < 2 || !isSlash(rest[0]) || !isSlash(rest[1]) {
		return u, true
	}
	end := strings.IndexAny(rest[2:], `/\?#`)
	host := rest[2:]
	if end >= 0 {
		host = host[:end]
	}
	if host == "" || isWindowsDriveLetter(host) {
		return u, true
	}
	parsed, ok := parseHost(host, true)
	if !ok {
		return webURL{}, false
	}
	if parsed != "localhost" {
		u.host, u.hasHost = parsed, true
	}
	return u, true
}

func isSlash(c byte) bool { return c == '/' || c == '\\' }

func isWindowsDriveLetter(s string) bool {
	return len(s) == 2 && isAlphaASCII(s[0]) && (s[1] == ':' || s[1] == '|')
}

// parseAuthority reads userinfo@host:port up to the path, query or fragment. port is -1 when
// there is none; credentials reports a userinfo with a name or a password in it. A special
// scheme needs a host.
func parseAuthority(s string, special bool) (host string, port int, credentials, ok bool) {
	stops := "/?#"
	if special {
		stops = `/?#\`
	}
	end := strings.IndexAny(s, stops)
	if end < 0 {
		end = len(s)
	}
	if at := strings.LastIndexByte(s[:end], '@'); at >= 0 {
		credentials = at > 0 && s[:at] != ":"
		s = s[at+1:]
		if at == 0 && s != "" && strings.ContainsRune(stops, rune(s[0])) {
			return "", -1, true, false
		}
	}
	// The host runs to a colon outside brackets, or to where the authority ends.
	inside, i := false, 0
	for ; i < len(s); i++ {
		c := s[i]
		if c == ':' && !inside || strings.IndexByte(stops, c) >= 0 {
			break
		}
		if c == '[' {
			inside = true
		} else if c == ']' {
			inside = false
		}
	}
	rawHost, rest := s[:i], s[i:]
	if rawHost == "" && (special || strings.HasPrefix(rest, ":")) {
		return "", -1, credentials, false
	}
	if host, ok = parseHost(rawHost, special); !ok {
		return "", -1, credentials, false
	}
	port = -1
	if after, hasPort := strings.CutPrefix(rest, ":"); hasPort {
		if port, ok = parsePort(after, stops); !ok {
			return "", -1, credentials, false
		}
	}
	return host, port, credentials, true
}

// parsePort reads digits up to the path, query or fragment; -1 for none. Anything else, or a
// number past 65535, fails.
func parsePort(s, stops string) (int, bool) {
	port, digits := 0, false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if '0' <= c && c <= '9' {
			port = port*10 + int(c-'0')
			if port > 65535 {
				return 0, false
			}
			digits = true
			continue
		}
		if strings.IndexByte(stops, c) < 0 {
			return 0, false
		}
		break
	}
	if !digits {
		return -1, true
	}
	return port, true
}

// parseHost is the host parser: an IPv6 address in brackets, else for a special scheme a domain
// (percent-decoded, to ASCII, then an IPv4 address when it ends in a number), and for any other
// an opaque host.
func parseHost(s string, special bool) (string, bool) {
	if strings.HasPrefix(s, "[") {
		if !strings.HasSuffix(s, "]") || len(s) < 2 {
			return "", false
		}
		pieces, ok := parseIPv6(s[1 : len(s)-1])
		if !ok {
			return "", false
		}
		return "[" + formatIPv6(pieces) + "]", true
	}
	if !special {
		if strings.ContainsAny(s, "\x00\t\n\r #/:<>?@[\\]^|") {
			return "", false
		}
		return percentEncodeControls(s), true
	}
	domain := s
	if strings.Contains(domain, "%") {
		domain = string(jsonx.PercentDecode(domain))
	}
	domain, ok := domainToASCII(domain)
	if !ok || domain == "" {
		return "", false
	}
	if endsInANumber(domain) {
		return parseIPv4(domain)
	}
	return domain, true
}

// percentEncodeControls percent-encodes C0 controls, DEL and every byte past ASCII, as an opaque
// host is written.
func percentEncodeControls(s string) string {
	const hex = "0123456789ABCDEF"
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if c := s[i]; c < 0x20 || c >= 0x7f {
			b.WriteByte('%')
			b.WriteByte(hex[c>>4])
			b.WriteByte(hex[c&0xf])
		} else {
			b.WriteByte(c)
		}
	}
	return b.String()
}

// domainToASCII lower-cases a domain, refuses the forbidden domain code points, and writes each
// label that is not ASCII in Punycode.
func domainToASCII(domain string) (string, bool) {
	if !utf8.ValidString(domain) {
		return "", false
	}
	for i := 0; i < len(domain); i++ {
		if c := domain[i]; c <= ' ' || c == 0x7f || strings.IndexByte("%#/:<>?@[\\]^|", c) >= 0 {
			return "", false
		}
	}
	ascii := true
	for i := 0; i < len(domain); i++ {
		if domain[i] >= utf8.RuneSelf {
			ascii = false
			break
		}
	}
	if ascii {
		return strings.ToLower(domain), true
	}
	// The ideographic full stops separate labels too.
	domain = strings.NewReplacer("。", ".", "．", ".", "｡", ".").Replace(strings.ToLower(domain))
	labels := strings.Split(domain, ".")
	for i, label := range labels {
		if isASCII(label) {
			continue
		}
		encoded, ok := punycode([]rune(label))
		if !ok {
			return "", false
		}
		labels[i] = "xn--" + encoded
	}
	return strings.Join(labels, "."), true
}

func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= utf8.RuneSelf {
			return false
		}
	}
	return true
}

// punycode encodes a label (RFC 3492).
func punycode(label []rune) (string, bool) {
	const (
		base, tMin, tMax, skew, damp = 36, 1, 26, 38, 700
		initialBias, initialN        = 72, 128
		maxDelta                     = 1 << 30
	)
	digit := func(d int) byte {
		if d < 26 {
			return byte('a' + d)
		}
		return byte('0' + d - 26)
	}
	adapt := func(delta, points int, first bool) int {
		if first {
			delta /= damp
		} else {
			delta /= 2
		}
		delta += delta / points
		k := 0
		for delta > ((base-tMin)*tMax)/2 {
			delta /= base - tMin
			k += base
		}
		return k + (base-tMin+1)*delta/(delta+skew)
	}
	var out []byte
	for _, r := range label {
		if r < 0x80 {
			out = append(out, byte(r))
		}
	}
	basic := len(out)
	handled := basic
	if basic > 0 {
		out = append(out, '-')
	}
	n, delta, bias := initialN, 0, initialBias
	for handled < len(label) {
		m := int(utf8.MaxRune) + 1
		for _, r := range label {
			if int(r) >= n && int(r) < m {
				m = int(r)
			}
		}
		if (m-n)*(handled+1) > maxDelta-delta {
			return "", false
		}
		delta += (m - n) * (handled + 1)
		n = m
		for _, r := range label {
			if int(r) < n {
				delta++
			}
			if int(r) != n {
				continue
			}
			q := delta
			for k := base; ; k += base {
				t := k - bias
				if t < tMin {
					t = tMin
				} else if t > tMax {
					t = tMax
				}
				if q < t {
					break
				}
				out = append(out, digit(t+(q-t)%(base-t)))
				q = (q - t) / (base - t)
			}
			out = append(out, digit(q))
			bias = adapt(delta, handled+1, handled == basic)
			delta = 0
			handled++
		}
		delta++
		n++
	}
	return string(out), true
}

// endsInANumber is the WHATWG ends-in-a-number checker: the last label (a final empty one aside)
// is all digits, or an IPv4 number.
func endsInANumber(domain string) bool {
	labels := strings.Split(domain, ".")
	last := labels[len(labels)-1]
	if last == "" {
		if len(labels) == 1 {
			return false
		}
		last = labels[len(labels)-2]
	}
	if last != "" && strings.Trim(last, "0123456789") == "" {
		return true
	}
	_, _, ok := parseIPv4Number(last)
	return ok
}

// parseIPv4Number reads one part of an IPv4 address: hex after 0x, octal after a 0, else
// decimal. overflow is set for a number past 32 bits.
func parseIPv4Number(s string) (n uint32, overflow, ok bool) {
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
		return 0, false, true
	}
	var v uint64
	for i := 0; i < len(s); i++ {
		d, valid := digitValue(s[i])
		if !valid || d >= radix {
			return 0, false, false
		}
		if v <= 1<<32 {
			v = v*uint64(radix) + uint64(d)
		}
	}
	if v > 1<<32-1 {
		return 0, true, true
	}
	return uint32(v), false, true
}

func digitValue(c byte) (int, bool) {
	switch {
	case '0' <= c && c <= '9':
		return int(c - '0'), true
	case 'a' <= c && c <= 'f':
		return int(c-'a') + 10, true
	case 'A' <= c && c <= 'F':
		return int(c-'A') + 10, true
	}
	return 0, false
}

// parseIPv4 reads a domain that ends in a number as an IPv4 address, written dotted.
func parseIPv4(domain string) (string, bool) {
	parts := strings.Split(domain, ".")
	if parts[len(parts)-1] == "" {
		parts = parts[:len(parts)-1]
	}
	if len(parts) > 4 {
		return "", false
	}
	numbers := make([]uint32, len(parts))
	for i, part := range parts {
		n, overflow, ok := parseIPv4Number(part)
		if !ok || overflow {
			return "", false
		}
		numbers[i] = n
	}
	last := numbers[len(numbers)-1]
	numbers = numbers[:len(numbers)-1]
	if last > ^uint32(0)>>(8*len(numbers)) {
		return "", false
	}
	address := last
	for i, n := range numbers {
		if n > 255 {
			return "", false
		}
		address += n << (8 * (3 - i))
	}
	return strconv.Itoa(int(address>>24)) + "." + strconv.Itoa(int(address>>16&0xff)) + "." +
		strconv.Itoa(int(address>>8&0xff)) + "." + strconv.Itoa(int(address&0xff)), true
}

// parseIPv6 is the WHATWG IPv6 parser, as the url crate has it.
func parseIPv6(s string) ([8]uint16, bool) {
	var pieces [8]uint16
	n := len(s)
	if n < 2 {
		return pieces, false
	}
	piece, compress, i := 0, -1, 0
	if s[0] == ':' {
		if s[1] != ':' {
			return pieces, false
		}
		i, piece, compress = 2, 1, 1
	}
	ipv4 := false
	for i < n {
		if piece == 8 {
			return pieces, false
		}
		if s[i] == ':' {
			if compress >= 0 {
				return pieces, false
			}
			i++
			piece++
			compress = piece
			continue
		}
		start, value := i, 0
		for i < n && i < start+4 {
			d, ok := digitValue(s[i])
			if !ok {
				break
			}
			value = value*16 + d
			i++
		}
		if i < n {
			switch s[i] {
			case '.':
				if i == start || piece > 6 {
					return pieces, false
				}
				i = start
				ipv4 = true
			case ':':
				i++
				if i == n {
					return pieces, false
				}
			default:
				return pieces, false
			}
		}
		if ipv4 {
			break
		}
		pieces[piece] = uint16(value)
		piece++
	}
	if ipv4 {
		if piece > 6 {
			return pieces, false
		}
		seen := 0
		for i < n {
			if seen > 0 {
				if seen < 4 && s[i] == '.' {
					i++
				} else {
					return pieces, false
				}
			}
			part := -1
			for i < n && '0' <= s[i] && s[i] <= '9' {
				d := int(s[i] - '0')
				switch part {
				case -1:
					part = d
				case 0:
					return pieces, false // no leading zero
				default:
					part = part*10 + d
					if part > 255 {
						return pieces, false
					}
				}
				i++
			}
			if part < 0 {
				return pieces, false
			}
			pieces[piece] = pieces[piece]*0x100 + uint16(part)
			seen++
			if seen == 2 || seen == 4 {
				piece++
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
		swaps := piece - compress
		piece = 7
		for ; swaps > 0; swaps-- {
			pieces[piece], pieces[compress+swaps-1] = pieces[compress+swaps-1], pieces[piece]
			piece--
		}
	} else if piece != 8 {
		return pieces, false
	}
	return pieces, true
}

// formatIPv6 writes an address as the url crate does: lower-case hex, the first longest run of
// two or more zero pieces as ::, and no dotted IPv4 part.
func formatIPv6(pieces [8]uint16) string {
	start, length := -1, 0
	for i := 0; i < 8; {
		if pieces[i] != 0 {
			i++
			continue
		}
		j := i
		for j < 8 && pieces[j] == 0 {
			j++
		}
		if j-i > length {
			start, length = i, j-i
		}
		i = j
	}
	if length < 2 {
		start = -1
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
		b.WriteString(strconv.FormatUint(uint64(pieces[i]), 16))
	}
	return b.String()
}
