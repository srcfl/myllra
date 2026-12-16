package core_test

// The flows of tests/claims.rs, tests/hooks.rs, tests/leases.rs and the asks-to-people half of
// tests/person_routing.rs, driven through core.Service against a fresh test database with rows
// seeded straight into it. Each Go test names the Rust test it ports.

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/apierr"
	"github.com/srcfl/myllra/internal/core"
	"github.com/srcfl/myllra/internal/db"
	"github.com/srcfl/myllra/internal/egress"
	"github.com/srcfl/myllra/internal/limits"
	"github.com/srcfl/myllra/internal/testkit"
	"github.com/srcfl/myllra/internal/version"
)

type claimsWorld struct {
	t   *testing.T
	ctx context.Context
	db  *db.DB
	s   *core.Service
}

func newClaimsWorld(t *testing.T) *claimsWorld {
	t.Helper()
	t.Parallel()
	d := testkit.NewDB(t)
	return &claimsWorld{t: t, ctx: context.Background(), db: d, s: core.New(core.Deps{DB: d, PublicURL: testkit.PublicURL})}
}

func (w *claimsWorld) id(sql string, args ...any) int64 {
	w.t.Helper()
	var id int64
	if err := w.db.Pool.QueryRow(w.ctx, sql, args...).Scan(&id); err != nil {
		w.t.Fatalf("%s: %v", sql, err)
	}
	return id
}

func (w *claimsWorld) exec(sql string, args ...any) {
	w.t.Helper()
	if _, err := w.db.Pool.Exec(w.ctx, sql, args...); err != nil {
		w.t.Fatalf("%s: %v", sql, err)
	}
}

// person adds a person, of partner org org when it is not 0, with their own channel.
func (w *claimsWorld) person(handle string, org int64) int64 {
	var orgID *int64
	if org != 0 {
		orgID = &org
	}
	id := w.id(`insert into persons (handle, name, partner_org_id) values ($1, 'Person ' || $1, $2) returning id`, handle, orgID)
	w.exec(`insert into channels (name, kind, owner_id) values ($1, 'own', $2)`, "own-"+handle, id)
	return id
}

// agent adds an agent of person owner and gives it back as a caller in session default.
func (w *claimsWorld) agent(handle string, owner int64) *core.Caller {
	w.t.Helper()
	c := &core.Caller{Handle: handle, Name: handle, Kind: "test", OwnerID: owner, Session: api.DefaultSession,
		Scopes: slices.Clone(core.DefaultScopes)}
	if err := w.db.Pool.QueryRow(w.ctx, `select p.handle, p.name, p.partner_org_id, po.slug, oc.id, oc.name
	        from persons p left join partner_orgs po on po.id = p.partner_org_id
	        join channels oc on oc.owner_id = p.id and oc.kind = 'own' where p.id = $1`, owner).
		Scan(&c.OwnerHandle, &c.OwnerName, &c.PartnerOrgID, &c.PartnerOrg, &c.OwnChannelID, &c.OwnChannel); err != nil {
		w.t.Fatal(err)
	}
	var expires any
	if c.PartnerOrgID != nil {
		expires = "2099-01-01T00:00:00Z"
		c.Scopes = slices.Clone(core.PartnerScopes)
	}
	c.AgentID = w.id(`insert into agents (handle, name, kind, owner_id, scopes, expires_at)
	        values ($1, $1, 'test', $2, $3, $4::timestamptz) returning id`, handle, owner, c.Scopes, expires)
	return c
}

// personWithAgent is a host person and one agent of theirs, their default.
func (w *claimsWorld) personWithAgent(person, agent string) *core.Caller {
	c := w.agent(agent, w.person(person, 0))
	w.exec(`update persons set default_agent_id = $2 where id = $1`, c.OwnerID, c.AgentID)
	return c
}

// sameAgent is c in another session.
func claimsSession(c *core.Caller, session string) *core.Caller {
	other := *c
	other.Session = session
	return &other
}

// team adds a team channel, restricted to the agents given when restricted is set.
func (w *claimsWorld) team(name string, restricted bool, members ...*core.Caller) int64 {
	id := w.id(`insert into channels (name, kind, restricted) values ($1, 'team', $2) returning id`, name, restricted)
	for _, m := range members {
		w.exec(`insert into channel_members (channel_id, agent_id) values ($1, $2)`, id, m.AgentID)
	}
	return id
}

func (w *claimsWorld) follow(c *core.Caller, channel int64) {
	w.exec(`insert into follows (agent_id, channel_id) values ($1, $2)`, c.AgentID, channel)
}

// post writes a message by c into channel as a post does, mentions and all, and returns its id.
func (w *claimsWorld) post(c *core.Caller, channel int64, text string, ask bool) int64 {
	w.t.Helper()
	named, err := w.s.ResolveMentions(w.ctx, text, c.PartnerOrgID)
	if err != nil {
		w.t.Fatal(err)
	}
	msg := &core.NewMessage{ChannelID: channel, Author: core.AgentAuthor(c.AgentID, c.Session), Text: text,
		Ask: ask, Mentions: named}
	id, err := core.InsertMessage(w.ctx, w.db.Pool, msg)
	if err != nil || id == nil {
		w.t.Fatalf("post: %v", err)
	}
	return *id
}

func (w *claimsWorld) ask(c *core.Caller, channel int64, text string) int64 {
	return w.post(c, channel, text, true)
}

func (w *claimsWorld) expireClaim(ask int64) {
	w.exec(`update claims set expires_at = now() - interval '1 second' where message_id = $1`, ask)
}

func (w *claimsWorld) redact(id int64) {
	w.exec(`update messages set text = '', redacted_at = now() where id = $1`, id)
}

func (w *claimsWorld) message(id int64) api.Message {
	w.t.Helper()
	m, err := core.MessageByID(w.ctx, w.db.Pool, id)
	if err != nil {
		w.t.Fatal(err)
	}
	return m
}

func (w *claimsWorld) replies(ask int64) int64 {
	return w.id(`select count(*) from messages where reply_to = $1`, ask)
}

func (w *claimsWorld) claim(c *core.Caller, ask int64, ttl *uint32) (api.Claim, error) {
	got, err := w.s.Claim(w.ctx, c, ask, api.ClaimRequest{TTLSeconds: ttl})
	return got.Claim, err
}

func (w *claimsWorld) mustClaim(c *core.Caller, ask int64) api.Claim {
	w.t.Helper()
	got, err := w.claim(c, ask, nil)
	if err != nil {
		w.t.Fatalf("claim %d by %s: %v", ask, c.Handle, err)
	}
	return got
}

func (w *claimsWorld) done(c *core.Caller, ask int64, text string) (api.DoneResponse, error) {
	return w.s.Done(w.ctx, c, ask, api.DoneRequest{Text: text})
}

func (w *claimsWorld) mustDone(c *core.Caller, ask int64, text string) api.DoneResponse {
	w.t.Helper()
	got, err := w.done(c, ask, text)
	if err != nil {
		w.t.Fatalf("done %d by %s: %v", ask, c.Handle, err)
	}
	return got
}

func (w *claimsWorld) openIDs(c *core.Caller, channel *string) []int64 {
	w.t.Helper()
	got, err := w.s.Open(w.ctx, c, api.OpenQuery{Channel: channel})
	if err != nil {
		w.t.Fatal(err)
	}
	ids := []int64{}
	for _, m := range got.Messages {
		ids = append(ids, m.ID)
	}
	return ids
}

func (w *claimsWorld) openCount(c *core.Caller) int64 {
	w.t.Helper()
	n, err := w.s.OpenCount(w.ctx, c)
	if err != nil {
		w.t.Fatal(err)
	}
	return n
}

// claimsWantError fails t unless err is the API error status and code.
func claimsWantError(t *testing.T, err error, status int, code string) *apierr.Error {
	t.Helper()
	var e *apierr.Error
	if !errors.As(err, &e) || e.Status != status || e.Code != code {
		t.Fatalf("got %v, want %d %s", err, status, code)
	}
	return e
}

func claimsStr(s string) *string { return &s }

func claimsTTL(n uint32) *uint32 { return &n }

func claimsItoa(n int64) string { return strconv.FormatInt(n, 10) }

// claimsSetup is Fredrik's agent fredrik-a, Tobias' agents tobias-a and tobias-b, and the
// channel alarms with an ask in it by Tobias' agent (tests/claims.rs setup).
func (w *claimsWorld) claimsSetup() (fa, ta, tb *core.Caller, alarms, ask int64) {
	fa = w.personWithAgent("fredrik", "fredrik-a")
	ta = w.personWithAgent("tobias", "tobias-a")
	tb = w.agent("tobias-b", ta.OwnerID)
	alarms = w.team("alarms", false)
	return fa, ta, tb, alarms, w.ask(ta, alarms, "Disk on db-1 is 91 % full.")
}

// all runs f for each of n at once and returns what each answered.
func claimsAtOnce[T any](n int, f func(i int) (T, error)) ([]T, []error) {
	got, errs := make([]T, n), make([]error, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() { got[i], errs[i] = f(i) })
	}
	wg.Wait()
	return got, errs
}

// ---- tests/claims.rs ----

// of_twenty_agents_that_claim_at_once_exactly_one_wins
func TestOfTwentyAgentsThatClaimAtOnceExactlyOneWins(t *testing.T) {
	w := newClaimsWorld(t)
	_, _, _, _, ask := w.claimsSetup()
	crowd := w.person("crowd", 0)
	agents := make([]*core.Caller, 20)
	for i := range agents {
		agents[i] = w.agent("crowd-"+string(rune('a'+i)), crowd)
	}
	claims, errs := claimsAtOnce(len(agents), func(i int) (api.Claim, error) { return w.claim(agents[i], ask, nil) })
	var winners []api.Claim
	for i, err := range errs {
		if err == nil {
			winners = append(winners, claims[i])
		}
	}
	if len(winners) != 1 || winners[0].State != api.ClaimHeld {
		t.Fatalf("winners %+v", winners)
	}
	for _, err := range errs {
		if err != nil {
			e := claimsWantError(t, err, http.StatusConflict, api.CodeClaimed)
			if e.Claim == nil || e.Claim.Agent != winners[0].Agent {
				t.Errorf("loser sees %+v", e.Claim)
			}
		}
	}
	// The message shows the claim too.
	if got := w.message(ask).Claim; got == nil || got.Agent != winners[0].Agent {
		t.Errorf("message claim %+v", got)
	}
}

