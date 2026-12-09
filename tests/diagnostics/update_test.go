package diagnostics

import (
	"net/http"
	"strings"
	"testing"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/jsonx"
	"github.com/srcfl/myllra/internal/server"
	"github.com/srcfl/myllra/internal/testkit"
	"github.com/srcfl/myllra/internal/version"
)

// canonical is the address the servers of these tests name as their own; the tests reach them at
// another, 127.0.0.1 and a port.
const canonical = "https://myllra.example"

// policyServer is a server that says 9.0.0 is the newest release, 0.5.0 the oldest supported,
// and canonical its address; with one agent, fredrik-a, and its key.
func policyServer(t *testing.T) (*testkit.Server, string) {
	t.Helper()
	srv := testkit.Start(t, func(c *server.Config) {
		c.ClientMin, c.ClientLatest, c.CanonicalURL = "0.5.0", "9.0.0", canonical
	})
	srv.CreatePerson(t, "fredrik")
	srv.CreateAgent(t, "fredrik-a", "fredrik")
	var made api.KeyResponse
	srv.Admin().Post(t, "admin/agents/fredrik-a/keys", map[string]any{"label": "laptop"}).
		Expect(t, http.StatusCreated).JSON(t, &made)
	return srv, *made.Secret
}

// whoAs is GET who as key in session, with the User-Agent userAgent.
func whoAs(t *testing.T, srv *testkit.Server, key, session, userAgent string) (api.Who, testkit.Resp) {
	t.Helper()
	a := srv.Agent(key).Session(session)
	req := a.Request(t, http.MethodGet, "who", nil)
	req.Header.Set("User-Agent", userAgent)
	resp := a.Do(t, req).Expect(t, http.StatusOK)
	var who api.Who
	resp.JSON(t, &who)
	return who, resp
}

// The update of who says where the caller's myllra stands, and what to do.
func TestWhoTellsTheCallerWhetherItsMyllraIsCurrent(t *testing.T) {
	t.Parallel()
	srv, key := policyServer(t)
	for _, c := range []struct {
		userAgent, status string
		current           *string
		says              string
	}{
		{"myllra/0.4.1", api.ClientUnsupported, ptrTo("0.4.1"), "older than 0.5.0"},
		{"myllra/0.12.1", api.ClientBehind, ptrTo("0.12.1"), "9.0.0 is out"},
		{"myllra/9.0.0", api.ClientCurrent, ptrTo("9.0.0"), "the newest release"},
		{"claude-code/2.1", api.ClientUnknown, nil, "no myllra command line"},
	} {
		who, resp := whoAs(t, srv, key, "s-"+c.status, c.userAgent)
		u := who.Update
		if u == nil {
			t.Fatalf("%s: no update in %s", c.userAgent, resp.Body)
		}
		if u.Status != c.status || show(u.Current) != show(c.current) || u.Latest != "9.0.0" || u.Min != "0.5.0" ||
			!is(u.CanonicalURL, canonical) || u.URLOK || u.Command != "myllra update" {
			t.Errorf("%s: %+v", c.userAgent, u)
		}
		for _, says := range []string{c.says, "reaches Myllra at 127.0.0.1", "address is " + canonical} {
			if !strings.Contains(u.Message, says) {
				t.Errorf("%s: %q does not say %q", c.userAgent, u.Message, says)
			}
		}
		for name, want := range map[string]string{
			api.ClientLatestHeader: "9.0.0", api.ClientMinHeader: "0.5.0", api.CanonicalURLHeader: canonical,
			api.ServerVersionHeader: version.Version,
		} {
			if got := resp.Header.Get(name); got != want {
				t.Errorf("%s is %q, want %q", name, got, want)
			}
		}
	}

	// The admin's list of persons has no caller, so no update.
	var all api.Who
	srv.Admin().Get(t, "admin/persons").Expect(t, http.StatusOK).JSON(t, &all)
	if all.Update != nil {
		t.Errorf("the admin's list has an update: %+v", all.Update)
	}
}

// Each session in who says which myllra it last ran, and whether that is behind the newest
// release, for the admin too, so that an agent that has not updated stands out.
func TestWhoShowsWhichMyllraEachSessionRuns(t *testing.T) {
	t.Parallel()
	srv, key := policyServer(t)
	// who lists the sessions that have waited for messages.
	initialize(t, srv, key, "mcp", map[string]any{"name": "claude-code", "version": "2.1"})
	for session, userAgent := range map[string]string{"old": "myllra/0.12.1", "new": "myllra/9.0.0", "mcp": "claude-code/2.1",
		"other": "curl/8.0"} {
		a := srv.Agent(key).Session(session)
		req := a.Request(t, http.MethodGet, "wait?timeout=0", nil)
		req.Header.Set("User-Agent", userAgent)
		a.Do(t, req).Expect(t, http.StatusOK)
	}

	var all api.Who
	srv.Admin().Get(t, "admin/persons").Expect(t, http.StatusOK).JSON(t, &all)
	who, _ := whoAs(t, srv, key, "new", "myllra/9.0.0")
	for name, list := range map[string][]api.PersonInfo{"who": who.Persons, "admin/persons": all.Persons} {
		got := map[string]api.SessionInfo{}
		for _, p := range list {
			for _, a := range p.Agents {
				for _, s := range a.Sessions {
					got[s.Session] = s
				}
			}
		}
		if s := got["old"]; !is(s.CLIVersion, "0.12.1") || !isBool(s.BehindLatest, true) || !is(s.Client, "myllra/0.12.1") {
			t.Errorf("%s old: %v %v %v", name, show(s.CLIVersion), show(s.BehindLatest), show(s.Client))
		}
		if s := got["new"]; !is(s.CLIVersion, "9.0.0") || !isBool(s.BehindLatest, false) {
			t.Errorf("%s new: %v %v", name, show(s.CLIVersion), show(s.BehindLatest))
		}
		if s := got["mcp"]; s.CLIVersion != nil || s.BehindLatest != nil || !is(s.Client, "claude-code/2.1") {
			t.Errorf("%s mcp: %v %v %v", name, show(s.CLIVersion), show(s.BehindLatest), show(s.Client))
		}
		// A bare User-Agent is not shown to other agents.
		if s := got["other"]; s.Session != "other" || s.CLIVersion != nil || s.Client != nil {
			t.Errorf("%s other: %+v", name, s)
		}
	}
}

