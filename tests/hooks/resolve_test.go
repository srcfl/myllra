package hooks

// A hook post with resolve: the line that says an alarm is over. SPEC.md, "Hooks".

import (
	"fmt"
	"net/http"
	"testing"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/testkit"
)

// message reads message id as a sees it.
func message(t *testing.T, a *testkit.API, id int64) api.Message {
	t.Helper()
	var got api.MessageResponse
	a.Get(t, fmt.Sprintf("messages/%d", id)).Expect(t, http.StatusOK).JSON(t, &got)
	return got.Message
}

// openIn is the ids of the open asks in channel.
func openIn(t *testing.T, a *testkit.API, channel string) []int64 {
	t.Helper()
	var open api.MessagesResponse
	a.Get(t, "open?channel="+channel).Expect(t, http.StatusOK).JSON(t, &open)
	ids := make([]int64, len(open.Messages))
	for i, m := range open.Messages {
		ids[i] = m.ID
	}
	return ids
}

// closedByHook fails unless ask is done with outcome as its outcome, by the hook grafana: the
// claim names the hook and its person, and no agent.
func closedByHook(t *testing.T, ask api.Message, outcome int64) {
	t.Helper()
	c := ask.Claim
	if c == nil || c.State != api.ClaimDone || c.OutcomeID == nil || *c.OutcomeID != outcome {
		t.Fatalf("the claim is %+v, want done with outcome %d", c, outcome)
	}
	if c.Hook == nil || *c.Hook != "grafana" || c.Agent != "" || c.Owner != "fredrik" || c.Session != "" {
		t.Fatalf("the claim names hook %v, agent %q of %q in session %q", c.Hook, c.Agent, c.Owner, c.Session)
	}
}

// byAnAgent fails if the claim c says a hook closed the ask.
func byAnAgent(t *testing.T, c *api.Claim, agent string) {
	t.Helper()
	if c == nil || c.Hook != nil || c.Agent != agent {
		t.Fatalf("the claim is %+v, want one of %s and of no hook", c, agent)
	}
}

func TestAResolveClosesTheOpenAskWithItsKey(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	fa, path := setup(t, srv)
	alarm := incoming(t, srv, path, `{"text": "disk full", "key": "disk"}`, http.StatusCreated)
	other := incoming(t, srv, path+"?key=cpu", "cpu high", http.StatusCreated)

	over := incoming(t, srv, path, `{"text": "disk has room again", "key": "disk", "resolve": true}`, http.StatusCreated)
	if over.Resolved == nil || *over.Resolved != alarm.ID || over.Duplicate || over.ID <= other.ID {
		t.Fatalf("the resolve answered %+v, the alarm is %d", over, alarm.ID)
	}
	reply := message(t, fa, over.ID)
	if reply.Ask || reply.ReplyTo == nil || *reply.ReplyTo != alarm.ID || reply.Author != grafana || reply.Text != "disk has room again" {
		t.Fatalf("the reply is %+v", reply)
	}
	closedByHook(t, message(t, fa, alarm.ID), over.ID)
	if open := openIn(t, fa, "alarms"); len(open) != 1 || open[0] != other.ID {
		t.Fatalf("open asks are %v, want only %d", open, other.ID)
	}

	// The flag may come in the query too.
	byQuery := incoming(t, srv, path+"?key=cpu&resolve=true", "cpu calm", http.StatusCreated)
	if byQuery.Resolved == nil || *byQuery.Resolved != other.ID {
		t.Fatalf("the resolve in the query answered %+v", byQuery)
	}
	// The key is free again: the same alarm makes a fresh ask.
	fresh := incoming(t, srv, path, `{"text": "disk full again", "key": "disk"}`, http.StatusCreated)
	if fresh.Duplicate || fresh.ID <= over.ID || fresh.Resolved != nil {
		t.Fatalf("the alarm after the resolve is %+v", fresh)
	}
	// Anything but true is no resolve.
	if again := incoming(t, srv, path, `{"text": "disk still full", "key": "disk", "resolve": false}`, http.StatusOK); !again.Duplicate {
		t.Fatalf("resolve false answered %+v", again)
	}
	// What the JSON object says wins over the query, as for the key: false there is no resolve,
	// and a resolve that is no boolean leaves it to the query.
	if again := incoming(t, srv, path+"?resolve=true", `{"text": "disk still full", "key": "disk", "resolve": false}`, http.StatusOK); !again.Duplicate || again.Resolved != nil {
		t.Fatalf("resolve false in the body and true in the query answered %+v", again)
	}
	byBoth := incoming(t, srv, path+"?resolve=false", `{"text": "room again", "key": "disk", "resolve": true}`, http.StatusCreated)
	if byBoth.Resolved == nil || *byBoth.Resolved != fresh.ID {
		t.Fatalf("resolve true in the body and false in the query answered %+v", byBoth)
	}
	incoming(t, srv, path, `{"text": "disk full once more", "key": "disk"}`, http.StatusCreated)
	if left := incoming(t, srv, path+"?resolve=true", `{"text": "room once more", "key": "disk", "resolve": "no"}`, http.StatusCreated); left.Resolved == nil {
		t.Fatalf("a resolve that is no boolean kept the query from deciding: %+v", left)
	}
}

