package tomlx

import (
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/srcfl/myllra/internal/rustcompat"
)

// strict mirrors a #[serde(deny_unknown_fields)] struct with every kind of field a config file
// has; testdata/strict.json holds what toml 0.8 and serde made of each document.
type strict struct {
	Agent   string           `toml:"agent"`
	Session string           `toml:"session" serde:"default"`
	Tries   uint32           `toml:"tries" serde:"default"`
	CI      *inner           `toml:"ci"`
	Agents  map[string]inner `toml:"agents" serde:"default"`
	List    []inner          `toml:"list" serde:"default"`
	Small   *int8            `toml:"small"`
	Ratio   *float64         `toml:"ratio"`
}

func (s *strict) SetDefaults()   { s.Session = "keeper" }
func (strict) SerdeName() string { return "Strict" }

type inner struct {
	Key string `toml:"key"`
	N   uint64 `toml:"n" serde:"default"`
}

func (inner) SerdeName() string { return "Inner" }

// debug writes s as Rust's #[derive(Debug)] did, to compare with the golden file.
func (s strict) debug() string {
	opt := func(set bool, v func() string) string {
		if !set {
			return "None"
		}
		return "Some(" + v() + ")"
	}
	in := func(i inner) string { return fmt.Sprintf("Inner { key: %s, n: %d }", rustcompat.Debug(i.Key), i.N) }
	var agents []string
	for _, k := range slices.Sorted(func(yield func(string) bool) {
		for k := range s.Agents {
			if !yield(k) {
				return
			}
		}
	}) {
		agents = append(agents, rustcompat.Debug(k)+": "+in(s.Agents[k]))
	}
	var list []string
	for _, i := range s.List {
		list = append(list, in(i))
	}
	return fmt.Sprintf("Strict { agent: %s, session: %s, tries: %d, ci: %s, agents: {%s}, list: [%s], small: %s, ratio: %s }",
		rustcompat.Debug(s.Agent), rustcompat.Debug(s.Session), s.Tries,
		opt(s.CI != nil, func() string { return in(*s.CI) }),
		strings.Join(agents, ", "), strings.Join(list, ", "),
		opt(s.Small != nil, func() string { return fmt.Sprint(*s.Small) }),
		opt(s.Ratio != nil, func() string { return formatFloat(*s.Ratio) }))
}

func TestStrictStructsReadAsSerdeReadThem(t *testing.T) {
	raw, err := os.ReadFile("testdata/strict.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases [][2]string
	if err := json.Unmarshal(raw, &cases); err != nil {
		t.Fatal(err)
	}
	if len(cases) < 25 {
		t.Fatal(len(cases))
	}
	for _, c := range cases {
		var got strict
		err := Decode(c[0], &got, Options{DenyUnknown: true})
		if want, isErr := strings.CutPrefix(c[1], "ERR "); isErr {
			if err == nil || err.Error() != want {
				t.Errorf("%q: %v, want %q", c[0], err, want)
			}
			continue
		}
		if err != nil {
			t.Errorf("%q: %v", c[0], err)
			continue
		}
		if got := "OK " + got.debug(); got != c[1] {
			t.Errorf("%q:\n got %s\nwant %s", c[0], got, c[1])
		}
	}
}

type kind string

func (kind) Variants() []string { return []string{"exec", "claude"} }

type withEnum struct {
	Kind kind   `toml:"kind"`
	Opt  *kind  `toml:"opt"`
	Name string `toml:"name" serde:"default"`
}

func TestEnumsAndSyntax(t *testing.T) {
	var v withEnum
	if err := Decode("kind = { claude = {} }\nopt = \"exec\"\nignored = 1\n", &v, Options{}); err != nil {
		t.Fatal(err)
	}
	if v.Kind != "claude" || v.Opt == nil || *v.Opt != "exec" {
		t.Fatalf("%+v", v)
	}
	for doc, want := range map[string]string{
		"kind = \"x\"":                      "unknown variant `x`, expected `exec` or `claude`",
		"kind = 1":                          "wanted string or table",
		"kind = {}":                         "wanted exactly 1 element, found 0 elements",
		"kind = { exec = 1 }":               "expected table, found integer",
		"kind = { exec = [1] }":             "expected empty table",
		"kind = \"exec\"\nopt = [\"exec\"]": "wanted string or table",
		"name = \"n\"":                      "missing field `kind`",
	} {
		err := Decode(doc, &v, Options{})
		var te *Error
		if err == nil || err.Error() != want || !asError(err, &te) || te.Syntax {
			t.Errorf("%q: %v, want %q", doc, err, want)
		}
	}
	err := Decode("kind = ", &v, Options{})
	var te *Error
	if !asError(err, &te) || !te.Syntax || te.Message == "" {
		t.Fatalf("%#v", err)
	}
	if err := Decode("x = 1", v, Options{}); err == nil {
		t.Fatal("a struct that is no pointer cannot be filled")
	}
}

func asError(err error, target **Error) bool {
	e, ok := err.(*Error)
	if ok {
		*target = e
	}
	return ok
}

func TestFloatsReadAsSerdeShowsThem(t *testing.T) {
	for f, want := range map[float64]string{1.5: "1.5", 1: "1.0", 1e20: "100000000000000000000.0", 3e-7: "0.0000003"} {
		if got := formatFloat(f); got != want {
			t.Errorf("%v: %q, want %q", f, got, want)
		}
	}
	if UnknownVariant("x", nil) != "unknown variant `x`, expected there are no variants" {
		t.Fatal(UnknownVariant("x", nil))
	}
}

// Keys set twice fail as they failed in the toml crate, where BurntSushi's parser lets them
// through. The shapes md.Keys() cannot show still read.
func TestRedefinedKeysFail(t *testing.T) {
	data, err := os.ReadFile("testdata/redefined.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases [][2]string
	if err := json.Unmarshal(data, &cases); err != nil {
		t.Fatal(err)
	}
	stillRead := []string{
		"a.b = 1\n[a]\nc = 1",
		"a = {}\na.b = 1",
		"[a]\nx.y = 1\n[a.x]\nz = 1",
		"x = [{a.b = 1, a = 2}]",
		"t = {a = [{b = 1}]}\nt.c = 2",
	}
	for _, c := range cases {
		var v struct{}
		err := Decode(c[0], &v, Options{})
		got := "OK"
		if err != nil {
			got = "ERR " + err.Error()
		}
		switch {
		case slices.Contains(stillRead, c[0]):
			if err != nil {
				t.Errorf("%q now fails (%v): take it off stillRead", c[0], err)
			}
		case c[1] == "OK" || !strings.Contains(c[1], "\n") && !strings.Contains(got, "already been defined"):
			if got != c[1] {
				t.Errorf("%q:\n got %s\nwant %s", c[0], got, c[1])
			}
		case err == nil:
			t.Errorf("%q: want %s, got OK", c[0], c[1])
		}
	}
	// Each element of an array of tables is a table of its own.
	var v struct{}
	if err := Decode("[[x]]\na.b = 1\n[[x]]\na = 2\n", &v, Options{}); err != nil {
		t.Fatal(err)
	}
}
