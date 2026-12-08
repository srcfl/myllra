package incoming

import (
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/apierr"
	"github.com/srcfl/myllra/internal/jsonx"
)

// needsWire skips a test that parses a body while jsonx.DecodeStrict, serde_json's reader, is
// still the skeleton's stub: the wire unit ports it. Once wire is merged it skips nothing.
func needsWire(t *testing.T) {
	t.Helper()
	defer func() {
		if r := recover(); r != nil {
			if text, ok := r.(string); ok && strings.HasPrefix(text, "not ported:") {
				t.Skipf("jsonx.DecodeStrict: %s", text)
			}
			panic(r)
		}
	}()
	var v jsonx.Value
	_ = jsonx.DecodeStrict([]byte("1"), &v, jsonx.DecodeOptions{})
}

func ptr(s string) *string { return &s }

func textOf(t *testing.T, body string) string {
	t.Helper()
	got, err := Parse([]byte(body), nil)
	if err != nil {
		t.Fatalf("%q: %v", body, err)
	}
	return got.Text
}

func invalid(t *testing.T, err error) {
	t.Helper()
	var e *apierr.Error
	if !errors.As(err, &e) || e.Status != 400 || e.Code != api.CodeInvalid {
		t.Fatalf("want 400 invalid, got %v", err)
	}
}

// incoming.rs tests::text_field
func TestTextField(t *testing.T) {
	needsWire(t)
	if got := textOf(t, `{"text": "disk full"}`); got != "disk full" {
		t.Fatal(got)
	}
}

func TestContentFieldAsDiscordSends(t *testing.T) {
	needsWire(t)
	if got := textOf(t, `{"content": "deploy done", "username": "ci"}`); got != "deploy done" {
		t.Fatal(got)
	}
}

func TestMessageField(t *testing.T) {
	needsWire(t)
	if got := textOf(t, `{"message": "hi"}`); got != "hi" {
		t.Fatal(got)
	}
}

func TestTextWinsOverContentAndMessage(t *testing.T) {
	needsWire(t)
	if got := textOf(t, `{"message": "m", "content": "c", "text": "t"}`); got != "t" {
		t.Fatal(got)
	}
	if got := textOf(t, `{"message": "m", "content": "c"}`); got != "c" {
		t.Fatal(got)
	}
}

func TestAFieldThatIsNotAStringIsSkipped(t *testing.T) {
	needsWire(t)
	if got := textOf(t, `{"text": 5, "content": "c"}`); got != "c" {
		t.Fatal(got)
	}
}

func TestOtherJSONIsPrettyPrinted(t *testing.T) {
	needsWire(t)
	for body, want := range map[string]string{
		`{"alert":"cpu","value":97}`: "{\n  \"alert\": \"cpu\",\n  \"value\": 97\n}",
		"[1,2]":                      "[\n  1,\n  2\n]",
		"42":                         "42",
	} {
		if got := textOf(t, body); got != want {
			t.Errorf("%s: got %q", body, got)
		}
	}
}

func TestPlainTextBody(t *testing.T) {
	needsWire(t)
	for _, body := range []string{"Disk on db-1 is 91 % full.", "  spaced  "} {
		if got := textOf(t, body); got != body {
			t.Errorf("got %q", got)
		}
	}
}

func TestBodyThatIsNotUTF8IsRefused(t *testing.T) {
	needsWire(t)
	_, err := Parse([]byte{0xff, 0xfe, 0x00}, nil)
	invalid(t, err)
}

func TestEmptyTextIsRefused(t *testing.T) {
	needsWire(t)
	for _, body := range []string{"", `{"text": ""}`} {
		_, err := Parse([]byte(body), nil)
		invalid(t, err)
	}
}

