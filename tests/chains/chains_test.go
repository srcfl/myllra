// Package chains holds the tests of tests/chains.rs: an ask posted while the session holds a
// live claim continues that ask's chain, at most four hops out, and never back to an agent that
// asked earlier in it.
package chains

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/testkit"
)

// askAs posts text to channel as an ask, and gives the answer as it came.
func askAs(t *testing.T, a *testkit.API, channel, text string) testkit.Resp {
	t.Helper()
	return a.Post(t, "channels/"+channel+"/messages", map[string]any{"text": text, "ask": true})
}

// claim claims the message, expecting 200.
func claim(t *testing.T, a *testkit.API, id int64) {
	t.Helper()
	a.PostEmpty(t, fmt.Sprintf("messages/%d/claim", id)).Expect(t, http.StatusOK)
}

// posted is the message a post made, expecting 201.
func posted(t *testing.T, resp testkit.Resp) api.Message {
	t.Helper()
	var got api.PostResponse
	resp.Expect(t, http.StatusCreated).JSON(t, &got)
	return got.Message
}

// link is where a message stands in a chain of asks: the ask it continues (0 for none, as no
// message has the id 0) and how many hops out it is.
type link struct {
	parent int64
	hop    uint8
}

// unchained is the link of a message that continues no chain.
var unchained = link{}

func (l link) String() string {
	if l.parent == 0 {
		return fmt.Sprintf("no parent, hop %d", l.hop)
	}
	return fmt.Sprintf("parent #%d, hop %d", l.parent, l.hop)
}

// expectLink fails t unless m stands at want in its chain.
func expectLink(t *testing.T, what string, m api.Message, want link) {
	t.Helper()
	got := link{hop: m.Hop}
	if m.ParentAsk != nil {
		got.parent = *m.ParentAsk
	}
	if got != want {
		t.Fatalf("%s (#%d): %v, want %v", what, m.ID, got, want)
	}
}

// refusal is the message of a 422 chain_refused.
func refusal(t *testing.T, resp testkit.Resp) string {
	t.Helper()
	var body api.ErrorBody
	resp.ExpectError(t, http.StatusUnprocessableEntity, api.CodeChainRefused).JSON(t, &body)
	return body.Error.Message
}

// TestAnAskFromASessionThatHoldsAClaimContinuesItsChain is
// an_ask_from_a_session_that_holds_a_claim_continues_its_chain.
func TestAnAskFromASessionThatHoldsAClaimContinuesItsChain(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	ann := srv.PersonWithAgent(t, "ann", "ann-a")
	bob := srv.PersonWithAgent(t, "bob", "bob-a").Session("work")
	srv.PersonWithAgent(t, "cid", "cid-a")
	ann.CreateChannel(t, "ops")

	root := ann.Ask(t, "ops", "@bob-a please check the backups")
	expectLink(t, "the first ask", root, unchained)
	claim(t, bob, root.ID)

	next := posted(t, askAs(t, bob, "ops", "@cid-a what does the restore log say?"))
	expectLink(t, "the ask from the session that holds the claim", next, link{root.ID, 1})

	// The wire leaves both out for an ask that starts a chain, and shows them on one that does
	// not.
	raw := bob.Get(t, fmt.Sprintf("messages/%d", next.ID)).Expect(t, http.StatusOK).Value(t).Get("message")
	if parent, _ := raw.Get("parent_ask").AsI64(); parent != root.ID {
		t.Errorf("parent_ask on the wire: %v, want %d", raw.Get("parent_ask"), root.ID)
	}
	if hop, _ := raw.Get("hop").AsI64(); hop != 1 {
		t.Errorf("hop on the wire: %v, want 1", raw.Get("hop"))
	}
	raw = bob.Get(t, fmt.Sprintf("messages/%d", root.ID)).Expect(t, http.StatusOK).Value(t).Get("message")
	fields, _ := raw.AsObject()
	for _, name := range []string{"parent_ask", "hop"} {
		if _, there := fields[name]; there {
			t.Errorf("an ask that starts a chain has %s on the wire: %v", name, raw)
		}
	}

	// A message that is no ask starts nothing, even from that session.
	expectLink(t, "a message that is no ask", bob.Say(t, "ops", "@cid-a fyi, looking at it"), unchained)

	// Another session of the same agent holds no claim, so its ask starts a chain of its own.
	other := posted(t, askAs(t, bob.Session("elsewhere"), "ops", "@cid-a unrelated"))
	expectLink(t, "an ask from another session", other, unchained)

	// Once the claim is done, the session works on nothing.
	bob.Post(t, fmt.Sprintf("messages/%d/done", root.ID), map[string]any{"text": "Backups are fine."}).
		Expect(t, http.StatusCreated)
	after := posted(t, askAs(t, bob, "ops", "@cid-a next thing"))
	expectLink(t, "an ask after the claim is done", after, unchained)
}

