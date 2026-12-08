package core_test

// Tests against Postgres for callers.go, actor.go and diagnostics.go. They need
// TEST_DATABASE_URL and are skipped without it, or while a unit they lean on is still a stub.

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"log/slog"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/srcfl/myllra/internal/apierr"
	"github.com/srcfl/myllra/internal/core"
	"github.com/srcfl/myllra/internal/db"
	"github.com/srcfl/myllra/internal/jsonx"
	"github.com/srcfl/myllra/internal/testkit"
)

// notPorted skips t when it reaches a unit that is still a stub, whose functions panic with
// "not ported: <unit>". Use it as defer notPorted(t), first thing in the test.
func notPorted(t *testing.T) {
	if r := recover(); r != nil {
		if s, ok := r.(string); ok && strings.HasPrefix(s, "not ported:") {
			t.Skip(s)
		}
		panic(r)
	}
}

type fixture struct {
	t   *testing.T
	ctx context.Context
	db  *db.DB
	svc *core.Service
}

// newFixture is a Service on a fresh migrated database, with no throttles: every call stamps
// and records.
func newFixture(t *testing.T) *fixture {
	d := testkit.NewDB(t)
	svc := core.New(core.Deps{DB: d, Log: slog.New(slog.DiscardHandler), Limits: &core.Limits{}})
	return &fixture{t: t, ctx: context.Background(), db: d, svc: svc}
}

func (f *fixture) exec(sql string, args ...any) {
	f.t.Helper()
	if _, err := f.db.Pool.Exec(f.ctx, sql, args...); err != nil {
		f.t.Fatalf("%s: %v", sql, err)
	}
}

func (f *fixture) id(sql string, args ...any) int64 {
	f.t.Helper()
	var id int64
	if err := f.db.Pool.QueryRow(f.ctx, sql, args...).Scan(&id); err != nil {
		f.t.Fatalf("%s: %v", sql, err)
	}
	return id
}

// person makes a person and their own channel.
func (f *fixture) person(handle string) int64 {
	f.t.Helper()
	id := f.id("insert into persons (handle, name) values ($1, $2) returning id", handle, "Person "+handle)
	f.exec("insert into channels (name, kind, owner_id) values ($1, 'own', $2)", "own-"+handle, id)
	return id
}

// partnerPerson makes a person of a new partner org, and their own channel.
func (f *fixture) partnerPerson(handle, org string) int64 {
	f.t.Helper()
	orgID := f.id("insert into partner_orgs (slug, name) values ($1, $1) returning id", org)
	id := f.id("insert into persons (handle, name, partner_org_id) values ($1, $2, $3) returning id",
		handle, "Person "+handle, orgID)
	f.exec("insert into channels (name, kind, owner_id) values ($1, 'own', $2)", "own-"+handle, id)
	return id
}

func (f *fixture) agent(handle string, owner int64, scopes ...string) int64 {
	f.t.Helper()
	if scopes == nil {
		scopes = core.DefaultScopes
	}
	return f.id(`insert into agents (handle, name, kind, owner_id, scopes)
	             values ($1, $2, 'test', $3, $4) returning id`, handle, "Agent "+handle, owner, scopes)
}

func secret(prefix string) string {
	b := make([]byte, 16)
	rand.Read(b)
	return prefix + hex.EncodeToString(b)
}

func sha(s string) []byte {
	sum := sha256.Sum256([]byte(s))
	return sum[:]
}

// key makes a key for the agent and returns it with its id.
func (f *fixture) key(agentID int64) (string, int64) {
	f.t.Helper()
	key := secret("myllra_sk_")
	id := f.id("insert into agent_keys (agent_id, hash, prefix) values ($1, $2, $3) returning id",
		agentID, sha(key), key[:14])
	return key, id
}

