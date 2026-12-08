package secrets

import (
	"log/slog"
	"strings"
	"unicode"
)

// Mask is what a hook post's secret is replaced with.
const Mask = "[secret removed]"

// MinTokenTail is the fewest token characters (A-Z a-z 0-9 _ -) that must follow a known prefix
// for it to count as a token.
const MinTokenTail = 16

// prefixes are the prefixes of tokens that services hand out, in the order they are tried. Each
// counts only when at least MinTokenTail token characters follow it and no letter or digit
// comes right before it, so prose that names the format, such as "keys start with myllra_sk_",
// passes. The shape a prefix reports is the prefix itself.
var prefixes = [...]string{
	"myllra_sk_",
	"myllra_in_",
	"myllra_wh_",
	// The same keys from before the rename, still valid.
	"myller_sk_",
	"myller_in_",
	"myller_wh_",
	"sk-ant-",
	"sk-proj-",
	"sk-svcacct-",
	"sk-admin-",
	"xai-",
	"ghp_",
	"github_pat_",
	"gho_",
	"ghs_",
	"ghu_",
	"ghr_",
	"sk_live_",
	"rk_live_",
	"xoxb-",
	"xoxp-",
	"xapp-",
	"xoxe-",
	"sbp_",
	"hf_",
	"npm_",
	"pypi-",
	"gsk_",
}

// fixedShapes are the keys whose prefix is followed by a fixed number of capitals and digits.
var fixedShapes = [...]struct{ prefix, shape string }{
	{"AKIA", "AWS access key id (AKIA...)"},
	{"ASIA", "AWS STS access key id (ASIA...)"},
}

const (
	fixedTail    = 16
	googlePrefix = "AIza"
	googleTail   = 35
	googleShape  = "Google API key (AIza...)"
	dbShape      = "database URL with password"
	pemBegin     = "-----BEGIN "
	pemDashes    = "-----"
	pemShape     = "PEM private key"
	// pemMaxLabel is the longest label between -----BEGIN and PRIVATE KEY----- worth looking at.
	pemMaxLabel = 40
)

var dbSchemes = [...]string{
	"postgres://",
	"postgresql://",
	"mysql://",
	"redis://",
	"rediss://",
	"mongodb://",
	"mongodb+srv://",
}

// Found is one secret in a text: its byte range and the kind of secret, which is safe to show.
type Found struct {
	Start, End int
	// Shape names the kind of secret, never the secret.
	Shape string
}

// String leaves the range out, so a Found in a log line cannot point at the secret.
func (f Found) String() string { return "Found(" + f.Shape + ")" }

// GoString is String, so %#v cannot show the range either.
func (f Found) GoString() string { return f.String() }

// LogValue is String, so slog cannot show the range either.
func (f Found) LogValue() slog.Value { return slog.StringValue(f.String()) }

// FirstShape names the kind of the first secret in text, if there is one.
func FirstShape(text string) (string, bool) {
	if f, ok := next(text, 0); ok {
		return f.Shape, true
	}
	return "", false
}

// MaskText returns text with each secret replaced by Mask (secrets::mask).
func MaskText(text string) string {
	found := Find(text)
	if len(found) == 0 {
		return text
	}
	var out strings.Builder
	out.Grow(len(text))
	at := 0
	for _, f := range found {
		out.WriteString(text[at:f.Start])
		out.WriteString(Mask)
		at = f.End
	}
	out.WriteString(text[at:])
	return out.String()
}

// Find lists every secret in text, in order, without overlaps.
func Find(text string) []Found {
	var found []Found
	for at := 0; ; {
		f, ok := next(text, at)
		if !ok {
			return found
		}
		found = append(found, f)
		at = f.End
	}
}

// next finds the first secret that starts at or after byte from.
func next(text string, from int) (Found, bool) {
	for i := from; i < len(text); i++ {
		if f, ok := matchAt(text, i); ok {
			return f, true
		}
	}
	return Found{}, false
}

