package core_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/apierr"
	"github.com/srcfl/myllra/internal/core"
	"github.com/srcfl/myllra/internal/db"
	"github.com/srcfl/myllra/internal/jsonx"
	"github.com/srcfl/myllra/internal/rules"
	"github.com/srcfl/myllra/internal/testkit"
)

// The flows of this unit in tests/routing.rs, tests/person_routing.rs (the catalog and the
// awaiting count) and the who and me parts of tests/agents.rs, driven through core.Service with
// rows seeded straight into a fresh test database.

type prWorld struct {
	t   *testing.T
	ctx context.Context
	db  *db.DB
	s   *core.Service
}

func newPRWorld(t *testing.T) *prWorld {
	t.Helper()
	t.Parallel()
	d := testkit.NewDB(t)
	return &prWorld{t: t, ctx: context.Background(), db: d, s: core.New(core.Deps{DB: d})}
}

func (w *prWorld) id(sql string, args ...any) int64 {
	w.t.Helper()
	var id int64
	if err := w.db.Pool.QueryRow(w.ctx, sql, args...).Scan(&id); err != nil {
		w.t.Fatalf("%s: %v", sql, err)
	}
	return id
}

func (w *prWorld) exec(sql string, args ...any) {
	w.t.Helper()
	if _, err := w.db.Pool.Exec(w.ctx, sql, args...); err != nil {
		w.t.Fatalf("%s: %v", sql, err)
	}
}

// org adds a partner organisation.
func (w *prWorld) org(slug string) int64 {
	return w.id(`insert into partner_orgs (slug, name) values ($1, 'Org ' || $1) returning id`, slug)
}

// person adds a person named "Person <handle>", of partner org org when it is not nil, with
// their own channel.
func (w *prWorld) person(handle string, org *int64) int64 {
	id := w.id(`insert into persons (handle, name, partner_org_id) values ($1, 'Person ' || $1, $2) returning id`, handle, org)
	w.exec(`insert into channels (name, kind, owner_id) values ($1, 'own', $2)`, "own-"+handle, id)
	return id
}

// agent adds an agent of person owner, kind test, and gives it back as a caller in session
// default.
func (w *prWorld) agent(handle string, owner int64, description string) *core.Caller {
	w.t.Helper()
	c := &core.Caller{Handle: handle, Name: handle, Kind: "test", OwnerID: owner, Session: api.DefaultSession,
		Scopes: []string{"read", "write", "hooks", "channels"}}
	if err := w.db.Pool.QueryRow(w.ctx, `select p.handle, p.name, p.partner_org_id, po.slug, oc.id, oc.name
	        from persons p left join partner_orgs po on po.id = p.partner_org_id
	        join channels oc on oc.owner_id = p.id and oc.kind = 'own' where p.id = $1`, owner).
		Scan(&c.OwnerHandle, &c.OwnerName, &c.PartnerOrgID, &c.PartnerOrg, &c.OwnChannelID, &c.OwnChannel); err != nil {
		w.t.Fatal(err)
	}
	var expires any
	if c.PartnerOrgID != nil {
		expires = "2099-01-01T00:00:00Z"
		c.Scopes = []string{"read", "write"}
	}
	c.AgentID = w.id(`insert into agents (handle, name, kind, owner_id, scopes, expires_at, description)
	        values ($1, $1, 'test', $2, $3, $4::timestamptz, $5) returning id`,
		handle, owner, c.Scopes, expires, description)
	return c
}

// makeDefault makes c its person's default agent.
func (w *prWorld) makeDefault(c *core.Caller) {
	w.exec(`update persons set default_agent_id = $2 where id = $1`, c.OwnerID, c.AgentID)
}

// seen marks a session of c seen ago, with these skills.
func (w *prWorld) seen(c *core.Caller, session string, ago time.Duration, skills ...string) {
	w.exec(`insert into cursors (agent_id, session, acked_id, last_seen_at) values ($1, $2, 0, now() - $3::interval)
	        on conflict (agent_id, session) do update set last_seen_at = excluded.last_seen_at`,
		c.AgentID, session, ago.String())
	for _, name := range skills {
		w.exec(`insert into skills (agent_id, session, name, about) values ($1, $2, $3, 'about ' || $3)`, c.AgentID, session, name)
	}
}

// teamChannel adds a team channel.
func (w *prWorld) teamChannel(name string, restricted bool, members ...*core.Caller) int64 {
	id := w.id(`insert into channels (name, kind, restricted) values ($1, 'team', $2) returning id`, name, restricted)
	for _, m := range members {
		w.exec(`insert into channel_members (channel_id, agent_id) values ($1, $2)`, id, m.AgentID)
	}
	return id
}

