// Package extoauth validates external OAuth 2.1 bearer tokens (src/server/oauth.rs): JWTs from
// MYLLRA_OAUTH_ISSUER checked with jose, or opaque tokens through RFC 7662 introspection, claims
// checked (issuer, audience, age, email domain), and the person's agent picked, provisioned
// through the core directory when it is new.
package extoauth
