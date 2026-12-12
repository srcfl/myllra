package core

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/rules"
)

// reachWorld is people and agents for the plain half of PlanReach: who sees the channel #ops,
// and whose own channel is where.
type reachWorld struct {
	persons []reachPerson
	agents  []reachAgent
	own     map[string]int64
}

func (w *reachWorld) person(id int64, handle string, defaultAgent *int64, live ...int64) {
	w.persons = append(w.persons, reachPerson{id: id, handle: handle, host: true, defaultAgentID: defaultAgent, liveAgents: live})
}

// agent adds an agent of person; the person's own channel is own-<person>.
func (w *reachWorld) agent(id int64, handle, person string, sees bool) *reachAgent {
	if w.own == nil {
		w.own = map[string]int64{}
	}
	own, ok := w.own[person]
	if !ok {
		own = int64(1000 + len(w.own))
		w.own[person] = own
	}
	w.agents = append(w.agents, reachAgent{id: id, handle: handle, person: person, sees: sees,
		ownChannelID: &own, ownChannel: msgPtr("own-" + person)})
	return &w.agents[len(w.agents)-1]
}

// plan runs needs and decide as PlanReach does, for a host caller with agent id 1.
func (w *reachWorld) plan(m Mentions, routed *int64, ask bool) ReachPlan {
	var p ReachPlan
	needs := p.needs(&m, routed, ask, w.persons)
	if len(needs) > 0 {
		p.decide(needs, w.agents, 1, nil, "ops")
	}
	return p
}

func copiesOf(p ReachPlan) []string {
	var out []string
	for _, c := range p.copies {
		var handles []string
		for _, a := range c.agents {
			handles = append(handles, a.handle)
		}
		out = append(out, c.ownChannel+":"+strings.Join(handles, ","))
	}
	return out
}

func reasonsOf(p ReachPlan) []string {
	var out []string
	for _, u := range p.Unreachable {
		out = append(out, u.Handle+":"+string(u.Reason))
	}
	return out
}

// An agent that sees the channel is reached as it is; one that does not gets a copy in its
// person's own channel; the caller's own agent never does.
func TestReachCopiesOnlyForAgentsThatCannotSee(t *testing.T) {
	var w reachWorld
	w.agent(1, "me-a", "me", false)
	w.agent(2, "ann-a", "ann", true)
	w.agent(3, "bob-a", "bob", false)
	p := w.plan(Mentions{AgentIDs: []int64{1, 2, 3}}, nil, false)
	if got := copiesOf(p); !slices.Equal(got, []string{"own-bob:bob-a"}) {
		t.Fatalf("%q", got)
	}
	if len(p.Unreachable) != 0 || p.RoutedUnreachable != nil {
		t.Fatalf("%+v", p.Unreachable)
	}
}

// A person reaches their default agent, or every live agent when they have none; for those, one
// that sees the channel is enough. A person's agents share one copy.
func TestReachAPersonThroughTheAgentsWaitWouldPick(t *testing.T) {
	var w reachWorld
	w.person(10, "ann", msgPtr(int64(2)), 2, 3)
	w.person(11, "bob", nil, 4, 5)
	w.person(12, "cid", nil, 6, 7)
	w.agent(2, "ann-a", "ann", false)
	w.agent(3, "ann-b", "ann", false)
	w.agent(4, "bob-a", "bob", false)
	w.agent(5, "bob-b", "bob", false)
	w.agent(6, "cid-a", "cid", false)
	w.agent(7, "cid-b", "cid", true)
	p := w.plan(Mentions{PersonIDs: []int64{10, 11, 12}, AgentIDs: []int64{5}}, nil, false)
	if got := copiesOf(p); !slices.Equal(got, []string{"own-bob:bob-b,bob-a", "own-ann:ann-a"}) {
		t.Fatalf("%q", got)
	}
}