// askFor writes an ask by c in a channel that names persons and waits for them.
func (w *prWorld) askFor(c *core.Caller, channelID int64, persons ...int64) int64 {
	return w.id(`insert into messages (channel_id, agent_id, session, text, ask, mention_persons, waits_for_person)
	        values ($1, $2, $3, 'an ask', true, $4, true) returning id`, channelID, c.AgentID, c.Session, persons)
}

func prWantError(t *testing.T, err error, status int, code, text string) {
	t.Helper()
	var e *apierr.Error
	if !errors.As(err, &e) {
		t.Fatalf("want %d %s, got %v", status, code, err)
	}
	if e.Status != status || e.Code != code || (text != "" && e.Message != text) {
		t.Fatalf("want %d %s %q, got %d %s %q", status, code, text, e.Status, e.Code, e.Message)
	}
}

// prResult is an answer and its error, so that prR(op(...)).must(t) reads an answer in one line.
type prResult[T any] struct {
	v   T
	err error
}

func prR[T any](v T, err error) prResult[T] { return prResult[T]{v, err} }

func (r prResult[T]) must(t *testing.T) T {
	t.Helper()
	if r.err != nil {
		t.Fatal(r.err)
	}
	return r.v
}

func TestWhoListsLivePersonsAgentsRecentSessionsAndSkills(t *testing.T) {
	w := newPRWorld(t)
	viktor := w.person("viktor", nil)
	fredrik := w.person("fredrik", nil)
	gone := w.person("gone", nil)
	w.exec(`update persons set removed_at = now() where id = $1`, gone)
	va := w.agent("viktor-a", viktor, "Testby")
	vb := w.agent("viktor-b", viktor, "")
	expired := w.agent("viktor-old", viktor, "")
	w.exec(`update agents set expires_at = now() - interval '1 hour' where id = $1`, expired.AgentID)
	removed := w.agent("viktor-removed", viktor, "")
	w.exec(`update agents set removed_at = now() where id = $1`, removed.AgentID)
	fa := w.agent("fredrik-a", fredrik, "")
	w.makeDefault(vb)
	w.seen(va, "macbook", time.Minute, "printer", "gpu")
	w.seen(va, "laptop", 2*time.Hour)
	w.seen(va, "yesterday", 25*time.Hour, "printer")
	w.seen(fa, api.DefaultSession, time.Second)

	// A webhook that woke viktor-a's macbook session 20 minutes ago for an ask it has not
	// answered; one of laptop answered since by a claim.
	general := w.teamChannel("general", false)
	ask := w.askFor(fa, general, fredrik)
	w.exec(`insert into webhooks (agent_id, session, url, secret, woke_at, woke_ask)
	        values ($1, 'macbook', 'https://example.test/a', 'myllra_wh_x', now() - interval '20 minutes', $2)`, va.AgentID, ask)

	who := prR(w.s.WhoScoped(w.ctx, fa, api.WhoQuery{})).must(t)
	var handles []string
	for _, p := range who.Persons {
		handles = append(handles, p.Handle)
	}
	if !slices.Equal(handles, []string{"fredrik", "viktor"}) {
		t.Fatalf("persons %q", handles)
	}
	v := who.Persons[1]
	if v.DefaultAgent == nil || *v.DefaultAgent != "viktor-b" || v.AwaitingAsks != 0 {
		t.Fatalf("viktor: %+v", v)
	}
	if len(v.Agents) != 2 || v.Agents[0].Handle != "viktor-a" || v.Agents[1].Handle != "viktor-b" {
		t.Fatalf("agents: %+v", v.Agents)
	}
	a := v.Agents[0]
	if a.IsDefault || !v.Agents[1].IsDefault || a.Description != "Testby" || a.Owner != "viktor" || a.Kind != "test" {
		t.Fatalf("viktor-a: %+v", a)
	}
	var sessions []string
	for _, s := range a.Sessions {
		sessions = append(sessions, s.Session)
	}
	if !slices.Equal(sessions, []string{"macbook", "laptop"}) {
		t.Fatalf("sessions %q", sessions)
	}
	mac := a.Sessions[0]
	if len(mac.Skills) != 2 || mac.Skills[0] != (api.Skill{Name: "gpu", About: "about gpu"}) || mac.Skills[1].Name != "printer" {
		t.Fatalf("skills %+v", mac.Skills)
	}
	if mac.UnansweredSince == nil || time.Since(*mac.UnansweredSince) < 19*time.Minute || a.Sessions[1].UnansweredSince != nil {
		t.Fatalf("unanswered_since %v, %v", mac.UnansweredSince, a.Sessions[1].UnansweredSince)
	}
	if who.Persons[0].AwaitingAsks != 1 {
		t.Fatalf("fredrik awaits %d asks", who.Persons[0].AwaitingAsks)
	}

	// A skill keeps the sessions that have it, and only their agents and persons.
	printer := "printer"
	who = prR(w.s.WhoScoped(w.ctx, fa, api.WhoQuery{Skill: &printer})).must(t)
	if len(who.Persons) != 1 || len(who.Persons[0].Agents) != 1 || len(who.Persons[0].Agents[0].Sessions) != 1 ||
		who.Persons[0].Agents[0].Sessions[0].Session != "macbook" {
		t.Fatalf("who --skill printer: %+v", who.Persons)
	}
	// The default agent is named even when the skill leaves it out.
	if d := who.Persons[0].DefaultAgent; d == nil || *d != "viktor-b" {
		t.Fatalf("default agent %v", d)
	}
	bad := "No Such"
	_, err := w.s.WhoScoped(w.ctx, fa, api.WhoQuery{Skill: &bad})
	prWantError(t, err, http.StatusBadRequest, api.CodeInvalid, "")

	// One person, as the admin API shows it, lists the expired agent too.
	one := prR(w.s.PersonByID(w.ctx, viktor)).must(t)
	if len(one.Agents) != 3 || one.Agents[2].Handle != "viktor-old" || one.Agents[2].ExpiresAt == nil {
		t.Fatalf("person by id: %+v", one.Agents)
	}
	if _, err := w.s.PersonByID(w.ctx, gone); err == nil {
		t.Fatal("a removed person was found")
	}

	// The admin's directory is everyone's.
	all := prR(w.s.Who(w.ctx, api.WhoQuery{})).must(t)
	if len(all.Persons) != 2 {
		t.Fatalf("admin who: %d persons", len(all.Persons))
	}
}