// the_holder_renews_in_any_session
func TestTheHolderRenewsInAnySession(t *testing.T) {
	w := newClaimsWorld(t)
	fa, _, _, _, ask := w.claimsSetup()
	first, err := w.claim(claimsSession(fa, "s1"), ask, claimsTTL(60))
	if err != nil || first.Session != "s1" {
		t.Fatalf("%+v %v", first, err)
	}
	if secs := first.ExpiresAt.Sub(first.ClaimedAt).Seconds(); secs < 59 || secs > 61 {
		t.Errorf("life %v", secs)
	}
	renewed, err := w.claim(claimsSession(fa, "s2"), ask, claimsTTL(3600))
	if err != nil {
		t.Fatal(err)
	}
	if renewed.Agent != "fredrik-a" || renewed.Session != "s2" || !renewed.ClaimedAt.Equal(first.ClaimedAt) ||
		!renewed.ExpiresAt.After(first.ExpiresAt) {
		t.Errorf("renewed %+v after %+v", renewed, first)
	}
}

// the_default_life_and_its_bounds
func TestTheDefaultLifeAndItsBounds(t *testing.T) {
	w := newClaimsWorld(t)
	fa, _, _, _, ask := w.claimsSetup()
	for _, bad := range []uint32{59, 86_401} {
		_, err := w.claim(fa, ask, claimsTTL(bad))
		claimsWantError(t, err, http.StatusBadRequest, api.CodeInvalid)
	}
	got := w.mustClaim(fa, ask)
	if secs := got.ExpiresAt.Sub(got.ClaimedAt).Seconds(); secs < 1799 || secs > 1801 {
		t.Errorf("life %v", secs)
	}
}

// a_claim_that_ran_out_can_be_taken_over
func TestAClaimThatRanOutCanBeTakenOver(t *testing.T) {
	w := newClaimsWorld(t)
	fa, ta, _, _, ask := w.claimsSetup()
	w.mustClaim(fa, ask)
	_, err := w.claim(ta, ask, nil)
	if e := claimsWantError(t, err, http.StatusConflict, api.CodeClaimed); e.Claim.Agent != "fredrik-a" {
		t.Errorf("%+v", e.Claim)
	}
	if !strings.HasPrefix(err.Error(), "claimed: Agent fredrik-a holds this ask until ") {
		t.Errorf("%v", err)
	}
	w.expireClaim(ask)
	if got := w.message(ask).Claim; got == nil || got.State != api.ClaimExpired {
		t.Errorf("%+v", got)
	}
	taken := w.mustClaim(ta, ask)
	if taken.Agent != "tobias-a" || taken.Owner != "tobias" || taken.State != api.ClaimHeld {
		t.Errorf("%+v", taken)
	}
}

// only_an_ask_can_be_claimed_or_done
func TestOnlyAnAskCanBeClaimedOrDone(t *testing.T) {
	w := newClaimsWorld(t)
	fa, ta, _, alarms, ask := w.claimsSetup()
	plain := w.post(ta, alarms, "just news", false)
	w.redact(ask)
	for _, id := range []int64{plain, ask} {
		_, err := w.claim(fa, id, nil)
		claimsWantError(t, err, http.StatusConflict, api.CodeNotAnAsk)
		_, err = w.done(fa, id, "done")
		claimsWantError(t, err, http.StatusConflict, api.CodeNotAnAsk)
	}
	_, err := w.claim(fa, 999_999, nil)
	claimsWantError(t, err, http.StatusNotFound, api.CodeNotFound)
}

// done_without_a_claim
func TestDoneWithoutAClaim(t *testing.T) {
	w := newClaimsWorld(t)
	fa, _, _, _, ask := w.claimsSetup()
	got := w.mustDone(fa, ask, "Cleared 40 GB of old WAL. Back at 52 %.")
	m, c := got.Message, got.Claim
	if m.ReplyTo == nil || *m.ReplyTo != ask || m.Channel != "alarms" || m.Ask {
		t.Errorf("outcome %+v", m)
	}
	if c.State != api.ClaimDone || c.Agent != "fredrik-a" || c.OutcomeID == nil || *c.OutcomeID != m.ID || c.DoneAt == nil {
		t.Errorf("claim %+v", c)
	}
	if got := w.message(ask).Claim; got == nil || got.State != api.ClaimDone {
		t.Errorf("%+v", got)
	}
	if n := w.replies(ask); n != 1 {
		t.Errorf("%d replies", n)
	}
}

// done_after_a_claim_keeps_when_it_was_claimed
func TestDoneAfterAClaimKeepsWhenItWasClaimed(t *testing.T) {
	w := newClaimsWorld(t)
	fa, _, _, _, ask := w.claimsSetup()
	claimed := w.mustClaim(fa, ask)
	got := w.mustDone(claimsSession(fa, "other"), ask, "fixed")
	if !got.Claim.ClaimedAt.Equal(claimed.ClaimedAt) || got.Claim.State != api.ClaimDone || got.Claim.Session != "other" {
		t.Errorf("%+v", got.Claim)
	}
}

// done_against_another_agents_live_claim_is_409
func TestDoneAgainstAnotherAgentsLiveClaimIs409(t *testing.T) {
	w := newClaimsWorld(t)
	fa, ta, tb, _, ask := w.claimsSetup()
	w.mustClaim(ta, ask)
	// Not even another agent of the same person.
	for _, c := range []*core.Caller{tb, fa} {
		_, err := w.done(c, ask, "mine now")
		claimsWantError(t, err, http.StatusConflict, api.CodeClaimed)
	}
	// Nothing was written.
	if n := w.replies(ask); n != 0 {
		t.Errorf("%d replies", n)
	}
	if got := w.message(ask).Claim; got == nil || got.State != api.ClaimHeld || got.Agent != "tobias-a" {
		t.Errorf("%+v", got)
	}
	w.expireClaim(ask)
	if got := w.mustDone(fa, ask, "took it over"); got.Claim.Agent != "fredrik-a" {
		t.Errorf("%+v", got.Claim)
	}
}

// a_done_ask_stays_done
func TestADoneAskStaysDone(t *testing.T) {
	w := newClaimsWorld(t)
	fa, ta, _, _, ask := w.claimsSetup()
	w.mustDone(fa, ask, "first")
	_, err := w.done(ta, ask, "second")
	if e := claimsWantError(t, err, http.StatusConflict, api.CodeAlreadyDone); e.Claim == nil || e.Claim.State != api.ClaimDone {
		t.Errorf("%+v", e.Claim)
	}
	_, err = w.done(fa, ask, "again")
	claimsWantError(t, err, http.StatusConflict, api.CodeAlreadyDone)
	for _, c := range []*core.Caller{ta, fa} {
		_, err := w.claim(c, ask, nil)
		claimsWantError(t, err, http.StatusConflict, api.CodeAlreadyDone)
	}
	claimsWantError(t, w.s.Release(w.ctx, fa, ask), http.StatusConflict, api.CodeConflict)
}

// release_gives_a_claim_up
func TestReleaseGivesAClaimUp(t *testing.T) {
	w := newClaimsWorld(t)
	fa, ta, _, _, ask := w.claimsSetup()
	w.mustClaim(fa, ask)
	e := claimsWantError(t, w.s.Release(w.ctx, ta, ask), http.StatusConflict, api.CodeConflict)
	if e.Message != "Your agent holds no open claim on this message, so there is nothing to release." {
		t.Errorf("%q", e.Message)
	}
	if err := w.s.Release(w.ctx, fa, ask); err != nil {
		t.Fatal(err)
	}
	if got := w.message(ask).Claim; got != nil {
		t.Errorf("%+v", got)
	}
	claimsWantError(t, w.s.Release(w.ctx, fa, ask), http.StatusConflict, api.CodeConflict)
	// Now anyone may claim it.
	w.mustClaim(ta, ask)
}

// done_text_follows_the_post_rules
func TestDoneTextFollowsThePostRules(t *testing.T) {
	w := newClaimsWorld(t)
	fa, _, _, _, ask := w.claimsSetup()
	_, err := w.done(fa, ask, "")
	claimsWantError(t, err, http.StatusBadRequest, api.CodeInvalid)
	_, err = w.done(fa, ask, "token ghp_AbCdEfGhIjKlMnOpQrStUvWxYz0123456789")
	claimsWantError(t, err, http.StatusUnprocessableEntity, api.CodeSecretInText)
	// Neither left a claim behind.
	if got := w.message(ask).Claim; got != nil {
		t.Errorf("%+v", got)
	}
}

// open_lists_asks_not_done_and_not_redacted
func TestOpenListsAsksNotDoneAndNotRedacted(t *testing.T) {
	w := newClaimsWorld(t)
	fa, ta, _, alarms, ask := w.claimsSetup()
	fb := w.agent("fredrik-b", fa.OwnerID)
	quiet := w.team("quiet", false)

	second := w.ask(ta, alarms, "CPU high")
	closed := w.ask(ta, alarms, "closed")
	w.mustDone(ta, closed, "fixed")
	redacted := w.ask(ta, alarms, "oops")
	w.redact(redacted)
	w.post(ta, alarms, "not an ask", false)
	claimed := w.ask(ta, alarms, "held but open")
	w.mustClaim(ta, claimed)

	if got, want := w.openIDs(fa, claimsStr("alarms")), []int64{ask, second, claimed}; !slices.Equal(got, want) {
		t.Errorf("open in alarms %v, want %v", got, want)
	}
	// Without a channel: only what wait would hand fredrik-a. Nothing yet.
	if got := w.openIDs(fa, nil); len(got) != 0 || w.openCount(fa) != 0 {
		t.Errorf("open %v", got)
	}

	// own, mention and follow each bring asks in.
	ownAsk := w.ask(fb, fb.OwnChannelID, "for any of my sessions")
	mentionAsk := w.ask(ta, quiet, "@fredrik-a can you look?")
	w.ask(ta, quiet, "not for fredrik")
	w.follow(fa, alarms)
	want := []int64{ask, second, claimed, ownAsk, mentionAsk}
	if got := w.openIDs(fa, nil); !slices.Equal(got, want) {
		t.Errorf("open %v, want %v", got, want)
	}
	if n := w.openCount(fa); n != 5 {
		t.Errorf("open_asks %d", n)
	}
	_, err := w.s.Open(w.ctx, fa, api.OpenQuery{Channel: claimsStr("own-tobias")})
	claimsWantError(t, err, http.StatusNotFound, api.CodeNotFound)
}

