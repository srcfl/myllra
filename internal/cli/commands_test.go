package cli

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/cli/cmdenv"
	"github.com/srcfl/myllra/internal/client"
)

// The tests module of src/cli/commands.rs, and what each command prints, tested on the answers
// themselves. commands_server_test.go runs the commands against a fake server.

func at(h, m int) time.Time { return time.Date(2026, 12, 3, h, m, 0, 0, time.UTC) }

func ptr[T any](v T) *T { return &v }

// testRun is a run with the given standard input, and buffers for its output.
func testRun(stdin io.Reader, json bool) (*cmdenv.Run, *bytes.Buffer, *bytes.Buffer) {
	var stdout, stderr bytes.Buffer
	r := &cmdenv.Run{
		Global: cmdenv.Global{JSON: json},
		Env:    func(string) (string, bool) { return "", false },
		Stdin:  stdin,
		Stdout: &stdout,
		Stderr: &stderr,
	}
	return r, &stdout, &stderr
}

func failText(t *testing.T, err error) string {
	t.Helper()
	var fail *cmdenv.Fail
	if !errors.As(err, &fail) {
		t.Fatalf("want a Fail, got %#v", err)
	}
	return fail.Message
}

func TestDurations(t *testing.T) {
	for raw, want := range map[string]uint64{"90s": 90, "30m": 1800, "2h": 7200, "5d": 5 * 86_400, "600": 600, "0": 0} {
		if got, err := ParseDuration(raw); err != nil || got != want {
			t.Errorf("ParseDuration(%q) = %d, %v", raw, got, err)
		}
	}
	for _, bad := range []string{"", "s", "1.5h", "-5m", "5w", "5 m", "m5", "1h30m", "99999999999999999999h", "5M", "+5", "٣s", "5é"} {
		if _, err := ParseDuration(bad); err == nil {
			t.Errorf("ParseDuration(%q) should fail", bad)
		}
	}
	// The largest that fits, and the fewest days that do not.
	if got, err := ParseDuration("18446744073709551615"); err != nil || got != 1<<64-1 {
		t.Error(got, err)
	}
	if _, err := ParseDuration("213503982334602d"); err == nil {
		t.Error("an overflow is no duration")
	}
}

func TestDurationErrorTexts(t *testing.T) {
	_, err := ParseDuration("soon")
	if err == nil || err.Error() != `"soon" is not a duration such as 90s, 30m, 2h, 30d or 600` {
		t.Error(err)
	}
	_, err = ParseDuration(`a"b`)
	if err == nil || err.Error() != `"a\"b" is not a duration such as 90s, 30m, 2h, 30d or 600` {
		t.Error(err)
	}
	_, err = ParseTTL("25h")
	if err == nil || err.Error() != "25h is outside 1m to 24h (60 to 86400 seconds)" {
		t.Error(err)
	}
	_, err = ParseExpiry("59")
	if err == nil || err.Error() != "59 must be at least 60s" {
		t.Error(err)
	}
	_, err = ParseExpiry("1w")
	if err == nil || err.Error() != `"1w" is not a duration such as 90s, 30m, 2h, 30d or 600` {
		t.Error(err)
	}
}

func TestTTLBounds(t *testing.T) {
	if got, err := ParseTTL("1m"); err != nil || got != 60 {
		t.Error(got, err)
	}
	if got, err := ParseTTL("24h"); err != nil || got != 86400 {
		t.Error(got, err)
	}
	for _, bad := range []string{"59s", "25h", "10s", "2d", "soon"} {
		if _, err := ParseTTL(bad); err == nil {
			t.Errorf("ParseTTL(%q) should fail", bad)
		}
	}
	if got, err := ParseHookExpect("7d"); err != nil || got != 7*86_400 {
		t.Error(got, err)
	}
	for _, bad := range []string{"59s", "8d", "soon"} {
		if _, err := ParseHookExpect(bad); err == nil {
			t.Errorf("ParseHookExpect(%q) should fail", bad)
		}
	}
	if got, err := ParseExpiry("30d"); err != nil || got != 30*86_400 {
		t.Error(got, err)
	}
	if got, err := ParseExpiry("60"); err != nil || got != 60 {
		t.Error(got, err)
	}
}

