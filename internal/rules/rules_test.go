package rules

import (
	"errors"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/apierr"
	"github.com/srcfl/myllra/internal/testkit/golden"
)

func ptr[T any](v T) *T { return &v }

func ok(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatalf("unexpected %v", err)
	}
}

// bad wants the 400 invalid every check answers.
func bad(t *testing.T, err error) {
	t.Helper()
	var e *apierr.Error
	if !errors.As(err, &e) || e.Status != 400 || e.Code != api.CodeInvalid {
		t.Fatalf("want 400 invalid, got %v", err)
	}
}

// rules.rs tests::text_bounds
func TestTextBounds(t *testing.T) {
	bad(t, Text(""))
	ok(t, Text(" "))
	ok(t, Text(strings.Repeat("a", api.MaxTextBytes)))
	bad(t, Text(strings.Repeat("a", api.MaxTextBytes+1)))
	// Bytes count, not characters: 'ä' is two bytes.
	ok(t, Text(strings.Repeat("ä", api.MaxTextBytes/2)))
	bad(t, Text(strings.Repeat("ä", api.MaxTextBytes/2)+"a"))
	if err := Text(strings.Repeat("a", api.MaxTextBytes+1)); err.(*apierr.Error).Message != "The text is 16385 bytes; send at most 16384." {
		t.Fatal(err)
	}
}

func TestNulIsRefusedWhereStringsReachTheDatabase(t *testing.T) {
	ok(t, NoNul("fine", "x"))
	bad(t, NoNul("a\x00b", "x"))
	bad(t, Text("a\x00b"))
	_, err := ClientID(ptr("a\x00"))
	bad(t, err)
	_, err = HookKey(ptr("\x00"))
	bad(t, err)
	bad(t, BoundedText("Fred\x00rik", 100, "name", true))
	bad(t, BoundedText("\x00", 100, "topic", false))
	bad(t, TeamChannelName("a\x00b"))
	bad(t, Handle("a\x00b", "handle"))
	_, err = Session(ptr("mac\x00myllra"))
	bad(t, err)
}

func TestReplaceNulKeepsTheRest(t *testing.T) {
	if got := ReplaceNul("a\x00b\x00"); got != "a�b�" {
		t.Fatal(got)
	}
	if got := ReplaceNul("clean"); got != "clean" {
		t.Fatal(got)
	}
}

func TestCutLeavesShortTextAlone(t *testing.T) {
	if Cut("hello") != "hello" {
		t.Fatal("short")
	}
	exact := strings.Repeat("a", api.MaxTextBytes)
	if Cut(exact) != exact {
		t.Fatal("exact")
	}
}

func TestCutFitsIn16KiBAndEndsWithTheMark(t *testing.T) {
	out := Cut(strings.Repeat("a", 20_000))
	if len(out) != api.MaxTextBytes || !strings.HasSuffix(out, CutMark) {
		t.Fatal(len(out))
	}
}

func TestCutStaysOnACharacterBoundary(t *testing.T) {
	// Three-byte characters cannot all fit the room left before the mark.
	out := Cut(strings.Repeat("€", 10_000))
	if len(out) > api.MaxTextBytes || !strings.HasSuffix(out, CutMark) {
		t.Fatal(len(out))
	}
	body := strings.TrimSuffix(out, CutMark)
	if strings.Trim(body, "€") != "" || !utf8.ValidString(body) {
		t.Fatal("not only whole €")
	}
	// One more '€' would not fit.
	if len(body)+3+len(CutMark) <= api.MaxTextBytes {
		t.Fatal(len(body))
	}
}

func TestClientIDBounds(t *testing.T) {
	if got, err := ClientID(nil); got != nil || err != nil {
		t.Fatal(got, err)
	}
	_, err := ClientID(ptr(""))
	bad(t, err)
	_, err = ClientID(ptr(strings.Repeat("x", 100)))
	ok(t, err)
	_, err = ClientID(ptr(strings.Repeat("x", 101)))
	bad(t, err)
}

func TestHookKeyBounds(t *testing.T) {
	_, err := HookKey(ptr(""))
	bad(t, err)
	_, err = HookKey(ptr(strings.Repeat("k", 200)))
	ok(t, err)
	_, err = HookKey(ptr(strings.Repeat("k", 201)))
	bad(t, err)
}

func TestSkillNames(t *testing.T) {
	for _, name := range []string{"printer", "gpu-a100", "3d-printer", strings.Repeat("a", 32)} {
		ok(t, SkillName(name))
	}
	for _, name := range []string{"", "-lab", "Printer", "gpu_a100", "lab 2", "skrivare-på-plan-2", strings.Repeat("a", 33)} {
		bad(t, SkillName(name))
	}
}

func TestSessionLabels(t *testing.T) {
	session := func(header *string) string {
		t.Helper()
		label, err := Session(header)
		ok(t, err)
		return label
	}
	for header, want := range map[string]string{
		"": "default", "   ": "default", " \t ": "default", "  mac/myllra ": "mac/myllra",
		"macbook/myllra": "macbook/myllra", "bärbar/ö": "bärbar/ö",
	} {
		if got := session(&header); got != want {
			t.Errorf("%q: got %q", header, got)
		}
	}
	if session(nil) != "default" {
		t.Fatal("nil")
	}
	session(ptr(" " + strings.Repeat("s", 100) + " "))
	session(ptr(strings.Repeat("s", 100)))
	for _, header := range []string{strings.Repeat("s", 101), "a\tb", "a\u007fb"} {
		_, err := Session(&header)
		bad(t, err)
	}
}