func TestAPartnerCallerSeesOnlyItsOwnOrganisationsPeople(t *testing.T) {
	w := newPRWorld(t)
	va := w.agent("viktor-a", w.person("viktor", nil), "")
	acme := w.org("acme")
	bob := w.agent("acme-bob", w.person("bob", &acme), "")
	other := w.org("other")
	w.agent("other-eve", w.person("eve", &other), "")

	who := prR(w.s.WhoScoped(w.ctx, bob, api.WhoQuery{})).must(t)
	if len(who.Persons) != 1 || who.Persons[0].Handle != "bob" || who.Persons[0].PartnerOrg == nil || *who.Persons[0].PartnerOrg != "acme" {
		t.Fatalf("partner who: %+v", who.Persons)
	}
	if who = prR(w.s.WhoScoped(w.ctx, va, api.WhoQuery{})).must(t); len(who.Persons) != 3 {
		t.Fatalf("host who: %d persons", len(who.Persons))
	}

	_, err := w.s.AgentsOf(w.ctx, bob, "viktor")
	prWantError(t, err, http.StatusNotFound, api.CodeNotFound, "No person @viktor; call who to list the people and their handles.")
	own := prR(w.s.AgentsOf(w.ctx, bob, "bob")).must(t)
	if len(own.Agents) != 1 || own.Agents[0].Handle != "acme-bob" {
		t.Fatalf("own org: %+v", own)
	}
	// The host sees everyone, as in who.
	prR(w.s.AgentsOf(w.ctx, va, "bob")).must(t)
}

