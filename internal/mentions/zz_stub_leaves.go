package mentions

// MaxHandleChars is the longest handle.
const MaxHandleChars = 32

// Parse returns the @handles in text, lower case, each once, in the order they first appear.
func Parse(text string) []string { panic("not ported: leaves") }

// SplitKnown splits handles into those isKnown accepts and the rest, keeping their order.
func SplitKnown(handles []string, isKnown func(string) bool) (known, unknown []string) {
	panic("not ported: leaves")
}

// InTextOrder orders handles by where they first appear in text.
func InTextOrder(text string, handles []string) []string { panic("not ported: leaves") }

// IsHandle reports whether s has the shape of a handle.
func IsHandle(s string) bool { panic("not ported: leaves") }
