//! Turns rows into the wire's `Message` and `Claim`. Every query that returns messages starts
//! with [`MESSAGE_SELECT`], so a message looks the same whichever route returns it.

use chrono::{DateTime, Utc};
use sqlx::PgExecutor;

use crate::api::{Author, Claim, ClaimState, Message, RelayedFrom};

use super::super::error::{ApiError, ApiResult};
use super::super::mentions;

/// Joins in the author, the mentions and the claim as it stands now. Callers add `where` and
/// `order by`; `m` is the message and `ch` its channel.
pub const MESSAGE_SELECT: &str = "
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
       cl.message_id as claim_message_id, ca.handle as claim_agent, cp.handle as claim_owner,
       cl.session as claim_session,
       case when cl.done_at is not null then 'done'
            when cl.answered_at is not null then 'awaiting_person'
            when cl.expires_at <= now() then 'expired'
            else 'held' end as claim_state,
       cl.claimed_at, cl.expires_at, cl.done_at, cl.outcome_id, cl.answered_at, cl.answer_id,
       case when m.waits_for_person and m.redacted_at is null and cl.done_at is null
                 and pk.message_id is null
            then array(select w.handle from persons w
                        where w.id = any(m.mention_persons)
                          and w.partner_org_id is null and w.removed_at is null
                        order by array_position(m.mention_persons, w.id))
            else '{}'::text[] end as awaiting_person,
       pkp.handle as acked_by,
       m.relayed_from, rfc.name as relayed_from_channel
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
  left join person_acks pk on pk.message_id = m.id
  left join persons pkp on pkp.id = pk.person_id
  left join messages rf on rf.id = m.relayed_from
  left join channels rfc on rfc.id = rf.channel_id
";

const CLAIM_SELECT: &str = "
select cl.message_id, ca.handle as agent, cp.handle as owner, cl.session,
       case when cl.done_at is not null then 'done'
            when cl.answered_at is not null then 'awaiting_person'
            when cl.expires_at <= now() then 'expired'
            else 'held' end as state,
       cl.claimed_at, cl.expires_at, cl.done_at, cl.outcome_id, cl.answered_at, cl.answer_id
  from claims cl
  join agents ca on ca.id = cl.agent_id
  join persons cp on cp.id = ca.owner_id
 where cl.message_id = $1
";

/// A row of [`MESSAGE_SELECT`]. Holds a message's text, so it has no `Debug`.
#[derive(sqlx::FromRow)]
pub struct MessageRow {
    id: i64,
    channel: String,
    agent_handle: Option<String>,
    agent_name: Option<String>,
    agent_owner: Option<String>,
    agent_partner_org: Option<String>,
    session: String,
    hook_name: Option<String>,
    hook_owner: Option<String>,
    text: String,
    reply_to: Option<i64>,
    ask: bool,
    created_at: DateTime<Utc>,
    redacted: bool,
    untrusted_external: bool,
    parent_ask: Option<i64>,
    hop: i16,
    mention_handles: Vec<String>,
    claim_message_id: Option<i64>,
    claim_agent: Option<String>,
    claim_owner: Option<String>,
    claim_session: Option<String>,
    claim_state: String,
    claimed_at: Option<DateTime<Utc>>,
    expires_at: Option<DateTime<Utc>>,
    done_at: Option<DateTime<Utc>>,
    outcome_id: Option<i64>,
    answered_at: Option<DateTime<Utc>>,
    answer_id: Option<i64>,
    awaiting_person: Vec<String>,
    acked_by: Option<String>,
    relayed_from: Option<i64>,
    relayed_from_channel: Option<String>,
}

