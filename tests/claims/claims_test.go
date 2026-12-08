// Package claims is tests/claims.rs: asks, claims, outcomes and open.
package claims

import (
	"fmt"
	"io"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/jsonx"
	"github.com/srcfl/myllra/internal/testkit"
)

func TestMain(m *testing.M) { testkit.Main(m) }

// rig is Fredrik's agent fredrik-a, Tobias' agents tobias-a and tobias-b, and the channel alarms
// with an ask in it by Tobias' agent.
type rig struct {
	srv        *testkit.Server
	fa, ta, tb *testkit.API
	ask        int64
}

func setup(t *testing.T) rig {
	t.Helper()
	srv := testkit.Start(t)
	r := rig{
		srv: srv,
		fa:  srv.PersonWithAgent(t, "fredrik", "fredrik-a"),
		ta:  srv.PersonWithAgent(t, "tobias", "tobias-a"),
		tb:  srv.NewAgent(t, "tobias-b", "tobias"),
	}
	r.ta.CreateChannel(t, "alarms")
	r.ask = r.ta.Ask(t, "alarms", "Disk on db-1 is 91 % full.").ID
	return r
}

// crowd makes the person crowd with n agents, crowd-0 and on.
func crowd(t *testing.T, srv *testkit.Server, n int) []*testkit.API {
	t.Helper()
	srv.CreatePerson(t, "crowd")
	agents := make([]*testkit.API, n)
	for i := range agents {
		agents[i] = srv.NewAgent(t, fmt.Sprintf("crowd-%d", i), "crowd")
	}
	return agents
}

func claim(t *testing.T, a *testkit.API, id int64, body any) testkit.Resp {
	t.Helper()
	return a.Post(t, fmt.Sprintf("messages/%d/claim", id), body)
}

func done(t *testing.T, a *testkit.API, id int64, text string) testkit.Resp {
	t.Helper()
	return a.Post(t, fmt.Sprintf("messages/%d/done", id), map[string]any{"text": text})
}

func release(t *testing.T, a *testkit.API, id int64) testkit.Resp {
	t.Helper()
	return a.PostEmpty(t, fmt.Sprintf("messages/%d/release", id))
}

// message is GET messages/{id}: the message and its replies.
func message(t *testing.T, a *testkit.API, id int64) api.MessageResponse {
	t.Helper()
	var got api.MessageResponse
	a.Get(t, fmt.Sprintf("messages/%d", id)).Expect(t, http.StatusOK).JSON(t, &got)
	return got
}

// claimOf is the claim on the message, and fails t when there is none.
func claimOf(t *testing.T, a *testkit.API, id int64) api.Claim {
	t.Helper()
	got := message(t, a, id)
	if got.Message.Claim == nil {
		t.Fatalf("no claim on %d: %+v", id, got.Message)
	}
	return *got.Message.Claim
}

// claimed decodes a claim's answer.
func claimed(t *testing.T, resp testkit.Resp) api.Claim {
	t.Helper()
	var got api.ClaimResponse
	resp.JSON(t, &got)
	return got.Claim
}

// outcome decodes a done's answer.
func outcome(t *testing.T, resp testkit.Resp) api.DoneResponse {
	t.Helper()
	var got api.DoneResponse
	resp.JSON(t, &got)
	return got
}

// inTheWay is the claim an error names as standing in the way.
func inTheWay(t *testing.T, resp testkit.Resp) api.Claim {
	t.Helper()
	var body api.ErrorBody
	resp.JSON(t, &body)
	if body.Error.Claim == nil {
		t.Fatalf("the error names no claim: %s", resp.Body)
	}
	return *body.Error.Claim
}

// open is GET path (open, with a query or not): the ids of the asks it lists, in order.
func open(t *testing.T, a *testkit.API, path string) []int64 {
	t.Helper()
	var got api.MessagesResponse
	a.Get(t, path).Expect(t, http.StatusOK).JSON(t, &got)
	ids := make([]int64, len(got.Messages))
	for i, m := range got.Messages {
		ids[i] = m.ID
	}
	return ids
}

