package incoming

import (
	"fmt"
	"log/slog"
	"unicode/utf8"

	"github.com/srcfl/myllra/internal/apierr"
	"github.com/srcfl/myllra/internal/jsonx"
	"github.com/srcfl/myllra/internal/rules"
	"github.com/srcfl/myllra/internal/secrets"
)

// Incoming is the message a hook post makes, before it is stored. It holds a message's text:
// String, GoString and LogValue leave the text out, so it cannot reach a log.
type Incoming struct {
	// Text is masked and cut to fit.
	Text string
	// Key is the dedup key, if the post gave one: it makes a repeat of the same alarm harmless
	// while the first is open.
	Key *string
	// Resolve is what the JSON object says in its boolean "resolve": true when the alarm with
	// this key is over. nil when it says nothing, or something that is no boolean; then the
	// query parameter decides.
	Resolve *bool
}

// String gives the size of the text, never the text.
func (in Incoming) String() string { return fmt.Sprintf("Incoming(%d bytes)", len(in.Text)) }

// GoString is String.
func (in Incoming) GoString() string { return in.String() }

// LogValue is String.
func (in Incoming) LogValue() slog.Value { return slog.StringValue(in.String()) }

// textFields are the members of a JSON object that may hold the text, in the order they are
// tried: what Slack and Discord webhook clients send.
var textFields = [...]string{"text", "content", "message"}

// Parse reads a hook's body. queryKey is the key query parameter; a string key in a JSON object
// wins over it. SPEC.md, "Hooks", gives the rule:
//
//   - A JSON object with a string in text, else content, else message: that string.
//   - Any other JSON: the document, pretty-printed.
//   - Any other body: the body, which must be UTF-8.
//
// A JSON object may also say "resolve" as a boolean, which wins over the query's resolve as its
// key wins over the query's key; the caller reads the query's when Resolve is nil.
//
// Each NUL becomes U+FFFD, since Postgres keeps none and the alarm must not be lost. Then secrets
// are masked, then a text over 16 KiB is cut. A failure is a 400 *apierr.Error.
func Parse(body []byte, queryKey *string) (Incoming, error) {
	var text string
	var key *string
	var resolve *bool
	// jsonx.DecodeStrict into a Value is serde_json::from_slice::<Value>, so the same bodies
	// count as JSON as in the Rust build: nesting deeper than 127, a lone surrogate or invalid
	// UTF-8 in a string make a body plain text.
	var doc jsonx.Value
	switch {
	case jsonx.DecodeStrict(body, &doc, jsonx.DecodeOptions{}) == nil:
		text, key, resolve = fromJSON(doc)
	case utf8.Valid(body):
		text = string(body)
	default:
		return Incoming{}, apierr.Invalid("The body is neither JSON nor UTF-8 text; send one of those.")
	}
	if text == "" {
		return Incoming{}, apierr.Invalid(`The hook post has no text; send a body, or JSON with "text".`)
	}
	if key == nil {
		key = queryKey
	}
	key, err := rules.HookKey(key)
	if err != nil {
		return Incoming{}, err
	}
	return Incoming{Text: rules.Cut(secrets.MaskText(rules.ReplaceNul(text))), Key: key, Resolve: resolve}, nil
}

// fromJSON is the text, the key and the resolve flag of a JSON body. Only a boolean is a resolve,
// as only a string is a key; nil when the object has none.
func fromJSON(doc jsonx.Value) (text string, key *string, resolve *bool) {
	members, isObject := doc.AsObject()
	if !isObject {
		return pretty(doc), nil, nil
	}
	if k, ok := members["key"].AsString(); ok {
		key = &k
	}
	if r, ok := members["resolve"].AsBool(); ok {
		resolve = &r
	}
	for _, name := range textFields {
		if t, ok := members[name].AsString(); ok {
			return t, key, resolve
		}
	}
	return pretty(doc), key, resolve
}

// pretty is serde_json::to_string_pretty of the document.
func pretty(doc jsonx.Value) string {
	compact, _ := doc.MarshalJSON()
	return string(jsonx.Pretty(compact))
}
