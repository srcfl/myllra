package core

// Asks, claims and outcomes (ops/claims.rs). SPEC.md, "Asks, claims and outcomes", gives the
// rules.
//
// Three operations change a claim: Claim, Done and a person's ack in /portal (AckAsk). Each takes
// the same row lock on the ask first (LockAsk), so they never cross. Who stands in the way of a
// claim or an outcome is decided in one place (claimInTheWay), and what the caller hears about it
// in another (s.claimObstacle); the Rust build spelled both out at each call site.

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/apierr"
	"github.com/srcfl/myllra/internal/db"
	"github.com/srcfl/myllra/internal/rules"
)

// maxOpenAsks is the most asks Open lists.
const maxOpenAsks int64 = 200

// claimTries is how many times Claim tries again when the claim changed under it.
const claimTries = 3

// NamesAPersonSQL is true when the ask m waits for a person: it named a person of the host
// organisation when it was written (waits_for_person, migration 0017), and one it names is still
// here. Only their ack in /portal closes it. An ask whose people were all merged away or removed
// is an ordinary ask again. SPEC.md, "Asks to people".
const NamesAPersonSQL = `
(m.waits_for_person
 and exists (select 1 from persons pp
              where pp.id = any(m.mention_persons)
                and pp.partner_org_id is null and pp.removed_at is null))
`

// ClosedSQL is true when the ask m is closed: its claim is done, or a person it names acked it
// in /portal.
const ClosedSQL = `
(exists (select 1 from claims d where d.message_id = m.id and d.done_at is not null)
 or exists (select 1 from person_acks pk where pk.message_id = m.id))
`

// claimUpsertSQL takes the claim when there is none, renews it for the agent that holds it, or
// takes over one that ran out. A done claim, an answered one (it waits for a person) and a live
// claim of another agent are left alone, and so is an ask a person acked; then no row comes back.
// One statement, so of agents that claim at once exactly one wins. $4 is the life in seconds.
const claimUpsertSQL = `
insert into claims (message_id, agent_id, session, claimed_at, expires_at)
select $1, $2, $3, now(), now() + make_interval(secs => $4)
 where not exists (select 1 from person_acks pk where pk.message_id = $1)
on conflict (message_id) do update
   set agent_id = excluded.agent_id,
       session = excluded.session,
       claimed_at = case when claims.agent_id = excluded.agent_id
                         then claims.claimed_at else excluded.claimed_at end,
       expires_at = excluded.expires_at
 where claims.done_at is null
   and claims.answered_at is null
   and (claims.agent_id = excluded.agent_id or claims.expires_at <= now())
returning message_id
`

// openAsksSQL names open_asks: every ask still open to agents, with the columns
// openForCallerSQL reads. An ask an agent already answered, which now waits for the person it
// names, is left out: it is for that person now, and agents that see it again would answer it
// again.
//
// Messages are append-only, so a closed ask stays in the index messages_open_asks for good; only
// claims and person_acks say it is closed. So open_ids finds the ids of the open asks from that
// index alone, and open_asks reads only their messages: with the columns asked for in the first
// step, the database read the row of every ask ever posted. Both are materialized so that the
// closed asks go first. Without that the planner ran the checks of who may see an ask, function
// calls per row, on every one of them.
const openAsksSQL = `with open_ids as materialized (
select m.id
  from messages m
 where m.ask and m.redacted_at is null
   and not exists (select 1 from claims d where d.message_id = m.id
                    and (d.done_at is not null or d.answered_at is not null))
   and not exists (select 1 from person_acks pk where pk.message_id = m.id)
), open_asks as materialized (
select m.id, m.channel_id, m.mention_agents, m.mention_persons, m.mention_skills
  from messages m
 where m.id = any(array(select id from open_ids)))
`

// openForCallerSQL is true when the open ask m, a row of open_asks, is one that wait would hand
// the caller for being in its own channel (undirected), mentioning it (with @person scoped to
// default_agent_id when set) or a skill of its session (session_has_skill, migration 0005), or
// being in a channel it follows (agent_follows, migration 0002; undirected asks for named
// followers, all asks for follows_all watchers). $1 agent, $2 person, $3 session; ch is m's
// channel. Open and Me.open_asks both use it, so they always agree.
const openForCallerSQL = `
agent_can_see_channel($1, $2, ch.id, ch.kind, ch.owner_id, ch.restricted)
and ((ch.kind = 'own'
      and cardinality(m.mention_agents) = 0
      and cardinality(m.mention_persons) = 0
      and cardinality(m.mention_skills) = 0)
     or $1 = any(m.mention_agents)
     or ($2 = any(m.mention_persons)
         and exists (select 1 from persons po
                      where po.id = $2
                        and (po.default_agent_id = $1 or po.default_agent_id is null)))
     or session_has_skill($1, $3, m.mention_skills)
     or (agent_follows($1, m.channel_id, ch.kind)
         and (exists (select 1 from agents wa where wa.id = $1 and wa.follows_all)
              or (cardinality(m.mention_agents) = 0
                  and cardinality(m.mention_persons) = 0
                  and cardinality(m.mention_skills) = 0))))
`

