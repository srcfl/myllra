// Package tokens makes and hashes the server's secrets (src/server/tokens.rs): agent keys, hook
// tokens and webhook secrets, their SHA-256 (what the database keeps) and SHA-512 (constant-time
// comparison of the admin token). The hashes must stay byte-identical to the Rust build's.
package tokens
