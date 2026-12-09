package jsonx

import (
	"errors"
	"runtime/debug"
	"strings"
	"testing"
	"time"
)

type inner struct {
	B string `json:"b"`
	A int    `json:"a"`
}

type sample struct {
	Text     string           `json:"text"`
	Reply    *int64           `json:"reply_to"`
	Skip     *int64           `json:"skip,omitempty"`
	Items    []string         `json:"items"`
	Empty    []string         `json:"empty,omitempty"`
	Flag     bool             `json:"flag,omitempty"`
	Hop      uint8            `json:"hop,omitempty"`
	At       time.Time        `json:"at"`
	Inner    inner            `json:"inner"`
	Map      map[string]int   `json:"map"`
	Detail   Value            `json:"detail"`
	Ignored  string           `json:"-"`
	ByNumber map[int64]string `json:"by_number,omitempty"`
}

func TestMarshalLikeSerde(t *testing.T) {
	detail, err := Parse([]byte(`{"z":1,"a":[1.0,-2,1e21],"m":"<&>"}`))
	if err != nil {
		t.Fatal(err)
	}
	s := sample{
		Text:   "a<b>&c  \x01\x7f\"\\\n\t",
		At:     time.Date(2026, 1, 2, 3, 4, 5, 120_000_000, time.UTC),
		Inner:  inner{B: "b", A: 1},
		Map:    map[string]int{"b": 2, "a": 1},
		Detail: detail,
	}
	got := string(MustMarshal(s))
	want := `{"text":"a<b>&c` + "  " + `\u0001` + "\x7f" + `\"\\\n\t","reply_to":null,"items":[],"at":"2026-01-02T03:04:05.120Z","inner":{"b":"b","a":1},"map":{"a":1,"b":2},"detail":{"a":[1.0,-2,1e+21],"m":"<&>","z":1}}`
	if got != want {
		t.Fatalf("got  %s\nwant %s", got, want)
	}
	sorted, err := MarshalSorted(s)
	if err != nil {
		t.Fatal(err)
	}
	wantSorted := `{"at":"2026-01-02T03:04:05.120Z","detail":{"a":[1.0,-2,1e+21],"m":"<&>","z":1},"inner":{"a":1,"b":"b"},"items":[],"map":{"a":1,"b":2},"reply_to":null,"text":"a<b>&c` + "  " + `\u0001` + "\x7f" + `\"\\\n\t"}`
	if string(sorted) != wantSorted {
		t.Fatalf("sorted got  %s\nwant %s", sorted, wantSorted)
	}
}

func TestNumberKeyedMapsSortByNumber(t *testing.T) {
	got := string(MustMarshal(map[int64]string{10: "b", 9: "a", -1: "z"}))
	if got != `{"-1":"z","9":"a","10":"b"}` {
		t.Fatal(got)
	}
}

func TestFormatTimeAutoSi(t *testing.T) {
	base := time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)
	cases := map[int]string{
		0:           "2026-03-04T05:06:07Z",
		500_000_000: "2026-03-04T05:06:07.500Z",
		123_456_000: "2026-03-04T05:06:07.123456Z",
		123_456_789: "2026-03-04T05:06:07.123456789Z",
		1_000:       "2026-03-04T05:06:07.000001Z",
	}
	for ns, want := range cases {
		if got := FormatTime(base.Add(time.Duration(ns))); got != want {
			t.Errorf("%d: got %s want %s", ns, got, want)
		}
	}
	stockholm := time.FixedZone("CET", 3600)
	if got := FormatTime(base.In(stockholm)); got != "2026-03-04T05:06:07Z" {
		t.Errorf("zone: %s", got)
	}
	if got := FormatTime(time.Date(12026, 1, 2, 3, 4, 5, 0, time.UTC)); got != "+12026-01-02T03:04:05Z" {
		t.Errorf("year past 9999: %s", got)
	}
}

// An Option<DateTime<Utc>> is written as chrono writes it too, not by time.Time's MarshalJSON.
func TestTimePointerAutoSi(t *testing.T) {
	at := time.Date(2026, 3, 4, 5, 6, 7, 120_000_000, time.FixedZone("CET", 3600))
	got := string(MustMarshal(struct {
		At   *time.Time `json:"at"`
		None *time.Time `json:"none"`
	}{At: &at}))
	if want := `{"at":"2026-03-04T04:06:07.120Z","none":null}`; got != want {
		t.Fatalf("got %s want %s", got, want)
	}
}

