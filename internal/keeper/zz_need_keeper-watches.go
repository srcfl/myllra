package keeper

import "github.com/srcfl/myllra/internal/cli/cmdenv"

// Helpers the keeper-watches unit (run.go) shares with the keeper unit, which writes them in its
// own files on goport/keeper. The skeleton has no stub for them because they are unexported.
// When both units are merged, delete this file: the keeper unit's definitions take its place, and
// the keeper keeps one copy of each.

// asciiEqualFold is Rust's eq_ignore_ascii_case (work.go).
func asciiEqualFold(a, b string) bool { panic("not ported: needed by keeper-watches") }

// errorCode is the server's error code in err, or "" (work.go).
func errorCode(err error) string { panic("not ported: needed by keeper-watches") }

// firstChars is at most the first n characters of s (work.go).
func firstChars(s string, n int) string { panic("not ported: needed by keeper-watches") }

// parentDir is Rust's Path::parent: "" for a bare name, false for the root and for "" (config.go).
func parentDir(path string) (string, bool) { panic("not ported: needed by keeper-watches") }

// home is $HOME, for ~ in paths; nil when it is not set (config.go).
func home(env cmdenv.Env) *string { panic("not ported: needed by keeper-watches") }

// asFail is err as the one-line failure the command line prints (service.go).
func asFail(err error) error { panic("not ported: needed by keeper-watches") }