// matchAt reports the secret that starts at byte i, if one does. The scan is by bytes: every
// shape starts with ASCII, so i in the middle of a character matches nothing.
func matchAt(text string, i int) (Found, bool) {
	rest := text[i:]
	found := func(length int, shape string) (Found, bool) {
		return Found{Start: i, End: i + length, Shape: shape}, true
	}
	if startsWord := i == 0 || !isASCIIAlphanumeric(text[i-1]); startsWord {
		for _, prefix := range prefixes {
			if strings.HasPrefix(rest, prefix) {
				if tail := tokenRun(rest[len(prefix):]); tail >= MinTokenTail {
					return found(len(prefix)+tail, prefix)
				}
			}
		}
		for _, key := range fixedShapes {
			if tail, ok := strings.CutPrefix(rest, key.prefix); ok && len(tail) >= fixedTail &&
				allBytes(tail[:fixedTail], isUpperOrDigit) {
				return found(len(key.prefix)+fixedTail, key.shape)
			}
		}
		if strings.HasPrefix(rest, googlePrefix) {
			if tail := tokenRun(rest[len(googlePrefix):]); tail >= googleTail {
				return found(len(googlePrefix)+tail, googleShape)
			}
		}
		for _, scheme := range dbSchemes {
			if strings.HasPrefix(rest, scheme) {
				if end, ok := dbURLWithPassword(rest, len(scheme)); ok {
					return found(end, dbShape)
				}
			}
		}
	}
	if strings.HasPrefix(rest, pemBegin) {
		after := rest[len(pemBegin):]
		closing := strings.Index(after, pemDashes)
		if closing < 0 || closing > pemMaxLabel {
			return Found{}, false
		}
		label := after[:closing]
		if !strings.HasSuffix(label, "PRIVATE KEY") || !allBytes(label, isUpperDigitOrSpace) {
			return Found{}, false
		}
		// The block runs to its footer, or to the end of the text when there is none.
		headerEnd := len(pemBegin) + closing + len(pemDashes)
		footer := "-----END " + label + "-----"
		if at := strings.Index(rest[headerEnd:], footer); at >= 0 {
			return found(headerEnd+at+len(footer), pemShape)
		}
		return found(len(rest), pemShape)
	}
	return Found{}, false
}

// dbURLWithPassword returns the length of the scheme://user:pass@host... token at the start of s
// if it holds a password before the @ of its authority that is neither empty nor all *.
func dbURLWithPassword(s string, schemeLen int) (int, bool) {
	// unicode.IsSpace is Rust's char::is_whitespace; the mentions tests check that over every char.
	urlEnd := strings.IndexFunc(s, func(c rune) bool {
		return unicode.IsSpace(c) || strings.ContainsRune(`"'<>)]`, c)
	})
	if urlEnd < 0 {
		urlEnd = len(s)
	}
	afterScheme := s[schemeLen:urlEnd]
	authority := afterScheme
	if end := strings.IndexAny(afterScheme, "/?#"); end >= 0 {
		authority = afterScheme[:end]
	}
	at := strings.LastIndexByte(authority, '@')
	if at < 0 {
		return 0, false
	}
	_, pass, ok := strings.Cut(authority[:at], ":")
	if !ok || strings.Trim(pass, "*") == "" {
		return 0, false
	}
	return urlEnd, true
}

// tokenRun counts the token characters (A-Z a-z 0-9 _ -) at the start of s.
func tokenRun(s string) int {
	n := 0
	for n < len(s) && (isASCIIAlphanumeric(s[n]) || s[n] == '_' || s[n] == '-') {
		n++
	}
	return n
}

func allBytes(s string, ok func(byte) bool) bool {
	for i := 0; i < len(s); i++ {
		if !ok(s[i]) {
			return false
		}
	}
	return true
}

func isASCIIAlphanumeric(b byte) bool {
	return b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= '0' && b <= '9'
}

func isUpperOrDigit(b byte) bool { return b >= 'A' && b <= 'Z' || b >= '0' && b <= '9' }

func isUpperDigitOrSpace(b byte) bool { return isUpperOrDigit(b) || b == ' ' }
