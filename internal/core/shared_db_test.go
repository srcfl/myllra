package core_test

// Tests against Postgres for shared.go and the agent_clients half of RecordClient: which
// clients used an agent in the last day. They need TEST_DATABASE_URL.

import (
	"context"
	"reflect"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/srcfl/myllra/internal/core"
	"github.com/srcfl/myllra/internal/db"
)

// app registers a Google sign-in app under name and gives it a live token for the agent,
// issued now; it gives the app's client id and the token.
func (f *fixture) app(clientID, name string, person, agentID int64) string {
	f.t.Helper()
	f.exec(`insert into oauth_clients (client_id, client_name, redirect_uris) values ($1, $2, '[]')
	        on conflict do nothing`, clientID, name)
	token := secret("myllra_oa_")
	f.exec(`insert into oauth_tokens (family_id, access_hash, refresh_hash, client_id, person_id,
	            agent_id, access_expires_at, refresh_expires_at)
	        values ($1, $2, $3, $4, $5, $6, now() + interval '1 hour', now() + interval '30 days')`,
		secret("family-"), sha(token), sha(secret("refresh-")), clientID, person, agentID)
	return token
}

// initialize records what an MCP initialize of this client says on the caller's session.
func (f *fixture) initialize(c *core.Caller, name string) {
	f.t.Helper()
	f.svc.RecordClient(f.ctx, c, core.ClientInfo{MCPName: text(name), MCPVersion: text("1.0")})
}

// sharedBy is the agent's shared_by_clients as who gives it.
func (f *fixture) sharedBy(agentID int64) []string {
	f.t.Helper()
	clients, err := core.AgentClients(f.ctx, f.db.Pool, []int64{agentID})
	if err != nil {
		f.t.Fatal(err)
	}
	return core.SharedBy(clients[agentID])
}

func expectShared(t *testing.T, what string, got []string, want ...string) {
	t.Helper()
	if len(want) == 0 {
		want = nil
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("%s: shared by %q, want %q", what, got, want)
	}
}

func TestTwoMCPClientsInOneSessionAreBothCounted(t *testing.T) {
	f := newFixture(t)
	viktor := f.person("viktor")
	agentID := f.agent("viktor-mcp", viktor)
	// /mcp keeps no MCP session, so both land in the session default.
	c := &core.Caller{AgentID: agentID, Session: "default"}
	f.initialize(c, "claude-ai")
	f.initialize(c, "Grok")
	if row, _ := f.sessionRow(agentID, "default"); !same(row.mcpName, "Grok") {
		t.Fatalf("the session keeps %v, the last name", row.mcpName)
	}
	expectShared(t, "two MCP clients", f.sharedBy(agentID), "claude-ai", "Grok")

	// Another agent of the same person is not shared by them.
	other := f.agent("viktor-grok", viktor)
	f.initialize(&core.Caller{AgentID: other, Session: "default"}, "Grok")
	expectShared(t, "one client", f.sharedBy(other))

	// A name seen more than a day ago no longer counts.
	f.exec("update agent_clients set last_seen_at = now() - interval '25 hours' where name = 'claude-ai'")
	expectShared(t, "a client gone for a day", f.sharedBy(agentID))
}

func TestTheCLIAndManySessionsOfOneClientAreNoSharing(t *testing.T) {
	f := newFixture(t)
	fredrik := f.person("fredrik")
	agentID := f.agent("fredrik-claude", fredrik)
	// The command line and the bridge say no MCP name.
	cli := &core.Caller{AgentID: agentID, Session: "mac/myllra"}
	f.svc.RecordClient(f.ctx, cli, core.ClientInfo{UserAgent: text("myllra/0.14.2")})
	f.svc.RecordClient(f.ctx, &core.Caller{AgentID: agentID, Session: "mac/bridge"},
		core.ClientInfo{UserAgent: text("myllra/0.14.2"), BridgeVersion: text("0.14.2"), BridgeAdapter: text("claude")})
	// The same tool's own MCP client, in several sessions and spellings.
	f.initialize(&core.Caller{AgentID: agentID, Session: "mac/a"}, "claude-code")
	f.initialize(&core.Caller{AgentID: agentID, Session: "mac/b"}, "Claude Code")
	f.initialize(&core.Caller{AgentID: agentID, Session: "default"}, "CLAUDE_CODE")
	// And the command line signed in with Google, which is its own app.
	f.app("cli-1", core.CLIAppName, fredrik, agentID)
	f.app("cli-2", " myllra-cli ", fredrik, agentID)
	expectShared(t, "the CLI beside one MCP client", f.sharedBy(agentID))
	clients, err := core.AgentClients(f.ctx, f.db.Pool, []int64{agentID})
	if err != nil {
		t.Fatal(err)
	}
	if got := clients[agentID]; len(got) != 1 || got[0].Key != "claudecode" {
		t.Errorf("clients %+v", got)
	}
}

