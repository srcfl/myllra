// Package jsonx writes and reads JSON exactly as the Rust build did with serde and serde_json.
//
// The external contract is byte for byte, and encoding/json differs from serde_json in ways that
// show: it escapes <, > and & and always escapes U+2028 and U+2029, writes a nil slice as null,
// prints time.Time with RFC3339Nano and floats with its own rules. Every JSON body, file and log
// value the program writes goes through this package; encoding/json is only used to read.
//
// What it gives:
//
//   - Marshal: a struct's fields in declaration order (serde derive), maps with sorted keys
//     (BTreeMap and serde_json::Value without preserve_order), nil slices as [] and nil maps as
//     {} (a Rust Vec or map is never null), pointers as null, strings escaped as serde_json does,
//     floats as zmij prints them, and time.Time as chrono prints DateTime<Utc> (AutoSi with Z).
//   - MarshalSorted: the same with every object's keys sorted, for whatever the Rust code passed
//     through serde_json::to_value or json!: MCP structuredContent, JSON-RPC envelopes, schemas.
//   - Pretty / MarshalPretty: serde_json::to_string_pretty (two spaces, "key": value).
//   - Value: serde_json::Value, keeping integer vs float the way serde_json parsed it.
//   - FormatTime: chrono's SecondsFormat::AutoSi.
//   - DecodeStrict and DecodeQuery (unit wire): serde's rules for required, default and unknown
//     fields, and serde_json's / serde_urlencoded's error texts, which reach callers in 400 bodies
//     and MCP tool errors.
//
// Struct tags: `json:"name"` and `json:"name,omitempty"` as usual, where omitempty stands for
// serde's skip_serializing_if (is_none, Vec::is_empty, is_false, is_zero, String::is_empty).
// `serde:"default"` marks a non-pointer field that may be missing when decoding (serde's
// #[serde(default)]); a pointer field is always optional, any other field is required.
package jsonx

// Defaulter is a type with a serde default that is not Go's zero value, such as
// #[serde(default = "default_true")]. Readers call SetDefaults on the zero value before they
// read into it.
type Defaulter interface {
	SetDefaults()
}
