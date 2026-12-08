// Package crypto holds the at-rest cipher for webhook secrets and authorization values
// (enc:v1:, AES-256-GCM with a key from HKDF-SHA-512 over MYLLRA_ENCRYPTION_KEY) and the
// server's TLS setting (src/crypto.rs). Stored values must stay byte-compatible with the Rust
// build: the same salt, info, nonce layout and encoding, so either build reads what the other
// wrote.
//
// The Rust build's process-wide TLS init (init_pqc_tls) has no counterpart: Go's crypto/tls
// offers X25519MLKEM768 by itself, and tlsx.Config names the key exchanges rustls offered, for
// the server here and for every outgoing client (tlsx.ClientConfig). ServerTLSConfig reads the
// certificate and key files as rustls-pemfile did (pem.go), so the same files load and a bad one
// fails with the same text.
package crypto
