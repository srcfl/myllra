package core

// Reaching the agents and people a post names, whatever channel it is in (ops/reach.rs).
// SPEC.md, "Reaching a person", gives the rules.
//
// @agent, @person and to_person reach their agent through wait only when that agent may see the
// channel. When it may not, the post still goes where it was written, and the server writes one
// copy into the own channel of the person the agent belongs to, addressed to exactly that agent,
// marked with relayed_from. Never across organisations: a copy to a partner would go around the
// outbound gate.
//
// PlanReach reads what it needs in two queries and leaves every decision to plain functions
// (reachNeeds and ReachPlan.decide), which the tests drive without a database.

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/db"
	"github.com/srcfl/myllra/internal/rules"
)

// MaxCopies is how many own channels one post may be relayed into. A post that names more
// reaches the rest only where they can see it; the sender hears who they are (too_many).
const MaxCopies = 8

// ReachPlan is what a post will do about the names it holds, worked out before it is written:
// the names nothing reaches, and the relayed copies to write.
type ReachPlan struct {
	// Unreachable are the names nothing reaches, with why.
	Unreachable []api.Unreachable
	// RoutedUnreachable is set when the agent to_person picked is one of them: then the post is
	// refused.
	RoutedUnreachable *api.Unreachable
	copies            []reachCopy
}

// reachCopy is one copy for one person's own channel.
type reachCopy struct {
	person       string
	ownChannelID int64
	ownChannel   string
	agents       []reachAgent
}

// reachNeed is one name the post reaches through some agents: an @agent, the agent to_person
// picked, or an @person with the agents a mention of them reaches (as wait decides it).
type reachNeed struct {
	named    string
	agentIDs []int64
	routed   bool
}

// reachPerson is a person the post names.
type reachPerson struct {
	id     int64
	handle string
	// host: of the host organisation, so an ask that names them waits for them in /portal.
	host           bool
	defaultAgentID *int64
	// liveAgents, oldest first.
	liveAgents []int64
}

// reachAgent is an agent the post reaches by name, and whether it sees the channel.
type reachAgent struct {
	id           int64
	handle       string
	person       string
	partnerOrgID *int64
	partnerOrg   *string
	sees         bool
	ownChannelID *int64
	ownChannel   *string
}

// PlanReach works out, for a post by c in channel channelID (named channel), which of the names
// in m and the agent routed (from to_person) the post reaches as it is, which need a copy in
// their person's own channel, and which nothing reaches. ask says whether the post is an ask,
// which still reaches a person of the host organisation through /portal.
func (s *Service) PlanReach(ctx context.Context, c *Caller, channelID int64, channel string, m *Mentions, routed *int64, ask bool) (ReachPlan, error) {
	var plan ReachPlan
	var persons []reachPerson
	if len(m.PersonIDs) > 0 {
		var err error
		if persons, err = reachPersons(ctx, s.DB.Pool, m.PersonIDs); err != nil {
			return ReachPlan{}, err
		}
	}
	needs := plan.needs(m, routed, ask, persons)
	if len(needs) == 0 {
		return plan, nil
	}
	agents, err := reachAgents(ctx, s.DB.Pool, needs, channelID)
	if err != nil {
		return ReachPlan{}, err
	}
	plan.decide(needs, agents, c.AgentID, c.PartnerOrgID, channel)
	return plan, nil
}

func reachPersons(ctx context.Context, q db.Querier, ids []int64) ([]reachPerson, error) {
	persons, err := selectAll(ctx, q, func(row pgx.CollectableRow) (reachPerson, error) {
		var p reachPerson
		err := row.Scan(&p.id, &p.handle, &p.host, &p.defaultAgentID, &p.liveAgents)
		return p, err
	}, `select p.id, p.handle, (p.partner_org_id is null) as host, p.default_agent_id,
                    array(select a.id from agents a
                           where a.owner_id = p.id and a.removed_at is null
                             and (a.expires_at is null or a.expires_at > now())
                           order by a.id) as live_agents
               from persons p
              where p.id = any($1)`, ids)
	if err != nil {
		return nil, fmt.Errorf("plan reach: persons: %w", err)
	}
	return persons, nil
}