// openForCallerFromSQL is the open asks for the caller, after the select list.
const openForCallerFromSQL = `
  from open_asks m join channels ch on ch.id = m.channel_id
 where ` + openForCallerSQL

// openInChannelIDsSQL is the ids of the oldest $2 open asks in channel $1, answered asks that
// wait for a person included.
const openInChannelIDsSQL = `select m.id from messages m
 where m.channel_id = $1 and m.ask and m.redacted_at is null
   and not exists (select 1 from claims d where d.message_id = m.id and d.done_at is not null)
   and not exists (select 1 from person_acks pk where pk.message_id = m.id)
 order by m.id limit $2`

const (
	// Open picks the ids of the asks it lists first, and MessageSelect renders only those, read
	// by primary key from the array. With the filter on MessageSelect itself, its joins ran on
	// every ask in reach, closed ones included, before the anti-joins dropped them; with the ids
	// in "m.id in (...)", the planner rendered every message to find the few it lists.
	openInChannelQuery = MessageSelect + " where m.id = any(array(" + openInChannelIDsSQL + ")) order by m.id"
	openForCallerQuery = openAsksSQL + MessageSelect +
		" where m.id = any(array(select m.id " + openForCallerFromSQL + " order by m.id limit $4)) order by m.id"
	openCountQuery = openAsksSQL + "select count(*)" + openForCallerFromSQL

	lockAskSQL        = "select id from messages where id = $1 for no key update"
	namesAPersonQuery = "select " + NamesAPersonSQL + " from messages m where m.id = $1"
	ackedBySQL        = `select p.handle from person_acks pk join persons p on p.id = pk.person_id
          where pk.message_id = $1`
	ensureClaimRowSQL = `insert into claims (message_id, agent_id, session, expires_at)
         values ($1, $2, $3, now())
         on conflict (message_id) do nothing`
	// lockClaimRowSQL: the agent is 0 for a claim a hook closed, which no agent holds.
	lockClaimRowSQL = `select coalesce(agent_id, 0), (done_at is not null) as done, (expires_at <= now()) as expired,
                (answered_at is not null) as answered
           from claims where message_id = $1 for update`
	releaseClaimSQL = `delete from claims
          where message_id = $1 and agent_id = $2 and done_at is null and answered_at is null`
	closeClaimSQLStart = `update claims
            set agent_id = $2,
                session = $3,
                claimed_at = case when agent_id = $2 then claimed_at else now() end,
                expires_at = greatest(expires_at, now()),
                `
	closeClaimSQLEnd = `
          where message_id = $1`
	// finishClaimSQL closes the claim with outcome $4: the ask is done.
	finishClaimSQL = closeClaimSQLStart + "done_at = now(), outcome_id = $4" + closeClaimSQLEnd
	// answerClaimSQL keeps the claim open with answer $4: the ask waits for a person's ack.
	answerClaimSQL = closeClaimSQLStart + "answered_at = now(), answer_id = $4" + closeClaimSQLEnd
)

// Claim is POST /api/v1/messages/{id}/claim: the caller's agent takes the ask, renews its claim
// (from any session), or takes over a claim that ran out. A claim that is done, answered or
// another agent's live one is 409 with that claim.
func (s *Service) Claim(ctx context.Context, c *Caller, id int64, req api.ClaimRequest) (api.ClaimResponse, error) {
	if err := c.RequireScope("write"); err != nil {
		return api.ClaimResponse{}, err
	}
	ttl, err := rules.ClaimSeconds(req.TTLSeconds)
	if err != nil {
		return api.ClaimResponse{}, err
	}
	if _, err := s.openAsk(ctx, c, id); err != nil {
		return api.ClaimResponse{}, err
	}
	for range claimTries {
		won, err := s.tryClaim(ctx, c, id, ttl)
		if err != nil {
			return api.ClaimResponse{}, err
		}
		current, err := ClaimOf(ctx, s.DB.Pool, id)
		if err != nil {
			return api.ClaimResponse{}, err
		}
		if won && current != nil {
			return api.ClaimResponse{Claim: *current}, nil
		}
		if current == nil {
			// A person's ack that lands between the claim and this read closes the ask and
			// removes the claim: the same 409 as when the ack came first.
			person, err := ackedBy(ctx, s.DB.Pool, id)
			if err != nil {
				return api.ClaimResponse{}, err
			}
			if person != nil {
				return api.ClaimResponse{}, apierr.ClosedByPerson(*person)
			}
		} else if claimInTheWay(*current, c.Handle) {
			return api.ClaimResponse{}, s.claimObstacle(ctx, *current)
		}
		// It ran out, went away or turned ours since the statement ran: try again.
	}
	current, err := ClaimOf(ctx, s.DB.Pool, id)
	if err != nil {
		return api.ClaimResponse{}, err
	}
	if current != nil {
		return api.ClaimResponse{}, apierr.Claimed(*current)
	}
	return api.ClaimResponse{}, apierr.Conflict("The claim kept changing while you claimed it; try again.")
}

