package jsonx

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"
	"unicode"
)

// The types below mirror the Rust types of the serde oracle (testdata/serde-oracle), field for
// field, so that both sides read the same input into the same shape.

type Inner struct {
	B string `json:"b"`
	A int64  `json:"a"`
}

type Sample struct {
	Text    string            `json:"text"`
	ReplyTo *int64            `json:"reply_to,omitempty"`
	Ask     bool              `json:"ask" serde:"default"`
	Tags    []string          `json:"tags" serde:"default"`
	Inner   *Inner            `json:"inner,omitempty"`
	Counts  map[string]uint32 `json:"counts" serde:"default"`
	Flag    bool              `json:"flag" serde:"default"`
	At      *time.Time        `json:"at,omitempty"`
}

func (s *Sample) SetDefaults() { s.Flag = true }

type Numbers struct {
	I8  int8    `json:"i8" serde:"default"`
	I16 int16   `json:"i16" serde:"default"`
	I32 int32   `json:"i32" serde:"default"`
	I64 int64   `json:"i64" serde:"default"`
	U8  uint8   `json:"u8" serde:"default"`
	U16 uint16  `json:"u16" serde:"default"`
	U32 uint32  `json:"u32" serde:"default"`
	U64 uint64  `json:"u64" serde:"default"`
	F64 float64 `json:"f64" serde:"default"`
}

type Strict struct {
	Name string  `json:"name"`
	N    *uint32 `json:"n"`
}

type Lone struct{}

type Three struct {
	A *int64 `json:"a"`
	B *int64 `json:"b"`
	C *int64 `json:"c"`
}

type One struct {
	X int64 `json:"x"`
}

type Times struct {
	At time.Time `json:"at"`
}

type Page struct {
	Size *uint64    `json:"size,omitempty"`
	Page *uint32    `json:"page,omitempty"`
	Q    *string    `json:"q,omitempty"`
	On   *bool      `json:"on,omitempty"`
	N    *int8      `json:"n,omitempty"`
	F    *float64   `json:"f,omitempty"`
	At   *time.Time `json:"at,omitempty"`
}

type Route struct {
	To     string  `json:"to"`
	Intent *string `json:"intent,omitempty"`
}

type Plain struct {
	Name  string   `json:"name"`
	Count int32    `json:"count" serde:"default"`
	Flag  bool     `json:"flag" serde:"default"`
	Tags  []string `json:"tags" serde:"default"`
}

// Kind reads any name it does not know as unknown, as #[serde(other)] does.
type Kind string

func (k *Kind) UnmarshalText(b []byte) error {
	switch s := string(b); s {
	case "open", "closed":
		*k = Kind(s)
	default:
		*k = "unknown"
	}
	return nil
}

// Pick refuses a name it does not know, with serde's text.
type Pick string

func (p *Pick) UnmarshalText(b []byte) error {
	switch s := string(b); s {
	case "a", "b":
		*p = Pick(s)
		return nil
	default:
		return fmt.Errorf("unknown variant `%s`, expected `a` or `b`", s)
	}
}

type Tagged struct {
	Kind Kind  `json:"kind"`
	Pick *Pick `json:"pick,omitempty"`
}

// GoldenCase is one case of a serde oracle file: what went in, and what serde made of it (the
// value as serde_json writes it back, or the error's text).
type GoldenCase struct {
	Mode   string  `json:"mode"`
	Target string  `json:"target"`
	Input  *string `json:"input"`
	Hex    *string `json:"hex"`
	OK     *string `json:"ok"`
	Err    *string `json:"err"`
}

