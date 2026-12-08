// Package jose verifies JSON Web Signatures and caches JSON Web Key Sets: one verifier and one
// cache for both the external OAuth 2.1 validator and the Google broker's id_token check
// (the Rust build had a copy in each of oauth.rs and google_oauth.rs). Algorithms: ES256, ES384,
// EdDSA, RS256, RS384, PS256, PS384; the standard library only.
//
// It also holds what both use to talk to an identity provider: NewClient, the HTTP client the
// Rust build configured twice, and Fetch, which sorts a failed fetch into FetchFailure so each
// caller can answer with its own words ("Could not reach the OAuth JWKS endpoint." against
// "Could not reach the Google JWKS endpoint.").
package jose