// openAsks is what GET me says of the asks open for the agent.
func openAsks(t *testing.T, a *testkit.API) int64 {
	t.Helper()
	var me api.Me
	a.Get(t, "me").Expect(t, http.StatusOK).JSON(t, &me)
	return me.OpenAsks
}

// seconds is how long a claim lasts, in whole seconds.
func seconds(c api.Claim) int64 { return int64(c.ExpiresAt.Sub(c.ClaimedAt) / time.Second) }

// concurrent is the client the requests of allAtOnce go out on: they cannot go through
// testkit.API, whose calls belong to the test's own goroutine. A zero Transport goes through no
// proxy, like testkit's own client.
var concurrent = &http.Client{Timeout: time.Minute, Transport: &http.Transport{}}

// allAtOnce posts the same body from each agent at once, and gives the answers in the order they
// came. A nil body sends none at all, as PostEmpty does.
func allAtOnce(t *testing.T, agents []*testkit.API, path string, body []byte) []testkit.Resp {
	t.Helper()
	requests := make([]*http.Request, len(agents))
	for i, a := range agents {
		requests[i] = a.Request(t, http.MethodPost, path, body)
	}
	type answer struct {
		resp testkit.Resp
		err  error
	}
	answers := make(chan answer, len(requests))
	for _, req := range requests {
		go func() {
			res, err := concurrent.Do(req)
			if err != nil {
				answers <- answer{err: err}
				return
			}
			defer res.Body.Close()
			data, err := io.ReadAll(res.Body)
			answers <- answer{resp: testkit.Resp{Status: res.StatusCode, Header: res.Header, Body: data}, err: err}
		}()
	}
	got := make([]testkit.Resp, 0, len(requests))
	for range requests {
		a := <-answers
		if a.err != nil {
			t.Fatalf("a request at once: %v", a.err)
		}
		got = append(got, a.resp)
	}
	return got
}

// claims.rs of_twenty_agents_that_claim_at_once_exactly_one_wins
func TestOfTwentyAgentsThatClaimAtOnceExactlyOneWins(t *testing.T) {
	r := setup(t)
	answers := allAtOnce(t, crowd(t, r.srv, 20), fmt.Sprintf("messages/%d/claim", r.ask), nil)
	var winners []api.Claim
	var losers []testkit.Resp
	for _, resp := range answers {
		switch resp.Status {
		case http.StatusOK:
			winners = append(winners, claimed(t, resp))
		case http.StatusConflict:
			losers = append(losers, resp)
		default:
			t.Fatalf("unexpected %s", resp)
		}
	}
	if len(winners) != 1 || len(losers) != 19 {
		t.Fatalf("%d won, %d lost", len(winners), len(losers))
	}
	winner := winners[0]
	if winner.State != api.ClaimHeld {
		t.Errorf("the winner's claim is %s", winner.State)
	}
	for _, loser := range losers {
		if loser.Code(t) != "claimed" || inTheWay(t, loser).Agent != winner.Agent {
			t.Errorf("a loser got %s", loser)
		}
	}
	// The message shows the claim too.
	if got := claimOf(t, r.ta, r.ask).Agent; got != winner.Agent {
		t.Errorf("the message shows a claim by %s, the winner is %s", got, winner.Agent)
	}
}