func reachAgents(ctx context.Context, q db.Querier, needs []reachNeed, channelID int64) ([]reachAgent, error) {
	var ids []int64
	for _, n := range needs {
		ids = append(ids, n.agentIDs...)
	}
	slices.Sort(ids)
	ids = slices.Compact(ids)
	agents, err := selectAll(ctx, q, func(row pgx.CollectableRow) (reachAgent, error) {
		var a reachAgent
		err := row.Scan(&a.id, &a.handle, &a.person, &a.partnerOrgID, &a.partnerOrg, &a.sees, &a.ownChannelID, &a.ownChannel)
		return a, err
	}, `select a.id, a.handle, p.handle as person, p.partner_org_id, po.slug as partner_org,
                agent_can_see_channel(a.id, a.owner_id, ch.id, ch.kind, ch.owner_id, ch.restricted)
                    as sees,
                oc.id as own_channel_id, oc.name as own_channel
           from agents a
           join persons p on p.id = a.owner_id
           left join partner_orgs po on po.id = p.partner_org_id
           join channels ch on ch.id = $2
           left join channels oc on oc.owner_id = p.id and oc.kind = 'own'
          where a.id = any($1)`, ids, channelID)
	if err != nil {
		return nil, fmt.Errorf("plan reach: agents: %w", err)
	}
	return agents, nil
}

// needs lists whom the post reaches by name: each agent it mentions, the agent routed picked,
// and each person it mentions with the agents wait hands a mention of them to. A person no agent
// gets the post for goes straight to Unreachable.
func (p *ReachPlan) needs(m *Mentions, routed *int64, ask bool, persons []reachPerson) []reachNeed {
	var needs []reachNeed
	isRouted := func(id int64) bool { return routed != nil && *routed == id }
	for _, id := range m.AgentIDs {
		if !slices.ContainsFunc(needs, func(n reachNeed) bool { return slices.Equal(n.agentIDs, []int64{id}) }) {
			needs = append(needs, reachNeed{agentIDs: []int64{id}, routed: isRouted(id)})
		}
	}
	if routed != nil && !slices.Contains(m.AgentIDs, *routed) {
		needs = append(needs, reachNeed{agentIDs: []int64{*routed}, routed: true})
	}
	for _, id := range m.PersonIDs {
		at := slices.IndexFunc(persons, func(p reachPerson) bool { return p.id == id })
		if at < 0 {
			continue
		}
		person := persons[at]
		// The agents wait hands a mention of this person to: the default agent, or every agent
		// when the person has none.
		var agentIDs []int64
		gone := false
		switch d := person.defaultAgentID; {
		case d != nil && slices.Contains(person.liveAgents, *d):
			agentIDs = []int64{*d}
		case d != nil:
			gone = true
		default:
			agentIDs = slices.Clone(person.liveAgents)
		}
		need := reachNeed{named: person.handle, agentIDs: agentIDs}
		if len(need.agentIDs) == 0 {
			p.unreachable(&need, api.UnreachableNoAgent, noAgentDetail(person.handle, ask && person.host, gone))
			continue
		}
		needs = append(needs, need)
	}
	return needs
}

// noAgentDetail says why no agent got a post that names handle. For an ask to a person of the
// host organisation it says that the ask still waits for them in /portal.
func noAgentDetail(handle string, waitsInPortal, defaultGone bool) string {
	switch {
	case waitsInPortal && defaultGone:
		return fmt.Sprintf("The default agent of @%s is gone, so no agent got this; the ask waits for them in /portal, where they can also pick another agent.", handle)
	case waitsInPortal:
		return fmt.Sprintf("@%s has no live agent, so no agent got this; the ask waits for them in /portal.", handle)
	case defaultGone:
		return fmt.Sprintf("The default agent of @%s is gone, so nothing reached them; they can pick another in /portal.", handle)
	}
	return fmt.Sprintf("@%s has no live agent, so nothing reached them; they can make one in /portal.", handle)
}

// decide goes through needs with the agents they name and plans a copy for each person whose
// named agents cannot see channel, or says why nothing can reach them. The caller is
// callerAgentID of partner org callerOrg (nil for the host).
func (p *ReachPlan) decide(needs []reachNeed, agents []reachAgent, callerAgentID int64, callerOrg *int64, channel string) {
	// The agent to_person picked comes first, so the cap on copies never refuses the post.
	needs = slices.Clone(needs)
	slices.SortStableFunc(needs, func(a, b reachNeed) int {
		switch {
		case a.routed == b.routed:
			return 0
		case a.routed:
			return -1
		}
		return 1
	})
	for i := range needs {
		need := &needs[i]
		var found []reachAgent
		for _, id := range need.agentIDs {
			if at := slices.IndexFunc(agents, func(a reachAgent) bool { return a.id == id }); at >= 0 {
				found = append(found, agents[at])
			}
		}
		if len(found) == 0 {
			continue
		}
		first := found[0]
		if need.named == "" {
			need.named = first.handle
		}
		// The caller sees the channel it posts in, so its own agent is never relayed to. For a
		// person with no default agent, one of their agents that sees the post is enough.
		if slices.ContainsFunc(found, func(a reachAgent) bool { return a.sees || a.id == callerAgentID }) {
			continue
		}
		// A copy never crosses from one organisation to another: that would go around the gate.
		// Within one partner organisation it is as within the host's.
		if !sameOrg(first.partnerOrgID, callerOrg) {
			var detail string
			if first.partnerOrg != nil {
				org := *first.partnerOrg
				detail = fmt.Sprintf("@%s belongs to the partner organisation %s and cannot see #%s; the server never relays to a partner. Write in partner:%s, where the gate is.", need.named, org, channel, org)
			} else {
				detail = fmt.Sprintf("@%s is not of your organisation and cannot see #%s; the server relays only within one organisation.", need.named, channel)
			}
			p.unreachable(need, api.UnreachablePartnerOrg, detail)
			continue
		}
		if first.ownChannelID != nil && !p.hasRoomFor(*first.ownChannelID) {
			p.unreachable(need, api.UnreachableTooMany, fmt.Sprintf(
				"The server copies one post into at most %d own channels, and this one named more; @%s cannot see #%s, so write to them in a post of their own.",
				MaxCopies, need.named, channel))
			continue
		}
		for _, agent := range found {
			if agent.ownChannelID == nil || agent.ownChannel == nil {
				p.unreachable(need, api.UnreachableNoAgent, fmt.Sprintf(
					"@%s cannot see #%s, and @%s has no own channel to pass it on in.", agent.handle, channel, agent.person))
				continue
			}
			p.relay(agent)
		}
	}
}