// tryClaim runs the claim statement once, in its own transaction, after the ask's lock; won is
// false when the claim stayed as it was.
func (s *Service) tryClaim(ctx context.Context, c *Caller, id int64, ttl uint32) (won bool, err error) {
	err = s.DB.InTx(ctx, func(tx pgx.Tx) error {
		// The lock done and a person's ack take first: a claim never lands on an ask that a
		// person acks at the same moment, and an ack always sees a claim made before it.
		if _, err := LockAsk(ctx, tx, id); err != nil {
			return err
		}
		var claimed int64
		err := tx.QueryRow(ctx, claimUpsertSQL, id, c.AgentID, c.Session, float64(ttl)).Scan(&claimed)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("claim ask %d: %w", id, err)
		}
		won = true
		return nil
	})
	return won, err
}

// claimInTheWay reports whether claim keeps the agent handle from claiming the ask: it is done,
// answered (the ask waits for a person), or another agent's and still live. One that ran out, or
// that the agent holds itself, is the agent's to take.
func claimInTheWay(claim api.Claim, handle string) bool {
	switch claim.State {
	case api.ClaimDone, api.ClaimAwaitingPerson:
		return true
	case api.ClaimHeld:
		return claim.Agent != handle
	}
	return false
}

// claimObstacle is the 409 for a claim that stands in the way: already_done for a done one,
// awaiting_person, naming the people the ask waits for, for an answered one, and claimed for any
// other.
func (s *Service) claimObstacle(ctx context.Context, claim api.Claim) error {
	switch claim.State {
	case api.ClaimDone:
		return apierr.AlreadyDone(claim)
	case api.ClaimAwaitingPerson:
		ask, err := MessageByID(ctx, s.DB.Pool, claim.MessageID)
		if err != nil {
			return err
		}
		return apierr.AwaitingPerson(claim, ask.AwaitingPerson)
	}
	return apierr.Claimed(claim)
}

// openAsk finds message id for c and refuses it when it is no ask: a redacted ask counts as none.
func (s *Service) openAsk(ctx context.Context, c *Caller, id int64) (MessageMeta, error) {
	msg, err := s.MessageMeta(ctx, c, id)
	if err != nil {
		return MessageMeta{}, err
	}
	if !msg.IsOpenToClaims() {
		return MessageMeta{}, apierr.NotAnAsk()
	}
	return msg, nil
}

// ackedBy is the handle of the person who acked ask id in /portal; nil when none did.
func ackedBy(ctx context.Context, q db.Querier, id int64) (*string, error) {
	var handle string
	err := q.QueryRow(ctx, ackedBySQL, id).Scan(&handle)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("who acked ask %d: %w", id, err)
	}
	return &handle, nil
}

// LockAsk locks ask id for the rest of tx and says whether it waits for a person, so that an
// agent's done answers it and leaves it open. Claim, Done and a person's ack all take this lock
// first, so they never cross. It locks the message, not its key: replies to it can still be
// written meanwhile. A message that is not there is 404.
func LockAsk(ctx context.Context, tx db.Querier, id int64) (waitsForPerson bool, err error) {
	var locked int64
	err = tx.QueryRow(ctx, lockAskSQL, id).Scan(&locked)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, apierr.NotFound(fmt.Sprintf("No message %d.", id))
	}
	if err != nil {
		return false, fmt.Errorf("lock ask %d: %w", id, err)
	}
	// A second statement, after the lock: it sees a merge that held the lock first and committed
	// (AdminMergePerson locks the asks that name the person before it removes them).
	if err := tx.QueryRow(ctx, namesAPersonQuery, id).Scan(&waitsForPerson); err != nil {
		return false, fmt.Errorf("whom ask %d waits for: %w", id, err)
	}
	return waitsForPerson, nil
}