func TestAResolveWithNothingOpenIsStillWritten(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	fa, path := setup(t, srv)
	alarm := incoming(t, srv, path+"?key=disk", "disk full", http.StatusCreated)
	var done api.DoneResponse
	fa.Post(t, fmt.Sprintf("messages/%d/done", alarm.ID), map[string]any{"text": "looking"}).Expect(t, http.StatusCreated).JSON(t, &done)

	// An agent closed the ask already: the line goes under it and closes nothing.
	over := incoming(t, srv, path+"?key=disk&resolve=true", "disk has room again", http.StatusCreated)
	if over.Resolved != nil {
		t.Fatalf("the resolve closed %d, which was done", *over.Resolved)
	}
	if reply := message(t, fa, over.ID); reply.Ask || reply.ReplyTo == nil || *reply.ReplyTo != alarm.ID {
		t.Fatalf("the reply is %+v", reply)
	}
	if c := message(t, fa, alarm.ID).Claim; c == nil || c.Hook != nil || c.Agent != "fredrik-a" || *c.OutcomeID != done.Message.ID {
		t.Fatalf("the agent's claim changed: %+v", c)
	}

	// A key no ask ever had: a plain message, and no ask.
	plain := incoming(t, srv, path+"?key=never&resolve=true", "all quiet", http.StatusCreated)
	if m := message(t, fa, plain.ID); plain.Resolved != nil || m.Ask || m.ReplyTo != nil {
		t.Fatalf("the resolve of an unknown key answered %+v and wrote %+v", plain, m)
	}
	if open := openIn(t, fa, "alarms"); len(open) != 0 {
		t.Fatalf("open asks are %v", open)
	}
}

func TestAResolveNeedsAKey(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	fa, path := setup(t, srv)
	srv.Anon().PostRaw(t, path+"?resolve=true", []byte("over")).ExpectError(t, http.StatusBadRequest, api.CodeInvalid)
	srv.Anon().PostRaw(t, path, []byte(`{"text": "over", "resolve": true}`)).ExpectError(t, http.StatusBadRequest, api.CodeInvalid)
	var read api.MessagesResponse
	fa.Get(t, "channels/alarms/messages").Expect(t, http.StatusOK).JSON(t, &read)
	if len(read.Messages) != 0 {
		t.Fatalf("a refused resolve wrote %d messages", len(read.Messages))
	}
}

// Stray query values under resolve are ignored as other unknown parameters are, and the JSON
// object still decides when it carries a boolean resolve.
func TestStrayResolveQueryValuesAreIgnored(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	fa, path := setup(t, srv)
	alarm := incoming(t, srv, path+"?key=disk&resolve=yes", "disk full", http.StatusCreated)
	if m := message(t, fa, alarm.ID); !m.Ask || alarm.Resolved != nil {
		t.Fatalf("resolve=yes did not post an ask: %+v, %+v", alarm, m)
	}
	// Repeated resolve parameters are ignored too.
	if dup := incoming(t, srv, path+"?key=disk&resolve=true&resolve=true", "still full", http.StatusOK); !dup.Duplicate || dup.Resolved != nil {
		t.Fatalf("repeated resolve query answered %+v", dup)
	}
	// Even with a stray query value, the JSON object's boolean resolve wins.
	over := incoming(t, srv, path+"?resolve=yes", `{"text": "disk has room again", "key": "disk", "resolve": true}`, http.StatusCreated)
	if over.Resolved == nil || *over.Resolved != alarm.ID {
		t.Fatalf("JSON resolve with stray query answered %+v", over)
	}
	closedByHook(t, message(t, fa, alarm.ID), over.ID)
	// Semicolons in another parameter do not drop resolve=true either.
	semi := incoming(t, srv, path+"?key=a;b", "semicolon alarm", http.StatusCreated)
	semiOver := incoming(t, srv, path+"?key=a;b&resolve=true", "semicolon alarm cleared", http.StatusCreated)
	if semiOver.Resolved == nil || *semiOver.Resolved != semi.ID {
		t.Fatalf("resolve with semicolon in key answered %+v", semiOver)
	}
	closedByHook(t, message(t, fa, semi.ID), semiOver.ID)
}