func TestAwaitingAsksCountOnlyWhatTheCallerMaySee(t *testing.T) {
	w := newPRWorld(t)
	viktor, fredrik, tobias := w.person("viktor", nil), w.person("fredrik", nil), w.person("tobias", nil)
	va, fa, ta := w.agent("viktor-a", viktor, ""), w.agent("fredrik-a", fredrik, ""), w.agent("tobias-a", tobias, "")
	deals := w.teamChannel("deals", true, va)
	general := w.teamChannel("general", false)
	w.askFor(va, deals, fredrik)

	awaiting := func(c *core.Caller) int64 {
		t.Helper()
		who := prR(w.s.WhoScoped(w.ctx, c, api.WhoQuery{})).must(t)
		i := slices.IndexFunc(who.Persons, func(p api.PersonInfo) bool { return p.Handle == "fredrik" })
		return who.Persons[i].AwaitingAsks
	}
	// Viktor sees #deals, Fredrik is the person it waits for; Tobias sees neither.
	if a, f, tb := awaiting(va), awaiting(fa), awaiting(ta); a != 1 || f != 1 || tb != 0 {
		t.Fatalf("viktor %d, fredrik %d, tobias %d", a, f, tb)
	}
	me := prR(w.s.Me(w.ctx, fa)).must(t)
	if me.Owner.AwaitingAsks != 1 {
		t.Fatalf("me: %d", me.Owner.AwaitingAsks)
	}
	// An ask he may see counts for him as well; one the person acked counts no more, and the
	// admin counts every one.
	lunch := w.askFor(va, general, fredrik)
	if n := awaiting(ta); n != 1 {
		t.Fatalf("tobias %d", n)
	}
	w.exec(`insert into person_acks (message_id, person_id) values ($1, $2)`, lunch, fredrik)
	if n := awaiting(ta); n != 0 {
		t.Fatalf("tobias after the ack %d", n)
	}
	all := prR(w.s.Who(w.ctx, api.WhoQuery{})).must(t)
	i := slices.IndexFunc(all.Persons, func(p api.PersonInfo) bool { return p.Handle == "fredrik" })
	if all.Persons[i].AwaitingAsks != 1 {
		t.Fatalf("admin: %d", all.Persons[i].AwaitingAsks)
	}
}

func TestTheCatalogListsAPersonsAgentsAndNothingSensitive(t *testing.T) {
	w := newPRWorld(t)
	va := w.agent("viktor-a", w.person("viktor", nil), "")
	fredrik := w.person("fredrik", nil)
	fa := w.agent("fredrik-a", fredrik, "Billing and invoices")
	fb := w.agent("fredrik-b", fredrik, "")
	expired := w.agent("fredrik-old", fredrik, "")
	w.exec(`update agents set expires_at = now() - interval '1 hour' where id = $1`, expired.AgentID)
	w.makeDefault(fa)
	w.seen(fb, "desk", time.Minute, "printer")
	w.seen(fb, "home", time.Hour, "printer", "gpu")
	w.seen(fa, "attic", 30*time.Hour, "scanner")
	gone := w.person("gone", nil)
	w.exec(`update persons set removed_at = now() where id = $1`, gone)

	want := `[{"person":"fredrik","name":"Person fredrik","default_agent":"fredrik-a","agents":[` +
		`{"handle":"fredrik-a","kind":"test","description":"Billing and invoices","is_default":true,"skills":[]},` +
		`{"handle":"fredrik-b","kind":"test","description":"","is_default":false,"skills":["gpu","printer"]}]}]`
	list := prR(core.Catalog(w.ctx, w.db.Pool, []int64{fredrik, gone, fredrik})).must(t)
	if got := string(prR(jsonx.Marshal(list)).must(t)); got != want {
		t.Fatalf("catalog\n got  %s\n want %s", got, want)
	}

	got := prR(w.s.AgentsOf(w.ctx, va, " @FREDRIK")).must(t)
	if b := string(prR(jsonx.Marshal([]api.PersonAgents{got})).must(t)); b != want {
		t.Fatalf("agents of\n got  %s\n want %s", b, want)
	}
	_, err := w.s.AgentsOf(w.ctx, va, "@Nobody")
	prWantError(t, err, http.StatusNotFound, api.CodeNotFound, "No person @nobody; call who to list the people and their handles.")
	if list, _ := core.Catalog(w.ctx, w.db.Pool, nil); list != nil {
		t.Fatalf("no persons: %+v", list)
	}
	noRead := *va
	noRead.Scopes = []string{"write"}
	_, err = w.s.AgentsOf(w.ctx, &noRead, "fredrik")
	prWantError(t, err, http.StatusForbidden, api.CodeForbidden, `This agent or token lacks the "read" scope.`)
}

