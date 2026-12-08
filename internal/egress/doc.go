// Package egress is every request the server makes to an address someone else gave it:
// webhooks, people's notify addresses (src/server/outgoing.rs, the URL rules and the client).
// CheckURL refuses what is not https on a public host; the Client refuses at dial time an
// address that is not public (so DNS cannot be used to reach the inside), follows no redirect
// and uses no proxy. MYLLRA_WEBHOOKS_LOCAL lifts the public-address rule, for tests.
package egress
