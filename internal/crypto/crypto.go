package crypto

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/sha512"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"unicode/utf8"
)

// EncryptedPrefix starts every value encrypted at rest: enc:v1: and then
// base64url(nonce || ciphertext || tag) without padding.
const EncryptedPrefix = "enc:v1:"

// MinEncryptionKeyChars is the fewest characters MYLLRA_ENCRYPTION_KEY may have.
const MinEncryptionKeyChars = 32

// The HKDF salt and info: they still carry the name from before the rename, and must, or no
// value stored so far could be read.
const (
	hkdfSalt = "myller-at-rest-v1"
	hkdfInfo = "myller-webhook-secret-v1"
)

// nonceAndTag is what AES-256-GCM adds to a plaintext: a 12-byte nonce and a 16-byte tag.
const nonceAndTag = 12 + 16

// encoding is base64url without padding, strict about the bits after the last character, as
// the Rust build's base64 engine is.
var encoding = base64.RawURLEncoding.Strict()

// SecretCipher encrypts and decrypts values at rest (webhook secrets and authorization values)
// with AES-256-GCM, under a key derived from MYLLRA_ENCRYPTION_KEY with HKDF-SHA-512. Its String,
// GoString and LogValue hide the key. Safe for concurrent use.
type SecretCipher struct {
	// aead puts a random nonce in front of each ciphertext and reads it back from there.
	aead cipher.AEAD
}

// String never shows the key.
func (c *SecretCipher) String() string { return "SecretCipher([hidden])" }

// GoString never shows the key.
func (c *SecretCipher) GoString() string { return c.String() }

// LogValue never shows the key.
func (c *SecretCipher) LogValue() slog.Value { return slog.StringValue(c.String()) }

// NewSecretCipher derives the 256-bit key from the operator's master secret with HKDF-SHA-512
// (SecretCipher::from_secret). A master secret of fewer than MinEncryptionKeyChars characters
// is refused.
func NewSecretCipher(master string) (*SecretCipher, error) {
	if utf8.RuneCountInString(master) < MinEncryptionKeyChars {
		return nil, fmt.Errorf("MYLLRA_ENCRYPTION_KEY has fewer than %d characters; "+
			"use a longer key, such as from `openssl rand -base64 32`", MinEncryptionKeyChars)
	}
	key, err := hkdf.Key(sha512.New, []byte(master), []byte(hkdfSalt), hkdfInfo, 32)
	if err != nil {
		return nil, fmt.Errorf("HKDF expand failed: %w", err)
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("invalid AES-256-GCM key: %w", err)
	}
	aead, err := cipher.NewGCMWithRandomNonce(block)
	if err != nil {
		return nil, fmt.Errorf("invalid AES-256-GCM key: %w", err)
	}
	return &SecretCipher{aead: aead}, nil
}

// Encrypt encrypts plaintext bound to aad and returns enc:v1:<base64url(nonce || ct || tag)>.
// The same aad must be given to read it back.
func (c *SecretCipher) Encrypt(plaintext string, aad []byte) (string, error) {
	sealed := c.aead.Seal(nil, nil, []byte(plaintext), aad)
	return EncryptedPrefix + encoding.EncodeToString(sealed), nil
}

// DecryptEncrypted opens a value Encrypt made with the same aad.
func (c *SecretCipher) DecryptEncrypted(stored string, aad []byte) (string, error) {
	encoded, ok := strings.CutPrefix(stored, EncryptedPrefix)
	if !ok {
		return "", errors.New("ciphertext missing enc:v1: prefix")
	}
	// Go's decoder skips line breaks; the Rust build's refuses them.
	if strings.ContainsAny(encoded, "\r\n") {
		return "", errors.New("invalid base64url in encrypted secret")
	}
	sealed, err := encoding.DecodeString(encoded)
	if err != nil {
		return "", fmt.Errorf("invalid base64url in encrypted secret: %w", err)
	}
	// An empty plaintext is refused as well: the Rust build never read one back.
	if len(sealed) <= nonceAndTag {
		return "", errors.New("encrypted secret is truncated")
	}
	plain, err := c.aead.Open(nil, nil, sealed, aad)
	if err != nil {
		return "", errors.New("could not decrypt secret (wrong key or AAD)")
	}
	if !utf8.Valid(plain) {
		return "", errors.New("decrypted secret is not UTF-8")
	}
	return string(plain), nil
}

// OpenWebhookSecret reads a stored secret: an enc:v1: value is decrypted with cipher, and any
// other value (a webhook secret stored before encryption was set up) comes back as it is. A nil
// cipher and an encrypted value is an error.
func OpenWebhookSecret(cipher *SecretCipher, stored string, aad []byte) (string, error) {
	if !strings.HasPrefix(stored, EncryptedPrefix) {
		return stored, nil
	}
	if cipher == nil {
		return "", errors.New("database holds an encrypted webhook secret, but MYLLRA_ENCRYPTION_KEY is not set")
	}
	return cipher.DecryptEncrypted(stored, aad)
}