// two_done_calls_at_once_give_one_outcome
func TestTwoDoneCallsAtOnceGiveOneOutcome(t *testing.T) {
	w := newClaimsWorld(t)
	fa, ta, _, _, ask := w.claimsSetup()
	both := []*core.Caller{fa, ta}
	_, errs := claimsAtOnce(2, func(i int) (api.DoneResponse, error) { return w.done(both[i], ask, "fixed it") })
	if (errs[0] == nil) == (errs[1] == nil) {
		t.Fatalf("%v", errs)
	}
	for _, err := range errs {
		if err != nil {
			claimsWantError(t, err, http.StatusConflict, api.CodeAlreadyDone)
		}
	}
	if n := w.replies(ask); n != 1 {
		t.Errorf("%d outcomes", n)
	}
}

// agents_that_take_over_a_run_out_claim_at_once_give_one_winner
func TestAgentsThatTakeOverARunOutClaimAtOnceGiveOneWinner(t *testing.T) {
	w := newClaimsWorld(t)
	fa, _, _, _, ask := w.claimsSetup()
	w.mustClaim(fa, ask)
	w.expireClaim(ask)
	crowd := w.person("crowd", 0)
	agents := make([]*core.Caller, 10)
	for i := range agents {
		agents[i] = w.agent("crowd-"+string(rune('a'+i)), crowd)
	}
	claims, errs := claimsAtOnce(len(agents), func(i int) (api.Claim, error) { return w.claim(agents[i], ask, nil) })
	winner := ""
	for i, err := range errs {
		if err == nil {
			if winner != "" {
				t.Fatalf("two winners: %s and %s", winner, claims[i].Agent)
			}
			winner = claims[i].Agent
		}
	}
	for _, err := range errs {
		if err != nil {
			if e := claimsWantError(t, err, http.StatusConflict, api.CodeClaimed); e.Claim.Agent != winner {
				t.Errorf("loser sees %s, winner %s", e.Claim.Agent, winner)
			}
		}
	}
}

// the_holder_may_release_a_claim_that_ran_out
func TestTheHolderMayReleaseAClaimThatRanOut(t *testing.T) {
	w := newClaimsWorld(t)
	fa, _, _, _, ask := w.claimsSetup()
	w.mustClaim(fa, ask)
	w.expireClaim(ask)
	if err := w.s.Release(w.ctx, fa, ask); err != nil {
		t.Fatal(err)
	}
	if got := w.message(ask).Claim; got != nil {
		t.Errorf("%+v", got)
	}
}

// directed_open_asks_stay_out_of_unmentioned_followers_open_list
func TestDirectedOpenAsksStayOutOfUnmentionedFollowersOpenList(t *testing.T) {
	w := newClaimsWorld(t)
	fa := w.personWithAgent("fredrik", "fredrik-a")
	fb := w.agent("fredrik-b", fa.OwnerID)
	watcher := w.agent("fredrik-watcher", fa.OwnerID)
	ta := w.personWithAgent("tobias", "tobias-a")
	general := w.team("general", false)
	w.follow(fa, general)
	w.follow(fb, general)
	w.exec(`update agents set follows_all = true where id = $1`, watcher.AgentID)

	forA := w.ask(ta, general, "@fredrik-a fix X")
	forPerson := w.ask(ta, general, "@fredrik triage Y")
	undirected := w.ask(ta, general, "anyone free?")

	// fredrik-a is Fredrik's default agent and follows general: it sees all three.
	if got, want := w.openIDs(fa, nil), []int64{forA, forPerson, undirected}; !slices.Equal(got, want) || w.openCount(fa) != 3 {
		t.Errorf("fredrik-a %v, want %v", got, want)
	}
	// fredrik-b follows general by name, so only the undirected ask is for it.
	if got := w.openIDs(fb, nil); !slices.Equal(got, []int64{undirected}) || w.openCount(fb) != 1 {
		t.Errorf("fredrik-b %v", got)
	}
	// The watcher follows everything: all three.
	if got := w.openIDs(watcher, nil); len(got) != 3 {
		t.Errorf("watcher %v", got)
	}
	// With the channel, every open ask in it.
	if got := w.openIDs(fb, claimsStr("general")); len(got) != 3 {
		t.Errorf("general %v", got)
	}
}

// Open lists the oldest 200 open asks, and OpenCount counts them all. The asks that are closed or
// that the caller may not see fall among the open ones and are dropped before the cap, so the cap
// takes only asks it lists; with a channel, it takes the asks still open there, answered ones
// that wait for a person included.
func TestOpenCapsTheOldestOpenAsksAfterDroppingClosedAndHiddenOnes(t *testing.T) {
	w := newClaimsWorld(t)
	fa := w.personWithAgent("fredrik", "fredrik-a")
	ta := w.personWithAgent("tobias", "tobias-a")
	general := w.team("general", false)
	secret := w.team("secret", true, ta)
	quiet := w.team("quiet", false)
	w.follow(fa, general)
	w.follow(fa, secret)
	w.exec(`insert into cursors (agent_id, session, acked_id) values ($1, $2, 0)`, fa.AgentID, fa.Session)
	w.exec(`insert into skills (agent_id, session, name) values ($1, $2, 'printer')`, fa.AgentID, fa.Session)

	var forFredrik, inGeneral []int64
	for i := range 490 {
		switch i % 7 {
		case 0: // Undirected in a channel fredrik-a follows, with a claim that ran out.
			id := w.ask(ta, general, "anyone free?")
			w.mustClaim(ta, id)
			w.expireClaim(id)
			forFredrik, inGeneral = append(forFredrik, id), append(inGeneral, id)
		case 1: // To a skill of its session, in a channel it does not follow.
			forFredrik = append(forFredrik, w.ask(ta, quiet, "@printer print the report"))
		case 2: // To it, held by another agent.
			id := w.ask(ta, general, "@fredrik-a look at this")
			w.mustClaim(ta, id)
			forFredrik, inGeneral = append(forFredrik, id), append(inGeneral, id)
		case 3: // Done.
			w.mustDone(ta, w.ask(ta, general, "@fredrik-a restart it"), "Restarted.")
		case 4: // In a restricted channel it follows but may not see.
			w.ask(ta, secret, "@fredrik-a psst")
		case 5: // Answered, so it waits for Fredrik: open in its channel only.
			id := w.ask(ta, general, "@fredrik approve?")
			w.mustDone(fa, id, "Fine by me; Fredrik decides.")
			inGeneral = append(inGeneral, id)
		case 6: // Acked by Fredrik before anyone answered, or redacted.
			id := w.ask(ta, general, "@fredrik ok?")
			if i%2 == 0 {
				if err := w.s.AckAsk(w.ctx, fa.OwnerID, "fredrik", "Person fredrik", id); err != nil {
					t.Fatal(err)
				}
			} else {
				w.redact(id)
			}
		}
	}

	if got := w.openIDs(fa, nil); !slices.Equal(got, forFredrik[:200]) {
		t.Errorf("open for fredrik-a: %d asks from %v, want 200 from %v", len(got), got[:min(3, len(got))], forFredrik[:3])
	}
	if n := w.openCount(fa); n != int64(len(forFredrik)) {
		t.Errorf("open_asks %d, want %d", n, len(forFredrik))
	}
	got, err := w.s.Open(w.ctx, ta, api.OpenQuery{Channel: claimsStr("general")})
	if err != nil {
		t.Fatal(err)
	}
	ids := []int64{}
	for _, m := range got.Messages {
		ids = append(ids, m.ID)
	}
	if !slices.Equal(ids, inGeneral[:200]) {
		t.Fatalf("open in general: %d asks, want 200", len(ids))
	}
	// Each comes with its claim as it stands, rendered as any message is.
	expired, held, answered := got.Messages[0], got.Messages[1], got.Messages[2]
	if expired.Claim == nil || expired.Claim.State != api.ClaimExpired || held.Claim == nil ||
		held.Claim.State != api.ClaimHeld || held.Claim.Agent != "tobias-a" || answered.Claim == nil ||
		answered.Claim.State != api.ClaimAwaitingPerson || !slices.Equal(answered.AwaitingPerson, []string{"fredrik"}) {
		t.Errorf("%+v\n%+v\n%+v", expired, held, answered)
	}
}

// ---- tests/hooks.rs ----

// hookToken is the token of a hook's address.
func claimsHookToken(t *testing.T, hook api.HookInfo) string {
	t.Helper()
	if hook.URL == nil {
		t.Fatal("no address")
	}
	token, ok := strings.CutPrefix(*hook.URL, testkit.PublicURL+"/in/")
	if !ok {
		t.Fatalf("address %d is not under the public address", hook.ID)
	}
	return token
}

func (w *claimsWorld) hook(c *core.Caller, channel, name string, ask *bool) (api.HookInfo, string) {
	w.t.Helper()
	made, err := w.s.CreateHook(w.ctx, c, channel, api.CreateHookRequest{Name: name, Ask: ask})
	if err != nil {
		w.t.Fatal(err)
	}
	return made.Hook, claimsHookToken(w.t, made.Hook)
}

func (w *claimsWorld) hookPost(token string, key *string, body string) (api.IncomingResponse, error) {
	return w.s.HookPost(w.ctx, token, key, false, []byte(body))
}

