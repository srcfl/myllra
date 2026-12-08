package tokens

import (
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"log/slog"
	"strings"
	"testing"

	"github.com/srcfl/myllra/internal/testkit/golden"
)

// tokens.rs tests::agent_key_has_prefix_and_43_characters_of_base64
func TestAgentKeyHasPrefixAnd43CharactersOfBase64(t *testing.T) {
	key, err := NewAgentKey()
	if err != nil {
		t.Fatal(err)
	}
	body, ok := strings.CutPrefix(key.Value, "myllra_sk_")
	if !ok || len(body) != 43 {
		t.Fatalf("%d", len(body))
	}
	if _, err := base64.RawURLEncoding.DecodeString(body); err != nil {
		t.Fatal(err)
	}
	if key.Hash != Hash(key.Value) {
		t.Fatal("hash")
	}
	if len(key.Prefix()) != 14 || !strings.HasPrefix(key.Value, key.Prefix()) {
		t.Fatal(key.Prefix() == "")
	}
}

func TestHookTokenHasItsOwnPrefix(t *testing.T) {
	token, _ := NewHookToken()
	if !strings.HasPrefix(token.Value, "myllra_in_") || len(token.Value) != len("myllra_in_")+43 {
		t.Fatal(len(token.Value))
	}
}

func TestWebhookSecretHasItsOwnPrefix(t *testing.T) {
	secret, _ := NewWebhookSecret()
	if !strings.HasPrefix(secret.Value, "myllra_wh_") || len(secret.Value) != len("myllra_wh_")+43 {
		t.Fatal(len(secret.Value))
	}
}

func TestTwoKeysDiffer(t *testing.T) {
	a, _ := NewAgentKey()
	b, _ := NewAgentKey()
	if a.Value == b.Value {
		t.Fatal("same key twice")
	}
}

func TestHashIsSHA256(t *testing.T) {
	// SHA-256 of "abc", from FIPS 180-2.
	sum := Hash("abc")
	if got := hex.EncodeToString(sum[:]); got != "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad" {
		t.Fatal(got)
	}
}

func TestHash512IsSHA512(t *testing.T) {
	// SHA-512 of "abc", from FIPS 180-2.
	sum := Hash512("abc")
	want := "ddaf35a193617abacc417349ae20413112e6fa4e89a97ea20a9eeee64b55d39a2192992a274fc1a836ba3c23a3feebbd454d4423643ce80e2a9ac94fa54ca49f"
	if got := hex.EncodeToString(sum[:]); got != want {
		t.Fatal(got)
	}
}

// tokens.rs tests::debug_hides_the_value, for every way Go may print a Secret.
func TestPrintingHidesTheValue(t *testing.T) {
	key, _ := NewAgentKey()
	var logged strings.Builder
	slog.New(slog.NewJSONHandler(&logged, nil)).Info("x", "key", key)
	slog.New(slog.NewTextHandler(&logged, nil)).Info("x", "key", key)
	for _, shown := range []string{fmt.Sprint(key), fmt.Sprintf("%+v", key), fmt.Sprintf("%#v", key), fmt.Sprint(&key), logged.String()} {
		if strings.Contains(shown, key.Value) || strings.Contains(shown, "myllra_sk_") || !strings.Contains(shown, "Secret([hidden])") {
			t.Errorf("%s", shown)
		}
	}
}

func TestPrefixCountsCharacters(t *testing.T) {
	if got := (Secret{Value: "äöüäöüäöüäöüäöüä"}).Prefix(); got != "äöüäöüäöüäöüäö" {
		t.Fatal(got)
	}
	if got := (Secret{Value: "short"}).Prefix(); got != "short" {
		t.Fatal(got)
	}
}

func TestRandomLabelIsURLSafeBase64(t *testing.T) {
	label, err := RandomLabel(16)
	if err != nil || len(label) != 22 || strings.ContainsAny(label, "+/=") {
		t.Fatal(label, err)
	}
}

// The hashes the Rust build keeps are the Go build's (testdata/rust_golden.jsonl, written by the
// leaves oracle; see internal/testkit/golden).
func TestRustGolden(t *testing.T) {
	for _, c := range golden.Read(t) {
		switch c.Fn {
		case "tokens.hash":
			sum := Hash(c.Str(0))
			c.Same(hex.EncodeToString(sum[:]))
		case "tokens.hash_512":
			sum := Hash512(c.Str(0))
			c.Same(hex.EncodeToString(sum[:]))
		default:
			t.Fatalf("no case %s", c.Fn)
		}
	}
}
