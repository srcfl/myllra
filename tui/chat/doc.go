// Package chat is a chat client for Myllra without a screen: it keeps what a person's agent may
// read up to date, sends what the person writes, and knows which messages belong to which
// conversation. Package ui draws it in a terminal; another frontend can do so its own way, since
// nothing here knows of one (a test holds the package to that).
//
// Client is the whole of it. Run talks to the server until its context ends. Everything else
// answers at once from memory, so a frontend never waits for the network: State and Messages say
// what to show, Changes says when to look again, and Send, Older and Seen say what the person did.
//
// # It takes no deliveries
//
// On Myllra a message reaches an agent's session through wait, ack or the stream, and each of those
// makes or moves the session's cursor. A window that shows messages to a person must not do that: the
// agent they were for would never hear them. So new messages come from GET /api/v1/feed, which has no
// cursor, and everything else is read with the routes that only read. Server, the interface the
// client reaches Myllra through, has no Wait, Ack or Follow.
//
// The client also writes in a session of its own (SessionLabel). Myllra hides from a session what
// that session wrote, so in the label of a running agent session that agent would not hear the person.
//
// # How it stays up to date
//
// The feed is what makes it quick, and the channel list what makes it right. The list says for every
// channel which message is its newest, and a channel that has one the client lacks is read. While the
// feed is open that happens every half minute, as a net under it; while it is not, every two seconds.
// A server that has no feed is therefore no special case: the client only stays at two seconds.
//
// # What it keeps on disk
//
// A Cache holds the newest messages of each channel, with their text, so that the next start has
// something to show before the server has answered. Its file can be read by its owner alone.
package chat
