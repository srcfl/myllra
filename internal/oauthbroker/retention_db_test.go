package oauthbroker_test

import (
	"context"
	"encoding/hex"
	"log/slog"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/srcfl/myllra/internal/core"
	"github.com/srcfl/myllra/internal/db"
	"github.com/srcfl/myllra/internal/oauthbroker"
	"github.com/srcfl/myllra/internal/testkit"
	"github.com/srcfl/myllra/internal/tokens"
)

// The purge of sign-in rows, against Postgres. It needs TEST_DATABASE_URL.

type retention struct {
	db  *db.DB
	ctx context.Context
	now time.Time
	// person and agent are whom the codes, tokens and sessions belong to.
	person, agent int64
}

func newRetention(t *testing.T) *retention {
	t.Helper()
	t.Parallel()
	r := &retention{db: testkit.NewDB(t), ctx: context.Background(), now: time.Now()}
	if err := r.db.Pool.QueryRow(r.ctx, "insert into persons (handle, name) values ('fredrik', 'Fredrik') returning id").Scan(&r.person); err != nil {
		t.Fatal(err)
	}
	r.exec(t, "insert into channels (name, kind, owner_id) values ('own-fredrik', 'own', $1)", r.person)
	if err := r.db.Pool.QueryRow(r.ctx,
		"insert into agents (handle, name, kind, owner_id, scopes) values ('fredrik-mcp', 'fredrik-mcp', 'mcp', $1, $2) returning id",
		r.person, core.DefaultScopes).Scan(&r.agent); err != nil {
		t.Fatal(err)
	}
	return r
}

func (r *retention) exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	if _, err := r.db.Pool.Exec(r.ctx, sql, args...); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
}

// ago is the time d before now.
func (r *retention) ago(d time.Duration) time.Time { return r.now.Add(-d) }

// in is the time d after now.
func (r *retention) in(d time.Duration) time.Time { return r.now.Add(d) }

const day = 24 * time.Hour

func (r *retention) client(t *testing.T, id string, registered time.Time, usedAt *time.Time) {
	t.Helper()
	r.exec(t, `insert into oauth_clients (client_id, redirect_uris, created_at, used_at)
               values ($1, '["https://claude.ai/api/mcp/auth_callback"]', $2, $3)`, id, registered, usedAt)
}

func (r *retention) portalFlow(t *testing.T, id string, expires time.Time) {
	t.Helper()
	r.exec(t, `insert into oauth_flows (id, flow_kind, google_verifier, nonce, expires_at)
               values ($1, 'portal', 'v', 'n', $2)`, id, expires)
}

func (r *retention) clientFlow(t *testing.T, id, client string, expires time.Time) {
	t.Helper()
	r.exec(t, `insert into oauth_flows (id, flow_kind, client_id, redirect_uri, code_challenge,
                   google_verifier, nonce, expires_at)
               values ($1, 'oauth', $2, 'https://claude.ai/api/mcp/auth_callback', 'c', 'v', 'n', $3)`,
		id, client, expires)
}

func (r *retention) choice(t *testing.T, id, client string, expires time.Time) {
	t.Helper()
	hash := tokens.Hash(id)
	r.exec(t, `insert into oauth_agent_choices (id_hash, csrf_token, client_id, redirect_uri,
                   code_challenge, person_id, expires_at)
               values ($1, 'csrf', $2, 'https://claude.ai/api/mcp/auth_callback', 'c', $3, $4)`,
		hash[:], client, r.person, expires)
}

func (r *retention) code(t *testing.T, code, client string, expires time.Time, used *time.Time) {
	t.Helper()
	hash := tokens.Hash(code)
	r.exec(t, `insert into oauth_codes (code_hash, client_id, redirect_uri, code_challenge,
                   person_id, agent_id, expires_at, used_at)
               values ($1, $2, 'https://claude.ai/api/mcp/auth_callback', 'c', $3, $4, $5, $6)`,
		hash[:], client, r.person, r.agent, expires, used)
}

func (r *retention) session(t *testing.T, token string, expires time.Time) {
	t.Helper()
	hash := tokens.Hash(token)
	r.exec(t, "insert into web_sessions (token_hash, person_id, csrf_token, expires_at) values ($1, $2, 'csrf', $3)",
		hash[:], r.person, expires)
}

// token is one token pair of family, named by its refresh token: issued at issued, good for
// the broker's hour and 30 days from then, and revoked when revoked is not nil.
func (r *retention) token(t *testing.T, family, refresh, client string, issued time.Time, revoked *time.Time) {
	t.Helper()
	access, refreshHash := tokens.Hash("access-of-"+refresh), tokens.Hash(refresh)
	r.exec(t, `insert into oauth_tokens (family_id, access_hash, refresh_hash, client_id, person_id,
                   agent_id, scopes, access_expires_at, refresh_expires_at, revoked_at, created_at)
               values ($1, $2, $3, $4, $5, $6, '["read"]', $7, $8, $9, $10)`,
		family, access[:], refreshHash[:], client, r.person, r.agent,
		issued.Add(time.Hour), issued.Add(30*day), revoked, issued)
}