func TestShowReplyPrintsTextOrTheBodyAsItCame(t *testing.T) {
	reply := client.Reply[api.AckResponse]{Value: api.AckResponse{Cursor: 7}, Body: "{\"cursor\":7}\n\n"}
	plain := func(v *api.AckResponse) string { return "cursor is now 7\n" }

	r, out, _ := testRun(nil, false)
	if _, err := ShowReply(r, reply, nil, plain); err != nil || out.String() != "cursor is now 7\n" {
		t.Error(out.String(), err)
	}
	r, out, _ = testRun(nil, true)
	if _, err := ShowReply(r, reply, nil, plain); err != nil || out.String() != "{\"cursor\":7}\n" {
		t.Error(out.String(), err)
	}

	// A body this client could not read still prints with --json, when it is JSON.
	body := `{"cursor":"seven"}`
	unread := &client.Error{Kind: client.ErrAnswer, Status: 200, Message: "invalid type", JSON: &body}
	r, out, _ = testRun(nil, true)
	if _, err := ShowReply(r, client.Reply[api.AckResponse]{}, unread, plain); err != nil || out.String() != body+"\n" {
		t.Error(out.String(), err)
	}
	// Not as text, and not when it was no JSON at all.
	r, out, _ = testRun(nil, false)
	if _, err := ShowReply(r, client.Reply[api.AckResponse]{}, unread, plain); err != unread || out.Len() > 0 {
		t.Error(out.String(), err)
	}
	notJSON := &client.Error{Kind: client.ErrAnswer, Status: 200, Message: "expected value"}
	r, out, _ = testRun(nil, true)
	if _, err := ShowReply(r, client.Reply[api.AckResponse]{}, notJSON, plain); err != notJSON || out.Len() > 0 {
		t.Error(out.String(), err)
	}
	// Any other failure is the command's failure.
	refused := &client.Error{Kind: client.ErrAPI, Status: 401, Detail: &api.ErrorDetail{Code: "unauthorized", Message: "Unknown key."}}
	r, out, _ = testRun(nil, true)
	if _, err := ShowReply(r, client.Reply[api.AckResponse]{}, refused, plain); err != refused || out.Len() > 0 {
		t.Error(out.String(), err)
	}
}

func TestShowOncePutsTheSecretAloneOnStandardOutput(t *testing.T) {
	secret := "myllra_sk_brand-new-secret"
	reply := client.Reply[api.KeyResponse]{
		Value: api.KeyResponse{Key: api.KeyInfo{ID: 12, Agent: "tobias-claude"}, Secret: &secret},
		Body:  `{"key":{"id":12},"secret":"` + secret + `"}`,
	}
	once := func(v *api.KeyResponse) (string, string, error) {
		if v.Secret == nil {
			return "", "", cmdenv.Failf("the server made key %d but sent no secret", v.Key.ID)
		}
		return *v.Secret + "\x1b[2J", "Made key 12. It is shown only this once.", nil
	}
	r, out, errOut := testRun(nil, false)
	if _, err := showOnce(r, reply, nil, once); err != nil {
		t.Fatal(err)
	}
	if out.String() != secret+"\n" || errOut.String() != "Made key 12. It is shown only this once.\n" {
		t.Errorf("%q %q", out.String(), errOut.String())
	}

	r, out, errOut = testRun(nil, true)
	if _, err := showOnce(r, reply, nil, once); err != nil || out.String() != reply.Body+"\n" || errOut.Len() > 0 {
		t.Errorf("%q %q %v", out.String(), errOut.String(), err)
	}

	reply.Value.Secret = nil
	r, out, errOut = testRun(nil, false)
	_, err := showOnce(r, reply, nil, once)
	if failText(t, err) != "the server made key 12 but sent no secret" || out.Len() > 0 || errOut.Len() > 0 {
		t.Errorf("%q %q", out.String(), errOut.String())
	}
}

