package core

import (
	"fmt"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/srcfl/myllra/internal/jsonx"
	"github.com/srcfl/myllra/internal/limits"
)

func optText(s string) *string { return &s }

func showText(p *string) string {
	if p == nil {
		return "<nil>"
	}
	return fmt.Sprintf("%q", *p)
}

func cleanOrNil(raw string, maxChars int) *string { return cleaned(raw, maxChars) }

// diagnostics::tests::text_is_cleaned_and_cut
func TestTextIsCleanedAndCut(t *testing.T) {
	if got := showText(cleanOrNil("  claude-code/2.1\x1b[31m\n\t(cli)  ", 100)); got != `"claude-code/2.1 [31m (cli)"` {
		t.Errorf("got %s", got)
	}
	long, ok := CleanText(strings.Repeat("ä", 300), 200)
	if !ok || utf8.RuneCountInString(long) != 200 {
		t.Errorf("cut to %d characters, ok %v", utf8.RuneCountInString(long), ok)
	}
	if got := showText(cleanOrNil("a\u202Eb", 10)); got != `"a b"` {
		t.Errorf("bidi override: %s", got)
	}
	if got := cleanOrNil(" \n\x00 ", 10); got != nil {
		t.Errorf("blank: %s", showText(got))
	}
}

func TestCleanTextFollowsRustCharRules(t *testing.T) {
	for _, tc := range []struct {
		raw      string
		maxChars int
		want     *string
	}{
		// C1 controls are controls too (char::is_control is Cc).
		{"a\u0085b\u009fc", 10, optText("a b c")},
		// Every bidi embedding, override and isolate.
		{"a\u202Ab\u202Bc\u202Cd\u202De\u2066f\u2067g\u2068h\u2069i", 30, optText("a b c d e f g h i")},
		// U+200E (a mark, not an override) and zero-width characters stay.
		{"a\u200Eb\u200Bc", 10, optText("a\u200Eb\u200Bc")},
		// Unicode whitespace splits words: no-break, ideographic, line separator.
		{"a\u00A0b\u3000c\u2028d", 10, optText("a b c d")},
		// Cut by characters, not bytes, after the spaces are collapsed.
		{"ab   cd", 4, optText("ab c")},
		{"日本語テキスト", 3, optText("日本語")},
		// Zero characters asked for, something there: an empty text, as Rust's take(0).
		{"abc", 0, optText("")},
		// The markers are matched in any ASCII case, anywhere.
		{"x MyLlRa_y", 50, nil},
		{"BEARER token", 50, nil},
		{"bearer", 50, optText("bearer")},
		{"bearer\ttoken", 50, nil}, // the tab becomes the space the marker holds
		{"myllra-cli/1.0", 50, optText("myllra-cli/1.0")},
	} {
		if got := cleanOrNil(tc.raw, tc.maxChars); showText(got) != showText(tc.want) {
			t.Errorf("CleanText(%q, %d) = %s, want %s", tc.raw, tc.maxChars, showText(got), showText(tc.want))
		}
	}
}

func TestCleanTextReadsBytesThatAreNotUTF8AsRustDoes(t *testing.T) {
	// Header bytes reach CleanText as they came; String::from_utf8_lossy turns each maximal
	// ill-formed subsequence into one U+FFFD.
	got, ok := CleanText("tool\xff\xfe/1.0 \xe2\x82x", 50)
	if !ok || got != "tool\uFFFD\uFFFD/1.0 \uFFFDx" {
		t.Errorf("got %q %v", got, ok)
	}
}

// diagnostics::tests::a_text_that_holds_a_secret_is_dropped_whole
func TestATextThatHoldsASecretIsDroppedWhole(t *testing.T) {
	for _, bad := range []string{
		"tool myllra_sk_abc123",
		"MYLLRA_OA_xyz",
		"x myller_sk_old",
		"Bearer abc.def",
		"hook myllra_in_zzz",
	} {
		if got := cleanOrNil(bad, 200); got != nil {
			t.Errorf("%q kept as %s", bad, showText(got))
		}
	}
}

// diagnostics::tests::versions_are_plain
func TestVersionsArePlain(t *testing.T) {
	version := func(raw string) *string {
		v, ok := CleanVersion(raw)
		if !ok {
			return nil
		}
		return &v
	}
	if got := showText(version("0.4.0")); got != `"0.4.0"` {
		t.Errorf("0.4.0: %s", got)
	}
	if got := showText(version("1.2.3-rc.1+b5")); got != `"1.2.3-rc.1+b5"` {
		t.Errorf("pre-release: %s", got)
	}
	if got := version("1.0 <script>"); got != nil {
		t.Errorf("markup kept: %s", showText(got))
	}
	if got := version(strings.Repeat("1", 65)); got != nil {
		t.Errorf("65 characters kept")
	}
	if got := version(strings.Repeat("1", 64)); got == nil || len(*got) != 64 {
		t.Errorf("64 characters: %s", showText(got))
	}
	// Spaces around it go, as CleanText collapses them; inside it they are refused.
	if got := showText(version("  0.4.0\n")); got != `"0.4.0"` {
		t.Errorf("padded: %s", got)
	}
	if got := version("0.4 .0"); got != nil {
		t.Errorf("inner space kept: %s", showText(got))
	}
	if got := version("0.4.0é"); got != nil {
		t.Errorf("non-ASCII letter kept: %s", showText(got))
	}
}

