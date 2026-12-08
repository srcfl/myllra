package tokens

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"log/slog"

	"github.com/srcfl/myllra/internal/api"
)

// KeyPrefixChars is how many characters of a key the server keeps in the clear, to tell keys
// apart: what KeyInfo.Prefix shows.
const KeyPrefixChars = 14

// secretBytes is how many random bytes each secret holds: 43 characters of base64.
const secretBytes = 32

// Secret is a new secret, shown to its owner once, and its SHA-256. String, GoString and
// LogValue hide the value, so it cannot reach a log.
type Secret struct {
	Value string
	Hash  [32]byte
}

// String never shows the value.
func (s Secret) String() string { return "Secret([hidden])" }

// GoString never shows the value.
func (s Secret) GoString() string { return s.String() }

// LogValue never shows the value.
func (s Secret) LogValue() slog.Value { return slog.StringValue(s.String()) }

// Prefix is the first KeyPrefixChars characters of the value, safe to store and show.
func (s Secret) Prefix() string {
	n := 0
	for i := range s.Value {
		if n == KeyPrefixChars {
			return s.Value[:i]
		}
		n++
	}
	return s.Value
}

// NewAgentKey makes an agent key: myllra_sk_ and 32 random bytes in URL-safe base64 without
// padding.
func NewAgentKey() (Secret, error) { return newSecret(api.AgentKeyPrefix) }

// NewHookToken makes a hook token: myllra_in_ and 32 random bytes in URL-safe base64 without
// padding.
func NewHookToken() (Secret, error) { return newSecret(api.HookTokenPrefix) }

// NewWebhookSecret makes a webhook secret: myllra_wh_ and 32 random bytes in URL-safe base64
// without padding. Unlike keys and tokens it is kept whole, since it signs each post.
func NewWebhookSecret() (Secret, error) { return newSecret(api.WebhookSecretPrefix) }

func newSecret(prefix string) (Secret, error) {
	body, err := RandomLabel(secretBytes)
	if err != nil {
		return Secret{}, err
	}
	value := prefix + body
	return Secret{Value: value, Hash: Hash(value)}, nil
}

// Hash is the SHA-256 of a key or token, as the database keeps it.
func Hash(value string) [32]byte { return sha256.Sum256([]byte(value)) }

// Hash512 is the SHA-512 of a token (CNSA 2.0), for constant-time comparisons of the admin
// token.
func Hash512(value string) [64]byte { return sha512.Sum512([]byte(value)) }

// RandomLabel is bytes random bytes from the OS in URL-safe base64 without padding, for things
// that are not secrets but must not repeat.
func RandomLabel(bytes int) (string, error) {
	buf := make([]byte, bytes)
	// crypto/rand.Read never fails (it crashes the program instead); the error stays in the
	// signature for the callers that were written against the Rust build's fallible source.
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}