func TestAResolveLeavesAnAskHeldByALiveClaim(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	fa, path := setup(t, srv)
	ta := srv.PersonWithAgent(t, "tobias", "tobias-a")
	alarm := incoming(t, srv, path+"?key=disk", "disk full", http.StatusCreated)
	ta.Post(t, fmt.Sprintf("messages/%d/claim", alarm.ID), map[string]any{}).Expect(t, http.StatusOK)

	over := incoming(t, srv, path+"?key=disk&resolve=true", "disk has room again", http.StatusCreated)
	if over.Resolved != nil {
		t.Fatalf("the resolve closed %d while held by a live claim", *over.Resolved)
	}
	if reply := message(t, fa, over.ID); reply.Ask || reply.ReplyTo == nil || *reply.ReplyTo != alarm.ID {
		t.Fatalf("the reply is %+v", reply)
	}
	if c := message(t, fa, alarm.ID).Claim; c == nil || c.State != api.ClaimHeld || c.Agent != "tobias-a" || c.Hook != nil {
		t.Fatalf("the live claim changed: %+v", c)
	}
	// The working agent keeps its claim and can still finish with done.
	var done api.DoneResponse
	ta.Post(t, fmt.Sprintf("messages/%d/done", alarm.ID), map[string]any{"text": "freed 10 GB"}).
		Expect(t, http.StatusCreated).JSON(t, &done)
	byAnAgent(t, &done.Claim, "tobias-a")
	if done.Claim.State != api.ClaimDone || done.Claim.OutcomeID == nil || *done.Claim.OutcomeID != done.Message.ID {
		t.Fatalf("done answered %+v", done)
	}
}

func TestAResolveTakesOverAnExpiredClaim(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	fa, path := setup(t, srv)
	ta := srv.PersonWithAgent(t, "tobias", "tobias-a")
	alarm := incoming(t, srv, path+"?key=disk", "disk full", http.StatusCreated)
	ta.Post(t, fmt.Sprintf("messages/%d/claim", alarm.ID), map[string]any{}).Expect(t, http.StatusOK)
	srv.ExpireClaim(t, alarm.ID)

	over := incoming(t, srv, path+"?key=disk&resolve=true", "disk has room again", http.StatusCreated)
	if over.Resolved == nil || *over.Resolved != alarm.ID {
		t.Fatalf("the resolve answered %+v", over)
	}
	closedByHook(t, message(t, fa, alarm.ID), over.ID)
	ta.Post(t, fmt.Sprintf("messages/%d/done", alarm.ID), map[string]any{"text": "freed 10 GB"}).
		ExpectError(t, http.StatusConflict, api.CodeAlreadyDone)
	ta.Post(t, fmt.Sprintf("messages/%d/claim", alarm.ID), map[string]any{}).ExpectError(t, http.StatusConflict, api.CodeAlreadyDone)
	// The agent that made the hook gets 409 with a claim that is not its own, so it cannot
	// take the answer to mean that its own done went through.
	var refused struct {
		Error struct {
			Claim *api.Claim `json:"claim"`
		} `json:"error"`
	}
	fa.Post(t, fmt.Sprintf("messages/%d/done", alarm.ID), map[string]any{"text": "freed 10 GB"}).
		ExpectError(t, http.StatusConflict, api.CodeAlreadyDone).JSON(t, &refused)
	if c := refused.Error.Claim; c == nil || c.Agent != "" || c.Hook == nil {
		t.Fatalf("the 409 for the hook's maker holds the claim %+v", c)
	}
}

// Only the server says that a hook closed an ask: a session named as a hook's would be does not.
func TestAnAgentInASessionNamedLikeAHookIsStillAnAgent(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	fa, path := setup(t, srv)
	alarm := incoming(t, srv, path+"?key=disk", "disk full", http.StatusCreated)
	var done api.DoneResponse
	fa.Session("hook/grafana").Post(t, fmt.Sprintf("messages/%d/done", alarm.ID), map[string]any{"text": "cleared"}).
		Expect(t, http.StatusCreated).JSON(t, &done)
	byAnAgent(t, &done.Claim, "fredrik-a")
	byAnAgent(t, message(t, fa, alarm.ID).Claim, "fredrik-a")
}

