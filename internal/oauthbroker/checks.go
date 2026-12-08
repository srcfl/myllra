package oauthbroker

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"fmt"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/srcfl/myllra/internal/core"
	"github.com/srcfl/myllra/internal/mentions"
)

// checkCleanText refuses a value with a control character or more than max characters. Its
// text names field; the caller picks the OAuth error code.
func checkCleanText(value string, max int, field string) (string, bool) {
	for _, r := range value {
		if unicode.IsControl(r) {
			return field + " must not contain NUL or control characters.", false
		}
	}
	if utf8.RuneCountInString(value) > max {
		return fmt.Sprintf("%s must be at most %d characters.", field, max), false
	}
	return "", true
}

// cleanText is checkCleanText as a 400 with the given OAuth error code.
func cleanText(value string, max int, field, code string) error {
	if msg, ok := checkCleanText(value, max, field); !ok {
		return badRequest(code, msg)
	}
	return nil
}

// isValidPKCE is a PKCE verifier or challenge: 43 to 128 of A-Z a-z 0-9 - . _ ~ (RFC 7636).
func isValidPKCE(s string) bool {
	if len(s) < 43 || len(s) > 128 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' ||
			c == '-' || c == '_' || c == '.' || c == '~') {
			return false
		}
	}
	return true
}

