package secrets

import (
	"fmt"
	"log/slog"
	"strings"
	"testing"

	"github.com/srcfl/myllra/internal/testkit/golden"
)

const tail = "AbCdEfGhIjKlMnOp0123"

func shape(text string) string {
	s, _ := FirstShape(text)
	return s
}

// secrets.rs tests::each_prefix_is_found
func TestEachPrefixIsFound(t *testing.T) {
	for _, prefix := range prefixes {
		if got := shape("here: " + prefix + tail + " done"); got != prefix {
			t.Errorf("%s: got %q", prefix, got)
		}
	}
}

func TestAPrefixAloneOrWithAShortTailPasses(t *testing.T) {
	for _, text := range []string{"keys start with myllra_sk_ and then 43 chars", "ghp_short", "ghp_" + strings.Repeat("a", 15)} {
		if _, found := FirstShape(text); found {
			t.Errorf("%q", text)
		}
	}
	if _, found := FirstShape("ghp_" + strings.Repeat("a", 16)); !found {
		t.Fatal("16 is enough")
	}
}

func TestAPrefixInsideAWordPasses(t *testing.T) {
	for _, text := range []string{"task-ant-" + tail, "xghp_" + tail} {
		if _, found := FirstShape(text); found {
			t.Errorf("%q", text)
		}
	}
	for _, text := range []string{"KEY=myllra_sk_" + tail, "KEY=myller_sk_" + tail, `"ghp_` + tail + `"`} {
		if _, found := FirstShape(text); !found {
			t.Errorf("%q", text)
		}
	}
}

func TestRealLookingKeys(t *testing.T) {
	for _, text := range []string{
		"sk-ant-api03-abcdefghijklmnopqrstuvwxyz0123456789",
		"token github_pat_11ABCDEFG0123456789_abcdefghijklmnop",
		"xoxb-1234567890-1234567890123-AbCdEfGhIjKl",
		"xoxp-1234567890-1234567890123",
	} {
		if _, found := FirstShape(text); !found {
			t.Errorf("%q", text)
		}
	}
}

func TestAWSAccessKeyID(t *testing.T) {
	if got := shape("id AKIAIOSFODNN7EXAMPLE here"); got != "AWS access key id (AKIA...)" {
		t.Fatal(got)
	}
	for _, text := range []string{"AKIA short", "AKIAiosfodnn7example", "XAKIAIOSFODNN7EXAMPLE"} {
		if _, found := FirstShape(text); found {
			t.Errorf("%q", text)
		}
	}
}

func TestPEMPrivateKeyHeaders(t *testing.T) {
	for _, label := range []string{"PRIVATE KEY", "RSA PRIVATE KEY", "OPENSSH PRIVATE KEY", "EC PRIVATE KEY", "ENCRYPTED PRIVATE KEY"} {
		text := fmt.Sprintf("-----BEGIN %s-----\nMIIabc\n-----END %s-----", label, label)
		if got := shape(text); got != "PEM private key" {
			t.Errorf("%s: %q", label, got)
		}
	}
	for _, text := range []string{"-----BEGIN CERTIFICATE-----\nMIIabc", "-----BEGIN PUBLIC KEY-----"} {
		if _, found := FirstShape(text); found {
			t.Errorf("%q", text)
		}
	}
}

func TestCleanTextPasses(t *testing.T) {
	for _, text := range []string{"Disk on db-1 is 91 % full. @fredrik", "postgres://myllra:***@db:5432/myllra", "postgres://myllra@db:5432/myllra", ""} {
		if _, found := FirstShape(text); found {
			t.Errorf("%q", text)
		}
	}
}

func TestModernAICloudAndDBSecretsAreFound(t *testing.T) {
	for text, want := range map[string]string{
		"key AIzaSyA1234567890_abcdefghijklmnopqrstu here":              "Google API key (AIza...)",
		"sts ASIAIOSFODNN7EXAMPLE":                                      "AWS STS access key id (ASIA...)",
		"xai-1234567890abcdefghij":                                      "xai-",
		"sk_live_51AbCdEfGhIjKlMnOpQr":                                  "sk_live_",
		"DATABASE_URL=postgres://user:supersecret@db.internal:5432/app": "database URL with password",
	} {
		if got := shape(text); got != want {
			t.Errorf("%q: got %q, want %q", text, got, want)
		}
	}
	if got := MaskText("connect redis://default:topsecret123@redis:6379/0 now"); got != "connect [secret removed] now" {
		t.Fatal(got)
	}
}

func TestMaskReplacesOnlyTheSecret(t *testing.T) {
	if got := MaskText("before ghp_" + tail + " after"); got != "before [secret removed] after" {
		t.Fatal(got)
	}
}

func TestMaskReplacesEverySecret(t *testing.T) {
	if got := MaskText("a myllra_in_" + tail + " b AKIAIOSFODNN7EXAMPLE c"); got != "a [secret removed] b [secret removed] c" {
		t.Fatal(got)
	}
}

func TestMaskTakesTheWholePEMBlock(t *testing.T) {
	text := "x\n-----BEGIN RSA PRIVATE KEY-----\nMIIabc\ndef\n-----END RSA PRIVATE KEY-----\ny"
	if got := MaskText(text); got != "x\n[secret removed]\ny" {
		t.Fatal(got)
	}
}

func TestMaskTakesAPEMBlockWithoutFooterToTheEnd(t *testing.T) {
	if got := MaskText("x\n-----BEGIN PRIVATE KEY-----\nMIIabc\ndef"); got != "x\n[secret removed]" {
		t.Fatal(got)
	}
}

func TestMaskLeavesCleanTextAlone(t *testing.T) {
	if got := MaskText("nothing here ünïcode"); got != "nothing here ünïcode" {
		t.Fatal(got)
	}
}

// secrets.rs tests::debug_shows_the_shape_only, for every way Go may print a Found.
func TestPrintingShowsTheShapeOnly(t *testing.T) {
	found := Find("ghp_" + tail)
	var logged strings.Builder
	noTime := &slog.HandlerOptions{ReplaceAttr: func(_ []string, a slog.Attr) slog.Attr {
		if a.Key == slog.TimeKey {
			return slog.Attr{}
		}
		return a
	}}
	slog.New(slog.NewJSONHandler(&logged, noTime)).Info("x", "found", found[0])
	slog.New(slog.NewTextHandler(&logged, noTime)).Info("x", "found", found[0])
	for _, shown := range []string{fmt.Sprint(found), fmt.Sprintf("%+v", found), fmt.Sprintf("%#v", found), logged.String()} {
		// The range is 0 to 24.
		if strings.Contains(shown, tail) || strings.Contains(shown, "End") || strings.Contains(shown, "24") {
			t.Errorf("shows more than the shape: %s", shown)
		}
		if !strings.Contains(shown, "Found(ghp_)") {
			t.Errorf("does not show the shape: %s", shown)
		}
	}
}

// Every answer the Rust build gave for the oracle's cases (testdata/rust_golden.jsonl, written by
// the leaves oracle; see internal/testkit/golden): the same secrets at the same byte ranges, and
// the same masked text.
func TestRustGolden(t *testing.T) {
	for _, c := range golden.Read(t) {
		switch c.Fn {
		case "secrets.find":
			found := [][]any{}
			for _, f := range Find(c.Str(0)) {
				found = append(found, []any{f.Start, f.End, f.Shape})
			}
			c.Same(found)
		case "secrets.mask":
			c.Same(MaskText(c.Str(0)))
		default:
			t.Fatalf("no case %s", c.Fn)
		}
	}
}