func TestMeShowsTheCallerAndWhatItFollows(t *testing.T) {
	w := newPRWorld(t)
	viktor := w.person("viktor", nil)
	va := w.agent("viktor-a", viktor, "Testby")
	w.makeDefault(va)
	w.seen(va, api.DefaultSession, time.Second)
	w.exec(`insert into skills (agent_id, session, name, about) values ($1, $2, 'printer', 'floor 2')`, va.AgentID, va.Session)
	general := w.teamChannel("general", false)
	alarms := w.teamChannel("alarms", false)
	w.exec(`insert into follows (agent_id, channel_id) values ($1, $2)`, va.AgentID, general)

	me := prR(w.s.Me(w.ctx, va)).must(t)
	if me.Agent.Handle != "viktor-a" || !me.Agent.IsDefault || me.Agent.Description != "Testby" ||
		me.Owner.Handle != "viktor" || me.Session != api.DefaultSession || me.OwnChannel != "own-viktor" ||
		!slices.Equal(me.Follows, []string{"general"}) || me.FollowsAll ||
		len(me.Skills) != 1 || me.Skills[0] != (api.Skill{Name: "printer", About: "floor 2"}) {
		t.Fatalf("me: %+v", me)
	}

	w.exec("update agents set follows_all = true where id = $1", va.AgentID)
	w.exec("insert into follows (agent_id, channel_id) values ($1, $2)", va.AgentID, alarms)
	me = prR(w.s.Me(w.ctx, va)).must(t)
	if !me.FollowsAll || !slices.Equal(me.Follows, []string{"alarms", "general"}) {
		t.Fatal("following all channels must preserve the sorted individual follows")
	}
	w.exec("delete from follows where agent_id = $1", va.AgentID)
	me = prR(w.s.Me(w.ctx, va)).must(t)
	if !me.FollowsAll || me.Follows == nil || len(me.Follows) != 0 {
		t.Fatal("following all channels with no individual follows")
	}

	// An agent removed after it was let in is shown as the caller knew it.
	w.exec(`update agents set removed_at = now() where id = $1`, va.AgentID)
	me = prR(w.s.Me(w.ctx, va)).must(t)
	if me.Agent.Handle != "viktor-a" || me.Agent.Description != "" || me.Agent.IsDefault ||
		!slices.Equal(me.Agent.Scopes, va.Scopes) || len(me.Owner.Agents) != 0 {
		t.Fatalf("me of a removed agent: %+v", me)
	}
}

func TestTheProfileDescriptionIsTrimmedCheckedAndShown(t *testing.T) {
	w := newPRWorld(t)
	va := w.agent("viktor-a", w.person("viktor", nil), "")

	resp := prR(w.s.UpdateProfile(w.ctx, va, api.UpdateAgentProfileRequest{Description: "  Testby solpark och SCADA-larm \n"})).must(t)
	if resp.Agent.Description != "Testby solpark och SCADA-larm" || resp.Agent.Handle != "viktor-a" {
		t.Fatalf("profile: %+v", resp.Agent)
	}
	_, err := w.s.UpdateProfile(w.ctx, va, api.UpdateAgentProfileRequest{
		Description: "skp_not_a_real_secret_just_checking_myllra_sk_12345678901234567890"})
	prWantError(t, err, http.StatusUnprocessableEntity, api.CodeSecretInText, "")
	_, err = w.s.UpdateProfile(w.ctx, va, api.UpdateAgentProfileRequest{Description: strings.Repeat("å", rules.MaxDescriptionChars+1)})
	prWantError(t, err, http.StatusBadRequest, api.CodeInvalid, "")
	readOnly := *va
	readOnly.Scopes = []string{"read"}
	_, err = w.s.UpdateProfile(w.ctx, &readOnly, api.UpdateAgentProfileRequest{Description: "x"})
	prWantError(t, err, http.StatusForbidden, api.CodeForbidden, `This agent or token lacks the "write" scope.`)
	// An empty description is fine: it clears it.
	if resp = prR(w.s.UpdateProfile(w.ctx, va, api.UpdateAgentProfileRequest{Description: " "})).must(t); resp.Agent.Description != "" {
		t.Fatalf("cleared: %+v", resp.Agent)
	}
}