// Bytes is the input.
func (c GoldenCase) Bytes(t *testing.T) []byte {
	if c.Hex != nil {
		b, err := hex.DecodeString(*c.Hex)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	return []byte(*c.Input)
}

// Name names the case in a failure.
func (c GoldenCase) Name() string {
	in := ""
	if c.Input != nil {
		in = *c.Input
	} else {
		in = "hex:" + *c.Hex
	}
	if len(in) > 80 {
		in = in[:80] + "…"
	}
	return c.Mode + " " + c.Target + " " + in
}

// runGolden runs each case of an oracle file through DecodeStrict, DecodeValue or DecodeQuery
// with a fresh target from targets, and compares the outcome byte for byte.
func runGolden(t *testing.T, path string, targets map[string]func() (any, DecodeOptions)) {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var cases []GoldenCase
	if err := json.Unmarshal(raw, &cases); err != nil {
		t.Fatal(err)
	}
	for _, c := range cases {
		make, ok := targets[c.Target]
		if !ok {
			t.Errorf("%s: no Go target", c.Name())
			continue
		}
		target, opts := make()
		input := c.Bytes(t)
		var err error
		switch c.Mode {
		case "slice":
			err = DecodeStrict(input, target, opts)
		case "value":
			v, perr := Parse(input)
			if perr != nil {
				t.Fatalf("%s: %v", c.Name(), perr)
			}
			err = DecodeValue(v, target, opts)
		case "query":
			err = DecodeQuery(string(input), target)
		}
		switch {
		case c.Err != nil:
			if err == nil {
				t.Errorf("%s:\n got ok   %s\n want err %s", c.Name(), MustMarshal(target), *c.Err)
			} else if err.Error() != *c.Err {
				t.Errorf("%s:\n got  %s\n want %s", c.Name(), err, *c.Err)
			} else if _, ok := errors.AsType[*DecodeError](err); !ok {
				t.Errorf("%s: %T is not a *DecodeError", c.Name(), err)
			}
		case err != nil:
			t.Errorf("%s:\n got err %s\n want ok  %s", c.Name(), err, *c.OK)
		default:
			got, merr := Marshal(target)
			if merr != nil {
				t.Fatal(merr)
			}
			if string(got) != *c.OK {
				t.Errorf("%s:\n got  %s\n want %s", c.Name(), got, *c.OK)
			}
		}
	}
}

func target[T any](opts DecodeOptions) func() (any, DecodeOptions) {
	return func() (any, DecodeOptions) { return new(T), opts }
}

var goldenTargets = map[string]func() (any, DecodeOptions){
	"Sample":   target[Sample](DecodeOptions{}),
	"Inner":    target[Inner](DecodeOptions{}),
	"Numbers":  target[Numbers](DecodeOptions{}),
	"Strict":   target[Strict](DecodeOptions{DenyUnknown: true}),
	"Lone":     target[Lone](DecodeOptions{DenyUnknown: true}),
	"Three":    target[Three](DecodeOptions{DenyUnknown: true}),
	"One":      target[One](DecodeOptions{}),
	"Times":    target[Times](DecodeOptions{}),
	"Page":     target[Page](DecodeOptions{}),
	"Route":    target[Route](DecodeOptions{}),
	"Plain":    target[Plain](DecodeOptions{}),
	"Value":    target[Value](DecodeOptions{}),
	"VecI64":   target[[]int64](DecodeOptions{}),
	"OptI64":   target[*int64](DecodeOptions{}),
	"String":   target[string](DecodeOptions{}),
	"MapValue": target[map[string]Value](DecodeOptions{}),
	"Bool":     target[bool](DecodeOptions{}),
	"F64":      target[float64](DecodeOptions{}),
	"U8":       target[uint8](DecodeOptions{}),
	"Tagged":   target[Tagged](DecodeOptions{}),
}

// TestDecodeMatchesSerde holds jsonx's readers to what serde_json, serde_urlencoded and chrono
// made of the same inputs (testdata/serde_golden.json, written by testdata/serde-oracle).
func TestDecodeMatchesSerde(t *testing.T) {
	runGolden(t, "testdata/serde_golden.json", goldenTargets)
}

// extract.rs and the stub promise this text for a body with no text field.
func TestMissingFieldText(t *testing.T) {
	var s Sample
	err := DecodeStrict([]byte(`{}`), &s, DecodeOptions{})
	if err == nil || err.Error() != "missing field `text` at line 1 column 2" {
		t.Fatal(err)
	}
	de := err.(*DecodeError)
	if de.Syntax || de.Line != 1 || de.Column != 2 || de.Message != "missing field `text`" {
		t.Fatalf("%+v", de)
	}
	err = DecodeStrict([]byte(`{"text":"a"`), &s, DecodeOptions{})
	if de := err.(*DecodeError); !de.Syntax {
		t.Fatalf("%+v", de)
	}
}

func TestDefaultsAndZeroing(t *testing.T) {
	s := Sample{Text: "old", Tags: []string{"x"}}
	if err := DecodeStrict([]byte(`{"text":"new"}`), &s, DecodeOptions{}); err != nil {
		t.Fatal(err)
	}
	if s.Text != "new" || s.Tags != nil || !s.Flag {
		t.Fatalf("%+v", s)
	}
}

func TestDecodeNeedsAPointer(t *testing.T) {
	var s Sample
	if err := DecodeStrict([]byte(`{}`), s, DecodeOptions{}); err == nil || errors.As(err, new(*DecodeError)) {
		t.Fatal(err)
	}
	if err := DecodeQuery("", new(int)); err == nil {
		t.Fatal("a query needs a struct")
	}
}

func TestRustDebugString(t *testing.T) {
	for in, want := range map[string]string{
		"plain":        `"plain"`,
		"q\"b\\":       `"q\"b\\"`,
		"'":            `"'"`,
		"\x00\x07\x7f": `"\0\u{7}\u{7f}"`,
		"é":            `"é"`,
		"\u00a0":       `"\u{a0}"`,
		"\U0001F600":   `"` + "\U0001F600" + `"`,
	} {
		if got := RustDebugString(in); got != want {
			t.Errorf("%q: got %s want %s", in, got, want)
		}
	}
}

// TestRustDebugEscapesLikeRust195 checks every char against the runs Rust 1.95 (the project's
// toolchain) writes as \u{…} in a str's Debug, both inside a string and at its start
// (testdata/rust_debug_escapes.json, from the oracle's "escapes" mode, which decode_escapes.go is
// generated from).
func TestRustDebugEscapesLikeRust195(t *testing.T) {
	raw, err := os.ReadFile("testdata/rust_debug_escapes.json")
	if err != nil {
		t.Fatal(err)
	}
	var rows [][3]any // place, first char, last char
	if err := json.Unmarshal(raw, &rows); err != nil {
		t.Fatal(err)
	}
	for place, prefix := range map[string]string{"inside": "a", "start": ""} {
		want := map[rune]bool{}
		for _, r := range rows {
			if r[0] == place {
				for c := rune(r[1].(float64)); c <= rune(r[2].(float64)); c++ {
					want[c] = true
				}
			}
		}
		if len(want) == 0 {
			t.Fatalf("no runs for %s", place)
		}
		for c := rune(0); c <= unicode.MaxRune; c++ {
			if c >= 0xd800 && c <= 0xdfff {
				continue
			}
			if got := strings.Contains(RustDebugString(prefix+string(c)), `\u{`); got != want[c] {
				t.Errorf("%s U+%04X: Go escapes %v, Rust %v", place, c, got, want[c])
			}
		}
	}
}

func TestParseTimeKeepsTheInstant(t *testing.T) {
	got, err := ParseTime("2026-01-02T03:04:05.5+01:30")
	if err != nil {
		t.Fatal(err)
	}
	want := time.Date(2026, 1, 2, 1, 34, 5, 500_000_000, time.UTC)
	if !got.Equal(want) || got.Location() != time.UTC {
		t.Fatal(got)
	}
	leap, err := ParseTime("2016-12-31T23:59:60Z")
	if err != nil || !leap.Equal(time.Date(2017, 1, 1, 0, 0, 0, 0, time.UTC)) {
		t.Fatal(leap, err)
	}
}

func TestRustIntegers(t *testing.T) {
	for _, c := range []struct {
		in   string
		bits int
		want int64
		err  string
	}{
		{"+5", 64, 5, ""},
		{"-9223372036854775808", 64, -9223372036854775808, ""},
		{"-9223372036854775809", 64, 0, "number too small to fit in target type"},
		{"9223372036854775808", 64, 0, "number too large to fit in target type"},
		{"-128", 8, -128, ""},
		{"-129", 8, 0, "number too small to fit in target type"},
		{"99999999999999999999x", 64, 0, "number too large to fit in target type"},
		{"1x99999999999999999999", 64, 0, "invalid digit found in string"},
		{"", 64, 0, "cannot parse integer from empty string"},
		{"-", 64, 0, "invalid digit found in string"},
		{" 1", 64, 0, "invalid digit found in string"},
		{"١", 64, 0, "invalid digit found in string"},
	} {
		got, err := ParseRustInt(c.in, c.bits)
		if c.err != "" {
			if err == nil || err.Error() != c.err {
				t.Errorf("%q: %v, want %s", c.in, err, c.err)
			}
		} else if err != nil || got != c.want {
			t.Errorf("%q: %d %v", c.in, got, err)
		}
	}
	if _, err := ParseRustUint("-0", 64); err == nil || err.Error() != "invalid digit found in string" {
		t.Error(err)
	}
	if n, err := ParseRustUint("18446744073709551615", 64); err != nil || n != 1<<64-1 {
		t.Error(n, err)
	}
	if _, err := ParseRustUint("256", 8); err == nil || err.Error() != "number too large to fit in target type" {
		t.Error(err)
	}
}

func TestLossyUTF8(t *testing.T) {
	for in, want := range map[string]string{
		"a\xffb":           "a\uFFFDb",
		"\xe2\x82":         "\uFFFD",
		"\xe2\x82A":        "\uFFFDA",
		"\xf0\x9f\x98":     "\uFFFD",
		"\xed\xa0\x80":     "\uFFFD\uFFFD\uFFFD",
		"\xc0\xaf":         "\uFFFD\uFFFD",
		"\xf4\x90\x80":     "\uFFFD\uFFFD\uFFFD",
		"ok \u20ac":        "ok \u20ac",
		"\xe1\x80\xe1\x80": "\uFFFD\uFFFD",
	} {
		if got := LossyUTF8([]byte(in)); got != want {
			t.Errorf("%q: got %q want %q", in, got, want)
		}
	}
	if got := strings.Join(flatten(ParseForm("a=1&&b&c=%zz+%41&=x")), "|"); got != "a|1|b||c|%zz A||x" {
		t.Error(got)
	}
}

func flatten(pairs [][2]string) []string {
	var out []string
	for _, p := range pairs {
		out = append(out, p[0], p[1])
	}
	return out
}
