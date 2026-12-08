package crypto

import "crypto/tls"

// EncryptedPrefix starts every value encrypted at rest.
const EncryptedPrefix = "enc:v1:"

// MinEncryptionKeyChars is the fewest characters MYLLRA_ENCRYPTION_KEY may have.
const MinEncryptionKeyChars = 32

// SecretCipher encrypts and decrypts values at rest. Its String hides the key.
type SecretCipher struct{ key []byte }

// String never shows the key.
func (c *SecretCipher) String() string { return "SecretCipher([hidden])" }

// NewSecretCipher derives the key from the master secret (SecretCipher::from_secret).
func NewSecretCipher(master string) (*SecretCipher, error) { panic("not ported: leaves") }

// Encrypt returns enc:v1:<...> for plaintext bound to aad.
func (c *SecretCipher) Encrypt(plaintext string, aad []byte) (string, error) {
	panic("not ported: leaves")
}

// DecryptEncrypted opens a value Encrypt made.
func (c *SecretCipher) DecryptEncrypted(stored string, aad []byte) (string, error) {
	panic("not ported: leaves")
}

// OpenWebhookSecret reads a stored webhook secret: plain text, or enc:v1: with a cipher. A nil
// cipher and an encrypted value is an error.
func OpenWebhookSecret(cipher *SecretCipher, stored string, aad []byte) (string, error) {
	panic("not ported: leaves")
}

// ServerTLSConfig loads the PEM certificate and key for direct TLS (MYLLRA_TLS_CERT,
// MYLLRA_TLS_KEY), preferring X25519MLKEM768, TLS 1.3 only when tls13Only.
func ServerTLSConfig(certPath, keyPath string, tls13Only bool) (*tls.Config, error) {
	panic("not ported: leaves")
}

// ClientTLSConfig is the TLS setting of every outgoing HTTPS client: system roots in place of
// webpki-roots, X25519MLKEM768 preferred.
func ClientTLSConfig() *tls.Config { panic("not ported: leaves") }
