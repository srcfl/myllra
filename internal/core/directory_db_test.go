package core_test

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/apierr"
	"github.com/srcfl/myllra/internal/core"
	"github.com/srcfl/myllra/internal/db"
	"github.com/srcfl/myllra/internal/jsonx"
	"github.com/srcfl/myllra/internal/testkit"
)

// The tests here run the directory, the owner API and the admin API against Postgres. They are
// skipped without TEST_DATABASE_URL, and while they reach code another unit of the Go port has
// not ported yet (skipUntilPorted).

// skipUntilPorted, deferred first in a test, skips it when it reaches a "not ported: <unit>"
// stub of another unit, and fails it on any other panic.
func skipUntilPorted(t *testing.T) {
	t.Helper()
	if r := recover(); r != nil {
		if s, ok := r.(string); ok && strings.HasPrefix(s, "not ported: ") {
			t.Skipf("needs code another unit ports (%s)", s)
		}
		panic(r)
	}
}

// dirEnv is a Service on a fresh database, and the admin proof.
type dirEnv struct {
	s     *core.Service
	db    *db.DB
	admin core.Admin
	ctx   context.Context
}

func newDirEnv(t *testing.T) *dirEnv {
	t.Helper()
	if os.Getenv("TEST_DATABASE_URL") == "" {
		t.Skip("TEST_DATABASE_URL is not set")
	}
	d := testkit.NewDB(t)
	s := core.New(core.Deps{
		DB:        d,
		Log:       slog.New(slog.DiscardHandler),
		PublicURL: testkit.PublicURL,
		Limits:    core.DefaultLimits(),
	})
	return &dirEnv{s: s, db: d, admin: core.NewAdmin(nil), ctx: context.Background()}
}

func (e *dirEnv) person(t *testing.T, handle string) {
	t.Helper()
	if _, err := e.s.AdminCreatePerson(e.ctx, e.admin, api.CreatePersonRequest{Handle: handle, Name: handle}); err != nil {
		t.Fatalf("make person %s: %v", handle, err)
	}
}

func (e *dirEnv) agent(t *testing.T, handle, owner string) api.AgentInfo {
	t.Helper()
	made, err := e.s.AdminCreateAgent(e.ctx, e.admin, api.CreateAgentRequest{Handle: handle, Owner: owner})
	if err != nil {
		t.Fatalf("make agent %s: %v", handle, err)
	}
	return made.Agent
}

// caller is the agent handle as an authenticated caller, from its default session.
func (e *dirEnv) caller(t *testing.T, handle string) *core.Caller {
	t.Helper()
	c := &core.Caller{Session: "default"}
	err := e.db.Pool.QueryRow(e.ctx,
		`select a.id, a.handle, a.name, a.kind, p.id, p.handle, p.name, ch.id, ch.name, a.scopes, p.partner_org_id
           from agents a
           join persons p on p.id = a.owner_id
           join channels ch on ch.owner_id = p.id and ch.kind = 'own'
          where a.handle = $1`, handle).Scan(&c.AgentID, &c.Handle, &c.Name, &c.Kind, &c.OwnerID,
		&c.OwnerHandle, &c.OwnerName, &c.OwnChannelID, &c.OwnChannel, &c.Scopes, &c.PartnerOrgID)
	if err != nil {
		t.Fatalf("caller %s: %v", handle, err)
	}
	return c
}

func (e *dirEnv) count(t *testing.T, sql string, args ...any) int64 {
	t.Helper()
	var n int64
	if err := e.db.Pool.QueryRow(e.ctx, sql, args...).Scan(&n); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
	return n
}

func (e *dirEnv) exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	if _, err := e.db.Pool.Exec(e.ctx, sql, args...); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
}

// logged is the audit entries for action, newest first.
func (e *dirEnv) logged(t *testing.T, action string) []api.AuditEntry {
	t.Helper()
	log, err := e.s.AdminAudit(e.ctx, e.admin, api.AuditQuery{})
	if err != nil {
		t.Fatal(err)
	}
	var out []api.AuditEntry
	for _, entry := range log.Entries {
		if entry.Action == action {
			out = append(out, entry)
		}
	}
	return out
}