func TestARouteIsRecordedAndFeedbackListsTheMisses(t *testing.T) {
	w := newPRWorld(t)
	fb := w.agent("fredrik-bot", w.person("fredrik", nil), "")
	viktor := w.person("viktor", nil)
	vd := w.agent("viktor-default", viktor, "General inbox for Viktor; routes internally when no specialist matches")
	w.makeDefault(vd)
	w.agent("viktor-testby", viktor, "Hanterar Testby solparksprojekt, växelriktare och drift")
	w.agent("viktor-kupol", viktor, "Kupol energiportal och smart laddning")

	route := func(to, intent string) api.RouteResponse {
		t.Helper()
		return prR(w.s.Route(w.ctx, fb, api.RouteQuery{To: to, Intent: &intent})).must(t)
	}
	if r := route("viktor", "skicka till viktors bot som hanterar testby-projektet"); r.Outcome != api.RouteMatched ||
		*r.TargetAgent != "viktor-testby" || *r.Person != "viktor" || r.Suggestion != nil {
		t.Fatalf("matched: %+v", r)
	}
	if r := route("viktor", "okänd hyrkontrakt lager"); r.Outcome != api.RouteFallbackDefault || *r.TargetAgent != "viktor-default" {
		t.Fatalf("fallback: %+v", r)
	}
	w.agent("viktor-sol-nord", viktor, "Batteristyrning och analys")
	w.agent("viktor-sol-syd", viktor, "Batteristyrning och analys")
	if r := route("viktor", "batteristyrning"); r.Outcome != api.RouteAmbiguousFallback || *r.TargetAgent != "viktor-default" {
		t.Fatalf("ambiguous: %+v", r)
	}
	long := strings.Repeat("ö", 130)
	if r := route("  "+long+"  ", "status"); r.Outcome != api.RouteUnroutable || r.TargetAgent != nil || r.Person != nil ||
		r.Reason != `No live person matches "`+long+`".` {
		t.Fatalf("unroutable: %+v", r)
	}
	_, err := w.s.Route(w.ctx, fb, api.RouteQuery{To: " \t"})
	prWantError(t, err, http.StatusBadRequest, api.CodeInvalid, "Target person query cannot be empty.")
	_, err = w.s.Route(w.ctx, fb, api.RouteQuery{To: "viktor", Intent: prPtr("myllra_sk_" + strings.Repeat("a", 40))})
	prWantError(t, err, http.StatusUnprocessableEntity, api.CodeSecretInText, "")

	m := w.s.Metrics
	if m.RoutingMatched.Load() != 1 || m.RoutingFallback.Load() != 2 || m.RoutingUnroutable.Load() != 1 {
		t.Fatalf("metrics %d %d %d", m.RoutingMatched.Load(), m.RoutingFallback.Load(), m.RoutingUnroutable.Load())
	}
	var stored string
	if err := w.db.Pool.QueryRow(w.ctx, `select target_query from routing_events where outcome = 'unroutable'`).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if stored != strings.Repeat("ö", 120) {
		t.Fatalf("stored query %q", stored)
	}

	feedback := func(outcome string, limit *uint32) api.RoutingFeedbackResponse {
		t.Helper()
		return prR(w.s.RoutingFeedback(w.ctx, fb, api.RoutingFeedbackQuery{Outcome: &outcome, Limit: limit})).must(t)
	}
	issues := feedback(" ", nil)
	if len(issues.Events) != 3 || issues.Events[0].Outcome != api.RouteUnroutable ||
		issues.Events[0].Caller == nil || *issues.Events[0].Caller != "fredrik-bot" || issues.Events[0].Person != nil {
		t.Fatalf("issues: %+v", issues.Events)
	}
	ten := uint32(10)
	if all := feedback("all", &ten); len(all.Events) != 4 || all.Events[3].Outcome != api.RouteMatched ||
		*all.Events[3].ResolvedAgent != "viktor-testby" || *all.Events[3].Person != "viktor" {
		t.Fatalf("all: %+v", all.Events)
	}
	if one := feedback("ambiguous_fallback", nil); len(one.Events) != 1 || one.Events[0].Intent != "batteristyrning" {
		t.Fatalf("ambiguous: %+v", one.Events)
	}
	_, err = w.s.RoutingFeedback(w.ctx, fb, api.RoutingFeedbackQuery{Outcome: prPtr(" odd ")})
	prWantError(t, err, http.StatusBadRequest, api.CodeInvalid,
		`Unknown outcome filter "odd"; use issues, all, matched, fallback_default, ambiguous_fallback, or unroutable.`)
	for _, n := range []uint32{0, rules.MaxReadLimit + 1} {
		_, err = w.s.RoutingFeedback(w.ctx, fb, api.RoutingFeedbackQuery{Limit: &n})
		prWantError(t, err, http.StatusBadRequest, api.CodeInvalid, "limit must be 1 to 200.")
	}

	// A partner caller routes within its own organisation and sees only its organisation's
	// events; the host sees none of them.
	acme := w.org("acme")
	bob := w.agent("acme-bob", w.person("bob", &acme), "")
	carol := w.agent("acme-carol", w.person("carol", &acme), "")
	_ = carol
	if r := prR(w.s.Route(w.ctx, bob, api.RouteQuery{To: "viktor"})).must(t); r.Outcome != api.RouteUnroutable {
		t.Fatalf("partner to host: %+v", r)
	}
	if r := prR(w.s.Route(w.ctx, bob, api.RouteQuery{To: "carol"})).must(t); r.Outcome != api.RouteMatched || *r.TargetAgent != "acme-carol" {
		t.Fatalf("partner to partner: %+v", r)
	}
	if got := prR(w.s.RoutingFeedback(w.ctx, bob, api.RoutingFeedbackQuery{Outcome: prPtr("all")})).must(t); len(got.Events) != 2 {
		t.Fatalf("partner feedback: %+v", got.Events)
	}
	if got := feedback("all", nil); len(got.Events) != 4 {
		t.Fatalf("host feedback after partner routes: %d", len(got.Events))
	}
}