// errClaimInTheWay ends Done's transaction when a claim stands in the way. What stands there is
// read once the transaction has rolled back.
var errClaimInTheWay = errors.New("a claim stands in the way")

// heldClaim is the claim row Done locks.
type heldClaim struct {
	agentID                 int64
	done, expired, answered bool
}

// Done is POST /api/v1/messages/{id}/done: posts the outcome as a reply to the ask and closes it,
// both in one transaction. The caller need not have claimed first. An ask that waits for a person
// gets the answer and stays open until the person acks it.
func (s *Service) Done(ctx context.Context, c *Caller, id int64, req api.DoneRequest) (api.DoneResponse, error) {
	if err := c.RequireScope("write"); err != nil {
		return api.DoneResponse{}, err
	}
	ask, err := s.openAsk(ctx, c, id)
	if err != nil {
		return api.DoneResponse{}, err
	}
	if err := rules.Text(req.Text); err != nil {
		return api.DoneResponse{}, err
	}
	partner, err := s.CheckPartnerDoneReply(ctx, c, ask.ChannelID, req.Text)
	if err != nil {
		return api.DoneResponse{}, err
	}
	// A reply in a partner channel from the partner itself is untrusted. It, and any reply
	// outside a partner channel, must hold no secret; a host reply the gate let out passed the
	// gate's checks instead.
	untrusted := partner != nil && partner.Inbound
	if partner == nil || untrusted {
		if err := RefuseSecrets(req.Text); err != nil {
			return api.DoneResponse{}, err
		}
	}
	if err := limitHit(s.rateLimits().AgentPosts, c.AgentID); err != nil {
		return api.DoneResponse{}, err
	}
	named, err := s.ResolveMentions(ctx, req.Text, c.PartnerOrgID)
	if err != nil {
		return api.DoneResponse{}, err
	}
	outcome := &NewMessage{
		ChannelID:         ask.ChannelID,
		Author:            AgentAuthor(c.AgentID, c.Session),
		Text:              req.Text,
		ReplyTo:           &id,
		Mentions:          named,
		UntrustedExternal: untrusted,
	}

	var outcomeID int64
	err = s.DB.InTx(ctx, func(tx pgx.Tx) (err error) {
		outcomeID, err = s.closeAsk(ctx, tx, c, id, outcome, partner)
		return err
	})
	if errors.Is(err, errClaimInTheWay) {
		claim, err := ClaimOf(ctx, s.DB.Pool, id)
		if err != nil {
			return api.DoneResponse{}, err
		}
		if claim == nil {
			return api.DoneResponse{}, fmt.Errorf("the claim on ask %d that stood in the way is gone", id)
		}
		return api.DoneResponse{}, s.claimObstacle(ctx, *claim)
	}
	if err != nil {
		return api.DoneResponse{}, err
	}
	s.AfterPublish(ctx, outcomeID, outcome)

	message, err := MessageByID(ctx, s.DB.Pool, outcomeID)
	if err != nil {
		return api.DoneResponse{}, err
	}
	claim, err := ClaimOf(ctx, s.DB.Pool, id)
	if err != nil {
		return api.DoneResponse{}, err
	}
	if claim == nil {
		return api.DoneResponse{}, fmt.Errorf("the claim on ask %d, which the server just closed, is gone", id)
	}
	return api.DoneResponse{Message: message, Claim: *claim}, nil
}

