package oauthbroker

import (
	"strings"
	"unicode/utf8"

	"github.com/srcfl/myllra/internal/apierr"
	"github.com/srcfl/myllra/internal/jsonx"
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
	for _, pair := range jsonx.ParseForm(s) {
		form = append(form, FormField{Name: pair[0], Value: pair[1]})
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
