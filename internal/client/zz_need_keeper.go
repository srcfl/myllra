package client

// The keeper prints some texts as the Rust build did, and the client unit already has the
// helpers that do it (unexported, on goport/client: ioText, debugString, lossyUTF8). These are
// their exported names, so the command line keeps one copy of each. At integration each becomes
// a one-line call to the unexported helper.

// IOText is an I/O error as Rust's io::Error printed it: the system's text and the number, such
// as "No such file or directory (os error 2)".
func IOText(err error) string { panic("not ported: needed by keeper") }

// DebugString is Rust's {:?} of a string: in double quotes, with \" \\ \n \r \t \0 escaped, and
// any character that does not print, or that combines with the one before it, as \u{hex}.
func DebugString(s string) string { panic("not ported: needed by keeper") }

// LossyUTF8 is String::from_utf8_lossy: each maximal ill-formed part becomes one U+FFFD.
func LossyUTF8(b []byte) string { panic("not ported: needed by keeper") }
