package client

import "errors"

// What the services unit calls and the skeleton has no stub for. The client unit has each of
// these (on goport/client ErrQuiet exported; ioText, debugString and lossyUTF8 unexported), and
// the keeper, bridge and keeper-watches units stub the same names with the same signatures. At
// integration each becomes one definition in the client unit (the functions a one-line call to
// its helper), and this file goes.

// ErrQuiet is what Follow returns when the stream sent nothing for a minute: the server writes
// a comment every 15 seconds, so such a stream is dead.
var ErrQuiet = errors.New("the stream went quiet")

// IOText is an I/O error as Rust's io::Error printed it: the system's text and the number, such
// as "No such file or directory (os error 2)".
func IOText(err error) string { panic("not ported: needed by services") }

// DebugString is Rust's {:?} of a string: in double quotes, with \" \\ \n \r \t \0 escaped, and
// any character that does not print, or that combines with the one before it, as \u{hex}.
func DebugString(s string) string { panic("not ported: needed by services") }

// LossyUTF8 is String::from_utf8_lossy: each maximal ill-formed part becomes one U+FFFD.
func LossyUTF8(b []byte) string { panic("not ported: needed by services") }
