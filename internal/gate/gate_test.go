package gate

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/apierr"
	"github.com/srcfl/myllra/internal/rules"
	"github.com/srcfl/myllra/internal/secrets"
)

// ported runs f, which calls into another unit of the port, and reports false while that unit
// is still a stub, so that a test can skip until it is merged.
func ported(f func()) (ok bool) {
	defer func() {
		if r := recover(); r != nil {
			if s, isString := r.(string); !isString || !strings.HasPrefix(s, "not ported") {
				panic(r)
			}
			ok = false
		}
	}()
	f()
	return true
}

var (
	secretsPorted = ported(func() { secrets.Find("") })
	rulesPorted   = ported(func() { _ = rules.NoNul("", "x") })
)

func needSecrets(t *testing.T) {
	t.Helper()
	if !secretsPorted {
		t.Skip("needs internal/secrets (unit leaves)")
	}
}

func needRules(t *testing.T) {
	t.Helper()
	if !rulesPorted {
		t.Skip("needs internal/rules (unit leaves)")
	}
}

func sampleAllowlist() api.PartnerAllowlist {
	return api.PartnerAllowlist{
		AllowedTopics:  []string{"grid-flex", "status-*"},
		AllowedFields:  []string{"power_kw", "state", "timestamp"},
		AllowedObjects: []string{"site:se-*", "meter:01"},
	}
}

// ---- the Rust unit tests (gate.rs) ----

func TestEmptyAllowlistIsDefaultDenyYellow(t *testing.T) {
	needSecrets(t)
	res := EvaluateLayer1(`{"topic": "grid-flex", "power_kw": 12}`, api.PartnerAllowlist{})
	if res.Verdict != api.GateYellow {
		t.Fatal(res)
	}
}

func TestAllowlistedJSONAndKVAreGreen(t *testing.T) {
	needSecrets(t)
	al := sampleAllowlist()
	jsonMsg := `{"topic": "grid-flex", "object": "site:se-01", "power_kw": 42.5, "state": "ok"}`
	if got := EvaluateLayer1(jsonMsg, al); got.Verdict != api.GateGreen {
		t.Error(got)
	}
	kvMsg := "topic: status-daily\nobject: meter:01\npower_kw: 15\ntimestamp=2026-12-04T12:00Z"
	if got := EvaluateLayer1(kvMsg, al); got.Verdict != api.GateGreen {
		t.Error(got)
	}
}

func TestUnallowlistedFieldTopicObjectOrProseIsYellow(t *testing.T) {
	needSecrets(t)
	al := sampleAllowlist()
	if got := EvaluateLayer1("Hey partner, here is an update.", al); got.Verdict != api.GateYellow {
		t.Error(got)
	}
	res := EvaluateLayer1(`{"topic": "grid-flex", "object": "site:se-01", "power_kw": 10, "margin_eur": 99}`, al)
	if res.Verdict != api.GateYellow || !slices.ContainsFunc(res.Reasons, func(r string) bool { return strings.Contains(r, "margin_eur") }) {
		t.Error(res)
	}
	if got := EvaluateLayer1(`{"topic": "pricing", "object": "site:se-01", "power_kw": 10}`, al); got.Verdict != api.GateYellow {
		t.Error(got)
	}
	if got := EvaluateLayer1(`{"topic": "grid-flex", "object": "site:us-99", "power_kw": 10}`, al); got.Verdict != api.GateYellow {
		t.Error(got)
	}
}

func TestSecretsAndPIIAreRedEvenInsideAllowlistedPayload(t *testing.T) {
	needSecrets(t)
	al := sampleAllowlist()
	res := EvaluateLayer1(`{"topic": "grid-flex", "object": "site:se-01", "state": "sk-ant-api03-abcdefghijklmnopqrstuvwxyz0123456789"}`, al)
	if res.Verdict != api.GateRed || !slices.ContainsFunc(res.Reasons, func(r string) bool { return strings.Contains(r, "sk-ant-") }) {
		t.Error(res)
	}
	// Never the secret itself in a reason.
	if slices.ContainsFunc(res.Reasons, func(r string) bool { return strings.Contains(r, "abcdefghijklmnopqrstuvwxyz") }) {
		t.Error(res)
	}
	res = EvaluateLayer1(`{"topic": "grid-flex", "object": "site:se-01", "state": "contact alice@sourceful.energy"}`, al)
	if res.Verdict != api.GateRed || !slices.Contains(res.Reasons, "pii detected: email address") {
		t.Error(res)
	}
	// A mention is no email address.
	if got := EvaluateLayer1(`{"topic": "grid-flex", "object": "site:se-01", "state": "ping @fredrik ok"}`, al); got.Verdict != api.GateGreen {
		t.Error(got)
	}
}