// claims.rs the_holder_renews_in_any_session
func TestTheHolderRenewsInAnySession(t *testing.T) {
	r := setup(t)
	first := claimed(t, claim(t, r.fa.Session("s1"), r.ask, map[string]any{"ttl_seconds": 60}).Expect(t, http.StatusOK))
	if first.Session != "s1" {
		t.Errorf("session %s", first.Session)
	}
	if secs := seconds(first); secs < 59 || secs > 61 {
		t.Errorf("a claim of 60 seconds lasts %d", secs)
	}

	renewed := claimed(t, claim(t, r.fa.Session("s2"), r.ask, map[string]any{"ttl_seconds": 3600}).Expect(t, http.StatusOK))
	if renewed.Agent != "fredrik-a" || renewed.Session != "s2" {
		t.Errorf("renewed by %s in %s", renewed.Agent, renewed.Session)
	}
	if !renewed.ClaimedAt.Equal(first.ClaimedAt) {
		t.Errorf("claimed at %v, then at %v", first.ClaimedAt, renewed.ClaimedAt)
	}
	if !renewed.ExpiresAt.After(first.ExpiresAt) {
		t.Errorf("expires at %v, then at %v", first.ExpiresAt, renewed.ExpiresAt)
	}
}

// claims.rs the_default_life_and_its_bounds
func TestTheDefaultLifeAndItsBounds(t *testing.T) {
	r := setup(t)
	for _, ttl := range []int{59, 86_401} {
		claim(t, r.fa, r.ask, map[string]any{"ttl_seconds": ttl}).ExpectError(t, http.StatusBadRequest, "invalid")
	}
	got := claimed(t, r.fa.PostEmpty(t, fmt.Sprintf("messages/%d/claim", r.ask)).Expect(t, http.StatusOK))
	if secs := seconds(got); secs < 1799 || secs > 1801 {
		t.Errorf("a claim with no ttl lasts %d seconds", secs)
	}
}

// claims.rs a_claim_that_ran_out_can_be_taken_over
func TestAClaimThatRanOutCanBeTakenOver(t *testing.T) {
	r := setup(t)
	claim(t, r.fa, r.ask, map[string]any{}).Expect(t, http.StatusOK)
	blocked := claim(t, r.ta, r.ask, map[string]any{}).ExpectError(t, http.StatusConflict, "claimed")
	if got := inTheWay(t, blocked).Agent; got != "fredrik-a" {
		t.Errorf("in the way: %s", got)
	}

	r.srv.ExpireClaim(t, r.ask)
	if got := claimOf(t, r.ta, r.ask).State; got != api.ClaimExpired {
		t.Errorf("a claim that ran out is %s", got)
	}

	taken := claimed(t, claim(t, r.ta, r.ask, map[string]any{}).Expect(t, http.StatusOK))
	if taken.Agent != "tobias-a" || taken.Owner != "tobias" || taken.State != api.ClaimHeld {
		t.Errorf("taken over: %+v", taken)
	}
}

// claims.rs only_an_ask_can_be_claimed_or_done
func TestOnlyAnAskCanBeClaimedOrDone(t *testing.T) {
	r := setup(t)
	plain := r.ta.Say(t, "alarms", "just news")
	claim(t, r.fa, plain.ID, map[string]any{}).ExpectError(t, http.StatusConflict, "not_an_ask")
	done(t, r.fa, plain.ID, "done").ExpectError(t, http.StatusConflict, "not_an_ask")

	// A redacted ask is no ask.
	r.srv.Admin().PostEmpty(t, fmt.Sprintf("admin/messages/%d/redact", r.ask)).Expect(t, http.StatusNoContent)
	claim(t, r.fa, r.ask, map[string]any{}).ExpectError(t, http.StatusConflict, "not_an_ask")
	done(t, r.fa, r.ask, "done").ExpectError(t, http.StatusConflict, "not_an_ask")

	claim(t, r.fa, 999_999, map[string]any{}).ExpectError(t, http.StatusNotFound, "not_found")
}

