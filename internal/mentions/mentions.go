package mentions

import (
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// MaxHandleChars is the longest handle, in characters.
const MaxHandleChars = 32

// Parse returns the handles a text names, lower-cased, each once, in the order they first appear.
//
// An @ counts at the start of the text or after whitespace or one of ( [ { " ' , ; :, so an
// e-mail address names no one. The handle is the run of letters, digits and hyphens after it,
// without trailing hyphens. A run that goes on into another letter, a digit of another script,
// _ or @, or that is longer than a handle can be, is no mention at all. SPEC.md, "Messages",
// gives the rule.
func Parse(text string) []string {
	chars := []rune(text)
	found := []string{}
	seen := map[string]bool{}
	for i := 0; i < len(chars); {
		if chars[i] != '@' || (i > 0 && !mayPrecede(chars[i-1])) {
			i++
			continue
		}
		start := i + 1
		end := start
		for end < len(chars) && (isASCIIAlphanumeric(chars[end]) || chars[end] == '-') {
			end++
		}
		// Past the run, or past the @ when there is none.
		i = end
		if end == start || !isASCIIAlphanumeric(chars[start]) {
			continue
		}
		if end < len(chars) {
			if next := chars[end]; isAlphanumeric(next) || next == '_' || next == '@' {
				continue
			}
		}
		handle := strings.ToLower(strings.TrimRight(string(chars[start:end]), "-"))
		if len(handle) > MaxHandleChars || seen[handle] {
			continue
		}
		seen[handle] = true
		found = append(found, handle)
	}
	return found
}

// mayPrecede reports whether c may come right before an @ that names someone. unicode.IsSpace is
// Rust's char::is_whitespace: the tests check that over every char.
func mayPrecede(c rune) bool {
	return unicode.IsSpace(c) || strings.ContainsRune(`([{"',;:`, c)
}

// SplitKnown splits parsed handles into those that name someone and those that do not, both in
// text order.
func SplitKnown(handles []string, isKnown func(string) bool) (known, unknown []string) {
	known, unknown = []string{}, []string{}
	for _, h := range handles {
		if isKnown(h) {
			known = append(known, h)
		} else {
			unknown = append(unknown, h)
		}
	}
	return known, unknown
}

// InTextOrder puts the given handles in the order the text names them. Handles the text does not
// name are left out, so a redacted message, whose text is empty, names no one.
func InTextOrder(text string, handles []string) []string {
	wanted := make(map[string]bool, len(handles))
	for _, h := range handles {
		wanted[h] = true
	}
	out := []string{}
	for _, h := range Parse(text) {
		if wanted[h] {
			out = append(out, h)
		}
	}
	return out
}

// IsHandle reports whether s has the shape of a handle: [a-z0-9][a-z0-9-]{0,31}. Skill names have
// it too, so that @name in a message can reach a skill.
func IsHandle(s string) bool { return HandleShaped(s, MaxHandleChars) }

// HandleShaped reports whether s is 1 to max of a-z, 0-9 and '-', starting with a letter or
// digit: the shape of a handle, with a bound of its own. Team channel names have it with 40.
func HandleShaped(s string, max int) bool {
	if s == "" || len(s) > max || s[0] == '-' {
		return false
	}
	for i := 0; i < len(s); i++ {
		if c := s[i]; !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-') {
			return false
		}
	}
	return true
}

func isASCIIAlphanumeric(c rune) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9'
}

// isAlphanumeric is Rust's char::is_alphanumeric, from the Rust build's own Unicode tables.
func isAlphanumeric(c rune) bool {
	if c < utf8.RuneSelf {
		return isASCIIAlphanumeric(c)
	}
	_, found := slices.BinarySearchFunc(rustAlphanumeric[:], c, func(run [2]rune, c rune) int {
		switch {
		case run[1] < c:
			return -1
		case run[0] > c:
			return 1
		}
		return 0
	})
	return found
}
