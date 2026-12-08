// Package diagnostics holds the tests of tests/diagnostics.rs: what a session says about its
// client, kept and shown to the operator at GET /api/v1/admin/sessions.
package diagnostics

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/jsonx"
	"github.com/srcfl/myllra/internal/testkit"
	"github.com/srcfl/myllra/internal/version"
)

func TestMain(m *testing.M) { testkit.Main(m) }

// latest is the version of this build, which the server compares with.
var latest = version.Version

// limit is how long one run of the command line may take.
const limit = 20 * time.Second

// header is one header a client sends.
type header struct{ name, value string }

// callAs is a GET me as key in session, with the extra headers a client would send, and no
// User-Agent unless they hold one.
func callAs(t *testing.T, srv *testkit.Server, key, session string, headers ...header) {
	t.Helper()
	a := srv.Agent(key).Session(session)
	req := a.Request(t, http.MethodGet, "me", nil)
	for _, h := range headers {
		req.Header.Set(h.name, h.value)
	}
	a.Do(t, req).Expect(t, http.StatusOK)
}

// mcp sends an MCP message as key in session.
func mcp(t *testing.T, srv *testkit.Server, key, session string, body map[string]any) {
	t.Helper()
	a := srv.Agent(key).Session(session)
	req := a.Request(t, http.MethodPost, "/mcp", jsonx.MustMarshal(body))
	// The Rust test sent the bare body, with no Content-Type.
	req.Header.Del("Content-Type")
	req.Header.Set("Mcp-Protocol-Version", "2025-03-26")
	a.Do(t, req).Expect(t, http.StatusOK)
}

