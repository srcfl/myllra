package client

// What the bridge unit calls and the skeleton has no stub for. The client unit ports these;
// when it does, this file goes.

// IOText is an I/O error as the Rust build printed an io::Error: the system's text as musl words
// it, and the number, "Permission denied (os error 13)" (the client's ioText). The bridge needs
// it for "could not read <state file>: …".
func IOText(err error) string { panic("not ported: needed by bridge") }

// Refresher is the TokenSource of a login that can renew its token (Client::renewing_from with
// a RefreshSource). RefreshSource has a field ExpiresAt, so on the skeleton's TokenSource it
// cannot be one itself. The commands unit needs the same and stubs it under the same name; if
// the client unit makes *RefreshSource the TokenSource, callers pass it directly instead.
func Refresher(src *RefreshSource) TokenSource { panic("not ported: needed by bridge") }