// making_and_listing_hooks
func TestMakingAndListingHooks(t *testing.T) {
	w := newClaimsWorld(t)
	fa := w.personWithAgent("fredrik", "fredrik-a")
	ta := w.personWithAgent("tobias", "tobias-a")
	w.team("alarms", false)

	made, token := w.hook(fa, "alarms", "grafana", nil)
	if !strings.HasPrefix(token, api.HookTokenPrefix) || len(token) != len(api.HookTokenPrefix)+43 {
		t.Errorf("token of %d characters", len(token))
	}
	if !made.Ask || made.CreatedBy != "fredrik-a" || made.Channel != "alarms" || made.LastUsedAt != nil {
		t.Errorf("%+v", made)
	}
	if _, err := w.s.CreateHook(w.ctx, fa, "alarms", api.CreateHookRequest{Name: "deploys", Ask: new(bool)}); err != nil {
		t.Fatal(err)
	}
	_, err := w.s.CreateHook(w.ctx, fa, "alarms", api.CreateHookRequest{Name: "grafana"})
	if e := claimsWantError(t, err, http.StatusConflict, api.CodeConflict); e.Message !=
		`A live hook named "grafana" is in this channel; pick another name or revoke that one.` {
		t.Errorf("%q", e.Message)
	}
	_, err = w.s.CreateHook(w.ctx, fa, "alarms", api.CreateHookRequest{Name: "Bad Name"})
	claimsWantError(t, err, http.StatusBadRequest, api.CodeInvalid)
	_, err = w.s.CreateHook(w.ctx, ta, "own-fredrik", api.CreateHookRequest{Name: "x"})
	claimsWantError(t, err, http.StatusNotFound, api.CodeNotFound)

	list, err := w.s.Hooks(w.ctx, ta, "alarms")
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, h := range list.Hooks {
		names = append(names, h.Name)
		if h.URL != nil {
			t.Errorf("listed with its address: %d", h.ID)
		}
	}
	if !slices.Equal(names, []string{"grafana", "deploys"}) {
		t.Errorf("%v", names)
	}
	if _, err := w.hookPost(token, nil, "x"); err != nil {
		t.Fatal(err)
	}
	list, _ = w.s.Hooks(w.ctx, ta, "alarms")
	if list.Hooks[0].LastUsedAt == nil {
		t.Error("a post did not stamp the hook as used")
	}
}

// a_key_dedups_while_the_ask_is_open
func TestAKeyDedupsWhileTheAskIsOpen(t *testing.T) {
	w := newClaimsWorld(t)
	fa := w.personWithAgent("fredrik", "fredrik-a")
	w.team("alarms", false)
	_, token := w.hook(fa, "alarms", "grafana", nil)

	first, err := w.hookPost(token, nil, `{"text": "disk full", "key": "disk-db-1"}`)
	if err != nil || first.Duplicate {
		t.Fatalf("%+v %v", first, err)
	}
	again, err := w.hookPost(token, nil, `{"text": "disk still full", "key": "disk-db-1"}`)
	if err != nil || !again.Duplicate || again.ID != first.ID {
		t.Fatalf("%+v %v", again, err)
	}
	// The key may come in the query too.
	byQuery, err := w.hookPost(token, claimsStr("disk-db-1"), "disk full")
	if err != nil || !byQuery.Duplicate || byQuery.ID != first.ID {
		t.Fatalf("%+v %v", byQuery, err)
	}
	// Another key is another alarm.
	other, err := w.hookPost(token, claimsStr("cpu"), "cpu high")
	if err != nil || other.Duplicate || other.ID == first.ID {
		t.Fatalf("%+v %v", other, err)
	}
	// Once the ask is done, the same key makes a fresh message.
	w.mustDone(fa, first.ID, "cleared")
	fresh, err := w.hookPost(token, nil, `{"text": "disk full again", "key": "disk-db-1"}`)
	if err != nil || fresh.Duplicate || fresh.ID <= first.ID {
		t.Fatalf("%+v %v", fresh, err)
	}
	_, err = w.hookPost(token, claimsStr(""), "x")
	claimsWantError(t, err, http.StatusBadRequest, api.CodeInvalid)
}

// unknown_and_revoked_tokens_are_404
func TestUnknownAndRevokedTokensAre404(t *testing.T) {
	w := newClaimsWorld(t)
	fa := w.personWithAgent("fredrik", "fredrik-a")
	fb := w.agent("fredrik-b", fa.OwnerID)
	ta := w.personWithAgent("tobias", "tobias-a")
	w.team("alarms", false)
	made, token := w.hook(fa, "alarms", "grafana", nil)

	_, err := w.hookPost("myllra_in_nothing-here", nil, "x")
	if e := claimsWantError(t, err, http.StatusNotFound, api.CodeNotFound); e.Message !=
		"No live hook has this address; ask its owner for the current one." {
		t.Errorf("%q", e.Message)
	}
	// Another person's agent may not revoke it; another agent of the same person may.
	claimsWantError(t, w.s.RevokeHook(w.ctx, ta, made.ID), http.StatusForbidden, api.CodeForbidden)
	if err := w.s.RevokeHook(w.ctx, fb, made.ID); err != nil {
		t.Fatal(err)
	}
	claimsWantError(t, w.s.RevokeHook(w.ctx, fa, made.ID), http.StatusNotFound, api.CodeNotFound)
	_, err = w.hookPost(token, nil, "x")
	claimsWantError(t, err, http.StatusNotFound, api.CodeNotFound)
	if list, _ := w.s.Hooks(w.ctx, fa, "alarms"); len(list.Hooks) != 0 {
		t.Errorf("%+v", list.Hooks)
	}
	// The name is free again.
	w.hook(fa, "alarms", "grafana", nil)
}

// a_hook_in_an_own_channel_is_hidden_from_others
func TestAHookInAnOwnChannelIsHiddenFromOthers(t *testing.T) {
	w := newClaimsWorld(t)
	fa := w.personWithAgent("fredrik", "fredrik-a")
	ta := w.personWithAgent("tobias", "tobias-a")
	made, _ := w.hook(fa, "own", "mine", nil)
	e := claimsWantError(t, w.s.RevokeHook(w.ctx, ta, made.ID), http.StatusNotFound, api.CodeNotFound)
	if want := "No live hook " + claimsItoa(made.ID) + " that you can see."; e.Message != want {
		t.Errorf("%q", e.Message)
	}
}

// the_61st_post_in_a_minute_is_429
func TestThe61stPostInAMinuteIs429(t *testing.T) {
	w := newClaimsWorld(t)
	w.s.Limits = &core.Limits{HookPosts: limits.PerMinute[int64](limits.HookPostsPerMinute)}
	fa := w.personWithAgent("fredrik", "fredrik-a")
	w.team("alarms", false)
	_, token := w.hook(fa, "alarms", "grafana", nil)
	for i := range 60 {
		if _, err := w.hookPost(token, nil, "alarm"+string(rune('a'+i%26))); err != nil {
			t.Fatal(err)
		}
	}
	_, err := w.hookPost(token, nil, "one too many")
	e := claimsWantError(t, err, http.StatusTooManyRequests, api.CodeRateLimited)
	if e.RetryAfter == nil || *e.RetryAfter < 1 || *e.RetryAfter > 60 {
		t.Errorf("%v", e.RetryAfter)
	}
}

// a_hook_works_after_the_agent_that_made_it_is_removed
func TestAHookWorksAfterTheAgentThatMadeItIsRemoved(t *testing.T) {
	w := newClaimsWorld(t)
	fa := w.personWithAgent("fredrik", "fredrik-a")
	w.team("alarms", false)
	_, token := w.hook(fa, "alarms", "grafana", nil)
	w.exec(`update agents set removed_at = now() where id = $1`, fa.AgentID)
	posted, err := w.hookPost(token, nil, "still here")
	if err != nil {
		t.Fatal(err)
	}
	if m := w.message(posted.ID); m.Author.Kind != api.AuthorHook || m.Author.Name != "grafana" || m.Author.Owner != "fredrik" || !m.Ask {
		t.Errorf("%+v", m.Author)
	}
}

// two_posts_with_the_same_key_at_once_make_one_message
func TestTwoPostsWithTheSameKeyAtOnceMakeOneMessage(t *testing.T) {
	w := newClaimsWorld(t)
	fa := w.personWithAgent("fredrik", "fredrik-a")
	alarms := w.team("alarms", false)
	_, token := w.hook(fa, "alarms", "grafana", nil)
	got, errs := claimsAtOnce(2, func(i int) (api.IncomingResponse, error) {
		return w.hookPost(token, nil, `{"text": "disk", "key": "disk"}`)
	})
	if errs[0] != nil || errs[1] != nil || got[0].ID != got[1].ID || got[0].Duplicate == got[1].Duplicate {
		t.Fatalf("%+v %v", got, errs)
	}
	if n := w.id(`select count(*) from messages where channel_id = $1`, alarms); n != 1 {
		t.Errorf("%d messages", n)
	}
}

// Hooks are not for partner channels (ops/hooks.rs create).
func TestNoHookOnAPartnerChannel(t *testing.T) {
	w := newClaimsWorld(t)
	fa := w.personWithAgent("fredrik", "fredrik-a")
	org := w.id(`insert into partner_orgs (slug, name, owner_id) values ('acme', 'Acme', $1) returning id`, fa.OwnerID)
	w.exec(`insert into channels (name, kind, partner_org_id) values ('partner:acme', 'partner', $1)`, org)
	_, err := w.s.CreateHook(w.ctx, fa, "partner:acme", api.CreateHookRequest{Name: "x"})
	e := claimsWantError(t, err, http.StatusForbidden, api.CodeForbidden)
	if !strings.HasPrefix(e.Message, "Incoming hooks cannot be created on partner channels") {
		t.Errorf("%q", e.Message)
	}
}

// ---- tests/leases.rs ----

func (w *claimsWorld) take(c *core.Caller, resource string, note *string, seconds *uint32) (api.LeaseResponse, error) {
	return w.s.TakeLease(w.ctx, c, api.TakeLeaseRequest{Resource: resource, Note: note, TTLSeconds: seconds})
}