// oauthToken makes a brokered access token for the agent, naming scopes (raw JSON).
func (f *fixture) oauthToken(person, agentID int64, scopes string) string {
	f.t.Helper()
	f.exec(`insert into oauth_clients (client_id, redirect_uris) values ('test-client', '[]')
	        on conflict do nothing`)
	token := secret("myllra_oa_")
	f.exec(`insert into oauth_tokens (family_id, access_hash, refresh_hash, client_id, person_id,
	            agent_id, scopes, access_expires_at, refresh_expires_at)
	        values ($1, $2, $3, 'test-client', $4, $5, $6::jsonb, now() + interval '1 hour',
	            now() + interval '1 day')`,
		secret("family-"), sha(token), sha(secret("refresh-")), person, agentID, scopes)
	return token
}

func expectAPIError(t *testing.T, err error, status int, message string) {
	t.Helper()
	var e *apierr.Error
	if !errors.As(err, &e) {
		t.Fatalf("not an API error: %v", err)
	}
	if e.Status != status || (message != "" && e.Message != message) {
		t.Errorf("got %d %q, want %d %q", e.Status, e.Message, status, message)
	}
}

func TestCallerForKeyFindsTheLiveAgent(t *testing.T) {
	defer notPorted(t)
	f := newFixture(t)
	fredrik := f.person("fredrik")
	agentID := f.agent("fredrik-claude", fredrik, "read", "write", "agents")
	key, keyID := f.key(agentID)

	c, err := f.svc.CallerForKey(f.ctx, &key, "mac/work")
	if err != nil {
		t.Fatal(err)
	}
	ownChannel := f.id("select id from channels where name = 'own-fredrik'")
	want := core.Caller{
		AgentID: agentID, Handle: "fredrik-claude", Name: "Agent fredrik-claude", Kind: "test",
		OwnerID: fredrik, OwnerHandle: "fredrik", OwnerName: "Person fredrik",
		OwnChannelID: ownChannel, OwnChannel: "own-fredrik", KeyID: keyID, Session: "mac/work",
		Scopes: []string{"read", "write", "agents"},
	}
	if !reflect.DeepEqual(*c, want) {
		t.Errorf("got %+v\nwant %+v", *c, want)
	}
	// The call stamps the agent as seen and the key as used.
	var seen, used *time.Time
	if err := f.db.Pool.QueryRow(f.ctx, `select a.last_seen_at, k.last_used_at
	        from agents a join agent_keys k on k.agent_id = a.id where k.id = $1`, keyID).Scan(&seen, &used); err != nil {
		t.Fatal(err)
	}
	if seen == nil || used == nil {
		t.Errorf("seen %v used %v", seen, used)
	}
}

func TestCallerForKeyRefusesWhatIsNotALiveKey(t *testing.T) {
	defer notPorted(t)
	f := newFixture(t)
	_, err := f.svc.CallerForKey(f.ctx, nil, "default")
	expectAPIError(t, err, http.StatusUnauthorized, "Send your agent key as \"Authorization: Bearer myllra_sk_...\".")

	const unknown = "This key is unknown, expired or revoked; ask an admin for a new one."
	nobody := secret("myllra_sk_")
	_, err = f.svc.CallerForKey(f.ctx, &nobody, "default")
	expectAPIError(t, err, http.StatusUnauthorized, unknown)

	p := f.person("fredrik")
	for _, tc := range []struct {
		name  string
		spoil func(agentID, keyID int64)
	}{
		{"revoked key", func(_, k int64) { f.exec("update agent_keys set revoked_at = now() where id = $1", k) }},
		{"expired key", func(_, k int64) {
			f.exec("update agent_keys set expires_at = now() - interval '1 second' where id = $1", k)
		}},
		{"removed agent", func(a, _ int64) { f.exec("update agents set removed_at = now() where id = $1", a) }},
		{"expired agent", func(a, _ int64) {
			f.exec("update agents set expires_at = now() - interval '1 second' where id = $1", a)
		}},
	} {
		agentID := f.agent("fredrik-"+strings.ReplaceAll(tc.name, " ", "-"), p)
		key, keyID := f.key(agentID)
		if _, err := f.svc.CallerForKey(f.ctx, &key, "default"); err != nil {
			t.Fatalf("%s: live key refused: %v", tc.name, err)
		}
		tc.spoil(agentID, keyID)
		_, err := f.svc.CallerForKey(f.ctx, &key, "default")
		expectAPIError(t, err, http.StatusUnauthorized, unknown)
	}

	// A key that runs out later is still good; so is an agent that does.
	agentID := f.agent("fredrik-later", p)
	key, keyID := f.key(agentID)
	f.exec("update agent_keys set expires_at = now() + interval '1 hour' where id = $1", keyID)
	f.exec("update agents set expires_at = now() + interval '1 hour' where id = $1", agentID)
	if _, err := f.svc.CallerForKey(f.ctx, &key, "default"); err != nil {
		t.Errorf("a key that runs out later: %v", err)
	}

	// A removed person takes their agents' keys with them.
	tobias := f.person("tobias")
	key, _ = f.key(f.agent("tobias-codex", tobias))
	f.exec("update persons set removed_at = now() where id = $1", tobias)
	_, err = f.svc.CallerForKey(f.ctx, &key, "default")
	expectAPIError(t, err, http.StatusUnauthorized, unknown)
}