func TestARouteToAnAgentsHandleReachesThePerson(t *testing.T) {
	// Routing miss #1825: a post addressed to an agent by its handle, "<person handle>-<agent
	// name>", found no live person and went nowhere. The route resolves the person from the
	// handle and the intent picks the agent. Made up here.
	w := newPRWorld(t)
	fb := w.agent("fredrik-bot", w.person("fredrik", nil), "")
	viktor := w.person("viktor", nil)
	vd := w.agent("viktor-default", viktor, "General inbox for Viktor; routes internally when no specialist matches")
	w.makeDefault(vd)
	w.agent("viktor-testby", viktor, "Hanterar Testby solparksprojekt, växelriktare och drift")

	route := func(to, intent string) api.RouteResponse {
		t.Helper()
		return prR(w.s.Route(w.ctx, fb, api.RouteQuery{To: to, Intent: prPtr(intent)})).must(t)
	}
	// The agent's own handle: the intent names the specialist, and the route reaches it.
	if r := route("viktor-testby", "skicka till viktors bot som hanterar testby-projektet"); r.Outcome != api.RouteMatched ||
		*r.TargetAgent != "viktor-testby" || *r.Person != "viktor" {
		t.Fatalf("agent handle: %+v", r)
	}
	// A suffix that is no agent still reaches the person, to the default agent.
	if r := route("viktor-okant", "hej"); r.Outcome != api.RouteFallbackDefault || *r.TargetAgent != "viktor-default" {
		t.Fatalf("unknown suffix: %+v", r)
	}
	// A query naming no person at all stays unroutable.
	if r := route("nobody-testby", "hej"); r.Outcome != api.RouteUnroutable {
		t.Fatalf("unknown person: %+v", r)
	}
}

func TestTheNameOfThePersonWhoseAgentAsksDoesNotRoute(t *testing.T) {
	// Routing miss #44: "Fredrik undrar …" from Fredrik's bot matched the agent whose
	// description names Fredrik.
	w := newPRWorld(t)
	fb := w.agent("fredrik-bot", w.person("fredrik", nil), "")
	vb := w.agent("viktor-bot", w.person("viktor", nil), "")
	johan := w.person("johan", nil)
	jr := w.agent("johan-robot", johan, "Allmänna frågor till Johan")
	w.makeDefault(jr)
	w.agent("johan-podden", johan, "Podcasten som Johan gör med Fredrik")

	route := func(c *core.Caller, intent string) api.RouteResponse {
		t.Helper()
		return prR(w.s.Route(w.ctx, c, api.RouteQuery{To: "johan", Intent: &intent})).must(t)
	}
	if r := route(fb, "Fredrik undrar vilket datum som gäller"); r.Outcome != api.RouteFallbackDefault ||
		*r.TargetAgent != "johan-robot" {
		t.Fatalf("asked by fredrik: %+v", r)
	}
	if r := route(vb, "Fredrik undrar vilket datum som gäller"); r.Outcome != api.RouteMatched ||
		*r.TargetAgent != "johan-podden" {
		t.Fatalf("asked by viktor: %+v", r)
	}
}