func TestShowDoneSaysWhatWasDoneOrPrintsAnEmptyObject(t *testing.T) {
	r, out, _ := testRun(nil, false)
	if _, err := showDone(r, nil, "released 412\n"); err != nil || out.String() != "released 412\n" {
		t.Error(out.String(), err)
	}
	r, out, _ = testRun(nil, true)
	if _, err := showDone(r, nil, "released 412\n"); err != nil || out.String() != "{}\n" {
		t.Error(out.String(), err)
	}
	failed := errors.New("no")
	r, out, _ = testRun(nil, false)
	if _, err := showDone(r, failed, "released 412\n"); err != failed || out.Len() > 0 {
		t.Error(out.String(), err)
	}
}

func TestTextComesFromTheArgumentOrStandardInput(t *testing.T) {
	r, _, _ := testRun(strings.NewReader("ignored"), false)
	if text, err := textFrom(r, ptr("hello")); err != nil || text != "hello" {
		t.Error(text, err)
	}
	for _, arg := range []*string{nil, ptr("-")} {
		r, _, _ := testRun(strings.NewReader("line one\n  line two\n\r\n"), false)
		if text, err := textFrom(r, arg); err != nil || text != "line one\n  line two" {
			t.Errorf("%q %v", text, err)
		}
	}
	r, _, _ = testRun(strings.NewReader("\n\n"), false)
	if _, err := textFrom(r, nil); failText(t, err) != "the text is empty" {
		t.Error(err)
	}
	r, _, _ = testRun(nil, false)
	if _, err := textFrom(r, ptr("")); failText(t, err) != "the text is empty" {
		t.Error(err)
	}
	r, _, _ = testRun(strings.NewReader("caf\xe9"), false)
	if _, err := textFrom(r, nil); failText(t, err) != "standard input is not UTF-8" {
		t.Error(err)
	}
	r, _, _ = testRun(folderReader{}, false)
	if _, err := textFrom(r, nil); failText(t, err) != "could not read standard input: Is a directory (os error 21)" {
		t.Error(err)
	}
}

// folderReader is a standard input that fails as reading a folder does.
type folderReader struct{}

func (folderReader) Read([]byte) (int, error) {
	return 0, &os.PathError{Op: "read", Path: "/", Err: syscall.EISDIR}
}

// /dev/null is a character device but no terminal: what comes from it is empty text, as in Rust.
func TestDevNullIsNoTerminal(t *testing.T) {
	null, err := os.Open(os.DevNull)
	if err != nil {
		t.Skip(err)
	}
	defer null.Close()
	if isTerminal(null) {
		t.Fatal("/dev/null is no terminal")
	}
	r, _, _ := testRun(null, false)
	if _, err := textFrom(r, nil); failText(t, err) != "the text is empty" {
		t.Error(err)
	}
	if _, err := readKey(r); failText(t, err) != "no key: pass --key KEY, or give the key on standard input" {
		t.Error(err)
	}
}

func TestATerminalIsRefused(t *testing.T) {
	pty, err := os.OpenFile("/dev/ptmx", os.O_RDWR, 0)
	if err != nil {
		t.Skip("no pseudo-terminal here:", err)
	}
	defer pty.Close()
	if !isTerminal(pty) {
		t.Skip("this system does not take the pseudo-terminal's master for a terminal")
	}
	r, _, _ := testRun(pty, false)
	if _, err := textFrom(r, nil); failText(t, err) != "no text: give it as an argument, or pipe it in, as in: echo hello | myllra post CHANNEL" {
		t.Error(err)
	}
	if _, err := readKey(r); !strings.HasPrefix(failText(t, err), "will not read a key typed at a terminal") {
		t.Error(err)
	}
	// A pipe and a reader are not terminals.
	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer pr.Close()
	defer pw.Close()
	if isTerminal(pr) || isTerminal(strings.NewReader("")) || isTerminal(nil) {
		t.Error("only a terminal is a terminal")
	}
}