func TestClaimTTLBounds(t *testing.T) {
	for in, want := range map[uint32]uint32{60: 60, 86_400: 86_400} {
		if got, err := ClaimSeconds(&in); err != nil || got != want {
			t.Fatal(in, got, err)
		}
	}
	if got, _ := ClaimSeconds(nil); got != 1800 {
		t.Fatal(got)
	}
	for _, in := range []uint32{59, 86_401, 0} {
		_, err := ClaimSeconds(&in)
		bad(t, err)
	}
}

func TestLimits(t *testing.T) {
	if got, _ := ReadLimit(nil); got != 50 {
		t.Fatal(got)
	}
	_, err := ReadLimit(ptr[uint32](0))
	bad(t, err)
	_, err = ReadLimit(ptr[uint32](201))
	bad(t, err)
	if got, _ := WaitLimit(nil); got != 20 {
		t.Fatal(got)
	}
	_, err = WaitLimit(ptr[uint32](101))
	bad(t, err)
	if got, _ := WaitSeconds(nil); got != 25 {
		t.Fatal(got)
	}
	if got, err := WaitSeconds(ptr[uint64](0)); got != 0 || err != nil {
		t.Fatal(got, err)
	}
	_, err = WaitSeconds(ptr[uint64](26))
	bad(t, err)
}

func TestTeamChannelNames(t *testing.T) {
	for _, name := range []string{"alarms", "a", strings.Repeat("a", 40), "my-own"} {
		ok(t, TeamChannelName(name))
	}
	for _, name := range []string{strings.Repeat("a", 41), "", "-x", "Alarms", "own", "own-fredrik", "owner"} {
		bad(t, TeamChannelName(name))
	}
}

// A name that reads as a command is no new channel's (srcfl/myllra#19), and the refusal says how
// to list the channels instead; a name that only holds such a word is fine.
func TestTeamChannelNamesThatReadAsACommandAreKeptBack(t *testing.T) {
	for _, name := range ReservedChannelNames {
		err := TeamChannelName(name)
		bad(t, err)
		for _, hint := range []string{`{"action": "list"}`, "myllra channels", "GET /api/v1/channels"} {
			if !strings.Contains(err.Error(), hint) {
				t.Errorf("%s: %q lacks %s", name, err, hint)
			}
		}
	}
	for _, name := range []string{"general", "listings", "list-2", "rm-team", "help-desk", "nullable", "allhands"} {
		ok(t, TeamChannelName(name))
	}
}

func TestBoundedTextRules(t *testing.T) {
	bad(t, BoundedText("", 10, "name", true))
	ok(t, BoundedText("", 10, "topic", false))
	ok(t, BoundedText(strings.Repeat("ä", 10), 10, "name", true))
	bad(t, BoundedText(strings.Repeat("ä", 11), 10, "name", true))
}

func TestTopicRules(t *testing.T) {
	ok(t, Topic(""))
	ok(t, Topic(strings.Repeat("t", MaxTopicChars)))
	bad(t, Topic(strings.Repeat("t", MaxTopicChars+1)))
	bad(t, Topic("bad\x00topic"))
}

// A check that passes returns a nil error, not a nil *apierr.Error in an interface.
func TestPassingChecksReturnNil(t *testing.T) {
	_, clientErr := ClientID(ptr("x"))
	_, sessionErr := Session(ptr("x"))
	for _, err := range []error{Text("x"), NoNul("x", "x"), TeamChannelName("x"), SkillName("x"),
		Handle("x", "x"), Topic("x"), BoundedText("x", 1, "x", true), clientErr, sessionErr} {
		if err != nil {
			t.Fatalf("%#v", err)
		}
	}
}

func optUint32(c golden.Case, i int) (n *uint32) { c.Arg(i, &n); return n }

// Every answer the Rust build gave for the oracle's cases (testdata/rust_golden.jsonl, written by
// the leaves oracle, testdata/leaves-oracle at the tag go-port-rust-oracle) is the Go build's
// answer too: values, and errors to the word.
func TestRustGolden(t *testing.T) {
	for _, c := range golden.Read(t) {
		var got any
		switch c.Fn {
		case "rules.text":
			got = golden.Unit(Text(c.Str(0)))
		case "rules.no_nul":
			got = golden.Unit(NoNul(c.Str(0), c.Str(1)))
		case "rules.replace_nul":
			got = ReplaceNul(c.Str(0))
		case "rules.cut":
			got = Cut(c.Str(0))
		case "rules.client_id":
			got = golden.Answer(ClientID(c.OptStr(0)))
		case "rules.hook_key":
			got = golden.Answer(HookKey(c.OptStr(0)))
		case "rules.session":
			got = golden.Answer(Session(c.OptStr(0)))
		case "rules.claim_seconds":
			got = golden.Answer(ClaimSeconds(optUint32(c, 0)))
		case "rules.read_limit":
			got = golden.Answer(ReadLimit(optUint32(c, 0)))
		case "rules.wait_limit":
			got = golden.Answer(WaitLimit(optUint32(c, 0)))
		case "rules.wait_seconds":
			var n *uint64
			c.Arg(0, &n)
			got = golden.Answer(WaitSeconds(n))
		case "rules.team_channel_name":
			got = golden.Unit(TeamChannelName(c.Str(0)))
		case "rules.skill_name":
			got = golden.Unit(SkillName(c.Str(0)))
		case "rules.handle":
			got = golden.Unit(Handle(c.Str(0), c.Str(1)))
		case "rules.topic":
			got = golden.Unit(Topic(c.Str(0)))
		case "rules.bounded_text":
			var max int
			var required bool
			c.Arg(1, &max)
			c.Arg(3, &required)
			got = golden.Unit(BoundedText(c.Str(0), max, c.Str(2), required))
		default:
			t.Fatalf("no case %s", c.Fn)
		}
		c.Same(got)
	}
}