// left is what a column of a table holds, sorted.
func (r *retention) left(t *testing.T, sql string) []string {
	t.Helper()
	rows, err := r.db.Pool.Query(r.ctx, sql)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatal(err)
		}
		out = append(out, s)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	slices.Sort(out)
	return out
}

func (r *retention) wantLeft(t *testing.T, what, sql string, want ...string) {
	t.Helper()
	slices.Sort(want)
	if got := r.left(t, sql); !slices.Equal(got, want) {
		t.Errorf("%s left: %q, want %q", what, got, want)
	}
}

func (r *retention) purge(t *testing.T, batch int) oauthbroker.Purged {
	t.Helper()
	n, err := oauthbroker.Purge(r.ctx, r.db, r.now, batch)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func ptr(t time.Time) *time.Time { return &t }

// What can never be used again goes; everything that still can stays.
func TestThePurgeDeletesWhatCanNoLongerBeUsed(t *testing.T) {
	r := newRetention(t)
	late := oauthbroker.SpentGrace + time.Minute

	// Clients. used_at marks the ones that got a code; ones a build from before it signed in
	// through have a code or a token and no mark.
	r.client(t, "fresh", r.ago(time.Hour), nil)
	r.client(t, "never-used", r.ago(2*day), nil)
	r.client(t, "used", r.ago(400*day), ptr(r.ago(399*day)))
	r.client(t, "code-before-the-mark", r.ago(2*day), nil)
	r.client(t, "token-before-the-mark", r.ago(90*day), nil)
	r.client(t, "picking", r.ago(2*day), nil)

	// Flows: a sign-in does not keep a client that never got a code, since anyone may start one.
	r.portalFlow(t, "portal-ran-out", r.ago(late))
	r.portalFlow(t, "portal-just-ran-out", r.ago(time.Minute))
	r.portalFlow(t, "portal-live", r.in(5*time.Minute))
	r.clientFlow(t, "used-ran-out", "used", r.ago(late))
	r.clientFlow(t, "used-live", "used", r.in(5*time.Minute))
	r.clientFlow(t, "never-used-live", "never-used", r.in(5*time.Minute))
	r.clientFlow(t, "fresh-live", "fresh", r.in(5*time.Minute))

	// Picks: one under way keeps its client.
	r.choice(t, "pick-ran-out", "used", r.ago(late))
	r.choice(t, "pick-live", "picking", r.in(5*time.Minute))

	// Codes.
	r.code(t, "code-ran-out", "used", r.ago(late), nil)
	r.code(t, "code-used-long-ago", "used", r.ago(late), ptr(r.ago(late)))
	r.code(t, "code-just-used", "used", r.in(4*time.Minute), ptr(r.ago(time.Minute)))
	r.code(t, "code-live", "used", r.in(4*time.Minute), nil)
	r.code(t, "code-of-an-old-build", "code-before-the-mark", r.ago(late), ptr(r.ago(late)))

	// Portal sessions.
	r.session(t, "session-ran-out", r.ago(late))
	r.session(t, "session-just-ran-out", r.ago(time.Minute))
	r.session(t, "session-live", r.in(time.Hour))

	// Token families.
	grace := oauthbroker.FamilyGrace
	// dead: rotated, and then its last token ran out longer than the grace ago.
	r.token(t, "dead", "dead-1", "used", r.ago(70*day), ptr(r.ago(69*day)))
	r.token(t, "dead", "dead-2", "used", r.ago(69*day), nil)
	// revoked: revoked whole longer than the grace ago, though its tokens had time left.
	r.token(t, "revoked", "revoked-1", "used", r.ago(grace+2*day), ptr(r.ago(grace+day)))
	// live: refreshed every few weeks, so its first tokens were rotated long ago; they stay, so
	// that one used again still revokes the family.
	r.token(t, "live", "live-1", "used", r.ago(90*day), ptr(r.ago(65*day)))
	r.token(t, "live", "live-2", "used", r.ago(65*day), ptr(r.ago(40*day)))
	r.token(t, "live", "live-3", "used", r.ago(40*day), ptr(r.ago(15*day)))
	r.token(t, "live", "live-4", "used", r.ago(15*day), nil)
	// lately: dead, but within the grace.
	r.token(t, "lately", "lately-1", "used", r.ago(35*day), ptr(r.ago(10*day)))
	r.token(t, "lately", "lately-2", "used", r.ago(10*day), ptr(r.ago(2*day)))
	r.token(t, "ran-out-lately", "ran-out-lately-1", "used", r.ago(31*day), nil)
	// old-build: dead past the grace too, and the only sign its client was used.
	r.token(t, "old-build", "old-build-1", "token-before-the-mark", r.ago(61*day), nil)

	n := r.purge(t, oauthbroker.PurgeBatch)
	want := oauthbroker.Purged{Flows: 3, Choices: 1, Codes: 3, Sessions: 1, Tokens: 4, Clients: 1}
	if n != want {
		t.Errorf("purged %+v, want %+v", n, want)
	}

	r.wantLeft(t, "clients", "select client_id from oauth_clients",
		"fresh", "used", "code-before-the-mark", "token-before-the-mark", "picking")
	r.wantLeft(t, "clients marked used", "select client_id from oauth_clients where used_at is not null",
		"used", "code-before-the-mark", "token-before-the-mark")
	r.wantLeft(t, "flows", "select id from oauth_flows",
		"portal-just-ran-out", "portal-live", "used-live", "fresh-live")
	r.wantLeft(t, "picks", "select encode(id_hash, 'hex') from oauth_agent_choices", hexHash("pick-live"))
	r.wantLeft(t, "codes", "select encode(code_hash, 'hex') from oauth_codes",
		hexHash("code-just-used"), hexHash("code-live"))
	r.wantLeft(t, "sessions", "select encode(token_hash, 'hex') from web_sessions",
		hexHash("session-just-ran-out"), hexHash("session-live"))
	r.wantLeft(t, "token families", "select distinct family_id from oauth_tokens",
		"live", "lately", "ran-out-lately")
	r.wantLeft(t, "tokens of the live family", "select encode(refresh_hash, 'hex') from oauth_tokens where family_id = 'live'",
		hexHash("live-1"), hexHash("live-2"), hexHash("live-3"), hexHash("live-4"))

	// A second run finds nothing more.
	if again := r.purge(t, oauthbroker.PurgeBatch); again.Total() != 0 {
		t.Errorf("a second run purged %+v", again)
	}
	// A day on, the fresh client has not got a code either, and goes with its flow; the one a
	// person was picking for goes once the pick has run out too.
	r.now = r.now.Add(day)
	if n := r.purge(t, oauthbroker.PurgeBatch); n.Clients != 2 {
		t.Errorf("a day later purged %+v", n)
	}
	r.wantLeft(t, "clients a day later", "select client_id from oauth_clients",
		"used", "code-before-the-mark", "token-before-the-mark")
}

// hexHash is the SHA-256 of s as encode(.., 'hex') writes it.
func hexHash(s string) string {
	h := tokens.Hash(s)
	return hex.EncodeToString(h[:])
}

// One run takes everything that is due, in as many batches as it needs.
func TestThePurgeGoesOnUntilNothingIsLeft(t *testing.T) {
	r := newRetention(t)
	for i := range 7 {
		r.portalFlow(t, "flow-"+string(rune('a'+i)), r.ago(2*time.Hour))
		r.client(t, "client-"+string(rune('a'+i)), r.ago(2*day), nil)
	}
	r.portalFlow(t, "live", r.in(time.Minute))
	if n := r.purge(t, 2); n.Flows != 7 || n.Clients != 7 {
		t.Errorf("purged %+v", n)
	}
	r.wantLeft(t, "flows", "select id from oauth_flows", "live")
	r.wantLeft(t, "clients", "select client_id from oauth_clients")
}

// A rotated refresh token of a live family stays however old it is, so using it again still
// revokes the family after a purge.
func TestARotatedTokenStillRevokesItsFamilyAfterThePurge(t *testing.T) {
	r := newRetention(t)
	r.client(t, "claude", r.ago(90*day), ptr(r.ago(90*day)))
	stolen := "myllra_or_" + strings.Repeat("s", 43)
	current := "myllra_or_" + strings.Repeat("c", 43)
	r.token(t, "family", stolen, "claude", r.ago(60*day), ptr(r.ago(45*day)))
	r.token(t, "family", current, "claude", r.ago(5*day), nil)
	if n := r.purge(t, oauthbroker.PurgeBatch); n.Tokens != 0 {
		t.Fatalf("purged %+v", n)
	}

	svc := core.New(core.Deps{DB: r.db, Log: slog.New(slog.DiscardHandler)})
	b, err := oauthbroker.New(oauthbroker.Config{ClientID: "google", PublicURL: testkit.PublicURL}, svc)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest("POST", "/oauth/token", strings.NewReader("grant_type=refresh_token&refresh_token="+stolen))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	if err := b.Token(rec, req); err != nil {
		t.Fatal(err)
	}
	if rec.Code != 400 || !strings.Contains(rec.Body.String(), "token family revoked") {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	r.wantLeft(t, "good tokens", "select family_id from oauth_tokens where revoked_at is null")
}