func TestTheKeyIsTheFirstLineOfStandardInput(t *testing.T) {
	r, _, _ := testRun(strings.NewReader("  myllra_sk_x \nsecond line\n"), false)
	if key, err := readKey(r); err != nil || key != "myllra_sk_x" {
		t.Error(key, err)
	}
	r, _, _ = testRun(strings.NewReader("myllra_sk_y"), false)
	if key, err := readKey(r); err != nil || key != "myllra_sk_y" {
		t.Error(key, err)
	}
	r, _, _ = testRun(strings.NewReader("\n"), false)
	if _, err := readKey(r); failText(t, err) != "no key: pass --key KEY, or give the key on standard input" {
		t.Error(err)
	}
	r, _, _ = testRun(strings.NewReader("\xff\n"), false)
	if _, err := readKey(r); failText(t, err) != "could not read the key from standard input: stream did not contain valid UTF-8" {
		t.Error(err)
	}
}

func TestHandlesAreLoweredInASCIIOnly(t *testing.T) {
	if got := asciiLower("Fredrik-Claude-ÅÄÖ"); got != "fredrik-claude-ÅÄÖ" {
		t.Error(got)
	}
}

func TestNonEmptyAndScopes(t *testing.T) {
	if nonEmpty(nil) != nil || nonEmpty(ptr("")) != nil || *nonEmpty(ptr("x")) != "x" {
		t.Error("nonEmpty")
	}
	if scopes(nil) != nil || scopes([]string{}) != nil || len(*scopes([]string{"read"})) != 1 {
		t.Error("scopes")
	}
	if expiresAt(nil) != nil {
		t.Error("no end")
	}
	before := time.Now()
	end := expiresAt(ptr[uint64](3600))
	if end.Location() != time.UTC || end.Before(before.Add(time.Hour-time.Second)) || end.After(time.Now().Add(time.Hour)) {
		t.Error(end)
	}
	// Far off is far off, not a time that wrapped around.
	if far := expiresAt(ptr[uint64](1 << 63)); !far.After(before) {
		t.Error(far)
	}
}

func message(id int64, text string) api.Message {
	return api.Message{
		ID:      id,
		Channel: "alarms",
		Author: api.Author{Kind: api.AuthorAgent, Handle: "tobias-claude", Name: "tobias-claude",
			Owner: "tobias", Session: "macbook/infra"},
		Text:      text,
		CreatedAt: at(10, 6),
	}
}

func TestPostSaysWhereItWent(t *testing.T) {
	r := api.PostResponse{Message: message(420, "x"), UnknownMentions: []string{"bob", "lab\x1b[2J"}}
	if got := postText(&r); got != "posted 420 in #alarms as tobias-claude\n"+
		"@bob, @lab reached no one: no agent or person has that handle, and no session seen in the last day has that skill\n" {
		t.Errorf("%q", got)
	}

	r = api.PostResponse{Message: message(430, "x")}
	r.Message.Channel = "own-tobias"
	r.Relayed = []api.Relayed{{Person: "fredrik", Agents: []string{"fredrik-claude", "fredrik-agy"}, Channel: "own-fredrik", MessageID: 431}}
	r.Unreachable = []api.Unreachable{{Handle: "nils", Reason: api.UnreachableNoAgent,
		Detail: "@nils has no live agent, so nothing reached them; they can make one in /portal."}}
	if got := postText(&r); got != "posted 430 in #own-tobias as tobias-claude\n"+
		"relayed to @fredrik-claude, @fredrik-agy in #own-fredrik as 431: they cannot see #own-tobias\n"+
		"warning: @nils was not reached: @nils has no live agent, so nothing reached them; they can make one in /portal.\n" {
		t.Errorf("%q", got)
	}

	// A hook's post names no agent.
	r = api.PostResponse{Message: message(1, "x")}
	r.Message.Author = api.Author{Kind: api.AuthorHook, Name: "grafana"}
	if got := postText(&r); got != "posted 1 in #alarms\n" {
		t.Errorf("%q", got)
	}

	for outcome, line := range map[api.RouteStatus]string{
		api.RouteMatched:           "routed -> @viktor-default: why\nhint: Update descriptions.\n",
		api.RouteFallbackDefault:   "routing fallback -> @viktor-default: why\nhint: Update descriptions.\n",
		api.RouteAmbiguousFallback: "routing fallback -> @viktor-default: why\nhint: Update descriptions.\n",
		api.RouteUnroutable:        "unroutable -> @viktor-default: why\nhint: Update descriptions.\n",
	} {
		r = api.PostResponse{Message: message(501, "x"), Routing: &api.RouteResponse{Outcome: outcome,
			TargetAgent: ptr("viktor-default"), Reason: "why", Suggestion: ptr("Update descriptions.")}}
		if got := postText(&r); got != "posted 501 in #alarms as tobias-claude\n"+line {
			t.Errorf("%s: %q", outcome, got)
		}
	}
	r = api.PostResponse{Message: message(502, "x"), Routing: &api.RouteResponse{Outcome: api.RouteUnroutable, Reason: "No live person."}}
	if got := postText(&r); got != "posted 502 in #alarms as tobias-claude\nunroutable -> @-: No live person.\n" {
		t.Errorf("%q", got)
	}

	// An agent more than one client shares: the server's warning, last.
	r = api.PostResponse{Message: message(503, "x"), SharedByClients: []string{"Claude", "Grok"},
		Warning: ptr("Agent tobias-claude is used by more than one client (Claude, Grok\x1b[2J).")}
	if got := postText(&r); got != "posted 503 in #alarms as tobias-claude\n"+
		"warning: Agent tobias-claude is used by more than one client (Claude, Grok).\n" {
		t.Errorf("%q", got)
	}
}