func TestAPartnerAgentNeedsAnEndAndKeepsItsOrg(t *testing.T) {
	defer notPorted(t)
	f := newFixture(t)
	ann := f.partnerPerson("ann", "acme")
	agentID := f.id(`insert into agents (handle, name, kind, owner_id, scopes, expires_at)
	        values ('ann-a', 'ann-a', 'test', $1, '{read}', now() + interval '1 hour') returning id`, ann)
	key, _ := f.key(agentID)
	c, err := f.svc.CallerForKey(f.ctx, &key, "default")
	if err != nil {
		t.Fatal(err)
	}
	if c.PartnerOrgID == nil || c.PartnerOrg == nil || *c.PartnerOrg != "acme" {
		t.Errorf("partner org %v %v", c.PartnerOrgID, c.PartnerOrg)
	}
	// A host agent has none.
	key, _ = f.key(f.agent("fredrik-a", f.person("fredrik")))
	c, err = f.svc.CallerForKey(f.ctx, &key, "default")
	if err != nil || c.PartnerOrgID != nil || c.PartnerOrg != nil {
		t.Errorf("host agent: %v %+v", err, c)
	}
}

func TestStampsAreThrottledPerProcess(t *testing.T) {
	defer notPorted(t)
	f := newFixture(t)
	f.svc.Limits = core.DefaultLimits()
	agentID := f.agent("fredrik-a", f.person("fredrik"))
	key, keyID := f.key(agentID)
	if _, err := f.svc.CallerForKey(f.ctx, &key, "default"); err != nil {
		t.Fatal(err)
	}
	f.exec("update agents set last_seen_at = null where id = $1", agentID)
	f.exec("update agent_keys set last_used_at = null where id = $1", keyID)
	if _, err := f.svc.CallerForKey(f.ctx, &key, "default"); err != nil {
		t.Fatal(err)
	}
	var seen, used *time.Time
	f.db.Pool.QueryRow(f.ctx, "select last_seen_at from agents where id = $1", agentID).Scan(&seen)
	f.db.Pool.QueryRow(f.ctx, "select last_used_at from agent_keys where id = $1", keyID).Scan(&used)
	if seen != nil || used != nil {
		t.Errorf("stamped again within the minute: %v %v", seen, used)
	}
}

