package jsonx

// What the mcp unit needs from the wire unit beyond its stub; query.go on goport/wire has both,
// with these signatures.

// ParseForm is form_urlencoded::parse: the name and value of each pair, in order, with + as a
// space, %XX decoded and bytes that are no UTF-8 made U+FFFD as String::from_utf8_lossy does.
func ParseForm(query string) [][2]string { panic("not ported: needed by mcp") }

// PercentDecode is percent_encoding::percent_decode: each % followed by two hex digits becomes
// that byte; anything else stays as it is.
func PercentDecode(s string) []byte { panic("not ported: needed by mcp") }