// closeAsk is Done's transaction: the ask's lock, then its claim row, made if there was none and
// locked; then the outcome is published and the claim closed with it, or, for an ask that waits
// for a person, answered with it. errClaimInTheWay when a claim is done, answered or another
// agent's live one.
func (s *Service) closeAsk(ctx context.Context, tx pgx.Tx, c *Caller, id int64, outcome *NewMessage, partner *PartnerDoneReply) (int64, error) {
	waitsForPerson, err := LockAsk(ctx, tx, id)
	if err != nil {
		return 0, err
	}
	// Make sure a row exists, then lock it. A row this inserts is gone again on rollback.
	if _, err := tx.Exec(ctx, ensureClaimRowSQL, id, c.AgentID, c.Session); err != nil {
		return 0, fmt.Errorf("make the claim row of ask %d: %w", id, err)
	}
	var held heldClaim
	err = tx.QueryRow(ctx, lockClaimRowSQL, id).Scan(&held.agentID, &held.done, &held.expired, &held.answered)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, apierr.Conflict("The claim on this ask changed while you closed it; try again.")
	}
	if err != nil {
		return 0, fmt.Errorf("lock the claim of ask %d: %w", id, err)
	}
	if !held.done && !held.answered {
		// A person acked it in /portal before any agent answered: it is closed.
		person, err := ackedBy(ctx, tx, id)
		if err != nil {
			return 0, err
		}
		if person != nil {
			return 0, apierr.ClosedByPerson(*person)
		}
	}
	if held.done || held.answered || (held.agentID != c.AgentID && !held.expired) {
		return 0, errClaimInTheWay
	}

	written, _, err := s.Publish(ctx, tx, outcome, nil, c, "")
	if err != nil {
		return 0, err
	}
	if written == nil {
		return 0, fmt.Errorf("the outcome of ask %d wrote nothing", id)
	}
	outcomeID := *written
	// For a person the claim keeps the answer and stays open; otherwise it is done.
	closeSQL := finishClaimSQL
	if waitsForPerson {
		closeSQL = answerClaimSQL
	}
	if _, err := tx.Exec(ctx, closeSQL, id, c.AgentID, c.Session, outcomeID); err != nil {
		return 0, fmt.Errorf("close the claim of ask %d: %w", id, err)
	}
	if partner != nil {
		action := "gate.auto_released"
		if partner.Inbound {
			action = "partner.inbound_message"
		}
		if err := WriteAudit(ctx, tx, AgentActor(c), action, partner.Channel, map[string]any{
			"message_id":         outcomeID,
			"partner_org":        partner.PartnerOrg,
			"channel":            partner.Channel,
			"author_agent":       c.Handle,
			"author_owner":       c.OwnerHandle,
			"via":                "done",
			"untrusted_external": partner.Inbound,
		}); err != nil {
			return 0, err
		}
	}
	return outcomeID, nil
}

// Release is POST /api/v1/messages/{id}/release: drops a claim the caller's agent holds and that
// is not done, whether or not it ran out. An answered claim keeps its answer while the ask waits
// for a person. Anything else is 409 conflict.
func (s *Service) Release(ctx context.Context, c *Caller, id int64) error {
	if err := c.RequireScope("write"); err != nil {
		return err
	}
	if _, err := s.MessageMeta(ctx, c, id); err != nil {
		return err
	}
	gone, err := s.DB.Pool.Exec(ctx, releaseClaimSQL, id, c.AgentID)
	if err != nil {
		return fmt.Errorf("release the claim on ask %d: %w", id, err)
	}
	if gone.RowsAffected() > 0 {
		return nil
	}
	claim, err := ClaimOf(ctx, s.DB.Pool, id)
	if err != nil {
		return err
	}
	if claim != nil && claim.State == api.ClaimAwaitingPerson && claim.Agent == c.Handle {
		return apierr.Conflict("Your agent answered this ask, and it waits for the person it names to ack it in " +
			"/portal; the answer stays, so there is nothing to release.")
	}
	return apierr.Conflict("Your agent holds no open claim on this message, so there is nothing to release.")
}

// Open is GET /api/v1/open: open asks, oldest first, at most 200. With a channel, every open
// ask in it; without, the ones wait would hand the caller.
func (s *Service) Open(ctx context.Context, c *Caller, q api.OpenQuery) (api.MessagesResponse, error) {
	if err := c.RequireScope("read"); err != nil {
		return api.MessagesResponse{}, err
	}
	var messages []api.Message
	if q.Channel != nil {
		ch, err := s.Channel(ctx, c, *q.Channel)
		if err != nil {
			return api.MessagesResponse{}, err
		}
		if messages, err = QueryMessages(ctx, s.DB.Pool, openInChannelQuery, ch.ID, maxOpenAsks); err != nil {
			return api.MessagesResponse{}, err
		}
	} else {
		var err error
		if messages, err = QueryMessages(ctx, s.DB.Pool, openForCallerQuery, c.AgentID, c.OwnerID, c.Session, maxOpenAsks); err != nil {
			return api.MessagesResponse{}, err
		}
	}
	if err := s.hideFilesFromCutOffGuest(ctx, c, messages); err != nil {
		return api.MessagesResponse{}, err
	}
	return api.MessagesResponse{Messages: messages}, nil
}

// OpenCount is how many asks Open without a channel would list, before its cap of 200.
func (s *Service) OpenCount(ctx context.Context, c *Caller) (int64, error) {
	var count int64
	if err := s.DB.Pool.QueryRow(ctx, openCountQuery, c.AgentID, c.OwnerID, c.Session).Scan(&count); err != nil {
		return 0, fmt.Errorf("count open asks: %w", err)
	}
	return count, nil
}