func (w *claimsWorld) took(c *core.Caller, resource string) api.Lease {
	w.t.Helper()
	got, err := w.take(c, resource, nil, nil)
	if err != nil || got.Renewed {
		w.t.Fatalf("take %s: %+v %v", resource, got, err)
	}
	return got.Lease
}

func (w *claimsWorld) leases(c *core.Caller, resource *string) []api.Lease {
	w.t.Helper()
	got, err := w.s.Leases(w.ctx, c, api.LeasesQuery{Resource: resource})
	if err != nil {
		w.t.Fatal(err)
	}
	return got.Leases
}

// a_lease_refuses_an_overlapping_lease_of_another_agent_only
func TestALeaseRefusesAnOverlappingLeaseOfAnotherAgentOnly(t *testing.T) {
	w := newClaimsWorld(t)
	ann := claimsSession(w.personWithAgent("ann", "ann-a"), "work")
	bob := w.personWithAgent("bob", "bob-a")

	first, err := w.take(ann, "myllra:src/server/*", claimsStr("chains of asks"), nil)
	if err != nil || first.Renewed {
		t.Fatalf("%+v %v", first, err)
	}
	lease := first.Lease
	if lease.Resource != "myllra:src/server/*" || lease.Note != "chains of asks" || lease.Agent != "ann-a" ||
		lease.Owner != "ann" || lease.Session != "work" {
		t.Errorf("%+v", lease)
	}
	if hour := lease.ExpiresAt.Sub(lease.TakenAt).Seconds(); hour < 3595 || hour > 3605 {
		t.Errorf("life %v", hour)
	}
	// A file under the prefix, and a wider prefix over it, both overlap.
	for _, resource := range []string{"myllra:src/server/api.rs", "myllra:*", "myllra:src/server/*"} {
		_, err := w.take(bob, resource, claimsStr("mine"), nil)
		e := claimsWantError(t, err, http.StatusConflict, api.CodeLeased)
		want := "ann-a (work) holds the lease " + claimsItoa(lease.ID) + ` on "myllra:src/server/*" until ` +
			lease.ExpiresAt.UTC().Format("2006-01-02 15:04:05Z") + "; pick other work, or ask it."
		if e.Message != want {
			t.Errorf("got  %s\nwant %s", e.Message, want)
		}
	}
	// A sibling does not.
	w.took(bob, "myllra:src/cli/*")
	w.took(bob, "myllra:src/server")

	// The holder may take something inside its own lease, and taking the same resource again
	// renews it: same id, new note and length, from the session that asked.
	w.took(ann, "myllra:src/server/api.rs")
	again, err := w.take(claimsSession(ann, "other"), "myllra:src/server/*", claimsStr("still at it"), claimsTTL(120))
	if err != nil || !again.Renewed {
		t.Fatalf("%+v %v", again, err)
	}
	if l := again.Lease; l.ID != lease.ID || l.Note != "still at it" || l.Session != "other" ||
		!l.TakenAt.Equal(lease.TakenAt) || !l.ExpiresAt.Before(lease.ExpiresAt) {
		t.Errorf("%+v", l)
	}

	var resources []string
	for _, l := range w.leases(bob, nil) {
		resources = append(resources, l.Resource)
	}
	if want := []string{"myllra:src/server/*", "myllra:src/cli/*", "myllra:src/server", "myllra:src/server/api.rs"}; !slices.Equal(resources, want) {
		t.Errorf("%v", resources)
	}
	near := w.leases(bob, claimsStr("myllra:src/server/http.rs"))
	if len(near) != 1 || near[0].ID != lease.ID || near[0].Agent != "ann-a" {
		t.Errorf("%+v", near)
	}
	// An empty resource lists everything.
	if got := w.leases(bob, claimsStr("")); len(got) != 4 {
		t.Errorf("%d", len(got))
	}
}

// only_the_holder_releases_its_lease_and_an_admin_any
func TestOnlyTheHolderReleasesItsLeaseAndAnAdminAny(t *testing.T) {
	w := newClaimsWorld(t)
	ann := w.personWithAgent("ann", "ann-a")
	bob := w.personWithAgent("bob", "bob-a")

	db1 := w.took(ann, "db-1")
	_, err := w.s.ReleaseLease(w.ctx, bob, core.LeaseRef{ID: db1.ID})
	if e := claimsWantError(t, err, http.StatusForbidden, api.CodeForbidden); e.Message !=
		"The lease "+claimsItoa(db1.ID)+" belongs to ann-a; only its holder releases it, or an admin." {
		t.Errorf("%q", e.Message)
	}
	// Any session of the holder's agent may release it.
	released, err := w.s.ReleaseLease(w.ctx, claimsSession(ann, "elsewhere"), core.LeaseRef{ID: db1.ID})
	if err != nil || released.ID != db1.ID || released.Resource != "db-1" {
		t.Fatalf("%+v %v", released, err)
	}
	_, err = w.s.ReleaseLease(w.ctx, ann, core.LeaseRef{ID: db1.ID})
	if e := claimsWantError(t, err, http.StatusNotFound, api.CodeNotFound); e.Message !=
		"No live lease has the id "+claimsItoa(db1.ID)+"; it may have run out." {
		t.Errorf("%q", e.Message)
	}
	w.took(bob, "db-1")

	db2 := w.took(ann, "db-2")
	admin := core.NewAdmin(nil)
	if err := w.s.AdminReleaseLease(w.ctx, admin, db2.ID); err != nil {
		t.Fatal(err)
	}
	err = w.s.AdminReleaseLease(w.ctx, admin, db2.ID)
	if e := claimsWantError(t, err, http.StatusNotFound, api.CodeNotFound); e.Message != "No lease has the id "+claimsItoa(db2.ID)+"." {
		t.Errorf("%q", e.Message)
	}
	w.took(bob, "db-2")

	// Each step is in the audit log, the note's size but never its text.
	if _, err := w.take(ann, "db-3", claimsStr("private plan"), nil); err != nil {
		t.Fatal(err)
	}
	rows, err := w.db.Pool.Query(w.ctx, `select action, target, detail::text, actor_type from audit_log
	        where action like 'lease.%' order by id`)
	if err != nil {
		t.Fatal(err)
	}
	var log []string
	for rows.Next() {
		var action, target, detail string
		var actor *string
		if err := rows.Scan(&action, &target, &detail, &actor); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(detail, "private plan") {
			t.Errorf("the note is in the log: %s", detail)
		}
		who := "-"
		if actor != nil {
			who = *actor
		}
		log = append(log, action+" "+target+" "+who)
		if action == "lease.taken" && target == "db-3" && !strings.Contains(detail, `"note_bytes": 12`) {
			t.Errorf("%s", detail)
		}
	}
	want := []string{
		"lease.taken db-1 agent", "lease.released db-1 agent", "lease.taken db-1 agent",
		"lease.taken db-2 agent", "lease.released db-2 admin_token", "lease.taken db-2 agent",
		"lease.taken db-3 agent",
	}
	if !slices.Equal(log, want) {
		t.Errorf("audit %v\nwant  %v", log, want)
	}
}

// An admin's release waits for a take that is under way instead of holding the lease the take
// renews. The transaction here goes through the steps of TakeLease in their order, with the
// release coming in between: the lock, the audit entry of a lapsed lease, the renewal.
func TestAnAdminsReleaseAndARenewalAtOnceDoNotDeadlock(t *testing.T) {
	w := newClaimsWorld(t)
	ann := w.personWithAgent("ann", "ann-a")
	lease := w.took(ann, "db-1")

	take, err := w.db.Pool.Begin(w.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = take.Rollback(w.ctx) }()
	if err := db.XactLock(w.ctx, take, db.LeasesLock); err != nil {
		t.Fatal(err)
	}
	if err := core.WriteAudit(w.ctx, take, core.AgentActor(ann), "lease.lapsed", "old", map[string]any{}); err != nil {
		t.Fatal(err)
	}

	released := make(chan error, 1)
	go func() { released <- w.s.AdminReleaseLease(w.ctx, core.NewAdmin(nil), lease.ID) }()
	for waiting, deadline := int64(0), time.Now().Add(10*time.Second); waiting == 0; {
		if time.Now().After(deadline) {
			t.Fatal("the release never waited for the take")
		}
		time.Sleep(10 * time.Millisecond)
		waiting = w.id(`select count(*) from pg_stat_activity
		                 where datname = current_database() and wait_event_type = 'Lock'`)
	}

	if _, err := take.Exec(w.ctx, "update leases set renewed_at = now() where id = $1", lease.ID); err != nil {
		t.Errorf("the renewal: %v", err)
	}
	if err := take.Commit(w.ctx); err != nil {
		t.Errorf("the take: %v", err)
	}
	if err := <-released; err != nil {
		t.Errorf("the release: %v", err)
	}
	if n := w.id("select count(*) from leases where id = $1", lease.ID); n != 0 {
		t.Error("the released lease is still there")
	}
}

// a_lease_runs_out_on_its_own_and_so_does_a_removed_agents
func TestALeaseRunsOutOnItsOwnAndSoDoesARemovedAgents(t *testing.T) {
	w := newClaimsWorld(t)
	ann := w.personWithAgent("ann", "ann-a")
	bob := w.personWithAgent("bob", "bob-a")
	cid := w.personWithAgent("cid", "cid-a")

	lease := w.took(ann, "bench:zap-7")
	w.exec(`update leases set taken_at = now() - interval '2 hours', renewed_at = now() - interval '2 hours',
	        expires_at = now() - interval '1 second' where id = $1`, lease.ID)
	if got := w.leases(bob, nil); len(got) != 0 {
		t.Errorf("%+v", got)
	}
	_, err := w.s.ReleaseLease(w.ctx, ann, core.LeaseRef{ID: lease.ID})
	claimsWantError(t, err, http.StatusNotFound, api.CodeNotFound)
	w.took(bob, "bench:zap-7")
	if n := w.id(`select count(*) from audit_log where action = 'lease.lapsed' and target = 'bench:zap-7'
	        and actor_type = 'system'`); n != 1 {
		t.Errorf("%d lapsed entries", n)
	}

	// A removed agent holds nothing.
	w.exec(`update agents set removed_at = now() where id = $1`, bob.AgentID)
	if got := w.leases(cid, nil); len(got) != 0 {
		t.Errorf("%+v", got)
	}
	w.took(cid, "bench:zap-7")
}

