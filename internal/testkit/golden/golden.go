// Package golden reads the golden cases of the server leaves (rules, mentions, secrets, tokens,
// incoming, crypto): what the Rust build answered for each case, one JSON object per line of the
// package's testdata/rust_golden.jsonl, {"fn": name, "args": [...], "out": answer}. A test runs
// each case through the Go function that fn names and compares the answer with Same.
//
// The files were written by the Rust build itself (the leaves oracle, which the tag
// go-port-rust-oracle still has), so they hold its answers, errors to the word.
package golden

import (
	"bufio"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/srcfl/myllra/internal/apierr"
)

// Path is where each package keeps its cases, relative to the package.
const Path = "testdata/rust_golden.jsonl"

// Case is one call and the Rust build's answer to it.
type Case struct {
	Fn   string            `json:"fn"`
	Args []json.RawMessage `json:"args"`
	Out  json.RawMessage   `json:"out"`
	t    *testing.T
}

// Read gives the cases of Path, and fails t when there are none.
func Read(t *testing.T) []Case {
	t.Helper()
	f, err := os.Open(Path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var cases []Case
	lines := bufio.NewScanner(f)
	lines.Buffer(nil, 1<<20)
	for lines.Scan() {
		c := Case{t: t}
		if err := json.Unmarshal(lines.Bytes(), &c); err != nil {
			t.Fatal(err)
		}
		cases = append(cases, c)
	}
	if err := lines.Err(); err != nil || len(cases) == 0 {
		t.Fatalf("no cases: %v", err)
	}
	return cases
}

// T is the test the case was read for.
func (c Case) T() *testing.T { return c.t }

// Arg reads argument i into v.
func (c Case) Arg(i int, v any) {
	c.t.Helper()
	if err := json.Unmarshal(c.Args[i], v); err != nil {
		c.t.Fatal(err)
	}
}

// Str is argument i as a string.
func (c Case) Str(i int) (s string) { c.Arg(i, &s); return s }

// OptStr is argument i as a string or null.
func (c Case) OptStr(i int) (s *string) { c.Arg(i, &s); return s }

// Want reads the Rust answer into v.
func (c Case) Want(v any) {
	c.t.Helper()
	if err := json.Unmarshal(c.Out, v); err != nil {
		c.t.Fatal(err)
	}
}

// Same compares got, as JSON, with the Rust answer.
func (c Case) Same(got any) {
	c.t.Helper()
	gotJSON, err := json.Marshal(got)
	if err != nil {
		c.t.Fatal(err)
	}
	if want, have := c.normal(c.Out), c.normal(gotJSON); want != have {
		args := make([]string, len(c.Args))
		for i, a := range c.Args {
			args[i] = string(a)
		}
		c.t.Errorf("%s(%s):\n got %s\nwant %s", c.Fn, strings.Join(args, ", "), have, want)
	}
}

// normal writes JSON again with encoding/json, so that both sides are spelled alike.
func (c Case) normal(raw []byte) string {
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		c.t.Fatal(err)
	}
	b, _ := json.Marshal(v)
	return string(b)
}

// Answer is the oracle's shape of a result: {"ok": value}, {"err": {status, code, message}} for
// an *apierr.Error, and {"err": text} for any other error.
func Answer[T any](value T, err error) any {
	if err == nil {
		return map[string]any{"ok": value}
	}
	var e *apierr.Error
	if errors.As(err, &e) {
		return map[string]any{"err": map[string]any{"status": e.Status, "code": e.Code, "message": e.Message}}
	}
	return map[string]any{"err": err.Error()}
}

// Unit is Answer for a check that gives no value.
func Unit(err error) any { return Answer[any](nil, err) }
