//! Hooks: secret addresses that post into one channel, for scripts and monitors.

use chrono::{DateTime, Utc};

use crate::api::{
    ChannelKind, CreateHookRequest, HookInfo, HookResponse, HooksResponse, IncomingResponse,
};

use super::super::auth::Caller;
use super::super::error::{ApiError, ApiResult, is_unique_violation};
use super::super::state::AppState;
use super::super::{incoming, rules, tokens};
use super::access;
use super::chain;
use super::person_asks;
use super::write::{self, NewAuthor, NewMessage};

/// The lock the `messages_in_order` trigger takes. A hook post with a `key` takes it first, so
/// its check for an open ask and its insert see the same world.
const MESSAGES_LOCK: i64 = 7_586_001;

/// `POST /api/v1/channels/{channel}/hooks`. The answer holds the address, this one time.
pub async fn create(
    state: &AppState,
    caller: &Caller,
    channel: &str,
    req: CreateHookRequest,
) -> ApiResult<HookResponse> {
    caller.require_scope("hooks")?;
    let ch = access::channel(state, caller, channel).await?;
    if ch.kind == ChannelKind::Partner {
        return Err(ApiError::forbidden(
            "Incoming hooks cannot be created on partner channels; partner messages must use authenticated partner agents and the outbound gate.",
        ));
    }
    rules::handle(&req.name, "hook name")?;
    state
        .hook_creates
        .hit(caller.agent_id)
        .map_err(ApiError::rate_limited)?;
    let ask = req.ask.unwrap_or(true);
    let token = tokens::new_hook_token().map_err(|err| {
        tracing::error!(error = %err, "the OS random source failed");
        ApiError::internal()
    })?;
    let inserted: Result<(i64, DateTime<Utc>), sqlx::Error> = sqlx::query_as(
        "insert into hooks (channel_id, name, token_hash, ask, created_by)
         values ($1, $2, $3, $4, $5)
         returning id, created_at",
    )
    .bind(ch.id)
    .bind(&req.name)
    .bind(token.hash.as_slice())
    .bind(ask)
    .bind(caller.agent_id)
    .fetch_one(&state.db)
    .await;
    let (id, created_at) = match inserted {
        Ok(row) => row,
        Err(err) if is_unique_violation(&err) => {
            return Err(ApiError::conflict(format!(
                "A live hook named \"{}\" is in this channel; pick another name or revoke that one.",
                req.name
            )));
        }
        Err(err) => return Err(err.into()),
    };
    Ok(HookResponse {
        hook: HookInfo {
            id,
            channel: ch.name,
            name: req.name,
            ask,
            created_by: caller.handle.clone(),
            created_at,
            last_used_at: None,
            url: Some(format!("{}/in/{}", state.public_url, token.value)),
        },
    })
}

#[derive(sqlx::FromRow)]
struct HookRow {
    id: i64,
    name: String,
    ask: bool,
    created_by: String,
    created_at: DateTime<Utc>,
    last_used_at: Option<DateTime<Utc>>,
}

/// `GET /api/v1/channels/{channel}/hooks`: the live hooks, without their addresses.
pub async fn list(state: &AppState, caller: &Caller, channel: &str) -> ApiResult<HooksResponse> {
    caller.require_scope("read")?;
    let ch = access::channel(state, caller, channel).await?;
    let rows: Vec<HookRow> = sqlx::query_as(
        "select h.id, h.name, h.ask, a.handle as created_by, h.created_at, h.last_used_at
           from hooks h join agents a on a.id = h.created_by
          where h.channel_id = $1 and h.revoked_at is null
          order by h.id",
    )
    .bind(ch.id)
    .fetch_all(&state.db)
    .await?;
    let hooks = rows
        .into_iter()
        .map(|r| HookInfo {
            id: r.id,
            channel: ch.name.clone(),
            name: r.name,
            ask: r.ask,
            created_by: r.created_by,
            created_at: r.created_at,
            last_used_at: r.last_used_at,
            url: None,
        })
        .collect();
    Ok(HooksResponse { hooks })
}

#[derive(sqlx::FromRow)]
struct RevokeRow {
    visible: bool,
    revoked: bool,
    same_owner: bool,
}