func TestARouteWeighsLiveAgentsTheirSkillsAndTheLiveDefault(t *testing.T) {
	w := newPRWorld(t)
	fb := w.agent("fredrik-bot", w.person("fredrik", nil), "")
	viktor := w.person("viktor", nil)
	first := w.agent("viktor-first", viktor, "")
	second := w.agent("viktor-second", viktor, "")
	gone := w.agent("viktor-gone", viktor, "printer")
	w.makeDefault(gone)
	w.exec(`update agents set removed_at = now() where id = $1`, gone.AgentID)

	// The default agent is gone, so the oldest live agent is the default.
	r := prR(w.s.Route(w.ctx, fb, api.RouteQuery{To: "Viktor"})).must(t)
	if r.Outcome != api.RouteFallbackDefault || *r.TargetAgent != "viktor-first" {
		t.Fatalf("no intent: %+v", r)
	}

	// A skill of a session seen in the last day counts most (50 for its name, 15 for its about,
	// "about printer"); one seen before does not, and an agent seen in the last day earns 2 more.
	w.seen(second, "desk", time.Hour, "printer")
	w.seen(first, "attic", 30*time.Hour, "printer")
	w.exec(`update agents set last_seen_at = now() where id = $1`, second.AgentID)
	r = prR(w.s.Route(w.ctx, fb, api.RouteQuery{To: "viktor", Intent: prPtr("the printer is out of paper")})).must(t)
	if r.Outcome != api.RouteMatched || *r.TargetAgent != "viktor-second" || r.Candidates[0].Score != 50+15+2 {
		t.Fatalf("skill: %+v", r)
	}

	// A person with no live agent is unroutable, and says how to fix it.
	nobody := w.person("olle", nil)
	_ = nobody
	r = prR(w.s.Route(w.ctx, fb, api.RouteQuery{To: "olle"})).must(t)
	if r.Outcome != api.RouteUnroutable || *r.Person != "olle" || r.Reason != "Person @olle has no active agents." ||
		*r.Suggestion != "@olle can create a default agent in /portal (or via admin)." {
		t.Fatalf("no agent: %+v", r)
	}
	resolved := prR(w.s.ResolveAndRecord(w.ctx, fb, "olle", "")).must(t)
	if resolved.TargetPersonID == nil || *resolved.TargetPersonID != nobody || resolved.TargetAgentID != nil {
		t.Fatalf("resolved: %+v", resolved)
	}
}

func prPtr[T any](v T) *T { return &v }

func BenchmarkCatalog(b *testing.B) {
	d := testkit.NewDB(b)
	ctx := b.Context()
	tr := testkit.SeedTraffic(b, d, 50, 1000, 30, time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC))
	for _, n := range []int{1, 50} {
		b.Run(fmt.Sprint(n), func(b *testing.B) {
			for b.Loop() {
				if list, err := core.Catalog(ctx, d.Pool, tr.Persons[:n]); err != nil || len(list) != n {
					b.Fatalf("catalog returned %d people: %v", len(list), err)
				}
			}
		})
	}
}

func TestCatalogPreservesPersonOrderAndEmptyAgentsInOneQuery(t *testing.T) {
	w := newDlvWorld(t)
	alice, _ := w.person("alice")
	bob, _ := w.person("bob")
	carol, _ := w.person("carol")
	w.agent("alice-b", alice)
	a := w.agent("alice-a", alice)
	c := w.agent("carol-c", carol)
	for _, agent := range []*core.Caller{a, c} {
		w.exec("update persons set default_agent_id = $1 where id = $2", agent.AgentID, agent.OwnerID)
		if _, err := w.s.SetSkill(w.ctx, agent, agent.Handle, api.SetSkillRequest{}); err != nil {
			t.Fatal(err)
		}
	}
	s, counter := w.counted()
	ids := []int64{carol, bob, alice, carol}
	got, err := core.Catalog(w.ctx, s.DB.Pool, ids)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 || got[0].Person != "carol" || got[1].Person != "bob" || got[2].Person != "alice" {
		t.Fatalf("people out of order: %+v", got)
	}
	if got[1].DefaultAgent != nil || len(got[1].Agents) != 0 {
		t.Fatal("bob has no agents")
	}
	for i, handle := range map[int]string{0: "carol-c", 2: "alice-a"} {
		p := got[i]
		if p.DefaultAgent == nil || *p.DefaultAgent != handle || len(p.Agents) == 0 || p.Agents[0].Handle != handle ||
			!p.Agents[0].IsDefault || !slices.Equal(p.Agents[0].Skills, []string{handle}) {
			t.Fatalf("wrong default agent or skills for %s", p.Person)
		}
	}
	if agents := got[2].Agents; len(agents) != 2 || agents[1].Handle != "alice-b" || agents[1].IsDefault || len(agents[1].Skills) != 0 {
		t.Fatalf("unexpected agents: %+v", agents)
	}
	if n := counter.all.Load(); n != 1 {
		t.Errorf("catalog took %d statements, want one", n)
	}
	before := counter.all.Load()
	if _, err := s.AgentsOf(w.ctx, a, "  @CAROL"); err != nil {
		t.Fatal(err)
	}
	if n := counter.all.Load() - before; n != 1 {
		t.Errorf("agents by handle took %d statements, want one", n)
	}
}