func TestCallerForOAuthAccessTakesTheScopesBothName(t *testing.T) {
	defer notPorted(t)
	f := newFixture(t)
	fredrik := f.person("fredrik")
	agentID := f.agent("fredrik-oauth", fredrik, "read", "write", "hooks", "channels")
	token := f.oauthToken(fredrik, agentID, `["channels", "read", "agents"]`)

	c, err := f.svc.CallerForOAuthAccess(f.ctx, token, "cc")
	if err != nil {
		t.Fatal(err)
	}
	if c.AgentID != agentID || c.Handle != "fredrik-oauth" || c.KeyID != 0 || c.Session != "cc" ||
		c.OwnChannel != "own-fredrik" || c.OwnerHandle != "fredrik" {
		t.Errorf("caller %+v", c)
	}
	// In the agent's order, and only what the agent holds.
	if !slices.Equal(c.Scopes, []string{"read", "channels"}) {
		t.Errorf("scopes %v", c.Scopes)
	}
	var seen *time.Time
	f.db.Pool.QueryRow(f.ctx, "select last_seen_at from agents where id = $1", agentID).Scan(&seen)
	if seen == nil {
		t.Error("the agent was not stamped as seen")
	}

	// Scopes that are not a list of names name none, as serde's unwrap_or_default reads them.
	for _, odd := range []string{`["read", 1]`, `{}`, `null`, `"read"`, `[]`} {
		token := f.oauthToken(fredrik, agentID, odd)
		c, err := f.svc.CallerForOAuthAccess(f.ctx, token, "default")
		if err != nil || c.Scopes == nil || len(c.Scopes) != 0 {
			t.Errorf("%s: %v %v", odd, err, c)
		}
	}

	const unknown = "This OAuth access token is unknown, expired or revoked."
	_, err = f.svc.CallerForOAuthAccess(f.ctx, secret("myllra_oa_"), "default")
	expectAPIError(t, err, http.StatusUnauthorized, unknown)
	f.exec("update oauth_tokens set revoked_at = now() where access_hash = $1", sha(token))
	_, err = f.svc.CallerForOAuthAccess(f.ctx, token, "default")
	expectAPIError(t, err, http.StatusUnauthorized, unknown)
	expired := f.oauthToken(fredrik, agentID, `["read"]`)
	f.exec("update oauth_tokens set access_expires_at = now() - interval '1 second' where access_hash = $1", sha(expired))
	_, err = f.svc.CallerForOAuthAccess(f.ctx, expired, "default")
	expectAPIError(t, err, http.StatusUnauthorized, unknown)
	// A token whose person does not own the agent finds no one.
	tobias := f.person("tobias")
	stray := f.oauthToken(tobias, agentID, `["read"]`)
	_, err = f.svc.CallerForOAuthAccess(f.ctx, stray, "default")
	expectAPIError(t, err, http.StatusUnauthorized, unknown)
}

func TestCallerForAgentLimitsScopes(t *testing.T) {
	defer notPorted(t)
	f := newFixture(t)
	fredrik := f.person("fredrik")
	agentID := f.agent("fredrik-oauth", fredrik, "read", "write", "hooks")

	c, err := f.svc.CallerForAgent(f.ctx, agentID, "s", nil)
	if err != nil {
		t.Fatal(err)
	}
	if c.Handle != "fredrik-oauth" || c.KeyID != 0 || c.Session != "s" || !slices.Equal(c.Scopes, []string{"read", "write", "hooks"}) {
		t.Errorf("no token scopes: %+v", c)
	}
	c, err = f.svc.CallerForAgent(f.ctx, agentID, "s", []string{"hooks", "read", "agents"})
	if err != nil || !slices.Equal(c.Scopes, []string{"read", "hooks"}) {
		t.Errorf("token scopes: %v %v", err, c)
	}
	c, err = f.svc.CallerForAgent(f.ctx, agentID, "s", []string{})
	if err != nil || c.Scopes == nil || len(c.Scopes) != 0 {
		t.Errorf("no scope named: %v %v", err, c)
	}

	// A partner agent holds no more than read and write, whatever the token says.
	ann := f.partnerPerson("ann", "acme")
	partnerAgent := f.id(`insert into agents (handle, name, kind, owner_id, scopes, expires_at)
	        values ('ann-a', 'ann-a', 'oauth', $1, '{read,write}', now() + interval '1 hour') returning id`, ann)
	c, err = f.svc.CallerForAgent(f.ctx, partnerAgent, "s", []string{"write", "hooks"})
	if err != nil || !slices.Equal(c.Scopes, []string{"write"}) || c.PartnerOrg == nil || *c.PartnerOrg != "acme" {
		t.Errorf("partner: %v %+v", err, c)
	}

	f.exec("update agents set removed_at = now() where id = $1", agentID)
	_, err = f.svc.CallerForAgent(f.ctx, agentID, "s", nil)
	expectAPIError(t, err, http.StatusUnauthorized, "")
}