// diagnostics::tests::the_bridge_header_is_read
func TestTheBridgeHeaderIsRead(t *testing.T) {
	for _, tc := range []struct {
		raw              string
		version, adapter *string
	}{
		{"0.4.0; adapter=claude,antigravity", optText("0.4.0"), optText("claude,antigravity")},
		{"0.4.0", optText("0.4.0"), nil},
		{"0.4.0; adapter=Claude, bad name,exec", optText("0.4.0"), optText("claude,exec")},
		{"; adapter=x", nil, optText("x")},
		{"<b>; adapter=<b>", nil, nil},
		// The first adapter list that keeps a name wins.
		{"1.0; adapter=<b>; adapter=exec", optText("1.0"), optText("exec")},
		{"1.0; other=1;adapter=herdr", optText("1.0"), optText("herdr")},
		{"", nil, nil},
		// Cut to 64 characters.
		{"1.0; adapter=" + strings.Repeat("a", 40) + "," + strings.Repeat("b", 40), optText("1.0"),
			optText(strings.Repeat("a", 40) + "," + strings.Repeat("b", 23))},
	} {
		version, adapter := ParseBridge(tc.raw)
		if showText(version) != showText(tc.version) || showText(adapter) != showText(tc.adapter) {
			t.Errorf("ParseBridge(%q) = %s, %s; want %s, %s", tc.raw, showText(version), showText(adapter),
				showText(tc.version), showText(tc.adapter))
		}
	}
}

// diagnostics::tests::initialize_gives_the_client_info
func TestInitializeGivesTheClientInfo(t *testing.T) {
	parse := func(text string) *jsonx.Value {
		v, err := jsonx.Parse([]byte(text))
		if err != nil {
			t.Fatal(err)
		}
		return &v
	}
	info := ClientInfoFromInitialize(parse(`{"protocolVersion": "2025-03-26",
		"clientInfo": {"name": "claude-code", "version": "2.1.0"}}`))
	if showText(info.MCPName) != `"claude-code"` || showText(info.MCPVersion) != `"2.1.0"` {
		t.Errorf("got %s %s", showText(info.MCPName), showText(info.MCPVersion))
	}
	// A client info of the wrong shape says nothing, and fails nothing.
	for _, odd := range []string{
		`{"clientInfo": "x"}`,
		`{"clientInfo": {"name": 7, "version": []}}`,
		`{}`,
		`[]`,
		`null`,
	} {
		if got := ClientInfoFromInitialize(parse(odd)); !got.same(ClientInfo{}) {
			t.Errorf("%s gave %+v", odd, got)
		}
	}
	if got := ClientInfoFromInitialize(nil); !got.same(ClientInfo{}) {
		t.Errorf("nil params gave %+v", got)
	}
	// What the client says is cleaned like any other text.
	info = ClientInfoFromInitialize(parse(`{"clientInfo": {"name": "Bearer abc", "version": "1.0 <b>"}}`))
	if info.MCPName != nil || info.MCPVersion != nil {
		t.Errorf("kept %s %s", showText(info.MCPName), showText(info.MCPVersion))
	}
}

// diagnostics::tests::the_cli_version_comes_from_the_bridge_or_our_user_agent
func TestTheCLIVersionComesFromTheBridgeOrOurUserAgent(t *testing.T) {
	for _, tc := range []struct {
		ua, bridge *string
		want       *string
	}{
		{optText("myllra/0.4.0"), nil, optText("0.4.0")},
		{optText("myller/0.3.1"), nil, optText("0.3.1")},
		{optText("curl/8.0"), optText("0.4.0"), optText("0.4.0")},
		{optText("curl/8.0"), nil, nil},
		{optText("myllra"), nil, nil},
		{nil, nil, nil},
		// The product name in any ASCII case, the first word only.
		{optText("MyLLRA/0.5.0 (linux)"), nil, optText("0.5.0")},
		{optText("tool myllra/0.5.0"), nil, nil},
		{optText("myllra/not-a-version"), nil, optText("not-a-version")},
		{optText("myllra/0.4/x"), nil, nil},
		{optText("   "), nil, nil},
	} {
		if got := CLIVersion(tc.ua, tc.bridge); showText(got) != showText(tc.want) {
			t.Errorf("CLIVersion(%s, %s) = %s, want %s", showText(tc.ua), showText(tc.bridge), showText(got), showText(tc.want))
		}
	}
}