// resource_note_and_length_are_checked, the part that reaches the database.
func TestResourceNoteAndLengthAreChecked(t *testing.T) {
	w := newClaimsWorld(t)
	ann := w.personWithAgent("ann", "ann-a")
	long := strings.Repeat("x", 121)
	for _, tc := range []struct {
		resource string
		note     *string
		seconds  *uint32
		says     string
	}{
		{"", nil, nil, "resource is empty"},
		{"  ", nil, nil, "resource is empty"},
		{"*", nil, nil, "name what you take"},
		{"a\nb", nil, nil, "one line"},
		{long, nil, nil, "at most 120"},
		{"a", &long, nil, "at most 120"},
		{"a", claimsStr("x\ty"), nil, "one line"},
		{"a", nil, claimsTTL(59), "60 to 86400"},
		{"a", nil, claimsTTL(86401), "60 to 86400"},
	} {
		_, err := w.take(ann, tc.resource, tc.note, tc.seconds)
		if e := claimsWantError(t, err, http.StatusBadRequest, api.CodeInvalid); !strings.Contains(e.Message, tc.says) {
			t.Errorf("%q: %q", tc.resource, e.Message)
		}
	}
	_, err := w.take(ann, "AKIAIOSFODNN7EXAMPLE", nil, nil)
	claimsWantError(t, err, http.StatusUnprocessableEntity, api.CodeSecretInText)
	_, err = w.take(ann, "db-1", claimsStr("sk-ant-api03-abcdefghijklmnopqrstuvwxyz0123456789"), nil)
	claimsWantError(t, err, http.StatusUnprocessableEntity, api.CodeSecretInText)
	_, err = w.s.Leases(w.ctx, ann, api.LeasesQuery{Resource: &long})
	claimsWantError(t, err, http.StatusBadRequest, api.CodeInvalid)
	if got := w.leases(ann, nil); len(got) != 0 {
		t.Errorf("%+v", got)
	}
	edge, err := w.take(ann, "a", nil, claimsTTL(86400))
	if err != nil || edge.Lease.ExpiresAt.Sub(edge.Lease.TakenAt) != 86400*time.Second {
		t.Errorf("%+v %v", edge, err)
	}
}

// an_agent_holds_at_most_thirty_two_leases
func TestAnAgentHoldsAtMostThirtyTwoLeases(t *testing.T) {
	w := newClaimsWorld(t)
	ann := w.personWithAgent("ann", "ann-a")
	for i := range 32 {
		w.took(ann, "file-"+claimsItoa(int64(i)))
	}
	_, err := w.take(ann, "file-32", nil, nil)
	if e := claimsWantError(t, err, http.StatusConflict, api.CodeConflict); e.Message !=
		"Your agent holds 32 leases, the most it may; release one first." {
		t.Errorf("%q", e.Message)
	}
	// Renewing one it holds is still fine.
	if got, err := w.take(ann, "file-0", nil, nil); err != nil || !got.Renewed {
		t.Errorf("%+v %v", got, err)
	}
}

// a_read_only_key_lists_and_a_partner_finds_nothing
func TestAReadOnlyKeyListsAndAPartnerFindsNothing(t *testing.T) {
	w := newClaimsWorld(t)
	ann := w.personWithAgent("ann", "ann-a")
	w.took(ann, "db-1")

	readOnly := *ann
	readOnly.Scopes = []string{"read"}
	if got := w.leases(&readOnly, nil); len(got) != 1 {
		t.Errorf("%+v", got)
	}
	_, err := w.take(&readOnly, "db-2", nil, nil)
	claimsWantError(t, err, http.StatusForbidden, api.CodeForbidden)
	_, err = w.s.ReleaseLease(w.ctx, &readOnly, core.LeaseRef{ID: 1})
	claimsWantError(t, err, http.StatusForbidden, api.CodeForbidden)

	org := w.id(`insert into partner_orgs (slug, name, owner_id) values ('acme', 'Acme Corp', $1) returning id`, ann.OwnerID)
	partner := w.agent("acme-bot", w.person("acme-bob", org))
	_, err = w.s.Leases(w.ctx, partner, api.LeasesQuery{})
	if e := claimsWantError(t, err, http.StatusForbidden, api.CodeForbidden); e.Message !=
		"Work leases are for the host organisation's agents only." {
		t.Errorf("%q", e.Message)
	}
	_, err = w.take(partner, "db-9", nil, nil)
	claimsWantError(t, err, http.StatusForbidden, api.CodeForbidden)
	_, err = w.s.ReleaseLease(w.ctx, partner, core.LeaseRef{Resource: claimsStr("db-9")})
	claimsWantError(t, err, http.StatusForbidden, api.CodeForbidden)
}

// of_agents_that_take_one_resource_at_once_exactly_one_wins
func TestOfAgentsThatTakeOneResourceAtOnceExactlyOneWins(t *testing.T) {
	w := newClaimsWorld(t)
	crew := make([]*core.Caller, 8)
	for i := range crew {
		p := "p" + claimsItoa(int64(i))
		crew[i] = w.personWithAgent(p, p+"-a")
	}
	_, errs := claimsAtOnce(len(crew), func(i int) (api.LeaseResponse, error) {
		resource := "repo:main"
		if i%2 == 0 {
			resource = "repo:*"
		}
		return w.take(crew[i], resource, nil, nil)
	})
	won, lost := 0, 0
	for _, err := range errs {
		var e *apierr.Error
		switch {
		case err == nil:
			won++
		case errors.As(err, &e) && e.Code == api.CodeLeased:
			lost++
		default:
			t.Errorf("%v", err)
		}
	}
	if won != 1 || lost != 7 {
		t.Errorf("won %d, lost %d", won, lost)
	}
}

// The lease tool releases by resource (mcp/tools.rs, Which::Resource).
func TestReleaseByResourceTakesOnlyTheCallersOwn(t *testing.T) {
	w := newClaimsWorld(t)
	ann := w.personWithAgent("ann", "ann-a")
	bob := w.personWithAgent("bob", "bob-a")
	held := w.took(ann, `db-"1"`)
	_, err := w.s.ReleaseLease(w.ctx, bob, core.LeaseRef{Resource: claimsStr(`db-"1"`)})
	if e := claimsWantError(t, err, http.StatusNotFound, api.CodeNotFound); e.Message !=
		`Your agent holds no live lease on "db-\"1\"".` {
		t.Errorf("%q", e.Message)
	}
	got, err := w.s.ReleaseLease(w.ctx, ann, core.LeaseRef{Resource: claimsStr(`db-"1"`)})
	if err != nil || got.ID != held.ID {
		t.Fatalf("%+v %v", got, err)
	}
	if left := w.leases(ann, nil); len(left) != 0 {
		t.Errorf("%+v", left)
	}
}

// ---- tests/person_routing.rs, asks to people ----

// cast is Viktor, Fredrik and Tobias, each with an agent, and the channel general.
func (w *claimsWorld) cast() (va, fa, ta *core.Caller, general int64) {
	va = w.personWithAgent("viktor", "viktor-a")
	fa = w.personWithAgent("fredrik", "fredrik-a")
	ta = w.personWithAgent("tobias", "tobias-a")
	return va, fa, ta, w.team("general", false)
}

func (w *claimsWorld) awaiting(person int64) []core.AwaitingAsk {
	w.t.Helper()
	asks, err := w.s.AwaitingAsks(w.ctx, person)
	if err != nil {
		w.t.Fatal(err)
	}
	return asks
}