// s256 is the S256 code challenge of a verifier.
func s256(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// equalSecret compares two secrets in constant time.
func equalSecret(a, b string) bool {
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

// asciiLower lower-cases ASCII letters only, as Rust's to_ascii_lowercase does.
func asciiLower(s string) string {
	for i := 0; i < len(s); i++ {
		if c := s[i]; c >= 'A' && c <= 'Z' {
			b := []byte(s)
			for j := i; j < len(b); j++ {
				if b[j] >= 'A' && b[j] <= 'Z' {
					b[j] += 'a' - 'A'
				}
			}
			return string(b)
		}
	}
	return s
}

// withoutControls drops control characters and keeps at most max characters.
func withoutControls(s string, max int) string {
	var b strings.Builder
	n := 0
	for _, r := range s {
		if n == max {
			break
		}
		if unicode.IsControl(r) {
			continue
		}
		b.WriteRune(r)
		n++
	}
	return b.String()
}

// firstChars is the first max characters of s.
func firstChars(s string, max int) string {
	n := 0
	for i := range s {
		if n == max {
			return s[:i]
		}
		n++
	}
	return s
}

// scopeAliases are the words a client may ask for each scope by.
var scopeAliases = map[string]string{
	"read": "read", "myllra:read": "read", "myller:read": "read",
	"write": "write", "myllra:write": "write", "myller:write": "write",
	"hooks": "hooks", "myllra:hooks": "hooks", "myller:hooks": "hooks",
	"channels": "channels", "myllra:channels": "channels", "myller:channels": "channels",
	"agents": "agents", "myllra:agents": "agents", "myller:agents": "agents",
}

// parseRequestedScopes reads a scope parameter: the default scopes when it is missing or blank,
// otherwise each word once, in order.
func parseRequestedScopes(raw *string) ([]string, error) {
	if raw == nil || strings.TrimSpace(*raw) == "" {
		return slices.Clone(core.DefaultScopes), nil
	}
	text := strings.TrimSpace(*raw)
	if err := cleanText(text, 256, "scope", "invalid_scope"); err != nil {
		return nil, err
	}
	var scopes []string
	for _, item := range strings.Fields(text) {
		mapped, ok := scopeAliases[item]
		if !ok {
			return nil, badRequest("invalid_scope", fmt.Sprintf("Unknown OAuth scope %s.", rustDebugString(item)))
		}
		if !slices.Contains(scopes, mapped) {
			scopes = append(scopes, mapped)
		}
	}
	if len(scopes) == 0 {
		return slices.Clone(core.DefaultScopes), nil
	}
	return scopes, nil
}

// parseRequestedAgent reads requested_agent as /oauth/authorize takes it: absent or blank is none;
// otherwise it must be a handle, matched without regard to case.
func parseRequestedAgent(raw *string) (*string, error) {
	if raw == nil || strings.TrimSpace(*raw) == "" {
		return nil, nil
	}
	handle := asciiLower(strings.TrimSpace(*raw))
	if !mentions.IsHandle(handle) {
		return nil, badRequest("invalid_request", "requested_agent must be an agent's handle: 1 to 32 of a-z, 0-9 and '-'.")
	}
	return &handle, nil
}

// validateRedirectURI admits an https address with a host, or an http one on loopback.
func validateRedirectURI(uri string) error {
	if err := cleanText(uri, 2048, "redirect_uri", "invalid_redirect_uri"); err != nil {
		return err
	}
	u, ok := parseWebURL(uri)
	if !ok {
		return badRequest("invalid_redirect_uri", "redirect_uri is not a valid URL.")
	}
	if u.fragment != nil || u.username != "" || u.password != "" {
		return badRequest("invalid_redirect_uri", "redirect_uri must not contain credentials or a fragment.")
	}
	switch {
	case u.scheme == "https" && u.host != "":
		return nil
	case isLoopbackHTTP(u):
		return nil
	case u.scheme == "http":
		return badRequest("invalid_redirect_uri", "HTTP redirect_uris must use a loopback host (127.0.0.1, localhost, or [::1]).")
	}
	return badRequest("invalid_redirect_uri", "redirect_uri must use https:// or a loopback http:// URL.")
}

// isLoopbackHTTP is an http address on the machine of whoever opens it: 127.0.0.1, localhost or
// [::1].
func isLoopbackHTTP(u *webURL) bool {
	return u.scheme == "http" &&
		(u.host == "127.0.0.1" || u.host == "[::1]" || strings.EqualFold(u.host, "localhost"))
}

// isCLIRedirect reports whether a code sent to redirectURI stays with the person who signs in:
// a loopback http address on their own machine. Any other address belongs to a client that
// anyone may have registered (/oauth/register takes any https address, and the copy-code page
// /oauth/cli-callback too, whose code can be pasted into someone else's terminal), so a code for
// an agent it named goes there only once the person has confirmed it on the page.
func isCLIRedirect(redirectURI string) bool {
	u, ok := parseWebURL(redirectURI)
	return ok && isLoopbackHTTP(u)
}

// validateResource admits an RFC 8707 resource on this server's origin, under its base path.
func validateResource(resource, publicURL string) error {
	res, ok := parseWebURL(resource)
	if !ok {
		return badRequest("invalid_target", "resource must be a valid URL.")
	}
	pub, ok := parseWebURL(publicURL)
	if !ok {
		return serverError("Server public_url is invalid.")
	}
	if res.fragment != nil || res.query != nil || res.username != "" || res.password != "" {
		return badRequest("invalid_target", "resource must not contain credentials, query parameters, or a fragment.")
	}
	sameOrigin := res.scheme == pub.scheme && res.host != "" && pub.host != "" &&
		strings.EqualFold(res.host, pub.host) && res.portOrKnownDefault() == pub.portOrKnownDefault()
	if !sameOrigin {
		return badRequest("invalid_target", "resource does not match this server's origin.")
	}
	pubPath := strings.TrimRight(pub.path(), "/")
	resPath := strings.TrimRight(res.path(), "/")
	rest, under := strings.CutPrefix(resPath, pubPath)
	if pubPath != "" && resPath != pubPath && !(under && strings.HasPrefix(rest, "/")) {
		return badRequest("invalid_target", "resource does not match this server's base URL.")
	}
	return nil
}

// rustDebugString quotes s as Rust's {:?} does for a str: quotes and backslashes escaped,
// \t \r \n \0 as such, and characters that are not printable or that extend a grapheme as
// \u{hex}.
func rustDebugString(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"':
			b.WriteString(`\"`)
		case '\\':
			b.WriteString(`\\`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		case 0:
			b.WriteString(`\0`)
		default:
			if unicode.In(r, unicode.Mn, unicode.Me, unicode.Other_Grapheme_Extend) || !rustPrintable(r) {
				fmt.Fprintf(&b, `\u{%x}`, r)
			} else {
				b.WriteRune(r)
			}
		}
	}
	b.WriteByte('"')
	return b.String()
}

// rustPrintable is core's is_printable: not a control, format, surrogate, private-use or
// unassigned character, and no separator but the space.
func rustPrintable(r rune) bool {
	if r == ' ' {
		return true
	}
	if unicode.In(r, unicode.Cc, unicode.Cf, unicode.Cs, unicode.Co, unicode.Zs, unicode.Zl, unicode.Zp) {
		return false
	}
	return unicode.In(r, unicode.L, unicode.M, unicode.N, unicode.P, unicode.S)
}