func TestKeyFromJSONWinsOverQuery(t *testing.T) {
	needsWire(t)
	for _, c := range []struct {
		body  string
		query *string
		want  *string
	}{
		{`{"text": "x", "key": "a"}`, ptr("b"), ptr("a")},
		{`{"text": "x"}`, ptr("b"), ptr("b")},
		{"plain", ptr("q"), ptr("q")},
		{"plain", nil, nil},
	} {
		got, err := Parse([]byte(c.body), c.query)
		if err != nil {
			t.Fatal(err)
		}
		if (got.Key == nil) != (c.want == nil) || got.Key != nil && *got.Key != *c.want {
			t.Errorf("%s: got key %v", c.body, got.Key)
		}
	}
}

func TestKeyBounds(t *testing.T) {
	needsWire(t)
	for _, query := range []string{"", strings.Repeat("k", 201)} {
		_, err := Parse([]byte("x"), &query)
		invalid(t, err)
	}
	_, err := Parse([]byte(fmt.Sprintf(`{"text":"x","key":"%s"}`, strings.Repeat("k", 201))), nil)
	invalid(t, err)
}

func TestSecretsAreMasked(t *testing.T) {
	needsWire(t)
	if got := textOf(t, `{"text": "token ghp_AbCdEfGhIjKlMnOp0123 leaked"}`); got != "token [secret removed] leaked" {
		t.Fatal(got)
	}
}

func TestLongTextIsCutOnACharacterBoundary(t *testing.T) {
	needsWire(t)
	out := textOf(t, strings.Repeat("ö", 10_000))
	if len(out) > api.MaxTextBytes || !strings.HasSuffix(out, "… [cut]") {
		t.Fatal(len(out))
	}
	if strings.Trim(strings.TrimSuffix(out, "… [cut]"), "ö") != "" {
		t.Fatal("not only whole ö")
	}
}

func TestNulBecomesTheReplacementCharacter(t *testing.T) {
	needsWire(t)
	if got := textOf(t, "a\x00b"); got != "a�b" {
		t.Fatal(got)
	}
	if got := textOf(t, `{"text": "a\u0000b"}`); got != "a�b" {
		t.Fatal(got)
	}
	// A NUL in the key is refused: the key is not text to keep, it is a name to match.
	_, err := Parse([]byte(`{"text": "x", "key": "a\u0000"}`), nil)
	invalid(t, err)
}

// incoming.rs tests::debug_hides_the_text, for every way Go may print an Incoming.
func TestPrintingHidesTheText(t *testing.T) {
	got := Incoming{Text: "very private words", Key: ptr("alarm-1")}
	var logged strings.Builder
	slog.New(slog.NewJSONHandler(&logged, nil)).Info("x", "incoming", got)
	for _, shown := range []string{fmt.Sprint(got), fmt.Sprintf("%+v", got), fmt.Sprintf("%#v", got), logged.String()} {
		if strings.Contains(shown, "private") || !strings.Contains(shown, "Incoming(18 bytes)") {
			t.Errorf("%s", shown)
		}
	}
}

// Every answer the Rust build gave for the oracle's hook bodies (testdata/rust_golden.jsonl,
// written by internal/rules/testdata/leaves-oracle): which bodies count as JSON, the
// pretty-printed text, the masking and the key, and each refusal to the word.
func TestRustGolden(t *testing.T) {
	needsWire(t)
	for _, c := range readGolden(t) {
		if c.Fn != "incoming.parse" {
			t.Fatalf("no case %s", c.Fn)
		}
		got, err := Parse(bodyArg(c, 0), c.optStr(1))
		if err != nil {
			c.same(answer[any](nil, err))
			continue
		}
		c.same(answer(map[string]any{"text": got.Text, "key": got.Key}, nil))
	}
}

// bodyArg reads a body: a string, or {"hex": ...} for bytes that are not UTF-8.
func bodyArg(c goldenCase, i int) []byte {
	var arg any
	c.arg(i, &arg)
	switch v := arg.(type) {
	case string:
		return []byte(v)
	case map[string]any:
		if body, err := hex.DecodeString(v["hex"].(string)); err == nil {
			return body
		}
	}
	c.t.Fatalf("a body: %s", c.Args[i])
	return nil
}
