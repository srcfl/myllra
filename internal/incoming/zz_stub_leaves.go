package incoming

// Incoming is what a hook post says. It holds message text: never log it.
type Incoming struct {
	Text string
	// Key is the dedup key, if the post gave one.
	Key *string
}

// Parse reads a hook body; queryKey is ?key= when given. A body it cannot read is 400 invalid
// (*apierr.Error) with the Rust build's text.
func Parse(body []byte, queryKey *string) (Incoming, error) { panic("not ported: leaves") }