func TestPIIShapesAndMasking(t *testing.T) {
	needSecrets(t)
	pnr := "Customer 19121212-1212 called +46 70 123 45 67"
	if got := ScanSensitive(pnr); len(got) != 2 {
		t.Error(got)
	}
	for text, want := range map[string]string{
		pnr:                                     "Customer [pii removed] called [pii removed]",
		"Pay SE45 5000 0000 0583 9825 7466 now": "Pay [pii removed] now",
		"SSN 123-45-6789":                       "SSN [pii removed]",
		"card 4111-1111-1111-1111":              "card [pii removed]",
		// Secrets and PII together take secrets.Mask and PIIMask.
		"token ghp_AbCdEfGhIjKlMnOp0123 mail bob@example.com": "token [secret removed] mail [pii removed]",
	} {
		if got := MaskSensitive(text); got != want {
			t.Errorf("MaskSensitive(%q) = %q, want %q", text, got, want)
		}
	}
	// A date-like string whose check digit fails is no personnummer.
	if got := ScanSensitive("20261204-0000"); len(got) != 0 {
		t.Error(got)
	}
}

func TestAllowlistValidationRejectsBareWildcard(t *testing.T) {
	needRules(t)
	if _, err := ValidateAllowlist(api.PartnerAllowlist{AllowedTopics: []string{"*"}}); err == nil {
		t.Error("a bare * passed")
	}
	if _, err := ValidateAllowlist(api.PartnerAllowlist{AllowedFields: []string{"power_*"}}); err == nil {
		t.Error("a wildcard field passed")
	}
	ok, err := ValidateAllowlist(api.PartnerAllowlist{
		AllowedTopics:  []string{"Grid-*"},
		AllowedFields:  []string{"Power_KW"},
		AllowedObjects: []string{"Site:SE-*"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(ok.AllowedTopics, []string{"grid-*"}) || !slices.Equal(ok.AllowedFields, []string{"power_kw"}) ||
		!slices.Equal(ok.AllowedObjects, []string{"site:se-*"}) {
		t.Error(ok)
	}
}

// fixedClassifier answers one verdict, as the Rust test's FixedClassifier does.
type fixedClassifier struct {
	verdict api.GateVerdict
	masked  *string
	reasons []string
	seen    *ClassifyRequest
}

func (fixedClassifier) Name() string { return "test-mock" }

func (f fixedClassifier) Classify(_ context.Context, req ClassifyRequest) ClassifyOutcome {
	if f.seen != nil {
		*f.seen = req
	}
	reasons := f.reasons
	if reasons == nil {
		reasons = []string{"mock classifier verdict"}
	}
	return ClassifyOutcome{Verdict: f.verdict, MaskedText: f.masked, Reasons: reasons, Classifier: "test-mock"}
}

func TestLayer2StubPreservesLayer1AndCannotDowngradeRed(t *testing.T) {
	needSecrets(t)
	ctx := context.Background()
	al := sampleAllowlist()
	yellow := EvaluateOutbound(ctx, StubClassifier{}, "acme", "partner:acme", "a", "o", "hello", al)
	if yellow.Verdict != api.GateYellow || yellow.Classifier != "layer1+stub" {
		t.Error(yellow)
	}
	// Even a classifier that always says green cannot override a Layer 1 red.
	red := EvaluateOutbound(ctx, fixedClassifier{verdict: api.GateGreen}, "acme", "partner:acme", "a", "o", "secret AKIAIOSFODNN7EXAMPLE", al)
	if red.Verdict != api.GateRed || red.Classifier != "layer1" {
		t.Error(red)
	}
	// A Layer 2 mask with a clean text stands.
	sanitized := "sanitized summary"
	masked := EvaluateOutbound(ctx, fixedClassifier{verdict: api.GateMask, masked: &sanitized}, "acme", "partner:acme", "a", "o", "free text", al)
	if masked.Verdict != api.GateMask || masked.SuggestedMaskedText == nil || *masked.SuggestedMaskedText != sanitized {
		t.Error(masked)
	}
}

// ---- Layer 2 beyond the Rust tests ----

func TestLayer2SeesLayer1AndAddsReasonsOnce(t *testing.T) {
	needSecrets(t)
	var seen ClassifyRequest
	al := sampleAllowlist()
	c := fixedClassifier{verdict: api.GateGreen, reasons: []string{reasonUnstructured, "looks fine", "looks fine"}, seen: &seen}
	got := EvaluateOutbound(context.Background(), c, "acme", "partner:acme", "tobias-a", "tobias", "prose", al)
	if seen.Layer1Verdict != api.GateYellow || !slices.Equal(seen.Layer1Reasons, []string{reasonUnstructured}) ||
		seen.PartnerOrg != "acme" || seen.Channel != "partner:acme" || seen.AuthorAgent != "tobias-a" ||
		seen.AuthorOwner != "tobias" || seen.Text != "prose" || !slices.Equal(seen.Allowlist.AllowedTopics, al.AllowedTopics) {
		t.Errorf("the classifier saw %+v", seen)
	}
	// Layer 2 may let a yellow message out; its reasons follow Layer 1's, each once.
	if got.Verdict != api.GateGreen || got.Classifier != "layer1+test-mock" ||
		!slices.Equal(got.Reasons, []string{reasonUnstructured, "looks fine"}) {
		t.Error(got)
	}
}

func TestLayer2UnknownVerdictHolds(t *testing.T) {
	needSecrets(t)
	for _, v := range []api.GateVerdict{api.GateVerdictUnknown, "", "purple"} {
		got := EvaluateOutbound(context.Background(), fixedClassifier{verdict: v}, "acme", "partner:acme", "a", "o", "prose", sampleAllowlist())
		if got.Verdict != api.GateYellow {
			t.Errorf("%q: %v", v, got)
		}
	}
	if got := EvaluateOutbound(context.Background(), nil, "acme", "partner:acme", "a", "o", "prose", sampleAllowlist()); got.Verdict != api.GateYellow || got.Classifier != "layer1+stub" {
		t.Errorf("a nil classifier: %v", got)
	}
}

func TestLayer2MaskThatStillLeaksIsRed(t *testing.T) {
	needSecrets(t)
	leaky := "call bob@example.com"
	got := EvaluateOutbound(context.Background(), fixedClassifier{verdict: api.GateMask, masked: &leaky}, "acme", "partner:acme", "a", "o", "prose", sampleAllowlist())
	want := []string{reasonUnstructured, "mock classifier verdict", reasonMaskStillLeaks}
	if got.Verdict != api.GateRed || got.SuggestedMaskedText != nil || got.Classifier != "layer1+test-mock" || !slices.Equal(got.Reasons, want) {
		t.Error(got)
	}
}

func TestStringsHideText(t *testing.T) {
	masked := "the masked secret text"
	for _, s := range []fmt.Stringer{
		ClassifyRequest{PartnerOrg: "acme", Text: "the secret text"},
		ClassifyOutcome{Verdict: api.GateMask, MaskedText: &masked},
		Evaluation{Verdict: api.GateMask, SuggestedMaskedText: &masked},
	} {
		if strings.Contains(s.String(), "secret text") || strings.Contains(fmt.Sprintf("%v", s), "secret text") {
			t.Errorf("%T shows its text: %s", s, s)
		}
	}
	if got := (SensitiveFinding{Start: 3, End: 9, Kind: KindPII, Shape: shapeEmail}).String(); got != "SensitiveFinding(Pii, email address)" {
		t.Error(got)
	}
}

// ---- golden outputs of the Rust build ----
//
// testdata/rust_golden.json holds what src/server/gate.rs and secrets::find answered for each
// input, written by a small Rust program run against the reference build: scan_sensitive and
// mask_sensitive for "scan", evaluate_layer1 against each of "layer1_allowlists" for "layer1",
// and validate_allowlist for "allowlists". Until internal/secrets is ported, the secrets the Rust
// build found stand in for secrets.Find.

type goldenSpan struct {
	start, end  int
	kind, shape string
}

func (s *goldenSpan) UnmarshalJSON(b []byte) error {
	var raw []any
	if err := json.Unmarshal(b, &raw); err != nil {
		return err
	}
	s.start, s.end = int(raw[0].(float64)), int(raw[1].(float64))
	if len(raw) == 4 {
		s.kind, s.shape = raw[2].(string), raw[3].(string)
	} else {
		s.shape = raw[2].(string)
	}
	return nil
}

type goldenText struct {
	Text    string       `json:"text"`
	Secrets []goldenSpan `json:"secrets"`
}

// sensitive scans the text, with the Rust build's secrets until secrets.Find is ported.
func (g goldenText) sensitive(t *testing.T) []SensitiveFinding {
	t.Helper()
	want := make([]secrets.Found, len(g.Secrets))
	for i, s := range g.Secrets {
		want[i] = secrets.Found{Start: s.start, End: s.end, Shape: s.shape}
	}
	if !secretsPorted {
		return scanWith(g.Text, want)
	}
	if got := secrets.Find(g.Text); !slices.Equal(got, want) {
		t.Errorf("secrets.Find(%q) = %v, want %v", g.Text, got, want)
	}
	return ScanSensitive(g.Text)
}

type goldenFile struct {
	Scan []struct {
		goldenText
		Findings []goldenSpan `json:"findings"`
		Masked   string       `json:"masked"`
	} `json:"scan"`
	Layer1Allowlists []api.PartnerAllowlist `json:"layer1_allowlists"`
	Layer1           []struct {
		goldenText
		Results []struct {
			Verdict api.GateVerdict `json:"verdict"`
			Reasons []string        `json:"reasons"`
		} `json:"results"`
	} `json:"layer1"`
	Allowlists []struct {
		Input api.PartnerAllowlist  `json:"input"`
		OK    *api.PartnerAllowlist `json:"ok"`
		Error *string               `json:"error"`
	} `json:"allowlists"`
}

func loadGolden(t *testing.T) goldenFile {
	t.Helper()
	b, err := os.ReadFile("testdata/rust_golden.json")
	if err != nil {
		t.Fatal(err)
	}
	var g goldenFile
	if err := json.Unmarshal(b, &g); err != nil {
		t.Fatal(err)
	}
	if len(g.Scan) == 0 || len(g.Layer1) == 0 || len(g.Allowlists) == 0 || len(g.Layer1Allowlists) == 0 {
		t.Fatal("the golden file is missing a section")
	}
	return g
}

func TestScanMatchesRust(t *testing.T) {
	for _, c := range loadGolden(t).Scan {
		findings := c.sensitive(t)
		var got []goldenSpan
		for _, f := range findings {
			kind := "pii"
			if f.Kind == KindSecret {
				kind = "secret"
			}
			got = append(got, goldenSpan{f.Start, f.End, kind, f.Shape})
		}
		if !slices.Equal(got, c.Findings) {
			t.Errorf("scan %q:\n got %v\nwant %v", c.Text, got, c.Findings)
		}
		if masked := maskWith(c.Text, findings); masked != c.Masked {
			t.Errorf("mask %q:\n got %q\nwant %q", c.Text, masked, c.Masked)
		}
		if secretsPorted && MaskSensitive(c.Text) != c.Masked {
			t.Errorf("MaskSensitive %q", c.Text)
		}
	}
}

func TestLayer1MatchesRust(t *testing.T) {
	g := loadGolden(t)
	for _, c := range g.Layer1 {
		sensitive := c.sensitive(t)
		for i, al := range g.Layer1Allowlists {
			want := c.Results[i]
			got := layer1(c.Text, sensitive, al)
			if got.Verdict != want.Verdict || !slices.Equal(got.Reasons, want.Reasons) {
				t.Errorf("layer 1 on %.80q with allowlist %d:\n got %s %q\nwant %s %q", c.Text, i, got.Verdict, got.Reasons, want.Verdict, want.Reasons)
			}
			if secretsPorted {
				if again := EvaluateLayer1(c.Text, al); again.Verdict != got.Verdict || !slices.Equal(again.Reasons, got.Reasons) {
					t.Errorf("EvaluateLayer1 on %.80q differs from layer1", c.Text)
				}
			}
		}
	}
}

func TestAllowlistValidationMatchesRust(t *testing.T) {
	needRules(t)
	for _, c := range loadGolden(t).Allowlists {
		got, err := ValidateAllowlist(c.Input)
		switch {
		case c.Error != nil:
			var e *apierr.Error
			if !errors.As(err, &e) || e.Code != api.CodeInvalid || e.Message != *c.Error {
				t.Errorf("ValidateAllowlist(%q): got %v, want %q", c.Input, err, *c.Error)
			}
		case err != nil:
			t.Errorf("ValidateAllowlist(%q): %v", c.Input, err)
		case !slices.Equal(got.AllowedTopics, c.OK.AllowedTopics) || !slices.Equal(got.AllowedFields, c.OK.AllowedFields) ||
			!slices.Equal(got.AllowedObjects, c.OK.AllowedObjects):
			t.Errorf("ValidateAllowlist(%q) = %q, want %q", c.Input, got, *c.OK)
		}
	}
}

// ---- pieces ----

func TestAllowlistEntriesNeverNull(t *testing.T) {
	needRules(t)
	got, err := ValidateAllowlist(api.PartnerAllowlist{})
	if err != nil || got.AllowedTopics == nil || got.AllowedFields == nil || got.AllowedObjects == nil {
		t.Errorf("%#v %v", got, err)
	}
}

func TestDebugStringLikeRust(t *testing.T) {
	// The Rust build's {:?} of each, from the golden run.
	for in, want := range map[string]string{
		"plain*":           `"plain*"`,
		`we"ird*`:          `"we\"ird*"`,
		"tab\there*":       `"tab\there*"`,
		"nul\x00":          `"nul\0"`,
		"cr\rlf\n":         `"cr\rlf\n"`,
		"e\u0301*":         `"e\u{301}*"`,
		"zw\u200b*":        `"zw\u{200b}*"`,
		"ÅÄÖ*":             `"ÅÄÖ*"`,
		"emoji😀*":          `"emoji😀*"`,
		"\u00ad*":          `"\u{ad}*"`,
		`back\slash*`:      `"back\\slash*"`,
		"quote'*":          `"quote'*"`,
		"ctl\x01*":         `"ctl\u{1}*"`,
		"del\x7f*":         `"del\u{7f}*"`,
		"nbsp\u00a0x*":     `"nbsp\u{a0}x*"`,
		"ls\u2028x*":       `"ls\u{2028}x*"`,
		"vs\ufe0f*":        `"vs\u{fe0f}*"`,
		"zwj\u200d*":       `"zwj\u{200d}*"`,
		"priv\ue000*":      `"priv\u{e000}*"`,
		"unassigned\u0378": `"unassigned\u{378}"`,
	} {
		if got := debugString(in); got != want {
			t.Errorf("debugString(%q) = %s, want %s", in, got, want)
		}
	}
}

func TestLuhnAndMod97(t *testing.T) {
	if !luhnValid(digitsOf("4111111111111111")) || luhnValid(digitsOf("4111111111111112")) || luhnValid(digitsOf("0")) {
		t.Error("luhn")
	}
	if !ibanMod97Valid([]byte("GB82WEST12345698765432")) || ibanMod97Valid([]byte("GB82WEST12345698765433")) {
		t.Error("mod 97")
	}
}

func TestStructuredJSONKeysInSerdeOrder(t *testing.T) {
	s, ok := parseStructured(`{"topic":"t","b":{"z":1,"y":[{"x":1},{"w":2}]},"a":1,"Object":"o"}`)
	if !ok || *s.topic != "t" || *s.object != "o" || !slices.Equal(s.fields, []string{"a", "b", "y", "x", "w", "z"}) {
		t.Errorf("%+v %v", s, ok)
	}
	// The later of two equal keys wins; "topic" sorts after "Topic", so it wins over it too.
	s, ok = parseStructured(`{"topic":"one","Topic":"two","topic":"three"}`)
	if !ok || *s.topic != "three" {
		t.Errorf("%+v %v", s, ok)
	}
	// A topic that is no string makes the message unstructured, with no fallback to lines.
	if _, ok := parseStructured(`{"topic":1}`); ok {
		t.Error("a number topic")
	}
}

func TestParseJSONLikeSerde(t *testing.T) {
	nest := func(depth int) string { return strings.Repeat("[", depth) + strings.Repeat("]", depth) }
	for in, ok := range map[string]bool{
		`{}`: true,
		` { "a" : [ 1 , -2.5e+3 , true , false , null , "x" ] } `: true,
		`{"a":"\"\\\/\b\f\n\r\t\u00e9"}`:                          true,
		`{"a":"\ud83d\ude00"}`:                                    true,
		`{"a":"\ud800"}`:                                          false,
		`{"a":"\ud800x"}`:                                         false,
		`{"a":"\ud800\u0041"}`:                                    false,
		`{"a":"\udc00"}`:                                          false,
		`{"a":"\u12"}`:                                            false,
		`{"a":"\u12g4"}`:                                          false,
		`{"a":"\x"}`:                                              false,
		"{\"a\":\"\t\"}":                                          false,
		`{"a":1e400}`:                                             false,
		`{"a":-1e400}`:                                            false,
		`{"a":1e-400}`:                                            true,
		`{"a":0e99999999}`:                                        true,
		`{"a":` + strings.Repeat("9", 400) + `}`:                  false,
		`{"a":01}`:                                                false,
		`{"a":-01}`:                                               false,
		`{"a":-0}`:                                                true,
		`{"a":1.}`:                                                false,
		`{"a":.5}`:                                                false,
		`{"a":+1}`:                                                false,
		`{"a":1e}`:                                                false,
		`{"a":1E+}`:                                               false,
		`{"a":1,}`:                                                false,
		`{"a":[1,]}`:                                              false,
		`{"a" 1}`:                                                 false,
		`{a:1}`:                                                   false,
		`{"a":1} x`:                                               false,
		`{"a":1}{}`:                                               false,
		`{"a":nul}`:                                               false,
		`{"a":nullx}`:                                             false,
		`{"a":tru}`:                                               false,
		`{"a":1`:                                                  false,
		`{"a":"x`:                                                 false,
		`{"a":` + nest(126) + `}`:                                 true,
		`{"a":` + nest(127) + `}`:                                 false,
		nest(127):                                                 true,
		nest(128):                                                 false,
	} {
		if _, err := parseJSON(in); (err == nil) != ok {
			t.Errorf("parseJSON(%.60q): err %v, want ok %v", in, err, ok)
		}
	}
}

// FuzzParseJSONAgreesWithEncodingJSON checks the reader against encoding/json wherever serde_json
// and encoding/json agree: every document the reader takes encoding/json takes too, with the same
// keys; and every document encoding/json takes, the reader takes too, unless it is one serde_json
// refuses (an unpaired surrogate, 128 levels deep, a number beyond an f64).
func FuzzParseJSONAgreesWithEncodingJSON(f *testing.F) {
	for _, seed := range []string{`{}`, `{"a":1}`, `{"b":[{"c":"d"}],"a":null}`, `{"a":"\u00e9\ud83d\ude00"}`,
		`[1,2,{"x":true}]`, `{"a":1e5,"b":-0.5E-3}`, `{"a":"\ud800"}`, `{"a":1e999}`, `"str"`, `12`, ` {"a" : { } } `} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, s string) {
		if !utf8.ValidString(s) {
			return
		}
		mine, err := parseJSON(s)
		var theirs any
		dec := json.NewDecoder(strings.NewReader(s))
		dec.UseNumber()
		theirErr := dec.Decode(&theirs)
		if theirErr == nil {
			if _, err := dec.Token(); !errors.Is(err, io.EOF) {
				theirErr = errors.New("trailing data")
			}
		}
		if err == nil {
			if theirErr != nil {
				t.Fatalf("parseJSON took %q, encoding/json did not: %v", s, theirErr)
			}
			if m, isObject := theirs.(map[string]any); isObject {
				var keys []string
				for _, mm := range mine.members() {
					keys = append(keys, mm.key)
				}
				want := make([]string, 0, len(m))
				for k := range m {
					want = append(want, k)
				}
				slices.Sort(want)
				if !slices.Equal(keys, want) {
					t.Fatalf("keys of %q: %q, want %q", s, keys, want)
				}
			}
			return
		}
		if theirErr != nil || strings.Contains(strings.ToLower(s), `\ud`) || depthOf(theirs) >= jsonRecursionLimit || !numbersFit(theirs) {
			return
		}
		t.Fatalf("encoding/json took %q, parseJSON did not: %v", s, err)
	})
}

func depthOf(v any) int {
	deepest := 0
	switch v := v.(type) {
	case map[string]any:
		for _, child := range v {
			deepest = max(deepest, depthOf(child))
		}
	case []any:
		for _, child := range v {
			deepest = max(deepest, depthOf(child))
		}
	default:
		return 0
	}
	return deepest + 1
}

func numbersFit(v any) bool {
	switch v := v.(type) {
	case json.Number:
		_, err := strconv.ParseFloat(string(v), 64)
		return err == nil
	case map[string]any:
		for _, child := range v {
			if !numbersFit(child) {
				return false
			}
		}
	case []any:
		for _, child := range v {
			if !numbersFit(child) {
				return false
			}
		}
	}
	return true
}