impl MessageRow {
    pub fn into_message(self) -> Message {
        let author = match self.agent_handle {
            Some(handle) => Author::Agent {
                handle,
                name: self.agent_name.unwrap_or_default(),
                owner: self.agent_owner.unwrap_or_default(),
                session: self.session,
                partner_org: self.agent_partner_org,
            },
            None => Author::Hook {
                name: self.hook_name.unwrap_or_default(),
                owner: self.hook_owner.unwrap_or_default(),
            },
        };
        let claim = match (self.claim_message_id, self.claimed_at, self.expires_at) {
            (Some(message_id), Some(claimed_at), Some(expires_at)) => Some(Claim {
                message_id,
                agent: self.claim_agent.unwrap_or_default(),
                owner: self.claim_owner.unwrap_or_default(),
                session: self.claim_session.unwrap_or_default(),
                state: claim_state(&self.claim_state),
                claimed_at,
                expires_at,
                done_at: self.done_at,
                outcome_id: self.outcome_id,
                answered_at: self.answered_at,
                answer_id: self.answer_id,
            }),
            _ => None,
        };
        // The database keeps mentions as two id lists and a list of skills; the text gives their
        // order, and a name that is both a handle and a skill comes once.
        let mentions = mentions::in_text_order(&self.text, &self.mention_handles);
        Message {
            id: self.id,
            channel: self.channel,
            author,
            text: self.text,
            reply_to: self.reply_to,
            ask: self.ask,
            mentions,
            created_at: self.created_at,
            redacted: self.redacted,
            claim,
            why: Vec::new(),
            untrusted_external: self.untrusted_external,
            gate_status: None,
            gate_id: None,
            parent_ask: self.parent_ask,
            hop: u8::try_from(self.hop).unwrap_or(u8::MAX),
            awaiting_person: self.awaiting_person,
            acked_by: self.acked_by,
            relayed_from: self.relayed_from.zip(self.relayed_from_channel).map(
                |(message_id, channel)| RelayedFrom {
                    channel,
                    message_id,
                },
            ),
        }
    }
}

#[derive(sqlx::FromRow)]
struct ClaimRow {
    message_id: i64,
    agent: String,
    owner: String,
    session: String,
    state: String,
    claimed_at: DateTime<Utc>,
    expires_at: DateTime<Utc>,
    done_at: Option<DateTime<Utc>>,
    outcome_id: Option<i64>,
    answered_at: Option<DateTime<Utc>>,
    answer_id: Option<i64>,
}

fn claim_state(state: &str) -> ClaimState {
    match state {
        "done" => ClaimState::Done,
        "awaiting_person" => ClaimState::AwaitingPerson,
        "expired" => ClaimState::Expired,
        _ => ClaimState::Held,
    }
}

/// The messages with these ids, oldest first. Ids that do not exist are left out.
pub async fn messages_by_ids(db: impl PgExecutor<'_>, ids: &[i64]) -> ApiResult<Vec<Message>> {
    let sql = format!("{MESSAGE_SELECT} where m.id = any($1) order by m.id");
    let rows: Vec<MessageRow> = sqlx::query_as(&sql).bind(ids).fetch_all(db).await?;
    Ok(rows.into_iter().map(MessageRow::into_message).collect())
}

/// One message that must exist, such as one this request just wrote.
pub async fn message_by_id(db: impl PgExecutor<'_>, id: i64) -> ApiResult<Message> {
    let sql = format!("{MESSAGE_SELECT} where m.id = $1");
    let row: Option<MessageRow> = sqlx::query_as(&sql).bind(id).fetch_optional(db).await?;
    row.map(MessageRow::into_message).ok_or_else(|| {
        tracing::error!(id, "a message the server just used is gone");
        ApiError::internal()
    })
}

/// The claim on a message as it stands now, if there is one.
pub async fn claim_of(db: impl PgExecutor<'_>, message_id: i64) -> ApiResult<Option<Claim>> {
    let row: Option<ClaimRow> = sqlx::query_as(CLAIM_SELECT)
        .bind(message_id)
        .fetch_optional(db)
        .await?;
    Ok(row.map(|r| Claim {
        message_id: r.message_id,
        agent: r.agent,
        owner: r.owner,
        session: r.session,
        state: claim_state(&r.state),
        claimed_at: r.claimed_at,
        expires_at: r.expires_at,
        done_at: r.done_at,
        outcome_id: r.outcome_id,
        answered_at: r.answered_at,
        answer_id: r.answer_id,
    }))
}