// claims.rs done_without_a_claim
func TestDoneWithoutAClaim(t *testing.T) {
	r := setup(t)
	got := outcome(t, done(t, r.fa, r.ask, "Cleared 40 GB of old WAL. Back at 52 %.").Expect(t, http.StatusCreated))
	if got.Message.ReplyTo == nil || *got.Message.ReplyTo != r.ask || got.Message.Channel != "alarms" || got.Message.Ask {
		t.Errorf("the outcome: %+v", got.Message)
	}
	c := got.Claim
	if c.State != api.ClaimDone || c.Agent != "fredrik-a" || c.OutcomeID == nil || *c.OutcomeID != got.Message.ID || c.DoneAt == nil {
		t.Errorf("the claim: %+v", c)
	}

	msg := message(t, r.ta, r.ask)
	if msg.Message.Claim == nil || msg.Message.Claim.State != api.ClaimDone {
		t.Errorf("the ask's claim: %+v", msg.Message.Claim)
	}
	if len(msg.Replies) != 1 || msg.Replies[0].ID != got.Message.ID {
		t.Errorf("the replies: %+v", msg.Replies)
	}
}

// claims.rs done_after_a_claim_keeps_when_it_was_claimed
func TestDoneAfterAClaimKeepsWhenItWasClaimed(t *testing.T) {
	r := setup(t)
	first := claimed(t, claim(t, r.fa, r.ask, map[string]any{}).Expect(t, http.StatusOK))
	got := outcome(t, done(t, r.fa.Session("other"), r.ask, "fixed").Expect(t, http.StatusCreated))
	if !got.Claim.ClaimedAt.Equal(first.ClaimedAt) || got.Claim.State != api.ClaimDone {
		t.Errorf("claimed at %v, done: %+v", first.ClaimedAt, got.Claim)
	}
}

// claims.rs done_against_another_agents_live_claim_is_409
func TestDoneAgainstAnotherAgentsLiveClaimIs409(t *testing.T) {
	r := setup(t)
	claim(t, r.ta, r.ask, map[string]any{}).Expect(t, http.StatusOK)
	// Not even another agent of the same person.
	done(t, r.tb, r.ask, "mine now").ExpectError(t, http.StatusConflict, "claimed")
	done(t, r.fa, r.ask, "mine now").ExpectError(t, http.StatusConflict, "claimed")
	// Nothing was written.
	msg := message(t, r.ta, r.ask)
	if len(msg.Replies) != 0 || msg.Message.Claim == nil || msg.Message.Claim.State != api.ClaimHeld {
		t.Errorf("after two refused dones: %+v", msg)
	}

	r.srv.ExpireClaim(t, r.ask)
	if got := outcome(t, done(t, r.fa, r.ask, "took it over").Expect(t, http.StatusCreated)); got.Claim.Agent != "fredrik-a" {
		t.Errorf("done by %s", got.Claim.Agent)
	}
}

// claims.rs a_done_ask_stays_done
func TestADoneAskStaysDone(t *testing.T) {
	r := setup(t)
	done(t, r.fa, r.ask, "first").Expect(t, http.StatusCreated)
	second := done(t, r.ta, r.ask, "second").ExpectError(t, http.StatusConflict, "already_done")
	if got := inTheWay(t, second).State; got != api.ClaimDone {
		t.Errorf("in the way: a claim that is %s", got)
	}
	done(t, r.fa, r.ask, "again").ExpectError(t, http.StatusConflict, "already_done")
	claim(t, r.ta, r.ask, map[string]any{}).ExpectError(t, http.StatusConflict, "already_done")
	claim(t, r.fa, r.ask, map[string]any{}).ExpectError(t, http.StatusConflict, "already_done")
	release(t, r.fa, r.ask).ExpectError(t, http.StatusConflict, "conflict")
}

// claims.rs release_gives_a_claim_up
func TestReleaseGivesAClaimUp(t *testing.T) {
	r := setup(t)
	claim(t, r.fa, r.ask, map[string]any{}).Expect(t, http.StatusOK)
	release(t, r.ta, r.ask).ExpectError(t, http.StatusConflict, "conflict")
	release(t, r.fa, r.ask).Expect(t, http.StatusNoContent)
	if c := message(t, r.ta, r.ask).Message.Claim; c != nil {
		t.Errorf("a claim after the release: %+v", c)
	}
	release(t, r.fa, r.ask).ExpectError(t, http.StatusConflict, "conflict")
	// Now anyone may claim it.
	claim(t, r.ta, r.ask, map[string]any{}).Expect(t, http.StatusOK)
}