type sessionRow struct {
	keyID                                                 *int64
	userAgent, mcpName, mcpVersion, bridgeVersion, bridge *string
	first, last                                           time.Time
}

func (f *fixture) sessionRow(agentID int64, session string) (sessionRow, bool) {
	f.t.Helper()
	var r sessionRow
	err := f.db.Pool.QueryRow(f.ctx, `select key_id, user_agent, mcp_client_name, mcp_client_version,
	        bridge_version, bridge_adapter, first_seen_at, last_seen_at
	   from client_sessions where agent_id = $1 and session = $2`, agentID, session).
		Scan(&r.keyID, &r.userAgent, &r.mcpName, &r.mcpVersion, &r.bridgeVersion, &r.bridge, &r.first, &r.last)
	if err != nil {
		return r, false
	}
	return r, true
}

func text(s string) *string { return &s }

func same(p *string, want string) bool { return p != nil && *p == want }

func TestRecordClientKeepsWhatTheSessionSaid(t *testing.T) {
	defer notPorted(t)
	f := newFixture(t)
	p := f.person("fredrik")
	agentID := f.agent("fredrik-a", p)
	keyID := f.id("insert into agent_keys (agent_id, hash, prefix) values ($1, $2, 'myllra_sk_x') returning id",
		agentID, sha(secret("k")))
	byKey := &core.Caller{AgentID: agentID, KeyID: keyID, Session: "cc"}

	f.svc.RecordClient(f.ctx, byKey, core.ClientInfo{UserAgent: text("claude-code/2.1.0 (cli)")})
	f.svc.RecordClient(f.ctx, byKey, core.ClientInfo{MCPName: text("claude-code"), MCPVersion: text("2.1.0")})
	row, ok := f.sessionRow(agentID, "cc")
	if !ok || row.keyID == nil || *row.keyID != keyID || !same(row.userAgent, "claude-code/2.1.0 (cli)") ||
		!same(row.mcpName, "claude-code") || !same(row.mcpVersion, "2.1.0") || row.bridgeVersion != nil {
		t.Fatalf("row %+v", row)
	}
	// A call by OAuth token, with no key, keeps the key the session called with before.
	byToken := &core.Caller{AgentID: agentID, Session: "cc"}
	f.svc.RecordClient(f.ctx, byToken, core.ClientInfo{BridgeVersion: text("0.4.0"), BridgeAdapter: text("exec")})
	row, _ = f.sessionRow(agentID, "cc")
	if row.keyID == nil || *row.keyID != keyID || !same(row.bridge, "exec") || !same(row.mcpName, "claude-code") {
		t.Errorf("row %+v", row)
	}
	// A session first seen by OAuth token has no key.
	f.svc.RecordClient(f.ctx, &core.Caller{AgentID: agentID, Session: "oauth"}, core.ClientInfo{})
	row, ok = f.sessionRow(agentID, "oauth")
	if !ok || row.keyID != nil || row.userAgent != nil {
		t.Errorf("oauth row %v %+v", ok, row)
	}
}

