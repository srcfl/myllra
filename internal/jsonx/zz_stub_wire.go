package jsonx

// DecodeError is a body or argument that does not fit its type, worded as serde_json words it
// ("missing field `text` at line 1 column 2", "unknown field `x`, expected one of `a`, `b`",
// "invalid type: string \"x\", expected i64"). Line and column are 0 when serde gives none
// (serde_json::from_value, as the MCP tools use).
type DecodeError struct {
	Message string
	Line    int
	Column  int
	// Syntax is true for a body that is no JSON at all, as opposed to JSON of the wrong shape.
	Syntax bool
}

func (e *DecodeError) Error() string { panic("not ported: wire") }

// DecodeOptions are the serde attributes of the type being read.
type DecodeOptions struct {
	// DenyUnknown is #[serde(deny_unknown_fields)].
	DenyUnknown bool
}

// DecodeStrict reads data into v by serde's rules: a field is required unless it is a pointer or
// tagged `serde:"default"`, types must match exactly (no string for a number), and a failure is
// a *DecodeError with serde_json's text.
func DecodeStrict(data []byte, v any, opts DecodeOptions) error { panic("not ported: wire") }

// DecodeValue is serde_json::from_value: v as a Value, read into dst, with error texts that carry
// no position. The MCP tools read their arguments this way.
func DecodeValue(src Value, dst any, opts DecodeOptions) error { panic("not ported: wire") }

// DecodeQuery reads a URL query string into v as axum's Query extractor does with
// serde_urlencoded, with its error texts.
func DecodeQuery(rawQuery string, v any) error { panic("not ported: wire") }
