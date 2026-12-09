package core_test

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"testing"

	"github.com/srcfl/myllra/internal/apierr"
	"github.com/srcfl/myllra/internal/core"
	"github.com/srcfl/myllra/internal/db"
	"github.com/srcfl/myllra/internal/testkit"
)

// The tests here run CallerForExternalOAuth against Postgres. They need TEST_DATABASE_URL.

type oauthEnv struct {
	s   *core.Service
	db  *db.DB
	ctx context.Context
}

func newOAuthEnv(t *testing.T) *oauthEnv {
	t.Helper()
	t.Parallel()
	d := testkit.NewDB(t)
	s := core.New(core.Deps{DB: d, Log: slog.New(slog.DiscardHandler), PublicURL: testkit.PublicURL})
	return &oauthEnv{s: s, db: d, ctx: context.Background()}
}

func (e *oauthEnv) exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	if _, err := e.db.Pool.Exec(e.ctx, sql, args...); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
}

// person makes a person with an e-mail address and their own channel, as the admin API would.
func (e *oauthEnv) person(t *testing.T, handle, email string) int64 {
	t.Helper()
	var id int64
	if err := e.db.Pool.QueryRow(e.ctx, "insert into persons (handle, name, email) values ($1, $2, $3) returning id",
		handle, "Person "+handle, email).Scan(&id); err != nil {
		t.Fatal(err)
	}
	e.exec(t, "insert into channels (name, kind, owner_id) values ($1, 'own', $2)", "own-"+handle, id)
	return id
}

