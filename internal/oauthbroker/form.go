package oauthbroker

import (
	"strings"
	"unicode/utf8"

	"github.com/srcfl/myllra/internal/apierr"
	"github.com/srcfl/myllra/internal/rustcompat"
)

// Form is a form-encoded body as name and value pairs, in the order they came.
type Form []FormField

// FormField is one name=value pair of a Form.
type FormField struct {
	Name  string
	Value string
}

// ParseForm reads a form-encoded body the way the Rust build did, by putting it after
// "http://localhost/?" and reading the URL's query pairs: '+' is a space, %XX is a byte, a
// pair without '=' has an empty value, and bytes that are not UTF-8 become U+FFFD. A body that
// is not UTF-8 is 400 invalid.
func ParseForm(body []byte) (Form, error) {
	if !utf8.Valid(body) {
		return nil, apierr.Invalid("Form body must be UTF-8 text.")
	}
	return parseFormString(string(body)), nil
}

// parseFormString is form_urlencoded::parse on what the URL parser leaves of raw as a query:
// C0 controls and spaces cut from the end, tabs and newlines taken out, and nothing from the
// first '#' on.
func parseFormString(raw string) Form {
	s := strings.TrimRightFunc(raw, isC0OrSpace)
	if strings.ContainsAny(s, "\t\n\r") {
		s = strings.Map(func(r rune) rune {
			if r == '\t' || r == '\n' || r == '\r' {
				return -1
			}
			return r
		}, s)
	}
	if i := strings.IndexByte(s, '#'); i >= 0 {
		s = s[:i]
	}
	var form Form
	for item := range strings.SplitSeq(s, "&") {
		if item == "" {
			continue
		}
		name, value, _ := strings.Cut(item, "=")
		form = append(form, FormField{Name: formDecode(name), Value: formDecode(value)})
	}
	return form
}

// Get is the first value for name.
func (f Form) Get(name string) (string, bool) {
	for _, field := range f {
		if field.Name == name {
			return field.Value, true
		}
	}
	return "", false
}

// Has reports whether name is in the form at all.
func (f Form) Has(name string) bool {
	_, ok := f.Get(name)
	return ok
}

// All is every value for name, in order.
func (f Form) All(name string) []string {
	var out []string
	for _, field := range f {
		if field.Name == name {
			out = append(out, field.Value)
		}
	}
	return out
}

func formDecode(s string) string {
	return rustcompat.Lossy(percentDecode(strings.ReplaceAll(s, "+", " ")))
}

// formEncode is form_urlencoded::byte_serialize: letters, digits and *-._ as they are, a space as
// '+', every other byte as %XX.
func formEncode(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9',
			c == '*', c == '-', c == '.', c == '_':
			b.WriteByte(c)
		case c == ' ':
			b.WriteByte('+')
		default:
			b.WriteByte('%')
			b.WriteByte(upperHex[c>>4])
			b.WriteByte(upperHex[c&15])
		}
	}
	return b.String()
}
