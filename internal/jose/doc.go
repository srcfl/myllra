// Package jose verifies JSON Web Signatures and caches JSON Web Key Sets: one verifier and one
// cache for both the external OAuth 2.1 validator and the Google broker's id_token check
// (the Rust build had a copy in each of oauth.rs and google_oauth.rs). Algorithms: ES256, ES384,
// EdDSA, RS256, RS384, PS256, PS384; the standard library only.
package jose