func TestSignInAppsCountByTheNameTheyRegistered(t *testing.T) {
	f := newFixture(t)
	viktor := f.person("viktor")
	agentID := f.agent("viktor-mcp", viktor)
	// claude.ai registered twice (a connector added again), and Grok once.
	claude := f.app("claude-1", "Claude", viktor, agentID)
	f.app("claude-2", "Claude", viktor, agentID)
	expectShared(t, "one app registered twice", f.sharedBy(agentID))
	f.app("grok-1", "Grok", viktor, agentID)
	expectShared(t, "two apps", f.sharedBy(agentID), "Claude", "Grok")

	// claude.ai's MCP client calls itself claude-ai, but it came through the app Claude: one
	// client, not two.
	c, err := f.svc.CallerForOAuthAccess(f.ctx, claude, "default")
	if err != nil {
		t.Fatal(err)
	}
	f.initialize(c, "claude-ai")
	expectShared(t, "an MCP client through an app", f.sharedBy(agentID), "Claude", "Grok")

	// A grant revoked, or not renewed for a day, no longer counts.
	f.exec("update oauth_tokens set revoked_at = now() where client_id = 'grok-1'")
	expectShared(t, "a revoked grant", f.sharedBy(agentID))
	f.app("grok-1", "Grok", viktor, agentID)
	f.exec("update oauth_tokens set created_at = now() - interval '25 hours' where client_id = 'grok-1'")
	expectShared(t, "a grant not renewed for a day", f.sharedBy(agentID))
	f.exec("update oauth_tokens set created_at = now() where client_id = 'grok-1'")
	expectShared(t, "the grant renewed", f.sharedBy(agentID), "Claude", "Grok")

	// A name that is client input is cleaned as the diagnostics clean it; one that holds a key
	// is not shown, and counts as the app with no name.
	f.app("odd-1", "Bad‮App", viktor, agentID)
	f.app("odd-2", "myllra_sk_0123456789abcdef", viktor, agentID)
	expectShared(t, "odd names", f.sharedBy(agentID), "an app with no name", "Bad App", "Claude", "Grok")
}

func TestAnAppWithNoNameIsShownByItsMCPClientsName(t *testing.T) {
	f := newFixture(t)
	viktor := f.person("viktor")
	agentID := f.agent("viktor-mcp", viktor)
	token := f.app("anon-1", "", viktor, agentID)
	expectShared(t, "one app", f.sharedBy(agentID))
	c, err := f.svc.CallerForOAuthAccess(f.ctx, token, "default")
	if err != nil {
		t.Fatal(err)
	}
	f.initialize(c, "mcp-remote")
	expectShared(t, "the app and its MCP client are one", f.sharedBy(agentID))
	f.initialize(&core.Caller{AgentID: agentID, Session: "default"}, "Claude Code")
	expectShared(t, "and another client", f.sharedBy(agentID), "Claude Code", "mcp-remote")
}