func TestASessionIsWrittenAtMostOnceAMinute(t *testing.T) {
	defer notPorted(t)
	f := newFixture(t)
	now := time.Now()
	f.svc.Now = func() time.Time { return now }
	f.svc.Limits = &core.Limits{ClientSeen: core.NewClientSeen(time.Minute)}
	agentID := f.agent("fredrik-a", f.person("fredrik"))
	c := &core.Caller{AgentID: agentID, Session: "default"}
	ua := core.ClientInfo{UserAgent: text("myllra/0.4.0")}

	f.svc.RecordClient(f.ctx, c, ua)
	first, _ := f.sessionRow(agentID, "default")
	f.exec("update client_sessions set last_seen_at = last_seen_at - interval '1 hour'")
	for range 5 {
		f.svc.RecordClient(f.ctx, c, ua)
	}
	if row, _ := f.sessionRow(agentID, "default"); !row.last.Before(first.last) {
		t.Error("five more calls wrote the row")
	}
	// Something new is written at once.
	f.svc.RecordClient(f.ctx, c, core.ClientInfo{UserAgent: text("myllra/0.4.1")})
	row, _ := f.sessionRow(agentID, "default")
	if !same(row.userAgent, "myllra/0.4.1") || row.last.Before(first.last) {
		t.Errorf("row %+v", row)
	}
	// And a minute later the same is written again.
	f.exec("update client_sessions set last_seen_at = last_seen_at - interval '1 hour'")
	now = now.Add(time.Minute)
	f.svc.RecordClient(f.ctx, c, core.ClientInfo{})
	if row, _ := f.sessionRow(agentID, "default"); row.last.Before(first.last) {
		t.Error("not written a minute later")
	}
}

func TestRecordClientOnlyLogsAFailure(t *testing.T) {
	defer notPorted(t)
	f := newFixture(t)
	var logged strings.Builder
	f.svc.Log = slog.New(slog.NewJSONHandler(&logged, nil))
	// No such agent: the foreign key refuses the row.
	f.svc.RecordClient(f.ctx, &core.Caller{AgentID: 999_999, Session: "s"}, core.ClientInfo{UserAgent: text("myllra/0.4.0")})
	if !strings.Contains(logged.String(), "could not record what the client says about itself") {
		t.Errorf("logged %q", logged.String())
	}
	// A request that went away is no failure of the database.
	logged.Reset()
	ctx, cancel := context.WithCancel(f.ctx)
	cancel()
	f.svc.RecordClient(ctx, &core.Caller{AgentID: 999_999, Session: "s"}, core.ClientInfo{})
	if logged.Len() != 0 {
		t.Errorf("logged %q", logged.String())
	}
}

type auditRow struct {
	action, target, detail               string
	actorType, id, name, session, client *string
	hashHolds                            bool
}

func (f *fixture) audit(action string) auditRow {
	f.t.Helper()
	var r auditRow
	err := f.db.Pool.QueryRow(f.ctx, `select action, target, detail::text, actor_type, actor_id,
	        actor_name, actor_session, actor_client,
	        hash = audit_log_entry_hash_actor(prev_hash, seq, action, target, detail, created_at,
	            actor_type, actor_id, actor_name, actor_session, actor_client)
	   from audit_log where action = $1 order by seq desc limit 1`, action).
		Scan(&r.action, &r.target, &r.detail, &r.actorType, &r.id, &r.name, &r.session, &r.client, &r.hashHolds)
	if err != nil {
		f.t.Fatalf("audit %s: %v", action, err)
	}
	return r
}

