package auth_test

// The Authenticator against Postgres: what a request's headers make of a key or token, the
// Myllra-Agent check and the client record. These need TEST_DATABASE_URL and are skipped
// without it, or while a unit they lean on is still a stub.

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"

	"github.com/srcfl/myllra/internal/apierr"
	"github.com/srcfl/myllra/internal/auth"
	"github.com/srcfl/myllra/internal/core"
	"github.com/srcfl/myllra/internal/db"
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

// never lets every failure through; these tests are not about the limit.
type never struct{}

func (never) Hit(netip.Addr) (uint64, bool) { return 0, true }

type fixture struct {
	t    *testing.T
	ctx  context.Context
	db   *db.DB
	auth *auth.Authenticator
}

func newFixture(t *testing.T) *fixture {
	d := testkit.NewDB(t)
	svc := core.New(core.Deps{DB: d, Log: slog.New(slog.DiscardHandler), Limits: &core.Limits{}})
	return &fixture{t: t, ctx: context.Background(), db: d, auth: auth.NewWithCounter(svc, auth.Config{}, never{})}
}

func (f *fixture) id(sql string, args ...any) int64 {
	f.t.Helper()
	var id int64
	if err := f.db.Pool.QueryRow(f.ctx, sql, args...).Scan(&id); err != nil {
		f.t.Fatalf("%s: %v", sql, err)
	}
	return id
}

