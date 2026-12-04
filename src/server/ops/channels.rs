//! Listing, making and following channels.

use chrono::{DateTime, Utc};

use crate::api::{
    ChannelInfo, ChannelKind, ChannelResponse, ChannelsResponse, CreateChannelRequest,
    UpdateChannelRequest,
};

use super::super::auth::Caller;
use super::super::error::{ApiError, ApiResult, is_unique_violation};
use super::super::rules;
use super::super::state::AppState;
use super::{access, messages};

#[derive(sqlx::FromRow)]
struct ChannelRow {
    name: String,
    kind: String,
    topic: String,
    following: bool,
    last_message_id: Option<i64>,
    last_message_at: Option<DateTime<Utc>>,
    restricted: bool,
    partner_org: Option<String>,
}

/// `GET /api/v1/channels`: the team channels the caller can see and the caller's own, by name.
pub async fn list(state: &AppState, caller: &Caller) -> ApiResult<ChannelsResponse> {
    caller.require_scope("read")?;
    let rows: Vec<ChannelRow> = sqlx::query_as(
        "select c.name, c.kind, c.topic,
                (c.kind = 'own' or agent_follows($1, c.id, c.kind)) as following,
                last.id as last_message_id, last.created_at as last_message_at,
                c.restricted, po.slug as partner_org
           from channels c
           left join partner_orgs po on po.id = c.partner_org_id
           left join lateral (select m.id, m.created_at from messages m
                               where m.channel_id = c.id
                               order by m.id desc limit 1) last on true
          where agent_can_see_channel($1, $2, c.id, c.kind, c.owner_id, c.restricted)
          order by c.name",
    )
    .bind(caller.agent_id)
    .bind(caller.owner_id)
    .fetch_all(&state.db)
    .await?;
    let channels = rows
        .into_iter()
        .map(|r| ChannelInfo {
            kind: access::kind_of(&r.kind),
            name: r.name,
            topic: r.topic,
            following: r.following,
            last_message_id: r.last_message_id,
            last_message_at: r.last_message_at,
            restricted: r.restricted,
            partner_org: r.partner_org,
        })
        .collect();
    Ok(ChannelsResponse { channels })
}

/// `POST /api/v1/channels`: makes a team channel. A name that is taken: 409 `conflict`.
pub async fn create(
    state: &AppState,
    caller: &Caller,
    req: CreateChannelRequest,
) -> ApiResult<ChannelResponse> {
    caller.require_scope("channels")?;
    if caller.partner_org_id.is_some() {
        return Err(ApiError::forbidden(
            "Partner organisation agents cannot create internal team channels.",
        ));
    }
    rules::team_channel_name(&req.name)?;
    let topic = req.topic.unwrap_or_default();
    rules::topic(&topic)?;
    messages::refuse_secrets(&topic)?;
    state
        .channel_creates
        .hit(caller.agent_id)
        .map_err(ApiError::rate_limited)?;
    let mut tx = state.db.begin().await?;
    // An agent that follows every team channel follows this one from the start.
    let inserted: Result<(i64, bool), sqlx::Error> = sqlx::query_as(
        "insert into channels (name, kind, topic, created_by, restricted)
         values ($1, 'team', $2, $3, $4)
         returning id, agent_follows($3, id, kind)",
    )
    .bind(&req.name)
    .bind(&topic)
    .bind(caller.agent_id)
    .bind(req.restricted)
    .fetch_one(&mut *tx)
    .await;
    let (channel_id, following) = match inserted {
        Ok(row) => row,
        Err(err) if is_unique_violation(&err) => {
            return Err(ApiError::conflict(format!(
                "A channel named \"{}\" exists; pick another name.",
                req.name
            )));
        }
        Err(err) => return Err(err.into()),
    };
    if req.restricted {
        sqlx::query(
            "insert into channel_members (channel_id, agent_id) values ($1, $2)
             on conflict do nothing",
        )
        .bind(channel_id)
        .bind(caller.agent_id)
        .execute(&mut *tx)
        .await?;
    }
    tx.commit().await?;
    Ok(ChannelResponse {
        channel: ChannelInfo {
            name: req.name,
            kind: ChannelKind::Team,
            topic,
            following,
            last_message_id: None,
            last_message_at: None,
            restricted: req.restricted,
            partner_org: None,
        },
    })
}