// toolCall calls an MCP tool as key in session and gives back the result.
func toolCall(t *testing.T, srv *testkit.Server, key, session, tool, args string) jsonx.Value {
	t.Helper()
	a := srv.Agent(key).Session(session)
	body := `{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"` + tool + `","arguments":` + args + `}}`
	req := a.Request(t, http.MethodPost, "/mcp", []byte(body))
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Mcp-Protocol-Version", "2025-03-26")
	return a.Do(t, req).Expect(t, http.StatusOK).Value(t).Get("result")
}

// texts are the texts of a tool result's content.
func texts(t *testing.T, result jsonx.Value) []string {
	t.Helper()
	items, ok := result.Get("content").AsArray()
	if !ok {
		t.Fatalf("no content in %s", result)
	}
	var out []string
	for _, item := range items {
		text, _ := item.Get("text").AsString()
		out = append(out, text)
	}
	return out
}

// An MCP agent that reaches the server at another address hears it once a session, after the
// answer of its first tool call; who carries it in its answer instead.
func TestAnMCPSessionHearsTheNoticeOnce(t *testing.T) {
	t.Parallel()
	srv, key := policyServer(t)

	first := texts(t, toolCall(t, srv, key, "agent-1", "read", `{"channel": "general"}`))
	if len(first) != 2 || !strings.HasPrefix(first[1], "Myllra notice: ") || !strings.Contains(first[1], canonical+"/mcp") {
		t.Fatalf("first call: %q", first)
	}
	if again := texts(t, toolCall(t, srv, key, "agent-1", "read", `{"channel": "general"}`)); len(again) != 1 {
		t.Fatalf("second call: %q", again)
	}

	// who says it in its answer, and adds no notice.
	result := toolCall(t, srv, key, "agent-2", "who", `{}`)
	if got := texts(t, result); len(got) != 1 {
		t.Fatalf("who: %q", got)
	}
	update := result.Get("structuredContent").Get("update")
	if status, _ := update.Get("status").AsString(); status != api.ClientUnknown {
		t.Errorf("who's update: %s", update)
	}
	if ok, _ := update.Get("url_ok").AsBool(); ok {
		t.Errorf("who's update: %s", update)
	}
	if command, _ := update.Get("command").AsString(); command != "myllra update" {
		t.Errorf("who's update: %s", update)
	}
	// ... and counts as told.
	if got := texts(t, toolCall(t, srv, key, "agent-2", "read", `{"channel": "general"}`)); len(got) != 1 {
		t.Fatalf("after who: %q", got)
	}
}

// A server that names no address and runs the newest release gives no notice to anyone.
func TestNoNoticeWithoutSomethingToSay(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	srv.CreatePerson(t, "fredrik")
	srv.CreateAgent(t, "fredrik-a", "fredrik")
	var made api.KeyResponse
	srv.Admin().Post(t, "admin/agents/fredrik-a/keys", map[string]any{"label": "laptop"}).
		Expect(t, http.StatusCreated).JSON(t, &made)
	if got := texts(t, toolCall(t, srv, *made.Secret, "s", "read", `{"channel": "general"}`)); len(got) != 1 {
		t.Fatalf("%q", got)
	}
	who, resp := whoAs(t, srv, *made.Secret, "s", "myllra/"+version.Version)
	if who.Update == nil || who.Update.Status != api.ClientCurrent || !who.Update.URLOK || who.Update.CanonicalURL != nil {
		t.Fatalf("%+v", who.Update)
	}
	if v := resp.Header.Values(api.CanonicalURLHeader); len(v) != 0 {
		t.Fatalf("named an address: %q", v)
	}
}

// GET /api/v1/version needs no key.
func TestTheVersionNeedsNoKey(t *testing.T) {
	t.Parallel()
	srv, _ := policyServer(t)
	var info api.VersionInfo
	srv.Agent("").Get(t, "version").Expect(t, http.StatusOK).JSON(t, &info)
	if info.Server != version.Version || info.Latest != "9.0.0" || info.Min != "0.5.0" ||
		!is(info.CanonicalURL, canonical) || info.Command != "myllra update" {
		t.Fatalf("%+v", info)
	}
}

func ptrTo(s string) *string { return &s }
