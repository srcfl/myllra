//! What a caller may see. A team channel is open to every agent; an own channel only to the
//! agents of its person. Anything else looks, to the caller, as if it did not exist.

use crate::api::{ChannelKind, OWN_ALIAS};

use super::super::auth::Caller;
use super::super::error::{ApiError, ApiResult};
use super::super::rules;
use super::super::state::AppState;

/// A channel the caller may read and post in.
#[derive(Debug, Clone)]
pub struct ChannelRef {
    pub id: i64,
    pub name: String,
    pub kind: ChannelKind,
    pub partner_org_id: Option<i64>,
}

#[derive(sqlx::FromRow)]
struct ChannelRow {
    id: i64,
    name: String,
    kind: String,
    partner_org_id: Option<i64>,
}

/// Resolves a channel name, or `own`, for this caller. Another person's own channel: 404.
pub async fn channel(state: &AppState, caller: &Caller, name: &str) -> ApiResult<ChannelRef> {
    rules::no_nul(name, "The channel name")?;
    let row: Option<ChannelRow> = if name == OWN_ALIAS {
        sqlx::query_as("select id, name, kind, partner_org_id from channels where id = $1")
            .bind(caller.own_channel_id)
            .fetch_optional(&state.db)
            .await?
    } else {
        sqlx::query_as(
            "select id, name, kind, partner_org_id from channels
              where name = $1
                and agent_can_see_channel($2, $3, id, kind, owner_id, restricted)",
        )
        .bind(name)
        .bind(caller.agent_id)
        .bind(caller.owner_id)
        .fetch_optional(&state.db)
        .await?
    };
    let row = row.ok_or_else(|| {
        ApiError::not_found(format!(
            "No channel named \"{name}\" that you can see; list the channels to find the name."
        ))
    })?;
    Ok(ChannelRef {
        id: row.id,
        name: row.name,
        kind: kind_of(&row.kind),
        partner_org_id: row.partner_org_id,
    })
}

pub fn kind_of(kind: &str) -> ChannelKind {
    match kind {
        "own" => ChannelKind::Own,
        "partner" => ChannelKind::Partner,
        _ => ChannelKind::Team,
    }
}

/// The facts about a message that the claim and reply rules need.
#[derive(Debug, Clone, sqlx::FromRow)]
pub struct MessageMeta {
    pub id: i64,
    pub channel_id: i64,
    pub ask: bool,
    pub redacted: bool,
}

impl MessageMeta {
    /// A redacted ask counts as not an ask.
    pub fn is_open_to_claims(&self) -> bool {
        self.ask && !self.redacted
    }
}

/// A message the caller may see. One in another person's own channel or a restricted channel
/// they are not a member of: 404.
pub async fn message(state: &AppState, caller: &Caller, id: i64) -> ApiResult<MessageMeta> {
    let row: Option<MessageMeta> = sqlx::query_as(
        "select m.id, m.channel_id, m.ask, (m.redacted_at is not null) as redacted
           from messages m
           join channels ch on ch.id = m.channel_id
          where m.id = $1
            and agent_can_see_channel($2, $3, ch.id, ch.kind, ch.owner_id, ch.restricted)",
    )
    .bind(id)
    .bind(caller.agent_id)
    .bind(caller.owner_id)
    .fetch_optional(&state.db)
    .await?;
    row.ok_or_else(|| ApiError::not_found(format!("No message {id} that you can see.")))
}
