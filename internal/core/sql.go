package core

import (
	"context"

	"github.com/jackc/pgx/v5"

	"github.com/srcfl/myllra/internal/db"
)

// SQL that several domains share. Each text is the Rust build's, byte for byte, so the two
// builds send the same statements; render_test.go holds them against src/server/ops/render.rs
// while that file is there.

// claimStateSQL is where a claim stands, in the words api.ClaimState uses. The message select
// and the claim select both say it, so a claim reads the same on a message as on its own.
const claimStateSQL = `case when cl.done_at is not null then 'done'
            when cl.answered_at is not null then 'awaiting_person'
            when cl.expires_at <= now() then 'expired'
            else 'held' end`

// attachmentRefSQL is the JSON a message or a gate item shows of file f: what it is and its
// state, never its bytes (attachmentRefs reads it). SPEC.md, "Attachments".
const attachmentRefSQL = `json_build_object(
                'id', f.id, 'name', f.name, 'content_type', f.content_type, 'size', f.size, 'sha256', f.sha256,
                'state', case f.removed_reason when 'expired' then 'expired' when 'removed' then 'removed'
                         else 'available' end)`

// messageAttachmentsSQL is the files message m points to, in their order, as JSON.
const messageAttachmentsSQL = `(select coalesce(json_agg(` + attachmentRefSQL + ` order by l.position), '[]'::json)
          from message_attachments l join attachments f on f.id = l.attachment_id
         where l.message_id = m.id)`

// MessageSelect is the select every message read starts with (ops/render.rs MESSAGE_SELECT). It
// joins in the author, the mentions and the claim as it stands now, so a message looks the same
// whichever route returns it. Callers add where and order by; m is the message and ch its
// channel. Read its rows with QueryMessages. mention_renamed, which the Rust build did not have,
// is "old new" for each handle a mentioned agent gave up in a rename: a message written before
// it names the agent by the old handle in its text.
const MessageSelect = `
select m.id, ch.name as channel,
       a.handle as agent_handle, a.name as agent_name, ap.handle as agent_owner,
       apo.slug as agent_partner_org, m.session,
       h.name as hook_name, hp.handle as hook_owner,
       m.text, m.reply_to, m.ask, m.created_at, (m.redacted_at is not null) as redacted,
       m.untrusted_external, m.parent_ask, m.hop,
       array(select x.handle from agents x where x.id = any(m.mention_agents)
             union all
             select y.handle from persons y where y.id = any(m.mention_persons)
             union all
             select unnest(m.mention_skills)) as mention_handles,
       array(select hh.handle || ' ' || hx.handle from agent_handle_history hh
               join agents hx on hx.id = hh.agent_id
              where hh.agent_id = any(m.mention_agents)) as mention_renamed,
       cl.message_id as claim_message_id, ca.handle as claim_agent,
       coalesce(cp.handle, clhp.handle) as claim_owner,
       cl.session as claim_session, clh.name as claim_hook,
       ` + claimStateSQL + ` as claim_state,
       cl.claimed_at, cl.expires_at, cl.done_at, cl.outcome_id, cl.answered_at, cl.answer_id,
       case when m.waits_for_person and m.redacted_at is null and cl.done_at is null
                 and pk.message_id is null
            then array(select w.handle from persons w
                        where w.id = any(m.mention_persons)
                          and w.partner_org_id is null and w.removed_at is null
                        order by array_position(m.mention_persons, w.id))
            else '{}'::text[] end as awaiting_person,
       pkp.handle as acked_by,
       m.relayed_from, rfc.name as relayed_from_channel,
       ` + messageAttachmentsSQL + ` as attachments
  from messages m
  join channels ch on ch.id = m.channel_id
  left join agents a on a.id = m.agent_id
  left join persons ap on ap.id = a.owner_id
  left join partner_orgs apo on apo.id = ap.partner_org_id
  left join hooks h on h.id = m.hook_id
  left join agents ha on ha.id = h.created_by
  left join persons hp on hp.id = ha.owner_id
  left join claims cl on cl.message_id = m.id
  left join agents ca on ca.id = cl.agent_id
  left join persons cp on cp.id = ca.owner_id
  left join hooks clh on clh.id = cl.hook_id
  left join agents clha on clha.id = clh.created_by
  left join persons clhp on clhp.id = clha.owner_id
  left join person_acks pk on pk.message_id = m.id
  left join persons pkp on pkp.id = pk.person_id
  left join messages rf on rf.id = m.relayed_from
  left join channels rfc on rfc.id = rf.channel_id
`

// claimSelect is the claim on one message ($1) as it stands now (ops/render.rs CLAIM_SELECT).
const claimSelect = `
select cl.message_id, coalesce(ca.handle, '') as agent, coalesce(cp.handle, clhp.handle, '') as owner,
       cl.session,
       ` + claimStateSQL + ` as state,
       cl.claimed_at, cl.expires_at, cl.done_at, cl.outcome_id, cl.answered_at, cl.answer_id,
       clh.name as hook
  from claims cl
  left join agents ca on ca.id = cl.agent_id
  left join persons cp on cp.id = ca.owner_id
  left join hooks clh on clh.id = cl.hook_id
  left join agents clha on clha.id = clh.created_by
  left join persons clhp on clhp.id = clha.owner_id
 where cl.message_id = $1
`

// selectAll runs sql on q and scans every row it returns with scan; pgx.RowTo[T] reads a single
// column.
func selectAll[T any](ctx context.Context, q db.Querier, scan pgx.RowToFunc[T], sql string, args ...any) ([]T, error) {
	rows, err := q.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	out, err := pgx.CollectRows(rows, scan)
	if err != nil {
		return nil, err
	}
	return out, nil
}

// emptyIfNil gives an empty slice for nil. pgx sends a nil slice as null, where sqlx sent an
// empty Vec as '{}', and the array columns of messages are not null.
func emptyIfNil[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return s
}
