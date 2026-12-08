package incoming

// The golden cases: what the Rust build answered for the cases of testdata/leaves-oracle, one per
// line of testdata/rust_golden.jsonl. Each leaf package that has such a file holds these same
// helpers.

import (
	"bufio"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/srcfl/myllra/internal/apierr"
)

type goldenCase struct {
	Fn   string            `json:"fn"`
	Args []json.RawMessage `json:"args"`
	Out  json.RawMessage   `json:"out"`
	t    *testing.T
}

func readGolden(t *testing.T) []goldenCase {
	t.Helper()
	f, err := os.Open("testdata/rust_golden.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var cases []goldenCase
	lines := bufio.NewScanner(f)
	lines.Buffer(nil, 1<<20)
	for lines.Scan() {
		c := goldenCase{t: t}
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

// arg reads argument i into v.
func (c goldenCase) arg(i int, v any) {
	if err := json.Unmarshal(c.Args[i], v); err != nil {
		c.t.Fatal(err)
	}
}

func (c goldenCase) str(i int) (s string) { c.arg(i, &s); return s }

// out reads the Rust answer into v.
func (c goldenCase) out(v any) {
	if err := json.Unmarshal(c.Out, v); err != nil {
		c.t.Fatal(err)
	}
}

func (c goldenCase) optStr(i int) (s *string) { c.arg(i, &s); return s }

// same compares got, as JSON, with the Rust answer.
func (c goldenCase) same(got any) {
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
func (c goldenCase) normal(raw []byte) string {
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		c.t.Fatal(err)
	}
	b, _ := json.Marshal(v)
	return string(b)
}

// answer is the oracle's shape of a result: {"ok": value}, {"err": {status, code, message}} for
// an *apierr.Error, and {"err": text} for any other error.
func answer[T any](value T, err error) any {
	if err == nil {
		return map[string]any{"ok": value}
	}
	var e *apierr.Error
	if errors.As(err, &e) {
		return map[string]any{"err": map[string]any{"status": e.Status, "code": e.Code, "message": e.Message}}
	}
	return map[string]any{"err": err.Error()}
}

// unit is answer for a check that gives no value.
func unit(err error) any { return answer[any](nil, err) }