// An Option<DateTime<Utc>> is a *time.Time: chrono's form too, not time.Time's MarshalJSON.
func TestPointerTimeLikeChrono(t *testing.T) {
	at := time.Date(2026, 3, 4, 5, 6, 7, 500_000_000, time.UTC)
	got := string(MustMarshal(struct {
		At    *time.Time `json:"at"`
		Never *time.Time `json:"never"`
	}{At: &at}))
	if got != `{"at":"2026-03-04T05:06:07.500Z","never":null}` {
		t.Error(got)
	}
}

func TestFormatFloatLikeZmij(t *testing.T) {
	cases := map[float64]string{
		1:          "1.0",
		-1:         "-1.0",
		0.1:        "0.1",
		1.5:        "1.5",
		100:        "100.0",
		1e15:       "1000000000000000.0",
		1e16:       "1e+16",
		1.25e16:    "1.25e+16",
		1e21:       "1e+21",
		-1e300:     "-1e+300",
		0.0001:     "0.0001",
		0.00001:    "0.00001",
		0.000001:   "1e-6",
		1.5e-7:     "1.5e-7",
		123.456:    "123.456",
		1234567.25: "1234567.25",
	}
	for f, want := range cases {
		if got := FormatFloat(f); got != want {
			t.Errorf("%v: got %s want %s", f, got, want)
		}
	}
}

func TestValueKeepsIntegersAndFloatsApart(t *testing.T) {
	v, err := Parse([]byte(`[1, 1.0, -5, 18446744073709551615, 18446744073709551616, 1E2]`))
	if err != nil {
		t.Fatal(err)
	}
	if got := v.String(); got != `[1,1.0,-5,18446744073709551615,1.8446744073709552e+19,100.0]` {
		t.Fatal(got)
	}
}

// Value nests arrays and objects at most 127 deep, as serde_json and DecodeStrict do, and a
// document nested far deeper is refused at the limit: it costs neither the stack nor the time
// its length would.
func TestValueRefusesDeepNesting(t *testing.T) {
	nest := func(open, close string, n int) []byte { // n levels around a 1
		return []byte(strings.Repeat(open, n) + "1" + strings.Repeat(close, n))
	}
	for name, doc := range map[string][]byte{
		"arrays 127 deep":  nest("[", "]", recursionLimit-1),
		"objects 127 deep": nest(`{"a":`, "}", recursionLimit-1),
		"mixed 127 deep":   []byte(`[` + string(nest(`{"a":[`, "]}", (recursionLimit-2)/2)) + `]`),
	} {
		if _, err := Parse(doc); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	for name, doc := range map[string][]byte{
		"arrays 128 deep":  nest("[", "]", recursionLimit),
		"objects 128 deep": nest(`{"a":`, "}", recursionLimit),
		"mixed 128 deep":   nest(`[{"a":`, "}]", recursionLimit/2),
	} {
		if _, err := Parse(doc); !errors.Is(err, errRecursionLimit) {
			t.Errorf("%s: %v", name, err)
		}
	}

	// A million [ and nothing else. Without the limit each [ was a call of readValue's, some
	// 500 MB of stack in all; with it 4 MB is plenty, and going past that ends the test binary.
	defer debug.SetMaxStack(debug.SetMaxStack(4 << 20))
	done := make(chan error, 1)
	go func() {
		_, err := Parse([]byte(strings.Repeat("[", 1<<20)))
		done <- err
	}()
	select {
	case err := <-done:
		if !errors.Is(err, errRecursionLimit) {
			t.Fatalf("a million [: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a million [ took more than 5 seconds")
	}
}

func TestPrettyMatchesSerde(t *testing.T) {
	got := string(Pretty([]byte(`{"a":[],"b":{},"c":[1,{"d":"<x>"}]}`)))
	want := "{\n  \"a\": [],\n  \"b\": {},\n  \"c\": [\n    1,\n    {\n      \"d\": \"<x>\"\n    }\n  ]\n}"
	if got != want {
		t.Fatalf("got %q", got)
	}
}