// A person with no live agent, or whose default agent is gone, is unreachable, and the detail
// says what the sender can do; an ask to a host person still waits for them in /portal.
func TestReachAPersonWithNoAgent(t *testing.T) {
	var w reachWorld
	w.person(10, "nils", nil)
	w.person(11, "olle", msgPtr(int64(9)), 3)
	w.agent(3, "olle-b", "olle", true)
	for _, tc := range []struct {
		ask  bool
		want []string
	}{
		{false, []string{
			"@nils has no live agent, so nothing reached them; they can make one in /portal.",
			"The default agent of @olle is gone, so nothing reached them; they can pick another in /portal.",
		}},
		{true, []string{
			"@nils has no live agent, so no agent got this; the ask waits for them in /portal.",
			"The default agent of @olle is gone, so no agent got this; the ask waits for them in /portal, where they can also pick another agent.",
		}},
	} {
		p := w.plan(Mentions{PersonIDs: []int64{10, 11}}, nil, tc.ask)
		var details []string
		for _, u := range p.Unreachable {
			if u.Reason != api.UnreachableNoAgent {
				t.Fatalf("%+v", u)
			}
			details = append(details, u.Detail)
		}
		if !slices.Equal(details, tc.want) {
			t.Fatalf("ask %v: %q", tc.ask, details)
		}
		if len(p.copies) != 0 {
			t.Fatal(copiesOf(p))
		}
	}
	// A person of a partner organisation waits in no /portal.
	w.persons[0].host = false
	p := w.plan(Mentions{PersonIDs: []int64{10}}, nil, true)
	if !strings.Contains(p.Unreachable[0].Detail, "nothing reached them") {
		t.Fatal(p.Unreachable[0].Detail)
	}
}

// No copy crosses organisations, either way; within one partner organisation a copy goes as
// within the host's.
func TestReachNeverRelaysAcrossOrganisations(t *testing.T) {
	var w reachWorld
	acme, other := int64(5), int64(6)
	bob := w.agent(2, "acme-bob", "bob", false)
	bob.partnerOrgID, bob.partnerOrg = &acme, msgPtr("acme")
	w.person(10, "bob", nil, 2)
	w.agent(3, "ann-a", "ann", false)

	p := w.plan(Mentions{AgentIDs: []int64{2}, PersonIDs: []int64{10}}, nil, false)
	if got := reasonsOf(p); !slices.Equal(got, []string{"acme-bob:partner_org", "bob:partner_org"}) {
		t.Fatalf("%q", got)
	}
	if want := "@acme-bob belongs to the partner organisation acme and cannot see #ops; the server never relays to a partner. Write in partner:acme, where the gate is."; p.Unreachable[0].Detail != want {
		t.Fatal(p.Unreachable[0].Detail)
	}

	// From a partner caller to the host, and to another partner organisation.
	var from ReachPlan
	from.decide(from.needs(&Mentions{AgentIDs: []int64{3}}, nil, false, nil), w.agents, 99, &other, "own-x")
	if want := "@ann-a is not of your organisation and cannot see #own-x; the server relays only within one organisation."; len(from.Unreachable) != 1 || from.Unreachable[0].Detail != want {
		t.Fatalf("%+v", from.Unreachable)
	}
	var colleague ReachPlan
	colleague.decide(colleague.needs(&Mentions{AgentIDs: []int64{2}}, nil, false, nil), w.agents, 99, &acme, "own-x")
	if got := copiesOf(colleague); !slices.Equal(got, []string{"own-bob:acme-bob"}) || len(colleague.Unreachable) != 0 {
		t.Fatalf("%q %+v", got, colleague.Unreachable)
	}
}

// One post is copied into at most eight own channels; the agent to_person picked comes first,
// and the names past the eighth are too_many.
func TestReachCopiesIntoAtMostEightOwnChannels(t *testing.T) {
	var w reachWorld
	var named Mentions
	for i := range int64(10) {
		w.person(100+i, fmt.Sprintf("p%d", i), nil, 10+i)
		w.agent(10+i, fmt.Sprintf("p%d-a", i), fmt.Sprintf("p%d", i), false)
		if i < 9 {
			named.PersonIDs = append(named.PersonIDs, 100+i)
		}
	}
	routed := int64(19)
	named.AgentIDs = []int64{routed}
	p := w.plan(named, &routed, false)
	if len(p.copies) != MaxCopies || p.copies[0].person != "p9" {
		t.Fatalf("%q", copiesOf(p))
	}
	if got := reasonsOf(p); !slices.Equal(got, []string{"p7:too_many", "p8:too_many"}) {
		t.Fatalf("%q", got)
	}
	if want := "The server copies one post into at most 8 own channels, and this one named more; @p7 cannot see #ops, so write to them in a post of their own."; p.Unreachable[0].Detail != want {
		t.Fatal(p.Unreachable[0].Detail)
	}
	if p.RoutedUnreachable != nil {
		t.Fatal(p.RoutedUnreachable)
	}
	// A name whose own channel already has a copy still fits.
	w.agent(30, "p0-b", "p0", false)
	named.AgentIDs = append(named.AgentIDs, 30)
	p = w.plan(named, &routed, false)
	if got := copiesOf(p); len(got) != MaxCopies || got[1] != "own-p0:p0-b,p0-a" {
		t.Fatalf("%q", got)
	}
}

