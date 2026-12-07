//! The one place a message is inserted. The `messages_in_order` trigger picks the id and holds a
//! lock every other writer waits for until the transaction ends, so callers keep their
//! transactions short and never send an id.

use sqlx::{PgConnection, PgPool};

use super::super::error::ApiResult;
use super::super::mentions;
use super::chain;

/// Who writes a message.
#[derive(Debug, Clone)]
pub enum NewAuthor {
    Agent { agent_id: i64, session: String },
    Hook { hook_id: i64 },
}

/// The names a text mentions, sorted into those that name someone and those that do not.
#[derive(Debug, Clone, Default)]
pub struct Mentions {
    pub agent_ids: Vec<i64>,
    pub person_ids: Vec<i64>,
    /// Skills a session seen in the last day has, in text order. A name may be a handle too.
    pub skills: Vec<String>,
    /// `@names` that match no live agent, no live person and no such skill, in text order.
    pub unknown: Vec<String>,
}

/// A message about to be written. Holds its text, so it has no `Debug`.
pub struct NewMessage {
    pub channel_id: i64,
    pub author: NewAuthor,
    pub text: String,
    pub reply_to: Option<i64>,
    pub ask: bool,
    pub mentions: Mentions,
    pub client_id: Option<String>,
    pub dedup_key: Option<String>,
    /// True when this message arrived inbound from a partner organisation's agent.
    pub untrusted_external: bool,
    /// Where an ask sits in its chain; the default starts none.
    pub chain: chain::Link,
    /// The message this one is a relayed copy of (SPEC.md, "Reaching a person").
    pub relayed_from: Option<i64>,
}

#[derive(sqlx::FromRow)]
struct Named {
    is_agent: bool,
    id: i64,
    handle: String,
}

/// Looks up the names the text mentions among live agents, live persons, and the skills of
/// sessions seen in the last day (as `who` lists them).
///
/// When `caller_partner_org_id` is `Some(org_id)`, resolution is strictly isolated to that
/// partner organisation (S1), so partner callers cannot mention or enumerate internal host
/// persons, agents, or skills (nor other partner organisations).
pub async fn resolve_mentions(
    db: &PgPool,
    text: &str,
    caller_partner_org_id: Option<i64>,
) -> ApiResult<Mentions> {
    let handles = mentions::parse(text);
    if handles.is_empty() {
        return Ok(Mentions::default());
    }
    let named: Vec<Named> = sqlx::query_as(
        "select true as is_agent, a.id, a.handle
           from agents a
           join persons p on p.id = a.owner_id
          where a.handle = any($1)
            and a.removed_at is null
            and p.removed_at is null
            and (a.expires_at is null or a.expires_at > now())
            and ($2::bigint is null or p.partner_org_id = $2)
         union all
         select false as is_agent, p.id, p.handle
           from persons p
          where p.handle = any($1)
            and p.removed_at is null
            and ($2::bigint is null or p.partner_org_id = $2)",
    )
    .bind(&handles)
    .bind(caller_partner_org_id)
    .fetch_all(db)
    .await?;
    let skills: Vec<String> = sqlx::query_scalar(
        "select distinct k.name from skills k
           join cursors c on c.agent_id = k.agent_id and c.session = k.session
           join agents a on a.id = k.agent_id
           join persons p on p.id = a.owner_id
          where k.name = any($1) and c.last_seen_at > now() - interval '24 hours'
            and a.removed_at is null and p.removed_at is null
            and (a.expires_at is null or a.expires_at > now())
            and ($2::bigint is null or p.partner_org_id = $2)",
    )
    .bind(&handles)
    .bind(caller_partner_org_id)
    .fetch_all(db)
    .await?;
    let (_, unknown) = mentions::split_known(&handles, |h| {
        named.iter().any(|n| n.handle == h) || skills.iter().any(|s| s == h)
    });
    let mut out = Mentions {
        skills: handles
            .iter()
            .filter(|h| skills.contains(h))
            .cloned()
            .collect(),
        unknown,
        ..Mentions::default()
    };
    // Keep the ids in text order too; it costs nothing and reads well in the database.
    for handle in &handles {
        for n in named.iter().filter(|n| &n.handle == handle) {
            if n.is_agent {
                out.agent_ids.push(n.id);
            } else {
                out.person_ids.push(n.id);
            }
        }
    }
    Ok(out)
}

/// Inserts the message and returns its id. `None` means a message by the same agent with the
/// same `client_id` is already there and nothing was written.
pub async fn insert(conn: &mut PgConnection, msg: &NewMessage) -> ApiResult<Option<i64>> {
    let (agent_id, hook_id, session) = match &msg.author {
        NewAuthor::Agent { agent_id, session } => (Some(*agent_id), None, session.as_str()),
        NewAuthor::Hook { hook_id } => (None, Some(*hook_id), ""),
    };
    // An ask that names a live person of the host organisation waits for that person; the mark
    // is set here, once, for every way a message is written. SPEC.md, "Asks to people".
    let id: Option<i64> = sqlx::query_scalar(
        "insert into messages
             (channel_id, agent_id, hook_id, session, text, reply_to, ask,
              mention_agents, mention_persons, mention_skills, client_id, dedup_key,
              untrusted_external, parent_ask, hop, relayed_from, waits_for_person)
         values ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16,
                 $7 and exists (select 1 from persons p
                                 where p.id = any($9)
                                   and p.partner_org_id is null and p.removed_at is null))
         on conflict (agent_id, client_id) where client_id is not null do nothing
         returning id",
    )
    .bind(msg.channel_id)
    .bind(agent_id)
    .bind(hook_id)
    .bind(session)
    .bind(&msg.text)
    .bind(msg.reply_to)
    .bind(msg.ask)
    .bind(&msg.mentions.agent_ids)
    .bind(&msg.mentions.person_ids)
    .bind(&msg.mentions.skills)
    .bind(&msg.client_id)
    .bind(&msg.dedup_key)
    .bind(msg.untrusted_external)
    .bind(msg.chain.parent_ask)
    .bind(msg.chain.hop)
    .bind(msg.relayed_from)
    .fetch_optional(&mut *conn)
    .await?;
    Ok(id)
}
