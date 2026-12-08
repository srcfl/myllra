// Package incoming reads the body a hook receives at POST /in/{token} (src/server/incoming.rs):
// the text to post, from JSON or plain text, and the dedup key from the body or ?key=.
package incoming