func (f *fixture) exec(sql string, args ...any) {
	f.t.Helper()
	if _, err := f.db.Pool.Exec(f.ctx, sql, args...); err != nil {
		f.t.Fatalf("%s: %v", sql, err)
	}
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

// personWithAgent makes a person, their own channel and an agent, and returns the agent's id.
func (f *fixture) personWithAgent(person, agent string) (personID, agentID int64) {
	f.t.Helper()
	personID = f.id("insert into persons (handle, name) values ($1, $1) returning id", person)
	f.exec("insert into channels (name, kind, owner_id) values ($1, 'own', $2)", "own-"+person, personID)
	return personID, f.agent(agent, personID)
}

func (f *fixture) agent(handle string, owner int64) int64 {
	f.t.Helper()
	return f.id("insert into agents (handle, name, kind, owner_id) values ($1, $1, 'test', $2) returning id",
		handle, owner)
}

func (f *fixture) key(agentID int64) string {
	f.t.Helper()
	key := secret("myllra_sk_")
	f.id("insert into agent_keys (agent_id, hash, prefix) values ($1, $2, $3) returning id", agentID, sha(key), key[:14])
	return key
}

func (f *fixture) oauthToken(prefix string, person, agentID int64) string {
	f.t.Helper()
	f.exec("insert into oauth_clients (client_id, redirect_uris) values ('c', '[]') on conflict do nothing")
	token := secret(prefix)
	f.exec(`insert into oauth_tokens (family_id, access_hash, refresh_hash, client_id, person_id,
	            agent_id, scopes, access_expires_at, refresh_expires_at)
	        values ($1, $2, $3, 'c', $4, $5, '["read", "write"]', now() + interval '1 hour',
	            now() + interval '1 day')`, secret("f"), sha(token), sha(secret("r")), person, agentID)
	return token
}

func request(pairs ...string) *http.Request {
	r := httptest.NewRequest(http.MethodGet, "/api/v1/me", nil)
	for i := 0; i+1 < len(pairs); i += 2 {
		r.Header.Add(pairs[i], pairs[i+1])
	}
	return r
}

func expectStatus(t *testing.T, err error, status int, message string) {
	t.Helper()
	var e *apierr.Error
	if !errors.As(err, &e) {
		t.Fatalf("not an API error: %v", err)
	}
	if e.Status != status || (message != "" && e.Message != message) {
		t.Errorf("got %d %q, want %d %q", e.Status, e.Message, status, message)
	}
}

func (f *fixture) sessions() int64 {
	return f.id("select count(*) from client_sessions")
}

// tests/auth.rs a_key_sent_under_another_agents_name_is_403_and_does_nothing
func TestAKeySentUnderAnotherAgentsNameIs403AndDoesNothing(t *testing.T) {
	defer notPorted(t)
	f := newFixture(t)
	fredrik, _ := f.personWithAgent("fredrik", "fredrik-claude")
	f.agent("fredrik-agy", fredrik)
	key := f.key(f.id("select id from agents where handle = 'fredrik-claude'"))

	_, err := f.auth.Caller(request("Authorization", "Bearer "+key, "Myllra-Agent", "fredrik-agy"))
	expectStatus(t, err, http.StatusForbidden,
		"This key belongs to fredrik-claude, not to the agent the request names in Myllra-Agent (--agent on the command line).")
	if n := f.sessions(); n != 0 {
		t.Errorf("a refused call recorded %d sessions", n)
	}
	// The right name passes, whatever its case, and so does a call that names no one.
	for _, name := range []string{"fredrik-claude", "Fredrik-Claude", " fredrik-claude ", ""} {
		c, err := f.auth.Caller(request("Authorization", "Bearer "+key, "Myllra-Agent", name))
		if err != nil || c.Handle != "fredrik-claude" {
			t.Errorf("%q: %v", name, err)
		}
	}
	// The old header name is read too.
	_, err = f.auth.Caller(request("Authorization", "Bearer "+key, "Myller-Agent", "nobody-at-all"))
	expectStatus(t, err, http.StatusForbidden, "")
	// A wrong key stays a 401 whatever name comes with it: the name is checked after the key.
	_, err = f.auth.Caller(request("Authorization", "Bearer myllra_sk_not-a-real-key", "Myllra-Agent", "fredrik-claude"))
	expectStatus(t, err, http.StatusUnauthorized, "This key is unknown, expired or revoked; ask an admin for a new one.")
}

func TestABrokeredTokenFindsItsAgentUnderEitherName(t *testing.T) {
	defer notPorted(t)
	f := newFixture(t)
	fredrik, agentID := f.personWithAgent("fredrik", "fredrik-oauth")
	for _, prefix := range []string{"myllra_oa_", "myller_oa_"} {
		token := f.oauthToken(prefix, fredrik, agentID)
		c, err := f.auth.Caller(request("Authorization", "Bearer "+token, "Myllra-Session", "cc"))
		if err != nil {
			t.Fatalf("%s: %v", prefix, err)
		}
		if c.Handle != "fredrik-oauth" || c.KeyID != 0 || c.Session != "cc" || strings.Join(c.Scopes, ",") != "read,write" {
			t.Errorf("%s: %+v", prefix, c)
		}
		_, err = f.auth.Caller(request("Authorization", "Bearer "+token, "Myllra-Agent", "fredrik-other"))
		expectStatus(t, err, http.StatusForbidden, "")
	}
	_, err := f.auth.Caller(request("Authorization", "Bearer "+secret("myllra_oa_")))
	expectStatus(t, err, http.StatusUnauthorized, "This OAuth access token is unknown, expired or revoked.")
	// Without external OAuth, any other bearer token is read as a key.
	_, err = f.auth.Caller(request("Authorization", "Bearer some-jwt.from.elsewhere"))
	expectStatus(t, err, http.StatusUnauthorized, "This key is unknown, expired or revoked; ask an admin for a new one.")
}

// tests/diagnostics.rs a_failed_call_records_nothing, and what a passing call records.
func TestOnlyAPassingCallRecordsItsClient(t *testing.T) {
	defer notPorted(t)
	f := newFixture(t)
	_, agentID := f.personWithAgent("fredrik", "fredrik-a")
	key := f.key(agentID)

	_, err := f.auth.Caller(request("Authorization", "Bearer myllra_sk_nottherealkey", "User-Agent", "myllra/0.4.0"))
	expectStatus(t, err, http.StatusUnauthorized, "")
	if n := f.sessions(); n != 0 {
		t.Fatalf("a failed call recorded %d sessions", n)
	}

	_, err = f.auth.Caller(request("Authorization", "Bearer "+key, "Myllra-Session", "macmini-bridge",
		"User-Agent", "myllra/0.3.1", "Myllra-Bridge", "0.3.1; adapter=claude,antigravity", "X-Forwarded-For", "203.0.113.9"))
	if err != nil {
		t.Fatal(err)
	}
	var row string
	if err := f.db.Pool.QueryRow(f.ctx, `select concat_ws('|', session, user_agent, bridge_version, bridge_adapter,
	        key_id is not null) from client_sessions`).Scan(&row); err != nil {
		t.Fatal(err)
	}
	if row != "macmini-bridge|myllra/0.3.1|0.3.1|claude,antigravity|t" {
		t.Errorf("row %q", row)
	}
	var all string
	f.db.Pool.QueryRow(f.ctx, "select string_agg(to_jsonb(cs)::text, '') from client_sessions cs").Scan(&all)
	if strings.Contains(all, "203.0.113.9") || strings.Contains(all, "192.0.2.1") || strings.Contains(all, key) {
		t.Errorf("more than the client's text is stored: %s", all)
	}

	// MCP works out its own session; the headers still say what the client is.
	c, err := f.auth.CallerWithSession(f.ctx, http.Header{"Authorization": {"Bearer " + key}, "User-Agent": {"claude-code/2.1.0"}}, "mcp")
	if err != nil || c.Session != "mcp" {
		t.Fatalf("%v %+v", err, c)
	}
	var ua string
	f.db.Pool.QueryRow(f.ctx, "select user_agent from client_sessions where session = 'mcp'").Scan(&ua)
	if ua != "claude-code/2.1.0" {
		t.Errorf("mcp user agent %q", ua)
	}
}
