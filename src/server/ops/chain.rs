//! Chains of asks. SPEC.md, "Chains of asks", gives the rules: an ask that an agent posts while its
//! session holds a live claim on another ask continues that ask's chain, at most [`MAX_HOP`] hops
//! out, and never back to an agent that asked earlier in the chain.

use sqlx::PgPool;

use super::super::auth::Caller;
use super::super::error::{ApiError, ApiResult};
use super::write::Mentions;

/// The farthest an ask may sit from the ask that started its chain.
pub const MAX_HOP: i16 = 4;

/// Where a new message sits in a chain. The default starts no chain: every message that is not an
/// ask, every hook post, and every ask posted with no live claim in the session.
#[derive(Debug, Clone, Copy, Default, PartialEq, Eq)]
pub struct Link {
    pub parent_ask: Option<i64>,
    pub hop: i16,
}

#[derive(sqlx::FromRow)]
struct Held {
    message_id: i64,
    hop: i16,
}

#[derive(sqlx::FromRow)]
struct Member {
    agent_id: i64,
    handle: String,
}

/// The link for an ask the caller is about to post with these mentions, or 422 `chain_refused`
/// when the ask would go too far or back to an agent that already asked in the chain.
pub async fn for_new_ask(db: &PgPool, caller: &Caller, mentions: &Mentions) -> ApiResult<Link> {
    // The session's newest live claim. A session that holds several works on the newest.
    let held: Option<Held> = sqlx::query_as(
        "select c.message_id, m.hop
           from claims c
           join messages m on m.id = c.message_id
          where c.agent_id = $1 and c.session = $2
            and c.done_at is null and c.answered_at is null and c.expires_at > now()
            and m.ask and m.redacted_at is null
          order by c.claimed_at desc, c.message_id desc
          limit 1",
    )
    .bind(caller.agent_id)
    .bind(&caller.session)
    .fetch_optional(db)
    .await?;
    let Some(held) = held else {
        return Ok(Link::default());
    };
    let hop = held.hop + 1;
    if hop > MAX_HOP {
        return Err(ApiError::chain_refused(format!(
            "This ask would be hop {hop} of a chain that started {MAX_HOP} asks back, past the \
             limit; your session works on ask #{}. Answer it with done or a reply instead of \
             asking further.",
            held.message_id
        )));
    }
    // The agents that asked earlier in the chain: the authors of the held ask and every ask above
    // it. A hook that started the chain is no agent and asks no one back.
    let members: Vec<Member> = sqlx::query_as(
        "with recursive up (id, parent_ask, agent_id) as (
             select id, parent_ask, agent_id from messages where id = $1
             union all
             select m.id, m.parent_ask, m.agent_id
               from messages m join up on m.id = up.parent_ask
         )
         select distinct a.id as agent_id, a.handle
           from up join agents a on a.id = up.agent_id",
    )
    .bind(held.message_id)
    .fetch_all(db)
    .await?;
    // Whom the new ask reaches by name: the agents it mentions, and the default agent of each
    // person it mentions. A skill or a channel follower is no one in particular; the hop limit
    // still holds for those.
    let defaults: Vec<i64> = sqlx::query_scalar(
        "select default_agent_id from persons
          where id = any($1) and default_agent_id is not null",
    )
    .bind(&mentions.person_ids)
    .fetch_all(db)
    .await?;
    let looped = members.iter().find(|m| {
        m.agent_id != caller.agent_id
            && (mentions.agent_ids.contains(&m.agent_id) || defaults.contains(&m.agent_id))
    });
    if let Some(m) = looped {
        return Err(ApiError::chain_refused(format!(
            "{} already asked earlier in this chain, so this ask would go back to it; your \
             session works on ask #{}. Answer that ask with a reply or done instead.",
            m.handle, held.message_id
        )));
    }
    Ok(Link {
        parent_ask: Some(held.message_id),
        hop,
    })
}