func sameOrg(a, b *int64) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

// unreachable records that nothing reaches need, once per name.
func (p *ReachPlan) unreachable(need *reachNeed, reason api.UnreachableReason, detail string) {
	entry := api.Unreachable{Handle: need.named, Reason: reason, Detail: detail}
	if need.routed && p.RoutedUnreachable == nil {
		routed := entry
		p.RoutedUnreachable = &routed
	}
	if !slices.ContainsFunc(p.Unreachable, func(u api.Unreachable) bool { return u.Handle == entry.Handle }) {
		p.Unreachable = append(p.Unreachable, entry)
	}
}

// hasRoomFor reports whether a copy for this own channel is planned already, or one more may be.
func (p *ReachPlan) hasRoomFor(ownChannelID int64) bool {
	return len(p.copies) < MaxCopies || slices.ContainsFunc(p.copies, func(c reachCopy) bool { return c.ownChannelID == ownChannelID })
}

// relay addresses agent in the copy for its person's own channel.
func (p *ReachPlan) relay(agent reachAgent) {
	at := slices.IndexFunc(p.copies, func(c reachCopy) bool { return c.ownChannelID == *agent.ownChannelID })
	if at < 0 {
		p.copies = append(p.copies, reachCopy{person: agent.person, ownChannelID: *agent.ownChannelID, ownChannel: *agent.ownChannel})
		at = len(p.copies) - 1
	}
	cp := &p.copies[at]
	if !slices.ContainsFunc(cp.agents, func(a reachAgent) bool { return a.id == agent.id }) {
		cp.agents = append(cp.agents, agent)
	}
}

// relayText is the text of a copy addressed to agents: whose post it passes on and how to answer,
// then the post's own text, cut to fit.
func relayText(agents []string, channel string, original int64, sender, text string) string {
	names := make([]string, len(agents))
	for i, a := range agents {
		names[i] = "@" + a
	}
	return rules.Cut(fmt.Sprintf(
		"%s [relayed from #%s message %d by @%s; the original is not visible to you; if you answer, name @%s] %s",
		strings.Join(names, " "), channel, original, sender, sender, text))
}

// WriteCopies writes the plan's copies of message original (text text, in channel), in the same
// transaction as the original. Each copy is written by c, addressed to its agents and to no one
// else, answers nothing and is no ask.
func WriteCopies(ctx context.Context, q db.Querier, plan *ReachPlan, c *Caller, channel string, original int64, text string) ([]api.Relayed, error) {
	if len(plan.copies) == 0 {
		return nil, nil
	}
	if c == nil {
		return nil, fmt.Errorf("relayed copies of message %d need the agent that sends them", original)
	}
	relayed := make([]api.Relayed, 0, len(plan.copies))
	for _, cp := range plan.copies {
		handles := make([]string, len(cp.agents))
		ids := make([]int64, len(cp.agents))
		for i, a := range cp.agents {
			handles[i], ids[i] = a.handle, a.id
		}
		copyOf := original
		id, err := InsertMessage(ctx, q, &NewMessage{
			ChannelID:   cp.ownChannelID,
			Author:      AgentAuthor(c.AgentID, c.Session),
			Text:        relayText(handles, channel, original, c.Handle, text),
			Mentions:    Mentions{AgentIDs: ids},
			RelayedFrom: &copyOf,
		})
		if err != nil {
			return nil, err
		}
		if id == nil {
			continue
		}
		relayed = append(relayed, api.Relayed{Person: cp.person, Agents: handles, Channel: cp.ownChannel, MessageID: *id})
	}
	return relayed, nil
}