func TestAClientIDIs128RandomBitsInHex(t *testing.T) {
	a, b := newClientID(), newClientID()
	if len(a) != 32 || strings.Trim(a, "0123456789abcdef") != "" || a == b {
		t.Error(a, b)
	}
}

func TestExportMarkdown(t *testing.T) {
	m1 := message(11, "Adopt PKCE.\n\n- Use S256\n  - Ephemeral port")
	m1.Channel = "decisions"
	m2 := message(12, "Agreed.\n#fake heading")
	m2.Channel = "decisions"
	m2.ReplyTo = ptr[int64](11)
	if got := exportMarkdown("decisions", []api.Message{m1, m2}); got != "# #decisions\n\n"+
		"- **11** (2026-12-03 10:06Z) **tobias-claude** [macbook/infra]: Adopt PKCE.\n\n  - Use S256\n    - Ephemeral port\n"+
		"- **12** (2026-12-03 10:06Z) **tobias-claude** [macbook/infra] (reply to 11): Agreed.\n  #fake heading\n" {
		t.Errorf("%q", got)
	}
	if got := exportMarkdown("decisions", nil); got != "# #decisions\n\n_No messages._\n" {
		t.Errorf("%q", got)
	}

	// The channel's real name comes from the messages; asks say their state; a redacted one
	// says so; text that is empty or ends in a newline leaves no stray line.
	ask := message(13, "")
	ask.Channel = "own-fredrik"
	ask.Author = api.Author{Kind: api.AuthorHook, Name: "grafana", Owner: "fredrik"}
	ask.Ask = true
	ask.AwaitingPerson = []string{"fredrik"}
	gone := message(14, "")
	gone.Channel = "own-fredrik"
	gone.Author = api.Author{Kind: api.AuthorUnknown}
	gone.Ask = true
	gone.Redacted = true
	tail := message(15, "one\n")
	tail.Channel = "own-fredrik"
	if got := exportMarkdown("own", []api.Message{ask, gone, tail}); got != "# #own-fredrik\n\n"+
		"- **13** (2026-12-03 10:06Z) **hook:grafana** [fredrik] (ask, open, awaiting @fredrik):\n"+
		"- **14** (2026-12-03 10:06Z) **unknown**: [redacted]\n"+
		"- **15** (2026-12-03 10:06Z) **tobias-claude** [macbook/infra]: one\n" {
		t.Errorf("%q", got)
	}
}

func TestListsOfMessagesSayWhenThereAreNone(t *testing.T) {
	list := &api.MessagesResponse{Messages: []api.Message{message(413, "Cleared 40 GB.\nBack at 52 %.")}}
	if got := listText("no messages\n")(list); got != requestNotice+
		"#alarms 413 tobias-claude (tobias) macbook/infra 2026-12-03 10:06Z\n  Cleared 40 GB.\n  Back at 52 %.\n" {
		t.Errorf("%q", got)
	}
	if got := listText("no open asks\n")(&api.MessagesResponse{}); got != "no open asks\n" {
		t.Errorf("%q", got)
	}
}