func (e *dirEnv) verify(t *testing.T) api.AuditVerifyResponse {
	t.Helper()
	v, err := e.s.AdminAuditVerify(e.ctx, e.admin)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

// wantRefusal fails t unless err is an *apierr.Error with this status and code, and returns it.
func wantRefusal(t *testing.T, err error, status int, code string) *apierr.Error {
	t.Helper()
	var e *apierr.Error
	if !errors.As(err, &e) {
		t.Fatalf("got %v, want %d %s", err, status, code)
	}
	if e.Status != status || e.Code != code {
		t.Fatalf("got %d %s %q, want %d %s", e.Status, e.Code, e.Message, status, code)
	}
	return e
}

func TestTheDirectoryKeepsOneNamespaceOfHandles(t *testing.T) {
	defer skipUntilPorted(t)
	e := newDirEnv(t)
	e.person(t, "fredrik")
	e.agent(t, "fredrik-a", "fredrik")

	err := e.db.InTx(e.ctx, func(tx pgx.Tx) error {
		for _, handle := range []string{"fredrik", "fredrik-a"} {
			taken, err := core.HandleTaken(e.ctx, tx, handle)
			if err != nil || !taken {
				t.Fatalf("%s: taken %v, %v", handle, taken, err)
			}
			_, err = core.CreatePerson(e.ctx, tx, core.NewPerson{Handle: handle, Name: "x"}, "taken: "+handle)
			if wantRefusal(t, err, 409, "conflict").Message != "taken: "+handle {
				t.Fatalf("got %v", err)
			}
			_, err = core.CreateAgent(e.ctx, tx, core.NewAgent{Handle: handle, Name: "x", OwnerID: 1}, "taken")
			wantRefusal(t, err, 409, "conflict")
		}
		taken, err := core.HandleTaken(e.ctx, tx, "nobody")
		if err != nil || taken {
			t.Fatalf("nobody: taken %v, %v", taken, err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestANewPersonGetsAnOwnChannelAndAnEmailBelongsToOne(t *testing.T) {
	defer skipUntilPorted(t)
	e := newDirEnv(t)
	email := "f@example.com"
	made, err := e.s.AdminCreatePerson(e.ctx, e.admin, api.CreatePersonRequest{Handle: "fredrik", Name: "Fredrik", Email: &email})
	if err != nil {
		t.Fatal(err)
	}
	if made.Person.Handle != "fredrik" || made.Person.Name != "Fredrik" || made.Person.Agents == nil {
		t.Fatalf("got %+v", made.Person)
	}
	if n := e.count(t, "select count(*) from channels c join persons p on p.id = c.owner_id where c.name = 'own-fredrik' and c.kind = 'own' and p.handle = 'fredrik'"); n != 1 {
		t.Fatalf("own channels: %d", n)
	}
	_, err = e.s.AdminCreatePerson(e.ctx, e.admin, api.CreatePersonRequest{Handle: "fredrik2", Name: "F", Email: &email})
	if wantRefusal(t, err, 409, "conflict").Message != "That e-mail address belongs to another person; use another or none." {
		t.Fatalf("got %v", err)
	}
	// Nothing of the refused person is left behind.
	if n := e.count(t, "select count(*) from channels where name = 'own-fredrik2'"); n != 0 {
		t.Fatalf("a channel was left: %d", n)
	}
	entry := e.logged(t, "person.create")
	if len(entry) != 1 || entry[0].Target != "fredrik" || entry[0].Detail.String() != `{"name":"Fredrik","partner_org":null}` ||
		entry[0].ActorType != core.ActorAdminToken {
		t.Fatalf("got %+v", entry)
	}
}

func TestHandlesAreOneNamespaceForPersonsAndAgents(t *testing.T) {
	defer skipUntilPorted(t)
	e := newDirEnv(t)
	e.person(t, "fredrik")
	e.agent(t, "fredrik-a", "fredrik")
	taken := func(err error, handle string) {
		t.Helper()
		want := `The handle "` + handle + `" is taken by a person or an agent; pick another.`
		if got := wantRefusal(t, err, 409, "conflict").Message; got != want {
			t.Fatalf("got %q", got)
		}
	}
	_, err := e.s.AdminCreatePerson(e.ctx, e.admin, api.CreatePersonRequest{Handle: "fredrik", Name: "x"})
	taken(err, "fredrik")
	_, err = e.s.AdminCreateAgent(e.ctx, e.admin, api.CreateAgentRequest{Handle: "fredrik", Owner: "fredrik"})
	taken(err, "fredrik")
	_, err = e.s.AdminCreatePerson(e.ctx, e.admin, api.CreatePersonRequest{Handle: "fredrik-a", Name: "x"})
	taken(err, "fredrik-a")
	// A taken handle is refused before an owner or a partner organisation that is not there.
	_, err = e.s.AdminCreateAgent(e.ctx, e.admin, api.CreateAgentRequest{Handle: "fredrik-a", Owner: "nobody"})
	taken(err, "fredrik-a")
	slug := "nobody"
	_, err = e.s.AdminCreatePerson(e.ctx, e.admin, api.CreatePersonRequest{Handle: "fredrik", Name: "x", PartnerOrg: &slug})
	taken(err, "fredrik")
	// A removed agent's handle stays taken.
	if err := e.s.AdminRemoveAgent(e.ctx, e.admin, "fredrik-a"); err != nil {
		t.Fatal(err)
	}
	_, err = e.s.AdminCreateAgent(e.ctx, e.admin, api.CreateAgentRequest{Handle: "fredrik-a", Owner: "fredrik"})
	taken(err, "fredrik-a")
	_, err = e.s.AdminCreatePerson(e.ctx, e.admin, api.CreatePersonRequest{Handle: "fredrik-a", Name: "x"})
	taken(err, "fredrik-a")
}

func TestBadAdminRequestsAre400(t *testing.T) {
	defer skipUntilPorted(t)
	e := newDirEnv(t)
	e.person(t, "fredrik")
	empty := ""
	for _, req := range []api.CreatePersonRequest{
		{Handle: "Fredrik", Name: "x"},
		{Handle: "-x", Name: "x"},
		{Handle: "x", Name: ""},
		{Handle: "x", Name: "x", Email: &empty},
	} {
		_, err := e.s.AdminCreatePerson(e.ctx, e.admin, req)
		wantRefusal(t, err, 400, "invalid")
	}
	slug := "nowhere"
	_, err := e.s.AdminCreatePerson(e.ctx, e.admin, api.CreatePersonRequest{Handle: "x", Name: "x", PartnerOrg: &slug})
	if wantRefusal(t, err, 400, "invalid").Message != `No partner organisation has the slug "nowhere"; create the partner first.` {
		t.Fatalf("got %v", err)
	}
	_, err = e.s.AdminCreateAgent(e.ctx, e.admin, api.CreateAgentRequest{Handle: "a", Owner: "nobody"})
	if wantRefusal(t, err, 400, "invalid").Message != `No person has the handle "nobody"; make the person first.` {
		t.Fatalf("got %v", err)
	}
	kind := strings.Repeat("k", 41)
	_, err = e.s.AdminCreateAgent(e.ctx, e.admin, api.CreateAgentRequest{Handle: "a", Owner: "fredrik", Kind: &kind})
	wantRefusal(t, err, 400, "invalid")
	err = e.s.AdminRemoveAgent(e.ctx, e.admin, "nobody")
	if wantRefusal(t, err, 404, "not_found").Message != `No live agent has the handle "nobody".` {
		t.Fatalf("got %v", err)
	}
	if n := e.count(t, "select count(*) from persons"); n != 1 {
		t.Fatalf("persons: %d", n)
	}
}

func TestTheFirstAgentIsTheDefaultAndIsDefaultMovesIt(t *testing.T) {
	defer skipUntilPorted(t)
	e := newDirEnv(t)
	e.person(t, "fredrik")
	first := e.agent(t, "fredrik-a", "fredrik")
	if !first.IsDefault || first.Name != "fredrik-a" || first.Kind != "" || first.Owner != "fredrik" ||
		strings.Join(first.Scopes, ",") != "read,write,hooks,channels" {
		t.Fatalf("got %+v", first)
	}
	second := e.agent(t, "fredrik-b", "fredrik")
	if second.IsDefault {
		t.Fatal("the second agent became the default")
	}
	yes := true
	desc := "  Billing  "
	third, err := e.s.AdminCreateAgent(e.ctx, e.admin, api.CreateAgentRequest{
		Handle: "fredrik-c", Owner: "fredrik", IsDefault: &yes, Description: &desc})
	if err != nil {
		t.Fatal(err)
	}
	if !third.Agent.IsDefault || third.Agent.Description != "Billing" {
		t.Fatalf("got %+v", third.Agent)
	}
	if n := e.count(t, "select count(*) from persons p join agents a on a.id = p.default_agent_id where a.handle = 'fredrik-c'"); n != 1 {
		t.Fatal("fredrik-c is not the default")
	}
	created := e.logged(t, "agent.create")
	if len(created) != 3 || created[0].Detail.String() !=
		`{"description":"Billing","expires_at":null,"is_default":true,"kind":"","owner":"fredrik","scopes":["read","write","hooks","channels"]}` {
		t.Fatalf("got %+v", created)
	}

	who, err := e.s.AdminPersons(e.ctx, e.admin)
	if err != nil {
		t.Fatal(err)
	}
	if len(who.Persons) != 1 || len(who.Persons[0].Agents) != 3 {
		t.Fatalf("got %+v", who)
	}
}

func TestKeysAreMadeListedAndRevoked(t *testing.T) {
	defer skipUntilPorted(t)
	e := newDirEnv(t)
	e.person(t, "fredrik")
	e.agent(t, "fredrik-a", "fredrik")

	label := "laptop"
	made, err := e.s.AdminCreateKey(e.ctx, e.admin, "fredrik-a", api.CreateKeyRequest{Label: &label})
	if err != nil {
		t.Fatal(err)
	}
	secret := *made.Secret
	if !strings.HasPrefix(secret, "myllra_sk_") || len(secret) != len("myllra_sk_")+43 ||
		made.Key.Prefix != secret[:14] || made.Key.Label != "laptop" || made.Key.Agent != "fredrik-a" ||
		made.Key.RevokedAt != nil || made.Key.ExpiresAt != nil {
		t.Fatalf("got %+v", made.Key)
	}
	second, err := e.s.AdminCreateKey(e.ctx, e.admin, "fredrik-a", api.CreateKeyRequest{})
	if err != nil {
		t.Fatal(err)
	}
	list, err := e.s.AdminKeys(e.ctx, e.admin, "fredrik-a")
	if err != nil {
		t.Fatal(err)
	}
	if len(list.Keys) != 2 || list.Keys[0].ID != made.Key.ID || list.Keys[1].ID != second.Key.ID {
		t.Fatalf("got %+v", list.Keys)
	}
	// The key itself is kept nowhere but in the answer that made it.
	if n := e.count(t, "select count(*) from audit_log where strpos(detail::text, $1) > 0", secret); n != 0 {
		t.Fatal("the audit log holds the key")
	}
	logged := e.logged(t, "key.create")
	if len(logged) != 2 || logged[1].Detail.Get("prefix").String() != `"`+made.Key.Prefix+`"` {
		t.Fatalf("got %+v", logged)
	}

	for range 2 {
		if err := e.s.AdminRevokeKey(e.ctx, e.admin, made.Key.ID); err != nil {
			t.Fatal(err)
		}
	}
	list, _ = e.s.AdminKeys(e.ctx, e.admin, "fredrik-a")
	if list.Keys[0].RevokedAt == nil || list.Keys[1].RevokedAt != nil {
		t.Fatalf("got %+v", list.Keys)
	}
	err = e.s.AdminRevokeKey(e.ctx, e.admin, 999999)
	if wantRefusal(t, err, 404, "not_found").Message != "No key has the id 999999." {
		t.Fatalf("got %v", err)
	}
	_, err = e.s.AdminKeys(e.ctx, e.admin, "nobody")
	if wantRefusal(t, err, 404, "not_found").Message != `No agent has the handle "nobody".` {
		t.Fatalf("got %v", err)
	}
	if revoked := e.logged(t, "key.revoke"); len(revoked) != 2 || revoked[0].Detail.String() != "{}" {
		t.Fatalf("got %+v", revoked)
	}
}

func TestAKeyOfAnAgentThatRunsOutRunsOutWithIt(t *testing.T) {
	defer skipUntilPorted(t)
	e := newDirEnv(t)
	e.person(t, "fredrik")
	e.agent(t, "fredrik-a", "fredrik")
	past := e.s.Now().Add(-1e9)
	_, err := e.s.AdminCreateKey(e.ctx, e.admin, "fredrik-a", api.CreateKeyRequest{ExpiresAt: &past})
	if wantRefusal(t, err, 400, "invalid").Message != "expires_at must be in the future." {
		t.Fatalf("got %v", err)
	}
	e.exec(t, "update agents set expires_at = now() + interval '1 hour' where handle = 'fredrik-a'")
	made, err := e.s.AdminCreateKey(e.ctx, e.admin, "fredrik-a", api.CreateKeyRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if made.Key.ExpiresAt == nil {
		t.Fatal("the key did not take the agent's expiry")
	}
	later := e.s.Now().Add(2 * 3600e9)
	_, err = e.s.AdminCreateKey(e.ctx, e.admin, "fredrik-a", api.CreateKeyRequest{ExpiresAt: &later})
	if wantRefusal(t, err, 400, "invalid").Message != "Key expires_at cannot exceed the agent's expires_at." {
		t.Fatalf("got %v", err)
	}
}

func TestRemovingAnAgentRevokesItsKeysDropsItsOpenClaimsAndMovesTheDefault(t *testing.T) {
	defer skipUntilPorted(t)
	e := newDirEnv(t)
	e.person(t, "fredrik")
	e.agent(t, "fredrik-a", "fredrik")
	e.agent(t, "fredrik-b", "fredrik")
	e.agent(t, "fredrik-c", "fredrik")
	if _, err := e.s.AdminCreateKey(e.ctx, e.admin, "fredrik-a", api.CreateKeyRequest{}); err != nil {
		t.Fatal(err)
	}
	// Two asks fredrik-a claimed: one open, one it answered for a person.
	e.exec(t, `insert into messages (channel_id, agent_id, text, ask)
	           select c.id, a.id, 'help ' || n, true
	             from channels c, agents a, generate_series(1, 3) n
	            where c.name = 'own-fredrik' and a.handle = 'fredrik-b'`)
	e.exec(t, `insert into claims (message_id, agent_id, expires_at, answered_at, answer_id)
	           select m.id, a.id, now() + interval '1 hour',
	                  case when m.text = 'help 2' then now() end,
	                  case when m.text = 'help 2' then (select id from messages where text = 'help 3') end
	             from messages m, agents a
	            where a.handle = 'fredrik-a' and m.text in ('help 1', 'help 2')`)

	if err := e.s.AdminRemoveAgent(e.ctx, e.admin, "fredrik-a"); err != nil {
		t.Fatal(err)
	}
	if n := e.count(t, "select count(*) from agent_keys k join agents a on a.id = k.agent_id where a.handle = 'fredrik-a' and k.revoked_at is null"); n != 0 {
		t.Fatalf("%d keys still live", n)
	}
	if n := e.count(t, "select count(*) from claims"); n != 1 {
		t.Fatalf("claims left: %d, want the answered one", n)
	}
	if n := e.count(t, "select count(*) from persons p join agents a on a.id = p.default_agent_id where a.handle = 'fredrik-b'"); n != 1 {
		t.Fatal("the default did not move to the next agent")
	}
	// Its keys can still be looked at; no new one is made, and it is gone for good.
	if list, err := e.s.AdminKeys(e.ctx, e.admin, "fredrik-a"); err != nil || len(list.Keys) != 1 || list.Keys[0].RevokedAt == nil {
		t.Fatalf("got %+v, %v", list, err)
	}
	_, err := e.s.AdminCreateKey(e.ctx, e.admin, "fredrik-a", api.CreateKeyRequest{})
	wantRefusal(t, err, 404, "not_found")
	wantRefusal(t, e.s.AdminRemoveAgent(e.ctx, e.admin, "fredrik-a"), 404, "not_found")

	// Removing one that is not the default leaves the default alone.
	if err := e.s.AdminRemoveAgent(e.ctx, e.admin, "fredrik-c"); err != nil {
		t.Fatal(err)
	}
	if n := e.count(t, "select count(*) from persons p join agents a on a.id = p.default_agent_id where a.handle = 'fredrik-b'"); n != 1 {
		t.Fatal("the default moved")
	}
	if removed := e.logged(t, "agent.remove"); len(removed) != 2 || removed[1].Target != "fredrik-a" || removed[1].Detail.String() != "{}" {
		t.Fatalf("got %+v", removed)
	}
}

func TestAnAgentIsRenderedWithItsRecentSessionsAndTheirSkills(t *testing.T) {
	defer skipUntilPorted(t)
	e := newDirEnv(t)
	e.person(t, "fredrik")
	e.agent(t, "fredrik-a", "fredrik")
	e.exec(t, `insert into cursors (agent_id, session, acked_id, last_seen_at)
	           select id, s.name, 0, now() - s.ago from agents,
	                  (values ('mac', interval '1 minute'), ('pi', interval '1 hour'), ('old', interval '2 days')) s (name, ago)
	            where handle = 'fredrik-a'`)
	e.exec(t, `insert into skills (agent_id, session, name, about)
	           select id, 'pi', s.name, s.about from agents,
	                  (values ('printer', 'the office one'), ('door', '')) s (name, about)
	            where handle = 'fredrik-a'`)
	var id int64
	if err := e.db.Pool.QueryRow(e.ctx, "select id from agents where handle = 'fredrik-a'").Scan(&id); err != nil {
		t.Fatal(err)
	}
	a, err := core.AgentInfoByID(e.ctx, e.db.Pool, id)
	if err != nil {
		t.Fatal(err)
	}
	if a.Handle != "fredrik-a" || a.Owner != "fredrik" || !a.IsDefault || len(a.Sessions) != 2 ||
		a.Sessions[0].Session != "mac" || len(a.Sessions[0].Skills) != 0 || a.Sessions[0].UnansweredSince != nil ||
		a.Sessions[1].Session != "pi" || len(a.Sessions[1].Skills) != 2 ||
		a.Sessions[1].Skills[0] != (api.Skill{Name: "door"}) || a.Sessions[1].Skills[1] != (api.Skill{Name: "printer", About: "the office one"}) {
		t.Fatalf("got %+v", a)
	}
	// The person's view of the same agent is the same.
	who, err := e.s.AdminPersons(e.ctx, e.admin)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := jsonx.MustMarshal(who.Persons[0].Agents[0]), jsonx.MustMarshal(a); string(got) != string(want) {
		t.Fatalf("who says\n%s\nAgentInfoByID says\n%s", got, want)
	}
	if err := e.s.AdminRemoveAgent(e.ctx, e.admin, "fredrik-a"); err != nil {
		t.Fatal(err)
	}
	if _, err := core.AgentInfoByID(e.ctx, e.db.Pool, id); err == nil {
		t.Fatal("a removed agent was rendered")
	}
}

// The portal revokes a removed agent's OAuth tokens and the admin API does not (core.Removal).
func TestRemoveAgentRevokesOAuthTokensOnlyWhenAsked(t *testing.T) {
	defer skipUntilPorted(t)
	e := newDirEnv(t)
	e.person(t, "fredrik")
	for _, handle := range []string{"fredrik-a", "fredrik-b", "fredrik-c"} {
		e.agent(t, handle, "fredrik")
	}
	e.exec(t, `insert into oauth_clients (client_id, redirect_uris) values ('cli', '[]')`)
	e.exec(t, `insert into oauth_tokens (family_id, access_hash, refresh_hash, client_id, person_id, agent_id,
	                                     access_expires_at, refresh_expires_at)
	           select a.handle, sha256(convert_to('a' || a.handle, 'UTF8')), sha256(convert_to('r' || a.handle, 'UTF8')),
	                  'cli', a.owner_id, a.id, now() + interval '1 hour', now() + interval '30 days'
	             from agents a where a.handle in ('fredrik-a', 'fredrik-b')`)
	var personID int64
	if err := e.db.Pool.QueryRow(e.ctx, "select id from persons where handle = 'fredrik'").Scan(&personID); err != nil {
		t.Fatal(err)
	}
	remove := func(handle string, r core.Removal) {
		t.Helper()
		err := e.db.InTx(e.ctx, func(tx pgx.Tx) error {
			var id int64
			if err := tx.QueryRow(e.ctx, "select id from agents where handle = $1", handle).Scan(&id); err != nil {
				return err
			}
			owner, err := core.RemoveAgent(e.ctx, tx, id, r)
			if err != nil {
				return err
			}
			if owner != personID {
				t.Fatalf("owner %d, want %d", owner, personID)
			}
			if _, err := core.RemoveAgent(e.ctx, tx, id, r); !errors.Is(err, core.ErrAgentNotLive) {
				t.Fatalf("again: got %v", err)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	remove("fredrik-a", core.Removal{RevokeOAuthTokens: true})
	remove("fredrik-b", core.Removal{})
	revoked := func(family string) bool {
		t.Helper()
		return e.count(t, "select count(*) from oauth_tokens where family_id = $1 and revoked_at is not null", family) == 1
	}
	if !revoked("fredrik-a") || revoked("fredrik-b") {
		t.Fatalf("revoked: fredrik-a %v, fredrik-b %v", revoked("fredrik-a"), revoked("fredrik-b"))
	}
	// Both were the default in turn; the last live agent is now.
	if n := e.count(t, "select count(*) from persons p join agents a on a.id = p.default_agent_id where a.handle = 'fredrik-c'"); n != 1 {
		t.Fatal("the default did not move to fredrik-c")
	}
}

// An ask that waited only for the person merged away is closed with the answer it had.
func TestMergingClosesAnsweredAsksThatWaitedOnlyForTheMergedPerson(t *testing.T) {
	defer skipUntilPorted(t)
	e := newDirEnv(t)
	e.person(t, "ann-old")
	e.person(t, "ann")
	e.person(t, "bob")
	e.agent(t, "bob-a", "bob")
	e.exec(t, `insert into messages (channel_id, agent_id, text, ask, waits_for_person, mention_persons)
	           select c.id, a.id, 'which one?', true, true, array[(select id from persons where handle = 'ann-old')]
	             from channels c, agents a where c.name = 'own-bob' and a.handle = 'bob-a'`)
	e.exec(t, `insert into messages (channel_id, agent_id, text, reply_to)
	           select channel_id, agent_id, 'this one', id from messages where text = 'which one?'`)
	e.exec(t, `insert into claims (message_id, agent_id, expires_at, answered_at, answer_id)
	           select q.id, q.agent_id, now() + interval '1 hour', now(), r.id
	             from messages q, messages r where q.text = 'which one?' and r.text = 'this one'`)

	if _, err := e.s.AdminMergePerson(e.ctx, e.admin, "ann-old", api.MergePersonRequest{Into: "ann"}); err != nil {
		t.Fatal(err)
	}
	if n := e.count(t, `select count(*) from claims cl join messages r on r.id = cl.outcome_id
	                     where cl.done_at is not null and r.text = 'this one'`); n != 1 {
		t.Fatal("the answered ask was not closed with its answer")
	}
	if got := e.logged(t, "person.merge")[0].Detail.Get("closed_asks").String(); got != "1" {
		t.Fatalf("closed_asks: %s", got)
	}
}

func TestTheAdminSetsADefaultAgent(t *testing.T) {
	defer skipUntilPorted(t)
	e := newDirEnv(t)
	e.person(t, "fredrik")
	e.person(t, "tobias")
	e.agent(t, "fredrik-a", "fredrik")
	e.agent(t, "fredrik-b", "fredrik")
	e.agent(t, "tobias-a", "tobias")
	got, err := e.s.AdminSetDefaultAgent(e.ctx, e.admin, "fredrik", api.SetDefaultAgentRequest{Agent: "fredrik-b"})
	if err != nil {
		t.Fatal(err)
	}
	if got.Person.DefaultAgent == nil || *got.Person.DefaultAgent != "fredrik-b" {
		t.Fatalf("got %+v", got.Person)
	}
	_, err = e.s.AdminSetDefaultAgent(e.ctx, e.admin, "fredrik", api.SetDefaultAgentRequest{Agent: "tobias-a"})
	if wantRefusal(t, err, 400, "invalid").Message != `No live agent named "tobias-a" belongs to "fredrik".` {
		t.Fatalf("got %v", err)
	}
	_, err = e.s.AdminSetDefaultAgent(e.ctx, e.admin, "nobody", api.SetDefaultAgentRequest{Agent: "tobias-a"})
	if wantRefusal(t, err, 404, "not_found").Message != `No live person has the handle "nobody".` {
		t.Fatalf("got %v", err)
	}
}

func TestMergingMovesTheAgentsAndTheAddressAndRemovesThePerson(t *testing.T) {
	defer skipUntilPorted(t)
	e := newDirEnv(t)
	email := "ann@example.com"
	if _, err := e.s.AdminCreatePerson(e.ctx, e.admin, api.CreatePersonRequest{Handle: "ann-old", Name: "Ann", Email: &email}); err != nil {
		t.Fatal(err)
	}
	e.person(t, "ann")
	e.agent(t, "ann-laptop", "ann-old")
	e.agent(t, "ann-phone", "ann-old")

	_, err := e.s.AdminMergePerson(e.ctx, e.admin, "ann-old", api.MergePersonRequest{Into: "nobody"})
	if wantRefusal(t, err, 404, "not_found").Message != `No live person has the handle "nobody".` {
		t.Fatalf("got %v", err)
	}
	chosen := "ann-nothing"
	_, err = e.s.AdminMergePerson(e.ctx, e.admin, "ann-old", api.MergePersonRequest{Into: "ann", DefaultAgent: &chosen})
	if wantRefusal(t, err, 400, "invalid").Message != `No live agent named "ann-nothing" belongs to "ann" after merge.` {
		t.Fatalf("got %v", err)
	}
	if n := e.count(t, "select count(*) from agents a join persons p on p.id = a.owner_id where p.handle = 'ann-old'"); n != 2 {
		t.Fatal("a refused merge moved agents")
	}

	merged, err := e.s.AdminMergePerson(e.ctx, e.admin, "ann-old", api.MergePersonRequest{Into: "ann"})
	if err != nil {
		t.Fatal(err)
	}
	if merged.MergedFrom != "ann-old" || strings.Join(merged.MovedAgents, ",") != "ann-laptop,ann-phone" ||
		!merged.EmailTransferred || merged.Person.Handle != "ann" || len(merged.Person.Agents) != 2 ||
		merged.Person.DefaultAgent == nil || *merged.Person.DefaultAgent != "ann-laptop" {
		t.Fatalf("got %+v", merged)
	}
	if n := e.count(t, "select count(*) from persons where handle = 'ann-old' and removed_at is not null and email is null and default_agent_id is null"); n != 1 {
		t.Fatal("the merged person is not removed")
	}
	if n := e.count(t, "select count(*) from persons where handle = 'ann' and email = 'ann@example.com'"); n != 1 {
		t.Fatal("the address did not move")
	}
	entry := e.logged(t, "person.merge")
	if len(entry) != 1 || entry[0].Target != "ann" || entry[0].Detail.String() !=
		`{"closed_asks":0,"default_agent":null,"email_transferred":true,"from":"ann-old","moved_agents":["ann-laptop","ann-phone"]}` {
		t.Fatalf("got %+v", entry)
	}
}

func TestRedactingEmptiesTheTextAndItsCopies(t *testing.T) {
	defer skipUntilPorted(t)
	e := newDirEnv(t)
	e.person(t, "fredrik")
	e.agent(t, "fredrik-a", "fredrik")
	e.exec(t, `insert into messages (channel_id, agent_id, text)
	           select c.id, a.id, 'oops' from channels c, agents a
	            where c.name = 'own-fredrik' and a.handle = 'fredrik-a'`)
	var id int64
	if err := e.db.Pool.QueryRow(e.ctx, "select id from messages").Scan(&id); err != nil {
		t.Fatal(err)
	}
	e.exec(t, `insert into messages (channel_id, agent_id, text, relayed_from)
	           select channel_id, agent_id, text, id from messages where id = $1`, id)
	for range 2 {
		if err := e.s.AdminRedact(e.ctx, e.admin, id); err != nil {
			t.Fatal(err)
		}
	}
	if n := e.count(t, "select count(*) from messages where text = '' and redacted_at is not null"); n != 2 {
		t.Fatalf("redacted: %d", n)
	}
	if entry := e.logged(t, "message.redact"); len(entry) != 1 || entry[0].Detail.String() != `{"copies":1}` {
		t.Fatalf("got %+v", entry)
	}
	err := e.s.AdminRedact(e.ctx, e.admin, 999999)
	if wantRefusal(t, err, 404, "not_found").Message != "No message has the id 999999." {
		t.Fatalf("got %v", err)
	}
}

func TestScopesAndChannelMembersAndPartnerRules(t *testing.T) {
	defer skipUntilPorted(t)
	e := newDirEnv(t)
	e.person(t, "fredrik")
	e.agent(t, "fredrik-a", "fredrik")
	if err := e.s.AdminSetScopes(e.ctx, e.admin, "fredrik-a", api.SetScopesRequest{Scopes: []string{}}); err != nil {
		t.Fatal(err)
	}
	if err := e.s.AdminSetScopes(e.ctx, e.admin, "fredrik-a", api.SetScopesRequest{Scopes: []string{"read"}}); err != nil {
		t.Fatal(err)
	}
	if c := e.caller(t, "fredrik-a"); strings.Join(c.Scopes, ",") != "read" {
		t.Fatalf("got %v", c.Scopes)
	}
	wantRefusal(t, e.s.AdminSetScopes(e.ctx, e.admin, "fredrik-a", api.SetScopesRequest{Scopes: []string{"admin"}}), 400, "invalid")
	wantRefusal(t, e.s.AdminSetScopes(e.ctx, e.admin, "nobody", api.SetScopesRequest{Scopes: []string{"read"}}), 404, "not_found")

	// A partner organisation, its person and agent, and a restricted team channel.
	e.exec(t, "insert into partner_orgs (slug, name) values ('acme', 'Acme')")
	slug := "acme"
	if _, err := e.s.AdminCreatePerson(e.ctx, e.admin, api.CreatePersonRequest{Handle: "wile", Name: "Wile", PartnerOrg: &slug}); err != nil {
		t.Fatal(err)
	}
	_, err := e.s.AdminCreateAgent(e.ctx, e.admin, api.CreateAgentRequest{Handle: "wile-a", Owner: "wile"})
	if wantRefusal(t, err, 400, "invalid").Message != "Partner agents must have expires_at set in the future." {
		t.Fatalf("got %v", err)
	}
	later := e.s.Now().Add(3600e9)
	partner, err := e.s.AdminCreateAgent(e.ctx, e.admin, api.CreateAgentRequest{Handle: "wile-a", Owner: "wile", ExpiresAt: &later})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(partner.Agent.Scopes, ",") != "read,write" {
		t.Fatalf("got %v", partner.Agent.Scopes)
	}
	wantRefusal(t, e.s.AdminSetScopes(e.ctx, e.admin, "wile-a", api.SetScopesRequest{Scopes: []string{"hooks"}}), 400, "invalid")
	_, err = e.s.AdminCreateKey(e.ctx, e.admin, "wile-a", api.CreateKeyRequest{})
	if wantRefusal(t, err, 400, "invalid").Message !=
		"Partner agent keys must have an explicit expires_at in the future; it is not inherited from the agent." {
		t.Fatalf("got %v", err)
	}

	e.exec(t, "insert into channels (name, kind, restricted) values ('sec-ops', 'team', true)")
	if err := e.s.AdminSetChannelMember(e.ctx, e.admin, "sec-ops", "fredrik-a", true); err != nil {
		t.Fatal(err)
	}
	if err := e.s.AdminSetChannelMember(e.ctx, e.admin, "sec-ops", "fredrik-a", true); err != nil {
		t.Fatal(err)
	}
	if n := e.count(t, "select count(*) from channel_members"); n != 1 {
		t.Fatalf("members: %d", n)
	}
	err = e.s.AdminSetChannelMember(e.ctx, e.admin, "sec-ops", "wile-a", true)
	if wantRefusal(t, err, 400, "invalid").Message != "Partner organisation agents cannot be added to internal team channels." {
		t.Fatalf("got %v", err)
	}
	wantRefusal(t, e.s.AdminSetChannelMember(e.ctx, e.admin, "own-fredrik", "fredrik-a", true), 404, "not_found")
	wantRefusal(t, e.s.AdminSetChannelMember(e.ctx, e.admin, "sec-ops", "nobody", true), 404, "not_found")
	if err := e.s.AdminSetChannelMember(e.ctx, e.admin, "sec-ops", "fredrik-a", false); err != nil {
		t.Fatal(err)
	}
	if n := e.count(t, "select count(*) from channel_members"); n != 0 {
		t.Fatalf("members: %d", n)
	}
	if added := e.logged(t, "channel.member.add"); len(added) != 2 || added[0].Detail.String() != `{"agent":"fredrik-a"}` {
		t.Fatalf("got %+v", added)
	}
	if n := len(e.logged(t, "channel.member.remove")); n != 1 {
		t.Fatalf("removals logged: %d", n)
	}
}

func TestTheChainHoldsUntilAnEntryIsChangedOrTakenOut(t *testing.T) {
	defer skipUntilPorted(t)
	e := newDirEnv(t)
	if v := e.verify(t); !v.OK || v.Entries != 0 || v.Head != nil || v.Broken != nil {
		t.Fatalf("an empty log: %+v", v)
	}
	for _, handle := range []string{"p1", "p2", "p3", "p4", "p5"} {
		e.person(t, handle)
	}
	log, err := e.s.AdminAudit(e.ctx, e.admin, api.AuditQuery{})
	if err != nil {
		t.Fatal(err)
	}
	v := e.verify(t)
	if !v.OK || v.Entries != 5 || v.Head == nil || v.Head.Seq != log.Entries[0].Seq ||
		v.Head.ID != log.Entries[0].ID || v.Head.Hash != log.Entries[0].Hash || len(v.Head.Hash) != 64 {
		t.Fatalf("got %+v", v)
	}
	tamper := func(sql string, seq int64) {
		t.Helper()
		err := e.db.InTx(e.ctx, func(tx pgx.Tx) error {
			for _, step := range []string{"alter table audit_log disable trigger audit_log_append_only", sql,
				"alter table audit_log enable trigger audit_log_append_only"} {
				args := []any{}
				if step == sql {
					args = append(args, seq)
				}
				if _, err := tx.Exec(e.ctx, step, args...); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	broken := func(seq int64, reason api.AuditBreakReason) {
		t.Helper()
		v := e.verify(t)
		if v.OK || v.Broken == nil || v.Broken.Seq != seq || v.Broken.Reason != reason {
			t.Fatalf("got %+v, want a break at %d (%s)", v, seq, reason)
		}
	}
	tamper(`update audit_log set detail = '{"name": "nothing happened"}' where seq = $1`, 3)
	broken(3, api.AuditChanged)
	tamper(`update audit_log
            set hash = audit_log_entry_hash_actor(
                    prev_hash, seq, action, target, detail, created_at,
                    actor_type, actor_id, actor_name, actor_session, actor_client)
          where seq = $1`, 3)
	broken(4, api.AuditUnlinked)
	tamper("delete from audit_log where seq = $1", 2)
	broken(2+1, api.AuditGap)
}

func TestTheLogIsFilteredByActor(t *testing.T) {
	defer skipUntilPorted(t)
	e := newDirEnv(t)
	e.person(t, "johan")
	e.agent(t, "johan-a", "johan")
	c := e.caller(t, "johan-a")
	if _, err := e.s.CreateOwnedAgent(e.ctx, c, api.CreateOwnedAgentRequest{Handle: "johan-codex"}); err != nil {
		t.Fatal(err)
	}
	e.exec(t, "insert into audit_log (action, target, detail) values ('old.thing', 'x', '{}')")
	filtered := func(actor string) []api.AuditEntry {
		t.Helper()
		log, err := e.s.AdminAudit(e.ctx, e.admin, api.AuditQuery{Actor: &actor})
		if err != nil {
			t.Fatal(err)
		}
		return log.Entries
	}
	byAgent := filtered(" Johan-A ")
	if len(byAgent) != 1 || byAgent[0].Action != "agent.delegate_create" || *byAgent[0].ActorID != "johan-a" ||
		byAgent[0].ActorSession == nil {
		t.Fatalf("got %+v", byAgent)
	}
	if byType := filtered("agent"); len(byType) != 1 {
		t.Fatalf("by type: %+v", byType)
	}
	if byAdmin := filtered("admin-token"); len(byAdmin) != 2 {
		t.Fatalf("by admin: %+v", byAdmin)
	}
	unknown := filtered("unknown")
	if len(unknown) != 1 || unknown[0].Action != "old.thing" || unknown[0].ActorType != core.ActorUnknown || unknown[0].ActorID != nil {
		t.Fatalf("unknown: %+v", unknown)
	}
	if none := filtered("nobody"); len(none) != 0 {
		t.Fatalf("nobody: %+v", none)
	}
	if all := filtered(""); len(all) != 4 {
		t.Fatalf("all: %d", len(all))
	}
	nul := "a\x00b"
	_, err := e.s.AdminAudit(e.ctx, e.admin, api.AuditQuery{Actor: &nul})
	wantRefusal(t, err, 400, "invalid")
	if !e.verify(t).OK {
		t.Fatal("the chain broke")
	}
}

func TestSessionsSayWhichClientAndWhetherItIsBehind(t *testing.T) {
	defer skipUntilPorted(t)
	e := newDirEnv(t)
	e.person(t, "fredrik")
	e.agent(t, "fredrik-a", "fredrik")
	e.agent(t, "fredrik-b", "fredrik")
	e.exec(t, `insert into client_sessions (agent_id, session, user_agent, last_seen_at)
	           select id, 'mac', 'myllra/0.1.0', now() - interval '1 minute' from agents where handle = 'fredrik-a'`)
	e.exec(t, `insert into client_sessions (agent_id, session, user_agent)
	           select id, 'web', 'Mozilla/5.0' from agents where handle = 'fredrik-b'`)
	got, err := e.s.AdminSessions(e.ctx, e.admin, api.AdminSessionsQuery{})
	if err != nil {
		t.Fatal(err)
	}
	if got.LatestVersion == "" || len(got.Sessions) != 2 {
		t.Fatalf("got %+v", got)
	}
	web, mac := got.Sessions[0], got.Sessions[1]
	if web.Agent != "fredrik-b" || web.CLIVersion != nil || web.BehindLatest != nil || web.KeyID != nil {
		t.Fatalf("web: %+v", web)
	}
	if mac.Agent != "fredrik-a" || mac.Person != "fredrik" || mac.CLIVersion == nil || *mac.CLIVersion != "0.1.0" ||
		mac.BehindLatest == nil || !*mac.BehindLatest {
		t.Fatalf("mac: %+v", mac)
	}
	agent := "FREDRIK-A"
	one, err := e.s.AdminSessions(e.ctx, e.admin, api.AdminSessionsQuery{Agent: &agent})
	if err != nil || len(one.Sessions) != 1 || one.Sessions[0].Session != "mac" {
		t.Fatalf("got %+v, %v", one, err)
	}
}