// diagnostics::tests::a_session_is_written_once_a_minute_unless_it_says_something_new
func TestASessionIsWrittenOnceAMinuteUnlessItSaysSomethingNew(t *testing.T) {
	seen := NewClientSeen(60 * time.Second)
	t0 := time.Now()
	at := func(secs int) time.Time { return t0.Add(time.Duration(secs) * time.Second) }
	ua := ClientInfo{UserAgent: optText("myllra/0.4.0")}
	mcp := ClientInfo{MCPName: optText("claude-code")}
	check := func(want bool, agent int64, session string, info ClientInfo, now time.Time, what string) {
		t.Helper()
		if got := seen.DueAt(agent, session, info, now); got != want {
			t.Errorf("%s: due %v, want %v", what, got, want)
		}
	}
	check(true, 1, "default", ua, t0, "first")
	check(false, 1, "default", ua, at(5), "the same within the minute")
	check(true, 1, "default", mcp, at(6), "the MCP client info is new")
	check(false, 1, "default", ua, at(7), "both again: the row already holds both")
	check(false, 1, "default", mcp, at(8), "and without flapping")
	check(true, 1, "other", ua, t0, "another session")
	check(true, 2, "default", ua, t0, "another agent")
	newer := ClientInfo{UserAgent: optText("myllra/0.5.0")}
	check(true, 1, "default", newer, at(9), "a new version is new too")
	check(false, 1, "default", newer, at(10), "said once")
	check(true, 1, "default", newer, at(70), "a minute later it is due anyway")
}

func TestClientSeenComparesWhatIsSaidNotWhereItIsKept(t *testing.T) {
	seen := NewClientSeen(time.Minute)
	t0 := time.Now()
	if !seen.DueAt(1, "s", ClientInfo{UserAgent: optText("x")}, t0) {
		t.Fatal("first call not due")
	}
	if seen.DueAt(1, "s", ClientInfo{UserAgent: optText("x")}, t0.Add(time.Second)) {
		t.Error("an equal text in another string counted as new")
	}
	// A clock that steps back counts as no time at all.
	if seen.DueAt(1, "s", ClientInfo{}, t0.Add(-time.Hour)) {
		t.Error("a clock that stepped back made the row due")
	}
}

func TestClientSeenDropsWhatIsDueAnywayWhenItGrows(t *testing.T) {
	seen := NewClientSeen(time.Minute)
	t0 := time.Now()
	at := func(secs int) time.Time { return t0.Add(time.Duration(secs) * time.Second) }
	for i := range limits.PruneAbove + 1 {
		seen.DueAt(int64(i), "s", ClientInfo{}, t0)
	}
	// Past PruneAbove the first call sweeps; every entry is under a minute old, so all stay.
	seen.DueAt(-1, "fresh", ClientInfo{}, at(30))
	// The old entries are due anyway from 60 s, but the next sweep waits for a minute after the
	// last one (or twice the entries), so a call does not look at every entry each time.
	seen.DueAt(-2, "next", ClientInfo{}, at(61))
	if n := seen.last.Len(); n != limits.PruneAbove+3 {
		t.Fatalf("%d entries before the next sweep", n)
	}
	seen.DueAt(-3, "third", ClientInfo{}, at(90))
	if n := seen.last.Len(); n != 2 {
		t.Fatalf("%d entries kept, want the one written since the last sweep and the new one", n)
	}
	if seen.DueAt(-2, "next", ClientInfo{}, at(91)) {
		t.Error("an entry in use was dropped")
	}
	if !seen.DueAt(-1, "fresh", ClientInfo{}, at(92)) {
		t.Error("an entry a minute old is not due")
	}
}

func TestASessionClientSeenHasNoRoomForIsDue(t *testing.T) {
	seen := NewClientSeen(time.Minute)
	t0 := time.Now()
	for i := range limits.TrackAtMost {
		seen.DueAt(int64(i), "s", ClientInfo{}, t0)
	}
	for range 3 {
		if !seen.DueAt(-1, "one too many", ClientInfo{}, t0.Add(time.Second)) {
			t.Fatal("a session there is no room for is not due")
		}
	}
	if seen.DueAt(0, "s", ClientInfo{}, t0.Add(time.Second)) {
		t.Error("a session it holds is due again within the minute")
	}
	if n := seen.last.Len(); n != limits.TrackAtMost {
		t.Fatalf("%d entries", n)
	}
}

func TestOverKeepsWhatTheRequestLacks(t *testing.T) {
	old := ClientInfo{UserAgent: optText("a"), MCPName: optText("n"), BridgeAdapter: optText("exec")}
	got := ClientInfo{UserAgent: optText("b"), MCPVersion: optText("2")}.Over(old)
	want := ClientInfo{UserAgent: optText("b"), MCPName: optText("n"), MCPVersion: optText("2"), BridgeAdapter: optText("exec")}
	if !got.same(want) {
		t.Errorf("got %+v", got)
	}
}