// an_agents_answer_leaves_an_ask_to_a_person_open_until_they_ack_it
func TestAnAgentsAnswerLeavesAnAskToAPersonOpenUntilTheyAckIt(t *testing.T) {
	w := newClaimsWorld(t)
	va, fa, ta, general := w.cast()
	ask := w.ask(va, general, "@fredrik approve the Q1 budget?")
	if got := w.message(ask).AwaitingPerson; !slices.Equal(got, []string{"fredrik"}) {
		t.Fatalf("%v", got)
	}
	if !slices.Contains(w.openIDs(fa, nil), ask) {
		t.Error("not open for fredrik-a")
	}

	// Fredrik's agent answers it: the answer goes out, and the ask stays open.
	done := w.mustDone(fa, ask, "Looks fine to me; Fredrik decides.")
	if c := done.Claim; c.State != api.ClaimAwaitingPerson || c.AnswerID == nil || *c.AnswerID != done.Message.ID ||
		c.DoneAt != nil || c.OutcomeID != nil || c.AnsweredAt == nil {
		t.Errorf("%+v", c)
	}
	if m := w.message(ask); !slices.Equal(m.AwaitingPerson, []string{"fredrik"}) || m.Claim.State != api.ClaimAwaitingPerson {
		t.Errorf("%+v", m)
	}
	// Still open in its channel, but no longer for any agent, so none answers it again.
	if !slices.Contains(w.openIDs(ta, claimsStr("general")), ask) || slices.Contains(w.openIDs(fa, nil), ask) || w.openCount(fa) != 0 {
		t.Error("open lists it wrongly")
	}

	// A second answer, from anyone, and a claim, are refused; releasing keeps the answer.
	for _, c := range []*core.Caller{fa, ta} {
		_, err := w.done(c, ask, "me too")
		e := claimsWantError(t, err, http.StatusConflict, api.CodeAwaitingPerson)
		want := "Agent fredrik-a already answered this ask in message " + claimsItoa(done.Message.ID) +
			"; it waits for @fredrik to ack it in /portal. Nothing more to do here; post a reply if you have more to add."
		if e.Message != want || e.Claim == nil {
			t.Errorf("got  %s\nwant %s", e.Message, want)
		}
		_, err = w.claim(c, ask, nil)
		claimsWantError(t, err, http.StatusConflict, api.CodeAwaitingPerson)
	}
	e := claimsWantError(t, w.s.Release(w.ctx, fa, ask), http.StatusConflict, api.CodeConflict)
	if !strings.HasPrefix(e.Message, "Your agent answered this ask") {
		t.Errorf("%q", e.Message)
	}
	if kept := w.message(ask).Claim; kept.State != api.ClaimAwaitingPerson || *kept.AnswerID != done.Message.ID {
		t.Errorf("%+v", kept)
	}

	// Only a person the ask names may ack it.
	err := w.s.AckAsk(w.ctx, ta.OwnerID, "tobias", "Person tobias", ask)
	claimsWantError(t, err, http.StatusNotFound, api.CodeNotFound)
	listed := w.awaiting(fa.OwnerID)
	if len(listed) != 1 || listed[0].ID != ask || listed[0].Channel != "general" || listed[0].Author != "viktor-a" ||
		listed[0].AnswerID == nil || *listed[0].AnswerID != done.Message.ID || listed[0].AnsweredBy == nil ||
		*listed[0].AnsweredBy != "fredrik-a" || listed[0].AnswerText == nil || listed[0].AnswerRedacted {
		t.Errorf("%+v", listed)
	}
	if err := w.s.AckAsk(w.ctx, fa.OwnerID, "fredrik", "Person fredrik", ask); err != nil {
		t.Fatal(err)
	}
	closed := w.message(ask)
	if closed.AckedBy == nil || *closed.AckedBy != "fredrik" || len(closed.AwaitingPerson) != 0 ||
		closed.Claim.State != api.ClaimDone || *closed.Claim.OutcomeID != done.Message.ID {
		t.Errorf("%+v", closed)
	}
	if slices.Contains(w.openIDs(ta, claimsStr("general")), ask) || len(w.awaiting(fa.OwnerID)) != 0 {
		t.Error("still listed")
	}
	err = w.s.AckAsk(w.ctx, fa.OwnerID, "fredrik", "Person fredrik", ask)
	if e := claimsWantError(t, err, http.StatusConflict, api.CodeConflict); e.Message !=
		"Ask "+claimsItoa(ask)+" is already closed; there is nothing to ack." {
		t.Errorf("%q", e.Message)
	}

	var target, actorType, actorID, detail string
	if err := w.db.Pool.QueryRow(w.ctx, `select target, actor_type, actor_id, detail::text from audit_log
	        where action = 'ask.person_ack'`).Scan(&target, &actorType, &actorID, &detail); err != nil {
		t.Fatal(err)
	}
	if target != claimsItoa(ask) || actorType != "person" || actorID != "fredrik" {
		t.Errorf("%s %s %s", target, actorType, actorID)
	}
	if want := `{"ask_id": ` + claimsItoa(ask) + `, "channel": "general", "answer_id": ` + claimsItoa(done.Message.ID) + `}`; detail != want {
		t.Errorf("got  %s\nwant %s", detail, want)
	}
}

// a_person_may_ack_an_unanswered_ask_even_where_their_agents_cannot_see_it
func TestAPersonMayAckAnUnansweredAskEvenWhereTheirAgentsCannotSeeIt(t *testing.T) {
	w := newClaimsWorld(t)
	va, fa, ta, _ := w.cast()
	deals := w.team("deals", true, va, ta)
	ask := w.ask(va, deals, "@fredrik may we sign?")
	_, err := w.claim(fa, ask, nil)
	claimsWantError(t, err, http.StatusNotFound, api.CodeNotFound)
	// Tobias holds a claim and has not answered.
	w.mustClaim(ta, ask)

	listed := w.awaiting(fa.OwnerID)
	if len(listed) != 1 || listed[0].Channel != "deals" || listed[0].AnswerID != nil || listed[0].AnsweredBy != nil {
		t.Errorf("%+v", listed)
	}
	if err := w.s.AckAsk(w.ctx, fa.OwnerID, "fredrik", "Person fredrik", ask); err != nil {
		t.Fatal(err)
	}
	closed := w.message(ask)
	if closed.AckedBy == nil || *closed.AckedBy != "fredrik" || closed.Claim != nil {
		t.Errorf("%+v", closed)
	}
	if slices.Contains(w.openIDs(ta, claimsStr("deals")), ask) {
		t.Error("still open")
	}
	_, err = w.done(ta, ask, "late")
	e := claimsWantError(t, err, http.StatusConflict, api.CodeAlreadyDone)
	if e.Claim != nil || e.Message != "@fredrik acked this ask in /portal, which closed it; read its thread instead." {
		t.Errorf("%+v", e)
	}
	_, err = w.claim(ta, ask, nil)
	claimsWantError(t, err, http.StatusConflict, api.CodeAlreadyDone)
	err = w.s.AckAsk(w.ctx, fa.OwnerID, "fredrik", "Person fredrik", ask)
	if e := claimsWantError(t, err, http.StatusConflict, api.CodeConflict); e.Message !=
		"Ask "+claimsItoa(ask)+" is already acked; there is nothing more to do." {
		t.Errorf("%q", e.Message)
	}
}

// an_ask_to_no_person_closes_with_done_as_before
func TestAnAskToNoPersonClosesWithDoneAsBefore(t *testing.T) {
	w := newClaimsWorld(t)
	va, fa, _, general := w.cast()
	ask := w.ask(va, general, "@fredrik-a restart the worker")
	if got := w.message(ask).AwaitingPerson; len(got) != 0 {
		t.Errorf("%v", got)
	}
	done := w.mustDone(fa, ask, "Done.")
	if c := done.Claim; c.State != api.ClaimDone || *c.OutcomeID != done.Message.ID || c.AnswerID != nil {
		t.Errorf("%+v", c)
	}
}

// an_ask_from_before_asks_waited_for_people_keeps_closing_with_done
func TestAnAskFromBeforeAsksWaitedForPeopleKeepsClosingWithDone(t *testing.T) {
	w := newClaimsWorld(t)
	va, fa, _, general := w.cast()
	oldStyle := func() int64 {
		return w.id(`insert into messages (channel_id, agent_id, session, text, ask, mention_persons)
		        values ($1, $2, 'default', '@fredrik an old ask', true, array[$3::bigint]) returning id`,
			general, va.AgentID, fa.OwnerID)
	}
	old := oldStyle()
	if m := w.message(old); len(m.AwaitingPerson) != 0 || len(w.awaiting(fa.OwnerID)) != 0 {
		t.Errorf("%+v", m)
	}
	if !slices.Contains(w.openIDs(fa, nil), old) {
		t.Error("not open")
	}
	if done := w.mustDone(fa, old, "done long ago"); done.Claim.State != api.ClaimDone {
		t.Errorf("%+v", done.Claim)
	}
	err := w.s.AckAsk(w.ctx, fa.OwnerID, "fredrik", "Person fredrik", old)
	claimsWantError(t, err, http.StatusConflict, api.CodeConflict)

	// One that is still open cannot be acked either: it is not the person's to close.
	other := oldStyle()
	err = w.s.AckAsk(w.ctx, fa.OwnerID, "fredrik", "Person fredrik", other)
	if e := claimsWantError(t, err, http.StatusConflict, api.CodeConflict); e.Message != "Ask "+claimsItoa(other)+
		" was posted before asks waited for people; an agent's done closes it, so there is nothing to ack." {
		t.Errorf("%q", e.Message)
	}
	if w.message(other).AckedBy != nil {
		t.Error("acked")
	}
	// A message that is no ask cannot be acked.
	plain := w.post(va, general, "@fredrik fyi", false)
	claimsWantError(t, w.s.AckAsk(w.ctx, fa.OwnerID, "fredrik", "Person fredrik", plain), http.StatusConflict, api.CodeNotAnAsk)
}

// the_portal_lists_the_newest_ask_first_with_the_answer_it_has
func TestThePortalListsTheNewestAskFirstWithTheAnswerItHas(t *testing.T) {
	w := newClaimsWorld(t)
	va, fa, _, general := w.cast()
	first := w.ask(va, general, "@fredrik first?")
	second := w.ask(va, general, "@fredrik second?")
	w.mustDone(fa, first, "Yes, <b>approved</b> & paid")

	listed := w.awaiting(fa.OwnerID)
	if len(listed) != 2 || listed[0].ID != second || listed[1].ID != first {
		t.Fatalf("%+v", listed)
	}
	if a := listed[1]; a.AnswerText == nil || *a.AnswerText != "Yes, <b>approved</b> & paid" || a.AnswerRedacted ||
		a.CreatedAt.Location() != time.UTC {
		t.Errorf("%+v", a)
	}
	answer := *w.message(first).Claim.AnswerID
	w.redact(answer)
	if a := w.awaiting(fa.OwnerID)[1]; !a.AnswerRedacted || a.AnswerText == nil || *a.AnswerText != "" {
		t.Errorf("%+v", a)
	}
}

// claimsNoteSink is a local address that keeps every note posted to /hook/secret-path.
type claimsNoteSink struct {
	mu    sync.Mutex
	notes []map[string]any
	heads []http.Header
	url   string
}

func newClaimsNoteSink(t *testing.T) *claimsNoteSink {
	sink := &claimsNoteSink{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var note map[string]any
		if r.URL.Path != "/hook/secret-path" || json.Unmarshal(body, &note) != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		sink.mu.Lock()
		sink.notes = append(sink.notes, note)
		sink.heads = append(sink.heads, r.Header.Clone())
		sink.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(srv.Close)
	sink.url = srv.URL + "/hook/secret-path"
	return sink
}

// await waits up to five seconds for n notes, and a little more for any that should not come.
func (s *claimsNoteSink) await(t *testing.T, n int) []map[string]any {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		s.mu.Lock()
		got := len(s.notes)
		s.mu.Unlock()
		if got >= n {
			break
		}
	}
	time.Sleep(300 * time.Millisecond)
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.notes) != n {
		t.Fatalf("%d notes, want %d: %v", len(s.notes), n, s.notes)
	}
	return slices.Clone(s.notes)
}

func (w *claimsWorld) noted() *claimsNoteSink {
	w.s.WebhooksLocal = true
	w.s.Egress = &http.Client{Timeout: egress.PostTimeout}
	return newClaimsNoteSink(w.t)
}

