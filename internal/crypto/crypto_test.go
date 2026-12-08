package crypto

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"testing"

	"github.com/srcfl/myllra/internal/testkit/golden"
)

func mustCipher(t *testing.T, master string) *SecretCipher {
	t.Helper()
	c, err := NewSecretCipher(master)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// crypto.rs tests::secret_cipher_round_trip_and_tamper_checks
func TestSecretCipherRoundTripAndTamperChecks(t *testing.T) {
	cipher := mustCipher(t, strings.Repeat("a", 32))
	aad := []byte("webhook:1:default")
	ct, err := cipher.Encrypt("myllra_wh_supersecret", aad)
	if err != nil || !strings.HasPrefix(ct, EncryptedPrefix) || strings.Contains(ct, "supersecret") {
		t.Fatal(ct, err)
	}

	if pt, err := OpenWebhookSecret(cipher, ct, aad); err != nil || pt != "myllra_wh_supersecret" {
		t.Fatal(pt, err)
	}
	// Wrong AAD fails.
	if _, err := OpenWebhookSecret(cipher, ct, []byte("webhook:2:default")); err == nil {
		t.Fatal("wrong aad")
	}
	// Wrong key fails.
	if _, err := OpenWebhookSecret(mustCipher(t, strings.Repeat("b", 32)), ct, aad); err == nil {
		t.Fatal("wrong key")
	}
	// Tampered ciphertext fails.
	last := "A"
	if strings.HasSuffix(ct, "A") {
		last = "B"
	}
	if _, err := OpenWebhookSecret(cipher, ct[:len(ct)-1]+last, aad); err == nil {
		t.Fatal("tampered")
	}
	// Missing cipher fails on an encrypted secret, passes on legacy plaintext.
	if _, err := OpenWebhookSecret(nil, ct, aad); err == nil {
		t.Fatal("no cipher")
	}
	if legacy, err := OpenWebhookSecret(nil, "myllra_wh_legacy", aad); err != nil || legacy != "myllra_wh_legacy" {
		t.Fatal(legacy, err)
	}
}

func TestShortEncryptionKeyIsRejected(t *testing.T) {
	_, err := NewSecretCipher("too-short")
	want := "MYLLRA_ENCRYPTION_KEY has fewer than 32 characters; use a longer key, such as from `openssl rand -base64 32`"
	if err == nil || err.Error() != want {
		t.Fatal(err)
	}
	// Characters count, not bytes: 31 of 'ä' are 62 bytes and still too few.
	if _, err := NewSecretCipher(strings.Repeat("ä", 31)); err == nil {
		t.Fatal("31 characters")
	}
}

// The stored form: enc:v1:, then a 12-byte nonce, the ciphertext and a 16-byte tag, in
// base64url without padding. Each value gets a nonce of its own.
func TestTheStoredForm(t *testing.T) {
	cipher := mustCipher(t, strings.Repeat("a", 32))
	first, _ := cipher.Encrypt("secret", nil)
	second, _ := cipher.Encrypt("secret", nil)
	if first == second {
		t.Fatal("the same nonce twice")
	}
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(first, EncryptedPrefix))
	if err != nil || len(raw) != 12+len("secret")+16 || strings.ContainsAny(first, "=+/") {
		t.Fatal(len(raw), err)
	}
}

// The Rust build refused to read back an empty value (28 bytes, nonce and tag only), so the Go
// build does too.
func TestAnEmptyValueIsNotReadBack(t *testing.T) {
	cipher := mustCipher(t, strings.Repeat("a", 32))
	ct, _ := cipher.Encrypt("", nil)
	if _, err := cipher.DecryptEncrypted(ct, nil); err == nil || err.Error() != "encrypted secret is truncated" {
		t.Fatal(err)
	}
}

func TestPrintingHidesTheKey(t *testing.T) {
	cipher := mustCipher(t, strings.Repeat("k", 32))
	var logged strings.Builder
	slog.New(slog.NewJSONHandler(&logged, nil)).Info("x", "cipher", cipher)
	for _, shown := range []string{fmt.Sprint(cipher), fmt.Sprintf("%+v", cipher), fmt.Sprintf("%#v", cipher), logged.String()} {
		if !strings.Contains(shown, "SecretCipher([hidden])") || strings.Contains(shown, "aead") {
			t.Errorf("%s", shown)
		}
	}
}

// What the Rust build wrote, the Go build reads, and the other way round (testdata/
// rust_golden.jsonl, written by the leaves oracle (see internal/testkit/golden); its crypto.open cases
// hold values the Go build encrypted). That pins the HKDF-SHA-512 key, the nonce layout and the
// encoding. Error texts are compared up to their first colon: what follows is the base64
// library's own detail, and no error text leaves the server.
func TestRustGolden(t *testing.T) {
	for _, c := range golden.Read(t) {
		switch c.Fn {
		case "crypto.from_secret":
			_, err := NewSecretCipher(c.Str(0))
			c.Same(golden.Answer[any](true, err))
		case "crypto.encrypt":
			master, plain, aad := c.Str(0), c.Str(1), c.Str(2)
			var stored string
			c.Want(&stored)
			got, err := mustCipher(t, master).DecryptEncrypted(stored, []byte(aad))
			if plain == "" {
				if err == nil {
					t.Errorf("read back an empty value: %s", stored)
				}
				continue
			}
			if err != nil || got != plain {
				t.Errorf("%s: got %q, %v", stored, got, err)
			}
		case "crypto.open":
			var cipher *SecretCipher
			if master := c.OptStr(0); master != nil {
				cipher = mustCipher(t, *master)
			}
			plain, err := OpenWebhookSecret(cipher, c.Str(1), []byte(c.Str(2)))
			if err != nil {
				err = fmt.Errorf("%s", firstPart(err.Error()))
			}
			var want map[string]any
			c.Want(&want)
			if text, failed := want["err"].(string); failed {
				want["err"] = firstPart(text)
				c.Out, _ = json.Marshal(want)
			}
			c.Same(golden.Answer(plain, err))
		default:
			t.Fatalf("no case %s", c.Fn)
		}
	}
}

func firstPart(text string) string {
	first, _, _ := strings.Cut(text, ": ")
	return first
}