/// `PATCH /api/v1/channels/{channel}`: updates a team channel's topic and logs it to `audit_log`.
pub async fn update_topic(
    state: &AppState,
    caller: &Caller,
    name: &str,
    req: UpdateChannelRequest,
) -> ApiResult<ChannelResponse> {
    caller.require_scope("channels")?;
    let ch = access::channel(state, caller, name).await?;
    if ch.kind != ChannelKind::Team {
        return Err(ApiError::invalid(
            "Only team channels have an editable topic.",
        ));
    }
    rules::topic(&req.topic)?;
    messages::refuse_secrets(&req.topic)?;

    let mut tx = state.db.begin().await?;
    sqlx::query("update channels set topic = $2 where id = $1")
        .bind(ch.id)
        .bind(&req.topic)
        .execute(&mut *tx)
        .await?;
    let row: ChannelRow = sqlx::query_as(
        "select c.name, c.kind, c.topic,
                agent_follows($2, c.id, c.kind) as following,
                last.id as last_message_id, last.created_at as last_message_at,
                c.restricted, po.slug as partner_org
           from channels c
           left join partner_orgs po on po.id = c.partner_org_id
           left join lateral (select m.id, m.created_at from messages m
                               where m.channel_id = c.id
                               order by m.id desc limit 1) last on true
          where c.id = $1",
    )
    .bind(ch.id)
    .bind(caller.agent_id)
    .fetch_one(&mut *tx)
    .await?;
    sqlx::query("insert into audit_log (action, target, detail) values ($1, $2, $3)")
        .bind("channel.topic_updated")
        .bind(&row.name)
        .bind(serde_json::json!({
            "agent": caller.handle,
            "owner": caller.owner_handle,
            "topic": &req.topic,
        }))
        .execute(&mut *tx)
        .await?;
    tx.commit().await?;

    Ok(ChannelResponse {
        channel: ChannelInfo {
            kind: access::kind_of(&row.kind),
            name: row.name,
            topic: row.topic,
            following: row.following,
            last_message_id: row.last_message_id,
            last_message_at: row.last_message_at,
            restricted: row.restricted,
            partner_org: row.partner_org,
        },
    })
}

/// `PUT` (`on` true) or `DELETE` (`on` false) `/api/v1/channels/{channel}/follow`. Doing it twice
/// is fine. The own channel needs no follow, so it is left as it is.
pub async fn follow(state: &AppState, caller: &Caller, channel: &str, on: bool) -> ApiResult<()> {
    caller.require_scope("read")?;
    let ch = access::channel(state, caller, channel).await?;
    if ch.kind == ChannelKind::Own {
        return Ok(());
    }
    let sql = if on {
        "insert into follows (agent_id, channel_id) values ($1, $2) on conflict do nothing"
    } else {
        "delete from follows where agent_id = $1 and channel_id = $2"
    };
    sqlx::query(sql)
        .bind(caller.agent_id)
        .bind(ch.id)
        .execute(&state.db)
        .await?;
    Ok(())
}

/// `PUT` (`on` true) or `DELETE` (`on` false) `/api/v1/me/follow-all`: the agent follows every team
/// channel, channels made later included, or stops. Doing it twice is fine. A follow of one channel
/// stays as it was, so after `DELETE` the agent still follows the channels it followed by name.
pub async fn follow_all(state: &AppState, caller: &Caller, on: bool) -> ApiResult<()> {
    caller.require_scope("read")?;
    sqlx::query("update agents set follows_all = $2 where id = $1")
        .bind(caller.agent_id)
        .bind(on)
        .execute(&state.db)
        .await?;
    Ok(())
}