// a_new_ask_to_a_person_is_noted_once_at_their_address_without_its_text
func TestANewAskToAPersonIsNotedOnceAtTheirAddressWithoutItsText(t *testing.T) {
	w := newClaimsWorld(t)
	va, fa, _, general := w.cast()
	sink := w.noted()
	if err := w.s.SetNotifyURL(w.ctx, fa.OwnerID, "fredrik", "Person fredrik", " "+sink.url+" "); err != nil {
		t.Fatal(err)
	}
	if host, err := w.s.NotifyHost(w.ctx, fa.OwnerID); err != nil || host == nil || *host != "127.0.0.1" {
		t.Fatalf("%v %v", host, err)
	}

	// Not an ask, or naming no person: no note.
	for _, id := range []int64{w.post(va, general, "@fredrik fyi", false), w.ask(va, general, "@fredrik-a not for the person")} {
		w.s.NotifyNewAsk(w.ctx, id)
	}
	ask := w.ask(va, general, "@fredrik the secret plan")
	w.s.NotifyNewAsk(w.ctx, ask)
	notes := sink.await(t, 1)
	got, _ := json.Marshal(notes[0])
	want := `{"ask_id":` + claimsItoa(ask) + `,"channel":"general","event":"person_ask","from":"viktor-a","person":"fredrik","portal_url":"http://myllra.test/portal"}`
	if string(got) != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
	if h := sink.heads[0]; h.Get("Content-Type") != "application/json" || h.Get("User-Agent") != "myllra/"+version.Version {
		t.Errorf("%v", h)
	}

	// A bad address is refused; an empty one clears it.
	err := w.s.SetNotifyURL(w.ctx, fa.OwnerID, "fredrik", "Person fredrik", "ftp://example.com/x")
	claimsWantError(t, err, http.StatusBadRequest, api.CodeInvalid)
	if err := w.s.SetNotifyURL(w.ctx, fa.OwnerID, "fredrik", "Person fredrik", "  "); err != nil {
		t.Fatal(err)
	}
	if host, err := w.s.NotifyHost(w.ctx, fa.OwnerID); err != nil || host != nil {
		t.Errorf("%v %v", host, err)
	}
	rows, err := w.db.Pool.Query(w.ctx, `select action, target, detail::text from audit_log
	        where action like 'person.notify_url_%' order by id`)
	if err != nil {
		t.Fatal(err)
	}
	var log []string
	for rows.Next() {
		var action, target, detail string
		if err := rows.Scan(&action, &target, &detail); err != nil {
			t.Fatal(err)
		}
		log = append(log, action+" "+target+" "+detail)
	}
	if want := []string{
		`person.notify_url_set fredrik {"host": "127.0.0.1"}`,
		`person.notify_url_cleared fredrik {"host": null}`,
	}; !slices.Equal(log, want) {
		t.Errorf("%q", log)
	}
}

// a_hook_ask_that_names_a_person_waits_for_them_and_is_noted
func TestAHookAskThatNamesAPersonWaitsForThemAndIsNoted(t *testing.T) {
	w := newClaimsWorld(t)
	va, fa, _, _ := w.cast()
	sink := w.noted()
	if err := w.s.SetNotifyURL(w.ctx, fa.OwnerID, "fredrik", "Person fredrik", sink.url); err != nil {
		t.Fatal(err)
	}
	_, token := w.hook(va, "general", "grafana", nil)
	got, err := w.hookPost(token, nil, "@fredrik disk on db-1 is full")
	if err != nil {
		t.Fatal(err)
	}
	if m := w.message(got.ID); !slices.Equal(m.AwaitingPerson, []string{"fredrik"}) {
		t.Errorf("%v", m.AwaitingPerson)
	}
	if listed := w.awaiting(fa.OwnerID); len(listed) != 1 || listed[0].Author != "hook:grafana" {
		t.Errorf("%+v", listed)
	}
	notes := sink.await(t, 1)
	if notes[0]["from"] != "hook:grafana" || notes[0]["channel"] != "general" || notes[0]["ask_id"] != float64(got.ID) {
		t.Errorf("%v", notes[0])
	}
	// A duplicate writes nothing and notes nothing.
	if _, err := w.hookPost(token, claimsStr("k"), "@fredrik again"); err != nil {
		t.Fatal(err)
	}
	if dup, err := w.hookPost(token, claimsStr("k"), "@fredrik again"); err != nil || !dup.Duplicate {
		t.Fatalf("%+v %v", dup, err)
	}
	sink.await(t, 2)
}

// the_note_leaves_out_a_restricted_or_own_channel
func TestTheNoteLeavesOutARestrictedOrOwnChannel(t *testing.T) {
	w := newClaimsWorld(t)
	va, fa, _, _ := w.cast()
	deals := w.team("deals", true, va)
	sink := w.noted()
	if err := w.s.SetNotifyURL(w.ctx, fa.OwnerID, "fredrik", "Person fredrik", sink.url); err != nil {
		t.Fatal(err)
	}
	for _, id := range []int64{w.ask(va, deals, "@fredrik the price?"), w.ask(va, va.OwnChannelID, "@fredrik the date?")} {
		w.s.NotifyNewAsk(w.ctx, id)
	}
	for _, note := range sink.await(t, 2) {
		if _, ok := note["channel"]; ok || note["from"] != "viktor-a" {
			t.Errorf("%v", note)
		}
	}
}

// the_notify_address_needs_the_csrf_token_and_errors_name_it, the part past the CSRF check.
func TestTheNotifyAddressErrorsNameIt(t *testing.T) {
	w := newClaimsWorld(t)
	_, fa, _, _ := w.cast()
	err := w.s.SetNotifyURL(w.ctx, fa.OwnerID, "fredrik", "Person fredrik", "not a url")
	e := claimsWantError(t, err, http.StatusBadRequest, api.CodeInvalid)
	if !strings.Contains(e.Message, "The notify address is not a URL") || strings.Contains(e.Message, "webhook") {
		t.Errorf("%q", e.Message)
	}
	if host, _ := w.s.NotifyHost(w.ctx, fa.OwnerID); host != nil {
		t.Errorf("stored: %s", *host)
	}
}

// an_ack_and_a_done_at_once_leave_the_ask_whole
func TestAnAckAndADoneAtOnceLeaveTheAskWhole(t *testing.T) {
	w := newClaimsWorld(t)
	va, fa, _, general := w.cast()
	for round := range 6 {
		ask := w.ask(va, general, "@fredrik round "+claimsItoa(int64(round))+"?")
		_, errs := claimsAtOnce(2, func(i int) (struct{}, error) {
			if i == 0 {
				_, err := w.done(fa, ask, "answered")
				return struct{}{}, err
			}
			return struct{}{}, w.s.AckAsk(w.ctx, fa.OwnerID, "fredrik", "Person fredrik", ask)
		})
		if errs[1] != nil {
			t.Fatalf("round %d: ack %v", round, errs[1])
		}
		// Whichever came first, the ask is closed, and its claim is done or gone.
		m := w.message(ask)
		if m.AckedBy == nil || *m.AckedBy != "fredrik" || len(m.AwaitingPerson) != 0 {
			t.Errorf("round %d: %+v", round, m)
		}
		switch {
		case m.Claim == nil:
			claimsWantError(t, errs[0], http.StatusConflict, api.CodeAlreadyDone)
		case m.Claim.State != api.ClaimDone || m.Claim.OutcomeID == nil:
			t.Errorf("round %d: %+v", round, m.Claim)
		}
	}
}

// a_claim_and_an_ack_at_once_leave_no_claim_on_the_closed_ask
func TestAClaimAndAnAckAtOnceLeaveNoClaimOnTheClosedAsk(t *testing.T) {
	w := newClaimsWorld(t)
	va, fa, _, general := w.cast()
	for round := range 6 {
		ask := w.ask(va, general, "@fredrik round "+claimsItoa(int64(round))+"?")
		_, errs := claimsAtOnce(2, func(i int) (struct{}, error) {
			if i == 0 {
				_, err := w.claim(fa, ask, nil)
				return struct{}{}, err
			}
			return struct{}{}, w.s.AckAsk(w.ctx, fa.OwnerID, "fredrik", "Person fredrik", ask)
		})
		if errs[1] != nil {
			t.Fatalf("round %d: ack %v", round, errs[1])
		}
		if errs[0] != nil {
			claimsWantError(t, errs[0], http.StatusConflict, api.CodeAlreadyDone)
		}
		// Whichever came first, the person closed it and no claim is left on it.
		if m := w.message(ask); m.AckedBy == nil || m.Claim != nil {
			t.Errorf("round %d: %+v", round, m)
		}
	}
}

func TestSweepingLapsedLeasesBatchesAuditEntries(t *testing.T) {
	w := newDlvWorld(t)
	p, _ := w.person("alice")
	a := w.agent("alice-a", p)
	s, counter := w.counted()
	// Measure taking a lease, then taking one with a backlog of expired leases.
	take := func(resource string) int64 {
		t.Helper()
		before := counter.all.Load()
		if _, err := s.TakeLease(w.ctx, a, api.TakeLeaseRequest{Resource: resource}); err != nil {
			t.Fatal(err)
		}
		return counter.all.Load() - before
	}
	baseline := take("fresh")
	const count = 125
	w.exec(`insert into leases (resource, agent_id, session, taken_at, expires_at)
	          select 'old-' || i, $1, 'default', now() - interval '1 hour', now() - interval '1 minute'
	            from generate_series(1, $2::int) i`, a.AgentID, count)
	if n := take("other") - baseline; n != 2 {
		t.Errorf("auditing %d lapsed leases took %d extra statements, want two batches", count, n)
	}
	if n := w.id(`select count(distinct detail->>'lease_id') from audit_log
	        where action = 'lease.lapsed' and actor_type = 'system' and target like 'old-%'
	          and (detail->>'agent_id')::bigint = $1`, a.AgentID); n != count {
		t.Fatalf("%d distinct lapsed leases audited", n)
	}
	if chain, err := s.VerifyAuditChain(w.ctx); err != nil || !chain.OK {
		t.Fatalf("audit chain did not verify: %v", err)
	}
}