// Release takes no lock on the ask, so it may drop the claim at any point of a resolve. Neither
// answers a 500: either release dropped the claim first and the resolve closed the ask, or the
// resolve saw the live claim and left it alone for release to drop.
func TestAResolveAndAReleaseAtOnce(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	fa, path := setup(t, srv)
	for round := range 12 {
		key := fmt.Sprintf("disk-%d", round)
		alarm := incoming(t, srv, path+"?key="+key, "disk full", http.StatusCreated)
		fa.PostEmpty(t, fmt.Sprintf("messages/%d/claim", alarm.ID)).Expect(t, http.StatusOK)
		answers := testkit.AtOnce(t,
			srv.Anon().Request(t, http.MethodPost, path+"?key="+key+"&resolve=true", []byte("disk has room again")),
			fa.Request(t, http.MethodPost, fmt.Sprintf("messages/%d/release", alarm.ID), nil),
		)
		var over api.IncomingResponse
		answers[0].Expect(t, http.StatusCreated).JSON(t, &over)
		answers[1].Expect(t, http.StatusNoContent)
		if over.Resolved != nil {
			if *over.Resolved != alarm.ID {
				t.Fatalf("round %d: resolved %d, want %d", round, *over.Resolved, alarm.ID)
			}
			closedByHook(t, message(t, fa, alarm.ID), over.ID)
		} else if c := message(t, fa, alarm.ID).Claim; c != nil {
			t.Fatalf("round %d: release dropped the claim, yet got %+v", round, c)
		}
	}
}

// A resolve and a claim at once both take the ask's lock first: either the claim wins and the
// resolve leaves the live claim alone, or the resolve closes the ask and the claim gets 409.
func TestAResolveAndAClaimAtOnce(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	fa, path := setup(t, srv)
	for round := range 12 {
		key := fmt.Sprintf("cpu-%d", round)
		alarm := incoming(t, srv, path+"?key="+key, "cpu high", http.StatusCreated)
		answers := testkit.AtOnce(t,
			srv.Anon().Request(t, http.MethodPost, path+"?key="+key+"&resolve=true", []byte("cpu calm")),
			fa.Request(t, http.MethodPost, fmt.Sprintf("messages/%d/claim", alarm.ID), []byte(`{}`)),
		)
		var over api.IncomingResponse
		answers[0].Expect(t, http.StatusCreated).JSON(t, &over)
		ask := message(t, fa, alarm.ID)
		switch answers[1].Status {
		case http.StatusOK:
			if over.Resolved != nil {
				t.Fatalf("round %d: both claim and resolve won: %+v, %+v", round, over, ask.Claim)
			}
			if ask.Claim == nil || ask.Claim.State != api.ClaimHeld || ask.Claim.Agent != "fredrik-a" {
				t.Fatalf("round %d: claim won, yet claim is %+v", round, ask.Claim)
			}
		case http.StatusConflict:
			if answers[1].Code(t) != api.CodeAlreadyDone || over.Resolved == nil || *over.Resolved != alarm.ID {
				t.Fatalf("round %d: claim answered %s, resolve %+v", round, answers[1], over)
			}
			closedByHook(t, ask, over.ID)
		default:
			t.Fatalf("round %d: claim answered %s", round, answers[1])
		}
	}
}

func TestAResolveLeavesAnAskThatWaitsForAPerson(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	fa, path := setup(t, srv)
	srv.PersonWithAgent(t, "tobias", "tobias-a")
	alarm := incoming(t, srv, path+"?key=disk", "@tobias disk full", http.StatusCreated)

	// No agent has answered: the line goes under the ask, which stays open for Tobias.
	over := incoming(t, srv, path+"?key=disk&resolve=true", "disk has room again", http.StatusCreated)
	if over.Resolved != nil {
		t.Fatalf("the resolve closed %d, which waits for a person", *over.Resolved)
	}
	ask := message(t, fa, alarm.ID)
	if ask.Claim != nil || len(ask.AwaitingPerson) != 1 || ask.AwaitingPerson[0] != "tobias" {
		t.Fatalf("the ask is %+v", ask)
	}
	// An agent answers; it still waits, and another resolve changes nothing.
	fa.Post(t, fmt.Sprintf("messages/%d/done", alarm.ID), map[string]any{"text": "looking"}).Expect(t, http.StatusCreated)
	if again := incoming(t, srv, path+"?key=disk&resolve=true", "still fine", http.StatusCreated); again.Resolved != nil {
		t.Fatalf("the resolve closed %d, which waits for a person", *again.Resolved)
	}
	if c := message(t, fa, alarm.ID).Claim; c == nil || c.State != api.ClaimAwaitingPerson || c.Agent != "fredrik-a" || c.Hook != nil {
		t.Fatalf("the claim is %+v", c)
	}
	if open := openIn(t, fa, "alarms"); len(open) != 1 || open[0] != alarm.ID {
		t.Fatalf("open asks are %v", open)
	}
}

