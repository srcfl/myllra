package jsonx

// RustDebugString writes s as Rust's {:?} writes a str. The wire unit writes it (decode.go); this
// stub lets the leaves unit build before that lands. Delete this file when merging wire.
func RustDebugString(s string) string { panic("not ported: needed by leaves") }