/// `DELETE /api/v1/hooks/{id}`: an agent of the same person as the hook's maker may revoke it.
pub async fn revoke(state: &AppState, caller: &Caller, id: i64) -> ApiResult<()> {
    caller.require_scope("hooks")?;
    let row: Option<RevokeRow> = sqlx::query_as(
        "select agent_can_see_channel($3, $2, c.id, c.kind, c.owner_id, c.restricted) as visible,
                (h.revoked_at is not null) as revoked,
                (a.owner_id = $2) as same_owner
           from hooks h
           join channels c on c.id = h.channel_id
           join agents a on a.id = h.created_by
          where h.id = $1",
    )
    .bind(id)
    .bind(caller.owner_id)
    .bind(caller.agent_id)
    .fetch_optional(&state.db)
    .await?;
    match row {
        Some(r) if r.visible && !r.revoked => {
            if !r.same_owner {
                return Err(ApiError::forbidden(
                    "Only an agent of the person whose agent made this hook may revoke it.",
                ));
            }
        }
        _ => {
            return Err(ApiError::not_found(format!(
                "No live hook {id} that you can see."
            )));
        }
    }
    sqlx::query("update hooks set revoked_at = now() where id = $1 and revoked_at is null")
        .bind(id)
        .execute(&state.db)
        .await?;
    Ok(())
}

#[derive(sqlx::FromRow)]
struct LiveHook {
    id: i64,
    channel_id: i64,
    ask: bool,
}

/// `POST /in/{token}`: one message from the hook. `query_key` is the `key` query parameter.
/// `duplicate` in the answer tells 200 from 201.
pub async fn post(
    state: &AppState,
    token: &str,
    query_key: Option<String>,
    body: &[u8],
) -> ApiResult<IncomingResponse> {
    let hook: Option<LiveHook> = sqlx::query_as(
        "select id, channel_id, ask from hooks where token_hash = $1 and revoked_at is null",
    )
    .bind(tokens::hash(token).as_slice())
    .fetch_optional(&state.db)
    .await?;
    let hook = hook.ok_or_else(|| {
        ApiError::not_found("No live hook has this address; ask its owner for the current one.")
    })?;
    state
        .hook_posts
        .hit(hook.id)
        .map_err(ApiError::rate_limited)?;
    let parsed = incoming::parse(body, query_key)?;
    let mentions = write::resolve_mentions(&state.db, &parsed.text, None).await?;

    let mut tx = state.db.begin().await?;
    if let Some(key) = &parsed.key {
        sqlx::query("select pg_advisory_xact_lock($1)")
            .bind(MESSAGES_LOCK)
            .execute(&mut *tx)
            .await?;
        let open: Option<i64> = sqlx::query_scalar(
            "select m.id from messages m
              where m.hook_id = $1 and m.dedup_key = $2 and m.ask and m.redacted_at is null
                and not exists (select 1 from claims c
                                 where c.message_id = m.id and c.done_at is not null)
                and not exists (select 1 from person_acks pk where pk.message_id = m.id)
              order by m.id desc limit 1",
        )
        .bind(hook.id)
        .bind(key)
        .fetch_optional(&mut *tx)
        .await?;
        if let Some(id) = open {
            tx.rollback().await?;
            stamp_used(state, hook.id).await;
            return Ok(IncomingResponse {
                id,
                duplicate: true,
            });
        }
    }
    let new = NewMessage {
        channel_id: hook.channel_id,
        author: NewAuthor::Hook { hook_id: hook.id },
        text: parsed.text,
        reply_to: None,
        ask: hook.ask,
        mentions,
        client_id: None,
        dedup_key: parsed.key,
        untrusted_external: false,
        chain: chain::Link::default(),
        relayed_from: None,
    };
    let id = write::insert(&mut tx, &new).await?.ok_or_else(|| {
        tracing::error!("a hook insert wrote nothing");
        ApiError::internal()
    })?;
    tx.commit().await?;
    stamp_used(state, hook.id).await;
    // An ask that waits for a person tells them so, as a post by an agent does.
    if new.ask && !new.mentions.person_ids.is_empty() {
        person_asks::notify_new(state, id).await;
    }
    Ok(IncomingResponse {
        id,
        duplicate: false,
    })
}

/// Outside the insert's transaction, which must stay short. A failure only goes to the log.
async fn stamp_used(state: &AppState, hook_id: i64) {
    if let Err(err) = sqlx::query("update hooks set last_used_at = now() where id = $1")
        .bind(hook_id)
        .execute(&state.db)
        .await
    {
        tracing::warn!(error = %err, "could not stamp the hook as used");
    }
}
