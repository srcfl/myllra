// Package crypto holds the at-rest cipher for webhook secrets and authorization values
// (enc:v1:, AES-256-GCM with a key from HKDF-SHA256 over MYLLRA_ENCRYPTION_KEY) and the TLS
// settings (src/crypto.rs). Stored values must stay byte-compatible with the Rust build: the
// same salt, info, nonce layout and encoding, so either build reads what the other wrote.
//
// The Rust build's process-wide TLS init (init_pqc_tls) has no counterpart: Go's crypto/tls
// offers X25519MLKEM768 by default, and TLSConfig sets the preference explicitly.
package crypto