func (e *oauthEnv) agent(t *testing.T, handle string, owner int64, scopes ...string) int64 {
	t.Helper()
	if scopes == nil {
		scopes = core.DefaultScopes
	}
	var id int64
	if err := e.db.Pool.QueryRow(e.ctx,
		"insert into agents (handle, name, kind, owner_id, scopes) values ($1, $1, 'test', $2, $3) returning id",
		handle, owner, scopes).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

func wantOAuthRefusal(t *testing.T, what string, err error, status int, message string) {
	t.Helper()
	var e *apierr.Error
	if !errors.As(err, &e) || e.Status != status || e.Message != message {
		t.Errorf("%s: %v, want %d %q", what, err, status, message)
	}
}

func TestExternalOAuthProvisionsTheOAuthAgent(t *testing.T) {
	e := newOAuthEnv(t)
	fredrik := e.person(t, "fredrik", "Fredrik@Sourceful.Energy")

	c, err := e.s.CallerForExternalOAuth(e.ctx, "  fredrik@sourceful.energy ", nil, nil, "default")
	if err != nil {
		t.Fatal(err)
	}
	if c.Handle != "fredrik-oauth" || c.Name != "fredrik-oauth" || c.Kind != "oauth" || c.OwnerID != fredrik ||
		c.OwnerHandle != "fredrik" || c.OwnChannel != "own-fredrik" || c.KeyID != 0 || c.Session != "default" ||
		c.PartnerOrgID != nil || !slices.Equal(c.Scopes, core.DefaultScopes) {
		t.Fatalf("caller %+v", c)
	}
	var description string
	var defaultAgent *int64
	if err := e.db.Pool.QueryRow(e.ctx,
		"select a.description, p.default_agent_id from agents a join persons p on p.id = a.owner_id where a.id = $1",
		c.AgentID).Scan(&description, &defaultAgent); err != nil {
		t.Fatal(err)
	}
	if description != "" || defaultAgent != nil {
		t.Errorf("the oauth agent has description %q and is the default %v; the Rust build made neither", description, defaultAgent)
	}

	// The second token finds it, with the token's scopes held to the agent's, in its order.
	again, err := e.s.CallerForExternalOAuth(e.ctx, "fredrik@sourceful.energy", []string{"write", "agents", "read"}, nil, "s2")
	if err != nil || again.AgentID != c.AgentID || !slices.Equal(again.Scopes, []string{"read", "write"}) || again.Session != "s2" {
		t.Fatalf("again: %+v, %v", again, err)
	}
	var n int
	_ = e.db.Pool.QueryRow(e.ctx, "select count(*) from agents where owner_id = $1", fredrik).Scan(&n)
	if n != 1 {
		t.Errorf("%d agents after two tokens", n)
	}
	// A token whose myllra scopes the agent lacks holds none.
	none, err := e.s.CallerForExternalOAuth(e.ctx, "fredrik@sourceful.energy", []string{"agents"}, nil, "s3")
	if err != nil || none.Scopes == nil || len(none.Scopes) != 0 {
		t.Fatalf("no shared scope: %+v, %v", none, err)
	}
}

func TestExternalOAuthNamedAgent(t *testing.T) {
	e := newOAuthEnv(t)
	fredrik := e.person(t, "fredrik", "fredrik@sourceful.energy")
	anna := e.person(t, "anna", "anna@sourceful.energy")
	bot := e.agent(t, "fredrik-bot", fredrik, "read", "write", "agents")
	e.agent(t, "anna-bot", anna)
	expired := e.agent(t, "fredrik-old", fredrik)
	e.exec(t, "update agents set expires_at = now() - interval '1 minute' where id = $1", expired)

	c, err := e.s.CallerForExternalOAuth(e.ctx, "fredrik@sourceful.energy", nil, oauthPtr("fredrik-bot"), "default")
	if err != nil || c.AgentID != bot || !slices.Equal(c.Scopes, []string{"read", "write", "agents"}) {
		t.Fatalf("named: %+v, %v", c, err)
	}
	for _, name := range []string{"anna-bot", "fredrik-old", "Fredrik-Bot", "nobody", ""} {
		_, err := e.s.CallerForExternalOAuth(e.ctx, "fredrik@sourceful.energy", nil, oauthPtr(name), "default")
		wantOAuthRefusal(t, name, err, 403, `No live agent named "`+name+`" belongs to fredrik.`)
	}
	// Naming an agent makes nothing.
	var n int
	_ = e.db.Pool.QueryRow(e.ctx, "select count(*) from agents where handle = 'fredrik-oauth'").Scan(&n)
	if n != 0 {
		t.Error("naming an agent made fredrik-oauth")
	}
	_, err = e.s.CallerForExternalOAuth(e.ctx, "fredrik@sourceful.energy", nil, oauthPtr("bot\x00"), "default")
	wantOAuthRefusal(t, "a NUL in the agent", err, 400, "agent holds a NUL character (U+0000); take it out and send again.")
}

func TestExternalOAuthRefusals(t *testing.T) {
	e := newOAuthEnv(t)
	gone := e.person(t, "gone", "gone@sourceful.energy")
	e.exec(t, "update persons set removed_at = now() where id = $1", gone)

	for _, email := range []string{"nobody@sourceful.energy", "gone@sourceful.energy", ""} {
		_, err := e.s.CallerForExternalOAuth(e.ctx, email, nil, nil, "default")
		wantOAuthRefusal(t, email, err, 403, "No live Myllra person has this e-mail address; ask an admin to add you.")
	}
	_, err := e.s.CallerForExternalOAuth(e.ctx, "gone@sourceful.energy\x00", nil, nil, "default")
	wantOAuthRefusal(t, "a NUL in the e-mail", err, 400, "email holds a NUL character (U+0000); take it out and send again.")
}

// When <handle>-oauth cannot be made, the person's oldest live agent is used.
func TestExternalOAuthFallsBackToTheOldestAgent(t *testing.T) {
	e := newOAuthEnv(t)

	// The handle is taken by someone else.
	taken := e.person(t, "taken", "taken@sourceful.energy")
	other := e.person(t, "other", "other@sourceful.energy")
	e.agent(t, "taken-oauth", other)
	first := e.agent(t, "taken-first", taken)
	e.agent(t, "taken-second", taken)
	c, err := e.s.CallerForExternalOAuth(e.ctx, "taken@sourceful.energy", nil, nil, "default")
	if err != nil || c.AgentID != first {
		t.Fatalf("taken handle: %+v, %v", c, err)
	}

	// The handle would be longer than 32 characters. An agent that was removed or ran out is
	// skipped, older or not.
	long := strings.Repeat("l", 27)
	longID := e.person(t, long, "long@sourceful.energy")
	removed := e.agent(t, long[:20]+"-a", longID)
	e.exec(t, "update agents set removed_at = now() where id = $1", removed)
	ranOut := e.agent(t, long[:20]+"-b", longID)
	e.exec(t, "update agents set expires_at = now() - interval '1 minute' where id = $1", ranOut)
	_, err = e.s.CallerForExternalOAuth(e.ctx, "long@sourceful.energy", nil, nil, "default")
	wantOAuthRefusal(t, "only agents that ran out or were removed", err, 403,
		"No live agent exists for "+long+"; ask an admin to make one.")
	live := e.agent(t, long[:20]+"-c", longID)
	e.agent(t, long[:20]+"-d", longID)
	c, err = e.s.CallerForExternalOAuth(e.ctx, "long@sourceful.energy", nil, nil, "default")
	if err != nil || c.AgentID != live {
		t.Fatalf("long handle: %+v, %v", c, err)
	}

	// The handle is taken by a removed agent of the person's own, and they have no other.
	alone := e.person(t, "alone", "alone@sourceful.energy")
	old := e.agent(t, "alone-oauth", alone)
	e.exec(t, "update agents set removed_at = now() where id = $1", old)
	_, err = e.s.CallerForExternalOAuth(e.ctx, "alone@sourceful.energy", nil, nil, "default")
	wantOAuthRefusal(t, "no agent", err, 403, "No live agent exists for alone; ask an admin to make one.")
}

// An <handle>-oauth agent that ran out is not taken, and keeps its handle, so it is not made
// again: the person gets their oldest live agent, and with none, 403. An agent stops at its
// expires_at however it was found.
func TestExternalOAuthSkipsAnAgentThatRanOut(t *testing.T) {
	e := newOAuthEnv(t)
	fredrik := e.person(t, "fredrik", "fredrik@sourceful.energy")
	oauth := e.agent(t, "fredrik-oauth", fredrik)
	e.exec(t, "update agents set expires_at = now() - interval '1 minute' where id = $1", oauth)
	_, err := e.s.CallerForExternalOAuth(e.ctx, "fredrik@sourceful.energy", nil, nil, "default")
	wantOAuthRefusal(t, "an oauth agent that ran out", err, 403, "No live agent exists for fredrik; ask an admin to make one.")
	var n int
	_ = e.db.Pool.QueryRow(e.ctx, "select count(*) from agents where owner_id = $1", fredrik).Scan(&n)
	if n != 1 {
		t.Errorf("%d agents: an oauth agent was made again", n)
	}
	bot := e.agent(t, "fredrik-bot", fredrik)
	c, err := e.s.CallerForExternalOAuth(e.ctx, "fredrik@sourceful.energy", nil, nil, "default")
	if err != nil || c.AgentID != bot {
		t.Fatalf("the live agent: %+v, %v", c, err)
	}

	// The agent this person's tokens reached runs out: the next token is refused.
	anna := e.person(t, "anna", "anna@sourceful.energy")
	c, err = e.s.CallerForExternalOAuth(e.ctx, "anna@sourceful.energy", nil, nil, "default")
	if err != nil || c.Handle != "anna-oauth" {
		t.Fatalf("anna-oauth: %+v, %v", c, err)
	}
	e.exec(t, "update agents set expires_at = now() - interval '1 second' where id = $1", c.AgentID)
	_, err = e.s.CallerForExternalOAuth(e.ctx, "anna@sourceful.energy", nil, nil, "default")
	wantOAuthRefusal(t, "anna-oauth ran out", err, 403, "No live agent exists for anna; ask an admin to make one.")
	_, err = e.s.CallerForExternalOAuth(e.ctx, "anna@sourceful.energy", nil, oauthPtr("anna-oauth"), "default")
	wantOAuthRefusal(t, "anna-oauth by name", err, 403, `No live agent named "anna-oauth" belongs to anna.`)
	_ = e.db.Pool.QueryRow(e.ctx, "select count(*) from agents where owner_id = $1", anna).Scan(&n)
	if n != 1 {
		t.Errorf("%d agents of anna's", n)
	}
}

func TestExternalOAuthPartnerScopes(t *testing.T) {
	e := newOAuthEnv(t)
	host := e.person(t, "host", "host@sourceful.energy")
	var org int64
	if err := e.db.Pool.QueryRow(e.ctx, "insert into partner_orgs (slug, name, owner_id) values ('acme', 'Acme', $1) returning id",
		host).Scan(&org); err != nil {
		t.Fatal(err)
	}
	partner := e.person(t, "pat", "pat@acme.example")
	e.exec(t, "update persons set partner_org_id = $1 where id = $2", org, partner)
	var bot int64
	if err := e.db.Pool.QueryRow(e.ctx,
		`insert into agents (handle, name, kind, owner_id, scopes, expires_at)
         values ('pat-bot', 'pat-bot', 'test', $1, '{read,write}', now() + interval '1 day') returning id`,
		partner).Scan(&bot); err != nil {
		t.Fatal(err)
	}
	c, err := e.s.CallerForExternalOAuth(e.ctx, "pat@acme.example", []string{"write", "hooks"}, oauthPtr("pat-bot"), "default")
	if err != nil || !slices.Equal(c.Scopes, []string{"write"}) || c.PartnerOrgID == nil || *c.PartnerOrgID != org ||
		c.PartnerOrg == nil || *c.PartnerOrg != "acme" {
		t.Fatalf("partner: %+v, %v", c, err)
	}
	// The scope filter is applied whatever the agent holds.
	e.exec(t, "alter table agents disable trigger agents_partner_guard")
	e.exec(t, "update agents set scopes = '{read,write,hooks}' where id = $1", bot)
	e.exec(t, "alter table agents enable trigger agents_partner_guard")
	c, err = e.s.CallerForExternalOAuth(e.ctx, "pat@acme.example", nil, oauthPtr("pat-bot"), "default")
	if err != nil || !slices.Equal(c.Scopes, []string{"read", "write"}) {
		t.Fatalf("partner with a host scope: %+v, %v", c, err)
	}

	// For a partner agent, expires_at is where access ends.
	e.exec(t, "update agents set scopes = '{read,write}', expires_at = now() - interval '1 second' where id = $1", bot)
	_, err = e.s.CallerForExternalOAuth(e.ctx, "pat@acme.example", nil, oauthPtr("pat-bot"), "default")
	wantOAuthRefusal(t, "a partner agent that ran out", err, 403, `No live agent named "pat-bot" belongs to pat.`)
	// A partner person's agent with no end at all (made before the person moved to the partner
	// organisation) is not live for them either, as for their keys.
	e.exec(t, "alter table agents disable trigger agents_partner_guard")
	e.exec(t, "insert into agents (handle, name, kind, owner_id, scopes) values ('pat-forever', 'pat-forever', 'test', $1, '{read}')", partner)
	e.exec(t, "alter table agents enable trigger agents_partner_guard")
	_, err = e.s.CallerForExternalOAuth(e.ctx, "pat@acme.example", nil, oauthPtr("pat-forever"), "default")
	wantOAuthRefusal(t, "a partner agent with no end", err, 403, `No live agent named "pat-forever" belongs to pat.`)
}

// partnerPerson makes a person of a new partner organisation.
func (e *oauthEnv) partnerPerson(t *testing.T, handle, email, org string) int64 {
	t.Helper()
	host := e.person(t, "host-"+handle, "host-"+email)
	var orgID int64
	if err := e.db.Pool.QueryRow(e.ctx, "insert into partner_orgs (slug, name, owner_id) values ($1, $1, $2) returning id",
		org, host).Scan(&orgID); err != nil {
		t.Fatal(err)
	}
	id := e.person(t, handle, email)
	e.exec(t, "update persons set partner_org_id = $1 where id = $2", orgID, id)
	return id
}

// partnerAgent makes an agent of a partner person's, which must have an end.
func (e *oauthEnv) partnerAgent(t *testing.T, handle string, owner int64, expires string) int64 {
	t.Helper()
	var id int64
	if err := e.db.Pool.QueryRow(e.ctx,
		`insert into agents (handle, name, kind, owner_id, scopes, expires_at)
         values ($1, $1, 'test', $2, '{read,write}', now() + $3::interval) returning id`,
		handle, owner, expires).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

// A partner person's first token that names no agent makes no <handle>-oauth, since a partner
// agent needs an end only an admin gives it: it gets their live agent, or 403 with none.
func TestExternalOAuthMakesNoAgentForAPartner(t *testing.T) {
	e := newOAuthEnv(t)
	pat := e.partnerPerson(t, "pat", "pat@acme.example", "acme")
	count := func() int {
		var n int
		_ = e.db.Pool.QueryRow(e.ctx, "select count(*) from agents where owner_id = $1", pat).Scan(&n)
		return n
	}

	_, err := e.s.CallerForExternalOAuth(e.ctx, "pat@acme.example", nil, nil, "default")
	wantOAuthRefusal(t, "no agent", err, 403, "No live agent exists for pat; ask an admin to make one.")
	if n := count(); n != 0 {
		t.Fatalf("%d agents made for a partner person", n)
	}

	ranOut := e.partnerAgent(t, "pat-old", pat, "1 day")
	e.exec(t, "update agents set expires_at = now() - interval '1 second' where id = $1", ranOut)
	_, err = e.s.CallerForExternalOAuth(e.ctx, "pat@acme.example", nil, nil, "default")
	wantOAuthRefusal(t, "only an agent that ran out", err, 403, "No live agent exists for pat; ask an admin to make one.")

	bot := e.partnerAgent(t, "pat-bot", pat, "1 day")
	c, err := e.s.CallerForExternalOAuth(e.ctx, "pat@acme.example", []string{"write", "hooks"}, nil, "default")
	if err != nil || c.AgentID != bot || !slices.Equal(c.Scopes, []string{"write"}) || c.PartnerOrg == nil || *c.PartnerOrg != "acme" {
		t.Fatalf("the live agent: %+v, %v", c, err)
	}
	if n := count(); n != 2 {
		t.Fatalf("%d agents of pat's, want 2: one was made", n)
	}

	// A <handle>-oauth an admin made is taken first, as for anyone.
	oauth := e.partnerAgent(t, "pat-oauth", pat, "1 hour")
	c, err = e.s.CallerForExternalOAuth(e.ctx, "pat@acme.example", nil, nil, "default")
	if err != nil || c.AgentID != oauth || !slices.Equal(c.Scopes, []string{"read", "write"}) {
		t.Fatalf("pat-oauth: %+v, %v", c, err)
	}
}

func oauthPtr[T any](v T) *T { return &v }