// initialize says initialize, with clientInfo unless it is nil.
func initialize(t *testing.T, srv *testkit.Server, key, session string, clientInfo map[string]any) {
	t.Helper()
	params := map[string]any{"protocolVersion": "2025-03-26"}
	if clientInfo != nil {
		params["clientInfo"] = clientInfo
	}
	mcp(t, srv, key, session, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize", "params": params})
}

func sessions(t *testing.T, srv *testkit.Server, query string) api.AdminSessionsResponse {
	t.Helper()
	var all api.AdminSessionsResponse
	srv.Admin().Get(t, "admin/sessions"+query).Expect(t, http.StatusOK).JSON(t, &all)
	return all
}

func find(t *testing.T, all api.AdminSessionsResponse, agent, session string) api.AdminSession {
	t.Helper()
	for _, s := range all.Sessions {
		if s.Agent == agent && s.Session == session {
			return s
		}
	}
	t.Fatalf("no session %s/%s in %+v", agent, session, all.Sessions)
	return api.AdminSession{}
}

// is reports whether an optional text is there and is want.
func is(got *string, want string) bool { return got != nil && *got == want }

// isBool reports whether an optional verdict is there and is want.
func isBool(got *bool, want bool) bool { return got != nil && *got == want }

// show is an optional value as Rust's {:?} would put it: None, or the value.
func show[T any](v *T) any {
	if v == nil {
		return "None"
	}
	return *v
}

func TestTheCLIUserAgentIsKeptWithTheKeyAndTheVersionCheck(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	srv.CreatePerson(t, "fredrik")
	srv.CreateAgent(t, "fredrik-a", "fredrik")
	var made api.KeyResponse
	srv.Admin().Post(t, "admin/agents/fredrik-a/keys", map[string]any{"label": "laptop"}).
		Expect(t, http.StatusCreated).JSON(t, &made)
	key := *made.Secret

	callAs(t, srv, key, "mac/work", header{"User-Agent", "myllra/0.0.1"})
	all := sessions(t, srv, "")
	if all.LatestVersion != latest {
		t.Fatalf("latest_version %s, not %s", all.LatestVersion, latest)
	}
	s := find(t, all, "fredrik-a", "mac/work")
	if s.Person != "fredrik" || s.KeyID == nil || *s.KeyID != made.Key.ID || !is(s.KeyLabel, "laptop") {
		t.Errorf("person %s, key %v %v", s.Person, show(s.KeyID), show(s.KeyLabel))
	}
	if !is(s.UserAgent, "myllra/0.0.1") || !is(s.CLIVersion, "0.0.1") || !isBool(s.BehindLatest, true) {
		t.Errorf("user agent %v, CLI %v, behind %v", show(s.UserAgent), show(s.CLIVersion), show(s.BehindLatest))
	}
	if s.ClientName != nil || s.BridgeVersion != nil || s.Adapter != nil {
		t.Errorf("client %v, bridge %v, adapter %v", show(s.ClientName), show(s.BridgeVersion), show(s.Adapter))
	}
	if s.FirstSeenAt.After(s.LastSeenAt) {
		t.Errorf("first seen %v after last seen %v", s.FirstSeenAt, s.LastSeenAt)
	}

	// A CLI at the server's version, or ahead of it, is not behind.
	callAs(t, srv, key, "mac/now", header{"User-Agent", "myllra/" + latest})
	callAs(t, srv, key, "mac/ahead", header{"User-Agent", "myllra/999.0.0"})
	all = sessions(t, srv, "")
	for _, session := range []string{"mac/now", "mac/ahead"} {
		if got := find(t, all, "fredrik-a", session).BehindLatest; !isBool(got, false) {
			t.Errorf("%s: behind %v", session, show(got))
		}
	}
}

func TestAVersionThatIsNotOursOrNotAVersionIsUnknown(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	key := srv.SeedAgent(t, "fredrik", "fredrik-a")
	callAs(t, srv, key, "curl", header{"User-Agent", "curl/8.4.0"})
	callAs(t, srv, key, "odd", header{"User-Agent", "myllra/not-a-version"})
	callAs(t, srv, key, "bare")
	all := sessions(t, srv, "")
	for _, session := range []string{"curl", "bare"} {
		if got := find(t, all, "fredrik-a", session).CLIVersion; got != nil {
			t.Errorf("%s: CLI version %s", session, *got)
		}
	}
	// Ours but not a version: shown as sent, and no verdict.
	if got := find(t, all, "fredrik-a", "odd").CLIVersion; !is(got, "not-a-version") {
		t.Errorf("odd: CLI version %v", show(got))
	}
	for _, session := range []string{"curl", "odd", "bare"} {
		if got := find(t, all, "fredrik-a", session).BehindLatest; got != nil {
			t.Errorf("%s: behind %t", session, *got)
		}
	}
	if got := find(t, all, "fredrik-a", "curl").UserAgent; !is(got, "curl/8.4.0") {
		t.Errorf("curl: user agent %v", show(got))
	}
	if got := find(t, all, "fredrik-a", "bare").UserAgent; got != nil {
		t.Errorf("bare: user agent %s", *got)
	}
}

func TestTheBridgeSaysItsVersionAndAdapters(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	key := srv.SeedAgent(t, "fredrik", "fredrik-a")
	callAs(t, srv, key, "macmini-bridge",
		header{"User-Agent", "myllra/0.3.1"},
		header{api.BridgeHeader, "0.3.1; adapter=claude,antigravity"})
	s := find(t, sessions(t, srv, ""), "fredrik-a", "macmini-bridge")
	if !is(s.BridgeVersion, "0.3.1") || !is(s.Adapter, "claude,antigravity") ||
		!is(s.CLIVersion, "0.3.1") || !isBool(s.BehindLatest, true) {
		t.Errorf("bridge %v, adapter %v, CLI %v, behind %v",
			show(s.BridgeVersion), show(s.Adapter), show(s.CLIVersion), show(s.BehindLatest))
	}
}

func TestMCPClientInfoIsKeptAndSurvivesLaterCallsWithoutIt(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	key := srv.SeedAgent(t, "fredrik", "fredrik-a")
	// A first call from this client, then its initialize.
	callAs(t, srv, key, "cc", header{"User-Agent", "claude-code/2.1.0 (cli)"})
	initialize(t, srv, key, "cc", map[string]any{"name": "claude-code", "version": "2.1.0"})
	s := find(t, sessions(t, srv, ""), "fredrik-a", "cc")
	if !is(s.ClientName, "claude-code") || !is(s.ClientVersion, "2.1.0") || !is(s.UserAgent, "claude-code/2.1.0 (cli)") {
		t.Errorf("client %v %v, user agent %v", show(s.ClientName), show(s.ClientVersion), show(s.UserAgent))
	}
	if s.CLIVersion != nil || s.BehindLatest != nil {
		t.Errorf("a client that is not ours has no CLI version: %v, behind %v", show(s.CLIVersion), show(s.BehindLatest))
	}

	// Later calls from the same session carry no clientInfo; what was said stays.
	mcp(t, srv, key, "cc", map[string]any{"jsonrpc": "2.0", "id": 2, "method": "tools/list"})
	// A new initialize with no clientInfo changes nothing either.
	initialize(t, srv, key, "cc", nil)
	s = find(t, sessions(t, srv, ""), "fredrik-a", "cc")
	if !is(s.ClientName, "claude-code") || !is(s.ClientVersion, "2.1.0") {
		t.Errorf("client %v %v", show(s.ClientName), show(s.ClientVersion))
	}

	// A new version of the client replaces the old one.
	initialize(t, srv, key, "cc", map[string]any{"name": "claude-code", "version": "2.2.0"})
	if got := find(t, sessions(t, srv, ""), "fredrik-a", "cc").ClientVersion; !is(got, "2.2.0") {
		t.Errorf("client version %v", show(got))
	}
}

func TestWhatClientsSendIsCleanedCutAndNeverAKey(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	key := srv.SeedAgent(t, "fredrik", "fredrik-a")
	callAs(t, srv, key, "long", header{"User-Agent", "tool/1.0 " + strings.Repeat("x", 500)})
	callAs(t, srv, key, "leak", header{"User-Agent", "tool/1.0 token=" + key})
	callAs(t, srv, key, "junk",
		header{"User-Agent", "  spaced   out\t\ttool/1.0 "},
		header{api.BridgeHeader, "<script>; adapter=<b>,Claude ,exec"})
	initialize(t, srv, key, "mcp", map[string]any{"name": strings.Repeat("n", 500), "version": "1.0 <script>alert(1)</script>"})
	initialize(t, srv, key, "mcp-leak", map[string]any{"name": "Bearer abc.def.ghi", "version": strings.Repeat("9", 80)})

	all := sessions(t, srv, "")
	if got := find(t, all, "fredrik-a", "long").UserAgent; got == nil || utf8.RuneCountInString(*got) != 200 {
		t.Errorf("long: user agent %v", show(got))
	}

	if got := find(t, all, "fredrik-a", "leak").UserAgent; got != nil {
		t.Error("leak: a user agent with the key in it was kept")
	}

	junk := find(t, all, "fredrik-a", "junk")
	if !is(junk.UserAgent, "spaced out tool/1.0") || junk.BridgeVersion != nil || !is(junk.Adapter, "claude,exec") {
		t.Errorf("junk: user agent %v, bridge %v, adapter %v", show(junk.UserAgent), show(junk.BridgeVersion), show(junk.Adapter))
	}

	m := find(t, all, "fredrik-a", "mcp")
	if m.ClientName == nil || utf8.RuneCountInString(*m.ClientName) != 100 || m.ClientVersion != nil {
		t.Errorf("mcp: client %v %v", show(m.ClientName), show(m.ClientVersion))
	}

	m = find(t, all, "fredrik-a", "mcp-leak")
	if m.ClientName != nil || m.ClientVersion != nil {
		t.Errorf("mcp-leak: client %v %v", show(m.ClientName), show(m.ClientVersion))
	}

	// Nothing in the answer is a key or an address.
	raw := srv.Admin().Get(t, "admin/sessions").Expect(t, http.StatusOK).Value(t).String()
	if strings.Contains(raw, key) {
		// Never print the answer then: it holds the key.
		t.Error("the sessions hold the key")
	}
	for _, never := range []string{api.AgentKeyPrefix, "127.0.0.1", "hash"} {
		if strings.Contains(raw, never) && !strings.Contains(raw, key) {
			t.Errorf("the sessions hold %s: %s", never, raw)
		}
	}
}

func TestNothingButTheTextTheClientSentIsStored(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	key := srv.SeedAgent(t, "fredrik", "fredrik-a")
	callAs(t, srv, key, "default", header{"User-Agent", "myllra/0.4.0"}, header{"X-Forwarded-For", "203.0.113.9"})
	rows, err := srv.DB.Pool.Query(context.Background(), "select to_jsonb(cs)::text from client_sessions cs")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var all strings.Builder
	for rows.Next() {
		var row *string
		if err := rows.Scan(&row); err != nil {
			t.Fatal(err)
		}
		if row != nil {
			all.WriteString(*row)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	for _, never := range []string{"203.0.113.9", "127.0.0.1"} {
		if strings.Contains(all.String(), never) {
			t.Errorf("%s is stored: %s", never, all.String())
		}
	}
	if strings.Contains(all.String(), key) {
		t.Error("the key is stored")
	}
}

func TestASessionIsWrittenAtMostOnceAMinute(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	key := srv.SeedAgent(t, "fredrik", "fredrik-a")
	lastSeen := func() time.Time {
		t.Helper()
		var at time.Time
		if err := srv.DB.Pool.QueryRow(context.Background(), "select last_seen_at from client_sessions").Scan(&at); err != nil {
			t.Fatal(err)
		}
		return at
	}
	ua := header{"User-Agent", "myllra/0.4.0"}
	callAs(t, srv, key, "default", ua)
	first := lastSeen()
	time.Sleep(30 * time.Millisecond)
	for range 5 {
		callAs(t, srv, key, "default", ua)
	}
	if got := lastSeen(); !got.Equal(first) {
		t.Fatalf("five more calls wrote last_seen_at %v over %v", got, first)
	}

	// A call that says something new is written at once.
	callAs(t, srv, key, "default", header{"User-Agent", "myllra/0.4.1"})
	if got := lastSeen(); !got.After(first) {
		t.Fatalf("last_seen_at %v did not move from %v", got, first)
	}
	if got := find(t, sessions(t, srv, ""), "fredrik-a", "default").UserAgent; !is(got, "myllra/0.4.1") {
		t.Errorf("user agent %v", show(got))
	}
	var count int64
	if err := srv.DB.Pool.QueryRow(context.Background(), "select count(*) from client_sessions").Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("%d rows", count)
	}
}

func TestFirstSeenStaysWhileLastSeenMovesAndSessionsAreListedNewestFirst(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	key := srv.SeedAgent(t, "fredrik", "fredrik-a")
	ua := header{"User-Agent", "myllra/0.4.0"}
	callAs(t, srv, key, "one", ua)
	time.Sleep(20 * time.Millisecond)
	callAs(t, srv, key, "two", ua)
	all := sessions(t, srv, "")
	var order []string
	for _, s := range all.Sessions {
		order = append(order, s.Session)
	}
	if !slices.Equal(order, []string{"two", "one"}) {
		t.Fatalf("listed %q", order)
	}
	first := find(t, all, "fredrik-a", "one").FirstSeenAt

	// Age the first row, then let a new fact move it: first_seen stays, last_seen moves.
	if _, err := srv.DB.Pool.Exec(context.Background(),
		`update client_sessions set last_seen_at = now() - interval '1 hour',
		        first_seen_at = now() - interval '2 hours' where session = 'one'`); err != nil {
		t.Fatal(err)
	}
	callAs(t, srv, key, "one", header{"User-Agent", "myllra/0.4.2"})
	all = sessions(t, srv, "")
	one := find(t, all, "fredrik-a", "one")
	if !one.FirstSeenAt.Before(first) {
		t.Errorf("first seen %v, not before %v", one.FirstSeenAt, first)
	}
	if !one.LastSeenAt.After(one.FirstSeenAt.Add(time.Hour)) {
		t.Errorf("last seen %v, first seen %v", one.LastSeenAt, one.FirstSeenAt)
	}
	if all.Sessions[0].Session != "one" {
		t.Errorf("listed first: %s", all.Sessions[0].Session)
	}
}

func TestTheListCanBeNarrowedAndLeavesOutRemovedAgents(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	a := srv.SeedAgent(t, "fredrik", "fredrik-a")
	srv.CreateAgent(t, "fredrik-b", "fredrik")
	b := srv.CreateKey(t, "fredrik-b")
	callAs(t, srv, a, "s1")
	callAs(t, srv, a, "s2")
	callAs(t, srv, b, "s1")

	if got := sessions(t, srv, "").Sessions; len(got) != 3 {
		t.Fatalf("%d sessions", len(got))
	}
	if onlyB := sessions(t, srv, "?agent=fredrik-b").Sessions; len(onlyB) != 1 || onlyB[0].Agent != "fredrik-b" {
		t.Fatalf("%+v", onlyB)
	}
	if got := sessions(t, srv, "?limit=2").Sessions; len(got) != 2 {
		t.Fatalf("%d sessions", len(got))
	}
	if got := sessions(t, srv, "?agent=nobody").Sessions; len(got) != 0 {
		t.Fatalf("%+v", got)
	}

	for _, bad := range []string{"limit=0", "limit=1001", "limit=x"} {
		srv.Admin().Get(t, "admin/sessions?"+bad).ExpectError(t, http.StatusBadRequest, "invalid")
	}

	srv.Admin().Delete(t, "admin/agents/fredrik-b").Expect(t, http.StatusNoContent)
	rest := sessions(t, srv, "").Sessions
	if len(rest) != 2 || rest[0].Agent != "fredrik-a" || rest[1].Agent != "fredrik-a" {
		t.Fatalf("%+v", rest)
	}
}

func TestOnlyTheOperatorMayReadTheSessions(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	key := srv.SeedAgent(t, "fredrik", "fredrik-a")
	callAs(t, srv, key, "default")
	srv.Anon().Get(t, "admin/sessions").ExpectError(t, http.StatusUnauthorized, "unauthorized")
	srv.Agent(key).Get(t, "admin/sessions").ExpectError(t, http.StatusUnauthorized, "unauthorized")
	// No other view of an agent carries what a client sent.
	who := srv.Agent(key).Get(t, "who").Expect(t, http.StatusOK).Value(t).String()
	if strings.Contains(who, "user_agent") {
		t.Fatalf("%s", who)
	}
}

func TestAFailedCallRecordsNothing(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	srv.SeedAgent(t, "fredrik", "fredrik-a")
	a := srv.Agent("myllra_sk_nottherealkey")
	req := a.Request(t, http.MethodGet, "me", nil)
	req.Header.Set("User-Agent", "myllra/0.4.0")
	a.Do(t, req).Expect(t, http.StatusUnauthorized)
	if got := sessions(t, srv, "").Sessions; len(got) != 0 {
		t.Fatalf("%+v", got)
	}
}

func TestTheCommandLineSaysItsVersionAndAdminSessionsPrintsIt(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	key := srv.SeedAgent(t, "fredrik", "fredrik-a")
	home := testkit.Home(t)
	testkit.Myllra(t, home).Env("MYLLRA_URL", srv.URL).Env("MYLLRA_KEY", key).Env("MYLLRA_SESSION", "mac/cli").
		Args("me").RunWithin(limit).OK(t)

	s := find(t, sessions(t, srv, ""), "fredrik-a", "mac/cli")
	if !is(s.UserAgent, "myllra/"+latest) || !is(s.CLIVersion, latest) || !isBool(s.BehindLatest, false) {
		t.Errorf("user agent %v, CLI %v, behind %v", show(s.UserAgent), show(s.CLIVersion), show(s.BehindLatest))
	}
	if s.BridgeVersion != nil || s.Adapter != nil {
		t.Errorf("a plain CLI is no bridge: %v %v", show(s.BridgeVersion), show(s.Adapter))
	}

	admin := func(args ...string) testkit.Result {
		t.Helper()
		return testkit.Myllra(t, home).Env("MYLLRA_URL", srv.URL).Env("MYLLRA_ADMIN_TOKEN", *srv.AdminToken).
			Args(args...).RunWithin(limit).OK(t)
	}
	table := admin("admin", "sessions", "fredrik-a")
	lines := strings.Split(table.Stdout, "\n")
	if len(lines) < 2 || !strings.HasPrefix(lines[0], "AGENT") || !strings.HasPrefix(lines[1], "fredrik-a") ||
		!strings.Contains(lines[1], "mac/cli") || !strings.Contains(lines[1], latest) || !strings.Contains(lines[1], " ok ") {
		t.Errorf("%s", table)
	}
	if !strings.Contains(table.Stdout, "latest is v"+latest) {
		t.Errorf("%s", table)
	}
	if strings.Contains(table.Stdout, key) {
		t.Error("the table shows the key")
	}

	if none := admin("admin", "sessions", "nobody"); none.Stdout != "no sessions\n" {
		t.Errorf("%s", none)
	}

	asJSON := admin("admin", "sessions", "--json", "--limit", "5")
	var parsed api.AdminSessionsResponse
	if err := json.Unmarshal([]byte(asJSON.Stdout), &parsed); err != nil || len(parsed.Sessions) != 1 {
		t.Errorf("%v: %s", err, asJSON)
	}
}

func TestTheBridgeMarksItsCallsWithItsVersionAndAdapters(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	key := srv.SeedAgent(t, "fredrik", "fredrik-claude")
	home := testkit.Home(t)
	testkit.Myllra(t, home).Args("login", "--url", srv.URL, "--agent", "fredrik-claude", "--key", key).
		RunWithin(limit).OK(t)
	cfgPath := filepath.Join(home, "bridge.toml")
	cfg := `
state_file = "` + filepath.Join(home, "state", "bridge.json") + `"

[[listeners]]
agent = "fredrik-claude"
session = "diag-bridge"

[[routes]]
name = "ops"
match_channel = "ops"
adapter = "exec"
command = ["/bin/true"]

[[routes]]
name = "claude"
match_skill = "diag-claude"
adapter = "claude"
claude_bin = "/bin/true"

[[routes]]
name = "elsewhere"
match_listener = "another-session"
adapter = "herdr"
`
	if err := os.WriteFile(cfgPath, []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
	run := testkit.Myllra(t, home).Args("bridge", "run", "--config", cfgPath, "--once").RunWithin(limit)
	if run.Code != 0 {
		t.Fatalf("%s", run)
	}

	s := find(t, sessions(t, srv, ""), "fredrik-claude", "diag-bridge")
	if !is(s.BridgeVersion, latest) || !is(s.Adapter, "claude,exec") || !is(s.CLIVersion, latest) || !isBool(s.BehindLatest, false) {
		t.Errorf("bridge %v, adapter %v, CLI %v, behind %v",
			show(s.BridgeVersion), show(s.Adapter), show(s.CLIVersion), show(s.BehindLatest))
	}
}