func TestNamesAreComparedByTheirLettersAndDigits(t *testing.T) {
	t.Parallel()
	if got, ok := core.AppClient("  Claude "); !ok || got.Key != "claude" || got.Name != "Claude" {
		t.Errorf("AppClient(Claude) = %+v %v", got, ok)
	}
	if _, ok := core.AppClient("myllra-cli"); ok {
		t.Error("the command line's app is a client")
	}
	if got, ok := core.AppClient(""); !ok || got.Key != "" || got.Name != "an app with no name" {
		t.Errorf("AppClient() = %+v %v", got, ok)
	}
	for name, key := range map[string]string{"Claude Code": "claudecode", "claude-code": "claudecode",
		"Grök 2": "grök2", "---": "---", "ÅÄÖ": "åäö"} {
		if got := core.ClientKey(name); got != key {
			t.Errorf("ClientKey(%q) = %q, want %q", name, got, key)
		}
	}
}

func TestAClientNameIsWrittenAtMostOnceAMinute(t *testing.T) {
	f := newFixture(t)
	now := time.Now()
	f.svc.Now = func() time.Time { return now }
	f.svc.Limits = &core.Limits{ClientSeen: core.NewClientSeen(time.Minute)}
	viktor := f.person("viktor")
	agentID := f.agent("viktor-mcp", viktor)
	c := &core.Caller{AgentID: agentID, Session: "default"}
	seen := func() (last time.Time, app *string) {
		t.Helper()
		if err := f.db.Pool.QueryRow(f.ctx,
			"select last_seen_at, oauth_client_id from agent_clients where agent_id = $1 and client = 'grok'",
			agentID).Scan(&last, &app); err != nil {
			t.Fatal(err)
		}
		return last, app
	}

	f.initialize(c, "Grok")
	first, _ := seen()
	f.exec("update agent_clients set last_seen_at = last_seen_at - interval '1 hour'")
	// Another client in between does not make Grok due again.
	f.initialize(c, "claude-ai")
	f.initialize(&core.Caller{AgentID: agentID, Session: "other"}, "grok")
	if last, _ := seen(); !last.Before(first) {
		t.Error("the name was written again within the minute")
	}
	// Through a sign-in app it is written at once, with the app.
	f.app("grok-1", "Grok", viktor, agentID)
	f.initialize(&core.Caller{AgentID: agentID, Session: "default", OAuthClientID: "grok-1"}, "Grok")
	if last, app := seen(); last.Before(first) || !same(app, "grok-1") {
		t.Errorf("through an app: %v %v", last, app)
	}
	// A minute later the same is written again.
	f.exec("update agent_clients set last_seen_at = last_seen_at - interval '1 hour'")
	now = now.Add(time.Minute)
	f.initialize(&core.Caller{AgentID: agentID, Session: "default", OAuthClientID: "grok-1"}, "Grok")
	if last, _ := seen(); last.Before(first) {
		t.Error("not written a minute later")
	}
}

// An unnamed app may have clients on several agents. Use only the names each
// agent gave it, even with multiple grants or a second app with no MCP name.
func TestClientNamesBelongToTheAgentAndAppTogether(t *testing.T) {
	f := newFixture(t)
	p := f.person("alice")
	a, b := f.agent("alice-a", p), f.agent("alice-b", p)
	for _, id := range []int64{a, b} {
		f.app("shared", "", p, id)
		f.app("shared", "", p, id)
	}
	f.app("other", "", p, b)
	c := &core.Caller{AgentID: a, Session: "s", OAuthClientID: "shared"}
	f.initialize(c, "Alpha")
	f.initialize(c, "Beta")
	q := &countClientQueries{Querier: f.db.Pool}
	clients, err := core.AgentClients(f.ctx, q, []int64{a, b})
	if err != nil {
		t.Fatal(err)
	}
	expectShared(t, "two MCP names", core.SharedBy(clients[a]), "Alpha", "Beta")
	if got := clients[b]; len(got) != 1 || got[0].Name != "an app with no name" {
		t.Errorf("the other agent has clients %v", got)
	}
	if q.count != 1 {
		t.Errorf("listing clients took %d queries, want one", q.count)
	}
}

type countClientQueries struct {
	db.Querier
	count int
}

func (q *countClientQueries) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	q.count++
	return q.Querier.Query(ctx, sql, args...)
}