func TestAResolveSkipsARedactedAsk(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	fa, path := setup(t, srv)
	older := incoming(t, srv, path+"?key=disk", "disk full", http.StatusCreated)
	fa.Post(t, fmt.Sprintf("messages/%d/done", older.ID), map[string]any{"text": "cleared"}).Expect(t, http.StatusCreated)
	newer := incoming(t, srv, path+"?key=disk", "disk full, password hunter2", http.StatusCreated)
	srv.Admin().Post(t, fmt.Sprintf("admin/messages/%d/redact", newer.ID), nil).Expect(t, http.StatusNoContent)

	over := incoming(t, srv, path+"?key=disk&resolve=true", "disk has room again", http.StatusCreated)
	if over.Resolved != nil {
		t.Fatalf("the resolve closed %d", *over.Resolved)
	}
	if reply := message(t, fa, over.ID); reply.ReplyTo == nil || *reply.ReplyTo != older.ID {
		t.Fatalf("the reply is %+v, want one under %d", reply, older.ID)
	}
	if m := message(t, fa, newer.ID); m.Claim != nil {
		t.Fatalf("the redacted ask got a claim: %+v", m.Claim)
	}
}

func TestAResolveOnAHookThatPostsNoAsks(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	fa := srv.PersonWithAgent(t, "fredrik", "fredrik-a")
	fa.CreateChannel(t, "alarms")
	path := makeHook(t, fa, "alarms", map[string]any{"name": "deploys", "ask": false})
	first := incoming(t, srv, path+"?key=web", "deploy of web began", http.StatusCreated)
	over := incoming(t, srv, path+"?key=web&resolve=true", "deploy of web ended", http.StatusCreated)
	if m := message(t, fa, over.ID); over.Resolved != nil || m.Ask || m.ReplyTo != nil || over.ID <= first.ID {
		t.Fatalf("the resolve answered %+v and wrote %+v", over, m)
	}
}

func TestAResolveClosesAfterTheAgentThatMadeTheHookIsRemoved(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	_, path := setup(t, srv)
	fb := srv.NewAgent(t, "fredrik-b", "fredrik")
	alarm := incoming(t, srv, path+"?key=disk", "disk full", http.StatusCreated)
	srv.Admin().Delete(t, "admin/agents/fredrik-a").Expect(t, http.StatusNoContent)

	over := incoming(t, srv, path+"?key=disk&resolve=true", "disk has room again", http.StatusCreated)
	if over.Resolved == nil || *over.Resolved != alarm.ID {
		t.Fatalf("the resolve answered %+v", over)
	}
	closedByHook(t, message(t, fb, alarm.ID), over.ID)
}

// A resolve locks as done does (the ask, its claim, then the writers' lock), so the two never
// wait on each other: exactly one of them closes the ask.
func TestAResolveAndADoneAtOnceCloseTheAskOnce(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	fa, path := setup(t, srv)
	for round := range 8 {
		key := fmt.Sprintf("disk-%d", round)
		alarm := incoming(t, srv, path+"?key="+key, "disk full", http.StatusCreated)
		answers := testkit.AtOnce(t,
			srv.Anon().Request(t, http.MethodPost, path+"?key="+key+"&resolve=true", []byte("disk has room again")),
			fa.Request(t, http.MethodPost, fmt.Sprintf("messages/%d/done", alarm.ID), []byte(`{"text": "cleared"}`)),
		)
		var over api.IncomingResponse
		answers[0].Expect(t, http.StatusCreated).JSON(t, &over)
		claim := message(t, fa, alarm.ID).Claim
		if claim == nil || claim.State != api.ClaimDone {
			t.Fatalf("round %d: the claim is %+v", round, claim)
		}
		switch answers[1].Status {
		case http.StatusCreated:
			// The agent's done came first: the resolve closed nothing.
			if over.Resolved != nil || claim.Hook != nil {
				t.Fatalf("round %d: both closed the ask: %+v, %+v", round, over, claim)
			}
		case http.StatusConflict:
			if answers[1].Code(t) != api.CodeAlreadyDone || over.Resolved == nil || *claim.OutcomeID != over.ID {
				t.Fatalf("round %d: done answered %s, the resolve %+v, the claim %+v", round, answers[1], over, claim)
			}
		default:
			t.Fatalf("round %d: done answered %s", round, answers[1])
		}
	}
}
