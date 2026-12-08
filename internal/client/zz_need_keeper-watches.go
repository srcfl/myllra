package client

// What the keeper-watches unit calls and the skeleton has no stub for. The keeper and bridge
// units stub the same two names, with the same signatures, in zz_need_keeper.go and
// zz_need_bridge.go; at integration all of these become one definition each in the client unit,
// and this file goes.

// DebugString is Rust's {:?} of a string: in double quotes, with \" \\ \n \r \t \0 escaped, and
// any character that does not print, or that combines with the one before it, as \u{hex}.
func DebugString(s string) string { panic("not ported: needed by keeper-watches") }

// Refresher is the TokenSource of a login that can renew its token (Client::renewing_from with
// a RefreshSource).
func Refresher(src *RefreshSource) TokenSource { panic("not ported: needed by keeper-watches") }
