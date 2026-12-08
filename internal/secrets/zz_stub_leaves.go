package secrets

// Mask replaces a secret in a masked text.
const Mask = "[secret removed]"

// MinTokenTail is the fewest characters after a known prefix that count as a token.
const MinTokenTail = 16

// Found is one secret in a text: its byte range and the kind of secret, which is safe to show.
type Found struct {
	Start, End int
	Shape      string
}

// String leaves the range out, so a Found in a log line cannot point at the secret.
func (f Found) String() string { return "Found(" + f.Shape + ")" }

// FirstShape names the kind of the first secret in text, if any.
func FirstShape(text string) (string, bool) { panic("not ported: leaves") }

// MaskText replaces every secret in text with Mask (secrets::mask).
func MaskText(text string) string { panic("not ported: leaves") }

// Find lists the secrets in text, in order, without overlaps.
func Find(text string) []Found { panic("not ported: leaves") }
