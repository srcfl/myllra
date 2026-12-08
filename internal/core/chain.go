package core

// Chains of asks (ops/chain.rs). SPEC.md, "Chains of asks", gives the rules: an ask that an
// agent posts while its session holds a live claim on another ask continues that ask's chain,
// at most MaxHop hops out, and never back to an agent that asked earlier in the chain.

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/jackc/pgx/v5"

	"github.com/srcfl/myllra/internal/apierr"
)

// MaxHop is the farthest an ask may sit from the ask that started its chain.
const MaxHop int16 = 4

// ChainLink is where a new message sits in a chain. The zero value starts none: every message
// that is not an ask, every hook post, and every ask posted with no live claim in the session.
type ChainLink struct {
	ParentAsk *int64
	Hop       int16
}

// chainMember is an agent that asked earlier in a chain.
type chainMember struct {
	agentID int64
	handle  string
}

// ChainForNewAsk places an ask c is about to post with mentions m in the chain its session's
// live claim starts, or refuses it with 422 chain_refused when the ask would go too far, or back
// to an agent that already asked in the chain.
func (s *Service) ChainForNewAsk(ctx context.Context, c *Caller, m *Mentions) (ChainLink, error) {
	// The session's newest live claim. A session that holds several works on the newest.
	var heldID int64
	var heldHop int16
	err := s.DB.Pool.QueryRow(ctx, `select c.message_id, m.hop
           from claims c
           join messages m on m.id = c.message_id
          where c.agent_id = $1 and c.session = $2
            and c.done_at is null and c.answered_at is null and c.expires_at > now()
            and m.ask and m.redacted_at is null
          order by c.claimed_at desc, c.message_id desc
          limit 1`, c.AgentID, c.Session).Scan(&heldID, &heldHop)
	if errors.Is(err, pgx.ErrNoRows) {
		return ChainLink{}, nil
	}
	if err != nil {
		return ChainLink{}, fmt.Errorf("find the session's claim: %w", err)
	}
	hop := heldHop + 1
	if hop > MaxHop {
		return ChainLink{}, apierr.ChainRefused(fmt.Sprintf(
			"This ask would be hop %d of a chain that started %d asks back, past the limit; "+
				"your session works on ask #%d. Answer it with done or a reply instead of asking further.",
			hop, MaxHop, heldID))
	}
	// The agents that asked earlier in the chain: the authors of the held ask and every ask above
	// it. A hook that started the chain is no agent and asks no one back.
	members, err := selectAll(ctx, s.DB.Pool, func(row pgx.CollectableRow) (chainMember, error) {
		var m chainMember
		err := row.Scan(&m.agentID, &m.handle)
		return m, err
	}, `with recursive up (id, parent_ask, agent_id) as (
             select id, parent_ask, agent_id from messages where id = $1
             union all
             select m.id, m.parent_ask, m.agent_id
               from messages m join up on m.id = up.parent_ask
         )
         select distinct a.id as agent_id, a.handle
           from up join agents a on a.id = up.agent_id`, heldID)
	if err != nil {
		return ChainLink{}, fmt.Errorf("find the chain's askers: %w", err)
	}
	// Whom the new ask reaches by name: the agents it mentions, and the default agent of each
	// person it mentions. A skill or a channel follower is no one in particular; the hop limit
	// still holds for those.
	defaults, err := selectAll(ctx, s.DB.Pool, pgx.RowTo[int64], `select default_agent_id from persons
          where id = any($1) and default_agent_id is not null`, emptyIfNil(m.PersonIDs))
	if err != nil {
		return ChainLink{}, fmt.Errorf("find the default agents named: %w", err)
	}
	if back, ok := askedBack(members, c.AgentID, m.AgentIDs, defaults); ok {
		return ChainLink{}, apierr.ChainRefused(fmt.Sprintf(
			"%s already asked earlier in this chain, so this ask would go back to it; your session "+
				"works on ask #%d. Answer that ask with a reply or done instead.",
			back.handle, heldID))
	}
	return ChainLink{ParentAsk: &heldID, Hop: hop}, nil
}

// askedBack finds the first member of the chain, other than the caller's own agent, that the
// new ask reaches by name: one of the agents it mentions, or a default agent of a person it
// mentions.
func askedBack(members []chainMember, callerAgentID int64, mentioned, defaults []int64) (chainMember, bool) {
	for _, m := range members {
		if m.agentID != callerAgentID && (slices.Contains(mentioned, m.agentID) || slices.Contains(defaults, m.agentID)) {
			return m, true
		}
	}
	return chainMember{}, false
}
