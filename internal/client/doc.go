// Package client is the command line's side of the wire (src/cli/client.rs, src/cli/config.rs,
// src/cli/oauth.rs): one Client per server, token and session, every REST call as a method that
// returns the parsed answer and the body it came in, the error kinds and their one-line texts,
// the config file (TOML) and which server, key and agent a run uses, and the OAuth sign-in and
// refresh.
//
// Refactor: renewal of an OAuth token sits behind TokenSource, so a Client does not know about
// config files; and the Server-Sent Events stream is read in one place, Follow, which listen,
// claude-channel and the bridge all use (the Rust build parsed it in wait.rs and reused that).
package client