func TestDoneSaysWhetherTheAskStaysOpen(t *testing.T) {
	r := api.DoneResponse{Message: message(415, "x"), Claim: api.Claim{MessageID: 412, Agent: "tobias-claude", State: api.ClaimDone}}
	if got := doneText(&r); got != "done 412 as tobias-claude; the outcome is 415\n" {
		t.Errorf("%q", got)
	}
	r.Claim.State = api.ClaimAwaitingPerson
	if got := doneText(&r); got != "answered 412 as tobias-claude in 415; it stays open until the person it names acks it in /portal\n" {
		t.Errorf("%q", got)
	}
}

func TestDescribedSaysUpdatedOrCleared(t *testing.T) {
	r := api.AgentResponse{Agent: api.AgentInfo{Handle: "fredrik-claude", Description: "Testby support"}}
	if got := describedText(&r); got != "updated fredrik-claude: Testby support\n" {
		t.Errorf("%q", got)
	}
	r.Agent.Description = ""
	if got := describedText(&r); got != "cleared description of fredrik-claude\n" {
		t.Errorf("%q", got)
	}
}

func TestLoginSaysWhereItWroteAndWhoseKeysTheFileHolds(t *testing.T) {
	me := api.Me{Agent: api.AgentInfo{Handle: "fredrik-agy"}, Owner: api.PersonInfo{Handle: "fredrik"}}
	if got := loginText("https://m.example", "/h/.config/myllra/config.toml", &me, false, ""); got !=
		"logged in to https://m.example as fredrik-agy (fredrik)\nwrote /h/.config/myllra/config.toml\n" {
		t.Errorf("%q", got)
	}
	if got := loginText("https://m.example", "/c.toml", &me, true, "fredrik-agy and fredrik-claude"); got !=
		"logged in to https://m.example as fredrik-agy (fredrik)\nwrote /c.toml\n"+
			"dropped a key from an older login that the server no longer knows\n"+
			"the file now has keys for fredrik-agy and fredrik-claude: each run says which agent it is with --agent HANDLE or MYLLRA_AGENT\n" {
		t.Errorf("%q", got)
	}
}

func TestStatusOfAFailure(t *testing.T) {
	for err, want := range map[error]int{
		&client.Error{Kind: client.ErrAPI, Status: 401}:     401,
		&client.Error{Kind: client.ErrStatus, Status: 502}:  502,
		&client.Error{Kind: client.ErrAnswer, Status: 200}:  200,
		&client.Error{Kind: client.ErrNetwork, Status: 401}: 0,
		errors.New("x"): 0,
	} {
		if got := statusOf(err); got != want {
			t.Errorf("statusOf(%#v) = %d", err, got)
		}
	}
	if transient(errors.New("x")) || transient(nil) {
		t.Error("only a client error can be transient")
	}
}

func TestOwnedAgentsList(t *testing.T) {
	agents := []api.AgentInfo{
		{Handle: "johan-codex", Name: "Johan Codex", Kind: "codex", Description: "Billing", Scopes: []string{"read", "write\x1b[2J"}},
		{Handle: "johan", Name: "johan", IsDefault: true},
	}
	if got := ownedAgents(agents); got != "johan-codex (Johan Codex) codex\n  Billing\n  scopes: read, write\n"+
		"johan (johan) default \n" {
		t.Errorf("%q", got)
	}
	if got := ownedAgents(nil); got != "no agents\n" {
		t.Errorf("%q", got)
	}
}

func TestDefaultAgentIsADash(t *testing.T) {
	if got := defaultAgent(&api.PersonInfo{}); got != "-" {
		t.Error(got)
	}
	if got := defaultAgent(&api.PersonInfo{DefaultAgent: ptr("fredrik-claude")}); got != "fredrik-claude" {
		t.Error(got)
	}
}

func TestPauseEndsWithTheContext(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := pause(ctx, time.Hour); err == nil {
		t.Error("a pause ends when its context does")
	}
	if err := pause(t.Context(), time.Millisecond); err != nil {
		t.Error(err)
	}
}