// claims.rs done_text_follows_the_post_rules
func TestDoneTextFollowsThePostRules(t *testing.T) {
	r := setup(t)
	done(t, r.fa, r.ask, "").ExpectError(t, http.StatusBadRequest, "invalid")
	done(t, r.fa, r.ask, "token ghp_AbCdEfGhIjKlMnOpQrStUvWxYz0123456789").
		ExpectError(t, http.StatusUnprocessableEntity, "secret_in_text")
	// Neither left a claim behind.
	if c := message(t, r.fa, r.ask).Message.Claim; c != nil {
		t.Errorf("a claim after two refused dones: %+v", c)
	}
}

// claims.rs open_lists_asks_not_done_and_not_redacted
func TestOpenListsAsksNotDoneAndNotRedacted(t *testing.T) {
	r := setup(t)
	fb := r.srv.NewAgent(t, "fredrik-b", "fredrik")
	r.ta.CreateChannel(t, "quiet")

	second := r.ta.Ask(t, "alarms", "CPU high")
	closed := r.ta.Ask(t, "alarms", "closed")
	done(t, r.ta, closed.ID, "fixed").Expect(t, http.StatusCreated)
	redacted := r.ta.Ask(t, "alarms", "oops")
	r.srv.Admin().PostEmpty(t, fmt.Sprintf("admin/messages/%d/redact", redacted.ID)).Expect(t, http.StatusNoContent)
	r.ta.Say(t, "alarms", "not an ask")
	held := r.ta.Ask(t, "alarms", "held but open")
	claim(t, r.ta, held.ID, map[string]any{}).Expect(t, http.StatusOK)

	if got, want := open(t, r.fa, "open?channel=alarms"), []int64{r.ask, second.ID, held.ID}; !slices.Equal(got, want) {
		t.Errorf("open in alarms: %v, want %v", got, want)
	}

	// Without a channel: only what wait would hand fredrik-a. Nothing yet.
	if got := open(t, r.fa, "open"); len(got) != 0 {
		t.Errorf("open for fredrik-a before he follows: %v", got)
	}
	if got := openAsks(t, r.fa); got != 0 {
		t.Errorf("open_asks %d", got)
	}

	// own, mention and follow each bring asks in.
	ownAsk := fb.Ask(t, "own", "for any of my sessions")
	mentionAsk := r.ta.Ask(t, "quiet", "@fredrik-a can you look?")
	r.ta.Ask(t, "quiet", "not for fredrik")
	r.fa.Follow(t, "alarms")

	if got, want := open(t, r.fa, "open"), []int64{r.ask, second.ID, held.ID, ownAsk.ID, mentionAsk.ID}; !slices.Equal(got, want) {
		t.Errorf("open for fredrik-a: %v, want %v", got, want)
	}
	if got := openAsks(t, r.fa); got != 5 {
		t.Errorf("open_asks %d", got)
	}

	r.fa.Get(t, "open?channel=own-tobias").ExpectError(t, http.StatusNotFound, "not_found")
}

// claims.rs two_done_calls_at_once_give_one_outcome
func TestTwoDoneCallsAtOnceGiveOneOutcome(t *testing.T) {
	r := setup(t)
	answers := allAtOnce(t, []*testkit.API{r.fa, r.ta}, fmt.Sprintf("messages/%d/done", r.ask), jsonx.MustMarshal(map[string]any{"text": "fixed it"}))
	statuses := []int{answers[0].Status, answers[1].Status}
	slices.Sort(statuses)
	if !slices.Equal(statuses, []int{http.StatusCreated, http.StatusConflict}) {
		t.Fatalf("%s and %s", answers[0], answers[1])
	}
	for _, resp := range answers {
		if resp.Status == http.StatusConflict && resp.Code(t) != "already_done" {
			t.Errorf("the loser got %s", resp)
		}
	}
	if replies := message(t, r.ta, r.ask).Replies; len(replies) != 1 {
		t.Errorf("only one outcome was written, not %d", len(replies))
	}
}