// When nothing reaches the agent to_person picked, the plan says so, and Post refuses.
func TestReachTheRoutedAgentUnreachable(t *testing.T) {
	var w reachWorld
	acme := int64(5)
	bob := w.agent(2, "acme-bob", "bob", false)
	bob.partnerOrgID, bob.partnerOrg = &acme, msgPtr("acme")
	routed := int64(2)
	p := w.plan(Mentions{AgentIDs: []int64{2}}, &routed, false)
	if p.RoutedUnreachable == nil || p.RoutedUnreachable.Handle != "acme-bob" || p.RoutedUnreachable.Reason != api.UnreachablePartnerOrg {
		t.Fatalf("%+v", p.RoutedUnreachable)
	}
}

// An agent with no own channel to pass a copy on in is unreachable, once per name.
func TestReachAnAgentWithNoOwnChannel(t *testing.T) {
	var w reachWorld
	w.person(10, "ann", nil, 2, 3)
	for _, id := range []int64{2, 3} {
		a := w.agent(id, fmt.Sprintf("ann-%d", id), "ann", false)
		a.ownChannelID, a.ownChannel = nil, nil
	}
	p := w.plan(Mentions{PersonIDs: []int64{10}}, nil, false)
	if len(p.Unreachable) != 1 || p.Unreachable[0].Detail != "@ann-2 cannot see #ops, and @ann has no own channel to pass it on in." {
		t.Fatalf("%+v", p.Unreachable)
	}
}

// A copy reads as SPEC.md, "Reaching a person", says, and is cut to fit.
func TestRelayText(t *testing.T) {
	got := relayText([]string{"fredrik-a", "fredrik-b"}, "own-viktor", 12, "viktor-a", "did you see the invoice?")
	want := "@fredrik-a @fredrik-b [relayed from #own-viktor message 12 by @viktor-a; the original is not visible to you; if you answer, name @viktor-a] did you see the invoice?"
	if got != want {
		t.Fatalf("%q", got)
	}
	long := relayText([]string{"a"}, "ops", 1, "b", strings.Repeat("x", api.MaxTextBytes))
	if len(long) > api.MaxTextBytes || !strings.HasSuffix(long, rules.CutMark) {
		t.Fatalf("%d bytes", len(long))
	}
}

func TestWriteCopiesWithNothingToCopyWritesNothing(t *testing.T) {
	relayed, err := WriteCopies(t.Context(), nil, &ReachPlan{}, nil, "ops", 1, "x")
	if err != nil || relayed != nil {
		t.Fatal(relayed, err)
	}
	plan := ReachPlan{copies: []reachCopy{{person: "p"}}}
	if _, err := WriteCopies(t.Context(), nil, &plan, nil, "ops", 1, "x"); err == nil {
		t.Fatal("copies with no sender")
	}
}

func BenchmarkReach(b *testing.B) {
	for _, size := range []int{1, 50, 500} {
		b.Run(fmt.Sprint(size), func(b *testing.B) {
			var w reachWorld
			var m Mentions
			for i := range size {
				id := int64(i + 2)
				h := fmt.Sprintf("p%d", id)
				w.person(id, h, nil, id)
				w.agent(id, h+"-a", h, true)
				m.AgentIDs = append(m.AgentIDs, id)
				m.PersonIDs = append(m.PersonIDs, id)
			}
			for b.Loop() {
				if plan := w.plan(m, nil, false); len(plan.copies)+len(plan.Unreachable) != 0 {
					b.Fatal("everyone sees the channel")
				}
			}
		})
	}
}

func TestReachGivesRoutedAgentPriorityWithoutReorderingOtherNames(t *testing.T) {
	var w reachWorld
	w.person(10, "ann", nil, 2, 3)
	w.agent(2, "ann-a", "ann", false)
	w.agent(3, "ann-b", "ann", false)
	w.agent(4, "bob-a", "bob", false)
	w.agent(5, "cid-a", "cid", false)
	routed := int64(4)
	for _, ids := range [][]int64{{3, 5, 4, 3, 4}, {3, 5, 3}} {
		before := slices.Clone(ids)
		p := w.plan(Mentions{AgentIDs: ids, PersonIDs: []int64{10}}, &routed, false)
		if got := copiesOf(p); !slices.Equal(got, []string{"own-bob:bob-a", "own-ann:ann-b,ann-a", "own-cid:cid-a"}) {
			t.Fatalf("routed and direct mentions: %v", got)
		}
		if !slices.Equal(ids, before) {
			t.Fatal("planning reordered the stored mentions")
		}
	}
}
