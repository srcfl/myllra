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

// hkdfBlobInfo derives the key that seals attachment bytes from the same master secret and
// salt: a key of its own, so the two uses never share one.
const hkdfBlobInfo = "myllra-attachment-v1"

// blobVersion is the first byte of every sealed blob: the layout version 1 is blobVersion,
// then nonce || ciphertext || tag.
const blobVersion byte = 1

// nonceAndTag is what AES-256-GCM adds to a plaintext: a 12-byte nonce and a 16-byte tag.
const nonceAndTag = 12 + 16

// encoding is base64url without padding, strict about the bits after the last character, as
// the Rust build's base64 engine is.
var encoding = base64.RawURLEncoding.Strict()

// SecretCipher encrypts and decrypts values at rest (webhook secrets and authorization values,
// and the bytes of attachments) with AES-256-GCM, under keys derived from MYLLRA_ENCRYPTION_KEY
// with HKDF-SHA-512. Its String, GoString and LogValue hide the keys. Safe for concurrent use.
type SecretCipher struct {
	// aead puts a random nonce in front of each ciphertext and reads it back from there.
	aead cipher.AEAD
	// blob does the same for attachments, under a key of their own (hkdfBlobInfo).
	blob cipher.AEAD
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
	aead, err := derivedAEAD(master, hkdfInfo)
	if err != nil {
		return nil, err
	}
	blob, err := derivedAEAD(master, hkdfBlobInfo)
	if err != nil {
		return nil, err
	}
	return &SecretCipher{aead: aead, blob: blob}, nil
}

// derivedAEAD is AES-256-GCM with a random nonce, under the 256-bit key HKDF-SHA-512 derives
// from master with the at-rest salt and info.
func derivedAEAD(master, info string) (cipher.AEAD, error) {
	key, err := hkdf.Key(sha512.New, []byte(master), []byte(hkdfSalt), info, 32)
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
	return aead, nil
}

// SealBlob encrypts the bytes of an attachment bound to aad, with a fresh random nonce, as
// blobVersion || nonce || ciphertext || tag. The same aad must be given to open it.
func (c *SecretCipher) SealBlob(plain, aad []byte) []byte {
	out := make([]byte, 1, 1+len(plain)+nonceAndTag)
	out[0] = blobVersion
	return c.blob.Seal(out, nil, plain, aad)
}

// OpenBlob opens what SealBlob made with the same aad. A blob of another layout, a wrong key, a
// wrong aad or a changed byte all fail, and say nothing of the contents.
func (c *SecretCipher) OpenBlob(sealed, aad []byte) ([]byte, error) {
	if len(sealed) == 0 || sealed[0] != blobVersion {
		return nil, errors.New("sealed attachment has an unknown layout")
	}
	if len(sealed) <= 1+nonceAndTag {
		return nil, errors.New("sealed attachment is truncated")
	}
	plain, err := c.blob.Open(nil, nil, sealed[1:], aad)
	if err != nil {
		return nil, errors.New("could not decrypt attachment (wrong key or AAD)")
	}
	return plain, nil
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