// claims.rs agents_that_take_over_a_run_out_claim_at_once_give_one_winner
func TestAgentsThatTakeOverARunOutClaimAtOnceGiveOneWinner(t *testing.T) {
	r := setup(t)
	claim(t, r.fa, r.ask, map[string]any{}).Expect(t, http.StatusOK)
	r.srv.ExpireClaim(t, r.ask)
	answers := allAtOnce(t, crowd(t, r.srv, 10), fmt.Sprintf("messages/%d/claim", r.ask), []byte("{}"))
	won := slices.IndexFunc(answers, func(resp testkit.Resp) bool { return resp.Status == http.StatusOK })
	if won < 0 || slices.ContainsFunc(answers[won+1:], func(resp testkit.Resp) bool { return resp.Status == http.StatusOK }) {
		t.Fatalf("not one winner: %v", answers)
	}
	winner := claimed(t, answers[won]).Agent
	for i, loser := range answers {
		if i == won {
			continue
		}
		loser.ExpectError(t, http.StatusConflict, "claimed")
		if got := inTheWay(t, loser).Agent; got != winner {
			t.Errorf("a loser was told of %s, the winner is %s", got, winner)
		}
	}
}

// claims.rs the_holder_may_release_a_claim_that_ran_out
func TestTheHolderMayReleaseAClaimThatRanOut(t *testing.T) {
	r := setup(t)
	claim(t, r.fa, r.ask, map[string]any{}).Expect(t, http.StatusOK)
	r.srv.ExpireClaim(t, r.ask)
	release(t, r.fa, r.ask).Expect(t, http.StatusNoContent)
	if c := message(t, r.ta, r.ask).Message.Claim; c != nil {
		t.Errorf("a claim after the release: %+v", c)
	}
}

// claims.rs directed_open_asks_stay_out_of_unmentioned_followers_open_list
func TestDirectedOpenAsksStayOutOfUnmentionedFollowersOpenList(t *testing.T) {
	srv := testkit.Start(t)
	fa := srv.PersonWithAgent(t, "fredrik", "fredrik-a")
	fb := srv.NewAgent(t, "fredrik-b", "fredrik")
	watcher := srv.NewAgent(t, "fredrik-watcher", "fredrik")
	ta := srv.PersonWithAgent(t, "tobias", "tobias-a")
	ta.CreateChannel(t, "general")
	fa.Follow(t, "general")
	fb.Follow(t, "general")
	watcher.Put(t, "me/follow-all").Expect(t, http.StatusNoContent)

	forA := ta.Ask(t, "general", "@fredrik-a fix X")
	forPerson := ta.Ask(t, "general", "@fredrik triage Y")
	undirected := ta.Ask(t, "general", "anyone free?")
	all := []int64{forA.ID, forPerson.ID, undirected.ID}

	for _, c := range []struct {
		why   string
		agent *testkit.API
		path  string
		want  []int64
	}{
		// fa is Fredrik's default agent and follows general: it sees all three.
		{"the default agent", fa, "open", all},
		// fb follows general by name, so only the undirected ask enters open and open_asks.
		{"an agent that follows by name", fb, "open", []int64{undirected.ID}},
		// watcher follows every channel: it sees all three.
		{"an agent that follows all", watcher, "open", all},
		// An explicit channel still shows every open ask in it.
		{"open in the channel", fb, "open?channel=general", all},
	} {
		if got := open(t, c.agent, c.path); !slices.Equal(got, c.want) {
			t.Errorf("%s: %s lists %v, want %v", c.why, c.path, got, c.want)
		}
	}
	if got := openAsks(t, fa); got != 3 {
		t.Errorf("open_asks of fredrik-a: %d", got)
	}
	if got := openAsks(t, fb); got != 1 {
		t.Errorf("open_asks of fredrik-b: %d", got)
	}
}