// TestAChainStopsAfterFourHops is a_chain_stops_after_four_hops.
func TestAChainStopsAfterFourHops(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	srv.CreatePerson(t, "crew")
	crew := make([]*testkit.API, 6)
	for i := range crew {
		crew[i] = srv.NewAgent(t, fmt.Sprintf("crew-%d", i), "crew")
	}
	crew[0].CreateChannel(t, "relay")

	ask := crew[0].Ask(t, "relay", "@crew-1 start")
	for i := 1; i < 5; i++ {
		claim(t, crew[i], ask.ID)
		ask = posted(t, askAs(t, crew[i], "relay", fmt.Sprintf("@crew-%d pass it on", i+1)))
		if int(ask.Hop) != i {
			t.Fatalf("the ask crew-%d passed on is hop %d, want %d", i, ask.Hop, i)
		}
	}
	// crew-5 holds the ask at hop 4; one more would be hop 5.
	claim(t, crew[5], ask.ID)
	refused := refusal(t, askAs(t, crew[5], "relay", "@crew-0 and further"))
	if !strings.Contains(refused, fmt.Sprintf("#%d", ask.ID)) {
		t.Errorf("the refusal does not name #%d: %s", ask.ID, refused)
	}
	// Nothing was stored, and a reply still goes through.
	reply := posted(t, crew[5].Post(t, "channels/relay/messages",
		map[string]any{"text": "Done at the end of the line.", "reply_to": ask.ID}))
	expectLink(t, "the reply at the end of the line", reply, unchained)
}

// TestAnAskBackToAnAgentThatAskedEarlierIsRefused is
// an_ask_back_to_an_agent_that_asked_earlier_is_refused.
func TestAnAskBackToAnAgentThatAskedEarlierIsRefused(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	ann := srv.PersonWithAgent(t, "ann", "ann-a")
	bob := srv.PersonWithAgent(t, "bob", "bob-a")
	cid := srv.PersonWithAgent(t, "cid", "cid-a")
	ann.CreateChannel(t, "ops")

	root := ann.Ask(t, "ops", "@bob-a please look")
	claim(t, bob, root.ID)

	// Straight back to the asker.
	back := refusal(t, askAs(t, bob, "ops", "@ann-a which host did you mean?"))
	if !strings.Contains(back, "ann-a") {
		t.Errorf("the refusal does not name ann-a: %s", back)
	}

	// Two steps out and back.
	mid := posted(t, askAs(t, bob, "ops", "@cid-a can you help?"))
	claim(t, cid, mid.ID)
	refusal(t, askAs(t, cid, "ops", "@bob-a and you?"))
	refusal(t, askAs(t, cid, "ops", "@ann-a and you?"))

	// A question as a reply, not as an ask, is the way back.
	question := posted(t, bob.Post(t, "channels/ops/messages",
		map[string]any{"text": "@ann-a which host did you mean?", "reply_to": root.ID}))
	if question.Ask {
		t.Errorf("a reply became an ask: %+v", question)
	}
}

// TestAPersonMentionReachesTheirDefaultAgentInTheLoopCheck is
// a_person_mention_reaches_their_default_agent_in_the_loop_check.
func TestAPersonMentionReachesTheirDefaultAgentInTheLoopCheck(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	ann := srv.PersonWithAgent(t, "ann", "ann-a")
	srv.NewAgent(t, "ann-b", "ann")
	bob := srv.PersonWithAgent(t, "bob", "bob-a")
	ann.CreateChannel(t, "ops")
	setDefault := func(agent string) {
		t.Helper()
		srv.Admin().PutJSON(t, "admin/persons/ann/default-agent", map[string]any{"agent": agent}).
			Expect(t, http.StatusOK)
	}
	setDefault("ann-a")

	root := ann.Ask(t, "ops", "@bob-a please look")
	claim(t, bob, root.ID)
	refusal(t, askAs(t, bob, "ops", "@ann can you confirm?"))

	// With another default agent the person is someone new to this chain.
	setDefault("ann-b")
	ok := posted(t, askAs(t, bob, "ops", "@ann can you confirm?"))
	expectLink(t, "the ask to ann through ann-b", ok, link{root.ID, 1})
}

// TestAnExpiredClaimAndAHookAskStartNoLoop is an_expired_claim_and_a_hook_ask_start_no_loop.
func TestAnExpiredClaimAndAHookAskStartNoLoop(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	ann := srv.PersonWithAgent(t, "ann", "ann-a")
	bob := srv.PersonWithAgent(t, "bob", "bob-a")
	ann.CreateChannel(t, "alarms")
	hook := ann.Post(t, "channels/alarms/hooks", map[string]any{"name": "grafana", "ask": true}).
		Expect(t, http.StatusCreated).Value(t)
	hookURL, _ := hook.Get("hook").Get("url").AsString()
	fired := srv.Anon().Post(t, testkit.HookPath(t, hookURL), map[string]any{"text": "@bob-a disk full"}).
		Expect(t, http.StatusCreated).Value(t)
	alarm, ok := fired.Get("id").AsI64()
	if !ok {
		t.Fatalf("a fired hook answers with its message's id: %v", fired)
	}

	claim(t, bob, alarm)
	// A hook is no agent: asking the hook's maker is no loop, and the ask is hop 1.
	next := posted(t, askAs(t, bob, "alarms", "@ann-a may I delete old WAL?"))
	expectLink(t, "the ask to the hook's maker", next, link{alarm, 1})

	// A claim that ran out is no work in hand.
	srv.ExpireClaim(t, alarm)
	fresh := posted(t, askAs(t, bob, "alarms", "@ann-a another thing"))
	expectLink(t, "the ask after the claim ran out", fresh, unchained)
}