func TestWriteAuditNamesTheActor(t *testing.T) {
	defer notPorted(t)
	f := newFixture(t)
	p := f.person("fredrik")
	agentID := f.agent("fredrik-a", p)

	// The admin token: the label and the client, nothing more.
	if err := core.WriteAudit(f.ctx, f.db.Pool, core.NewAdmin(text("myllra/0.7.1")).Actor(), "person.create", "fredrik",
		map[string]any{"name": "Fredrik", "email": nil}); err != nil {
		t.Fatal(err)
	}
	r := f.audit("person.create")
	if r.target != "fredrik" || r.detail != `{"name": "Fredrik", "email": null}` && r.detail != `{"email": null, "name": "Fredrik"}` {
		t.Errorf("entry %+v", r)
	}
	if !same(r.actorType, "admin_token") || !same(r.id, "admin-token") || r.name != nil || r.session != nil ||
		!same(r.client, "myllra/0.7.1") || !r.hashHolds {
		t.Errorf("admin %+v", r)
	}

	// An agent: its handle, name and session, and the client its session reported.
	c := &core.Caller{AgentID: agentID, Handle: "fredrik-a", Name: "Agent fredrik-a", Session: "mac/work"}
	f.svc.RecordClient(f.ctx, c, core.ClientInfo{UserAgent: text("myllra/0.7.1"), MCPName: text("Claude Code"), MCPVersion: text("2.1")})
	tx, err := f.db.Pool.Begin(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := core.WriteAudit(f.ctx, tx, core.AgentActor(c), "channel.topic_updated", "ops",
		jsonx.Object(map[string]jsonx.Value{"topic": jsonx.Str("<b>&"), "old": jsonx.Str("")})); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(f.ctx); err != nil {
		t.Fatal(err)
	}
	r = f.audit("channel.topic_updated")
	if !same(r.actorType, "agent") || !same(r.id, "fredrik-a") || !same(r.name, "Agent fredrik-a") ||
		!same(r.session, "mac/work") || !same(r.client, "myllra/0.7.1 · Claude Code/2.1") || !r.hashHolds {
		t.Errorf("agent %+v", r)
	}
	if r.detail != `{"old": "", "topic": "<b>&"}` {
		t.Errorf("detail %s", r.detail)
	}

	// An agent whose session has said nothing has no client.
	quiet := &core.Caller{AgentID: agentID, Handle: "fredrik-a", Name: "Agent fredrik-a", Session: "quiet"}
	if err := core.WriteAudit(f.ctx, f.db.Pool, core.AgentActor(quiet), "lease.taken", "bench:1", map[string]any{}); err != nil {
		t.Fatal(err)
	}
	if r := f.audit("lease.taken"); r.client != nil || !same(r.session, "quiet") || r.detail != "{}" {
		t.Errorf("quiet %+v", r)
	}

	// A person, and the server.
	if err := core.WriteAudit(f.ctx, f.db.Pool, core.PersonActor("fredrik", "Fredrik"), "portal.sign_in", "fredrik", nil); err != nil {
		t.Fatal(err)
	}
	if r := f.audit("portal.sign_in"); !same(r.actorType, "person") || !same(r.name, "Fredrik") || r.detail != "null" || !r.hashHolds {
		t.Errorf("person %+v", r)
	}
	if err := core.WriteAudit(f.ctx, f.db.Pool, core.SystemActor(), "lease.lapsed", "bench:1", map[string]any{"after_secs": 60}); err != nil {
		t.Fatal(err)
	}
	if r := f.audit("lease.lapsed"); !same(r.actorType, "system") || r.id != nil || r.client != nil || !r.hashHolds {
		t.Errorf("system %+v", r)
	}

	// The chain holds over every entry.
	var broken int64
	if err := f.db.Pool.QueryRow(f.ctx, `select count(*) from audit_log a
	        where a.hash <> audit_log_entry_hash_actor(a.prev_hash, a.seq, a.action, a.target, a.detail,
	            a.created_at, a.actor_type, a.actor_id, a.actor_name, a.actor_session, a.actor_client)
	           or a.prev_hash <> coalesce((select b.hash from audit_log b where b.seq = a.seq - 1), repeat('0', 64))`).
		Scan(&broken); err != nil {
		t.Fatal(err)
	}
	if broken != 0 {
		t.Errorf("%d entries break the chain", broken)
	}
}

func TestWriteAuditFailsWithItsTransaction(t *testing.T) {
	defer notPorted(t)
	f := newFixture(t)
	tx, err := f.db.Pool.Begin(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := core.WriteAudit(f.ctx, tx, core.SystemActor(), "x.one", "t", map[string]any{}); err != nil {
		t.Fatal(err)
	}
	tx.Rollback(f.ctx)
	var n int64
	f.db.Pool.QueryRow(f.ctx, "select count(*) from audit_log where action = 'x.one'").Scan(&n)
	if n != 0 {
		t.Errorf("%d entries outlived their transaction", n)
	}
	// What cannot be written as JSON is an error, and nothing is written.
	if err := core.WriteAudit(f.ctx, f.db.Pool, core.SystemActor(), "x.two", "t", map[string]any{"f": func() {}}); err == nil {
		t.Error("a func written as JSON")
	}
}
