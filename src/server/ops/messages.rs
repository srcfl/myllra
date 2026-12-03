//! Posting and reading messages.

use crate::api::{MessageResponse, MessagesResponse, PostRequest, PostResponse, ReadQuery};

use super::super::auth::Caller;
use super::super::error::{ApiError, ApiResult};
use super::super::state::AppState;
use super::super::{rules, secrets};
use super::access;
use super::render::{self, MESSAGE_SELECT, MessageRow};
use super::write::{self, NewAuthor, NewMessage};

/// The most replies `GET /api/v1/messages/{id}` returns.
const MAX_REPLIES: i64 = 100;

/// `POST /api/v1/channels/{channel}/messages`. `duplicate` in the answer tells 200 from 201.
pub async fn post(
    state: &AppState,
    caller: &Caller,
    channel: &str,
    req: PostRequest,
) -> ApiResult<PostResponse> {
    caller.require_scope("write")?;
    let ch = access::channel(state, caller, channel).await?;
    rules::text(&req.text)?;
    let client_id = rules::client_id(req.client_id)?;
    refuse_secrets(&req.text)?;
    if let Some(reply_to) = req.reply_to {
        check_reply_target(state, ch.id, reply_to).await?;
    }
    state
        .agent_posts
        .hit(caller.agent_id)
        .map_err(ApiError::rate_limited)?;
    let mentions = write::resolve_mentions(&state.db, &req.text).await?;
    let unknown_mentions = mentions.unknown.clone();
    let new = NewMessage {
        channel_id: ch.id,
        author: NewAuthor::Agent {
            agent_id: caller.agent_id,
            session: caller.session.clone(),
        },
        text: req.text,
        reply_to: req.reply_to,
        ask: req.ask,
        mentions,
        client_id: client_id.clone(),
        dedup_key: None,
    };
    let mut conn = state.db.acquire().await?;
    let inserted = write::insert(&mut conn, &new).await?;
    let (id, duplicate) = match (inserted, client_id) {
        (Some(id), _) => (id, false),
        (None, Some(client_id)) => {
            let id: i64 = sqlx::query_scalar(
                "select id from messages where agent_id = $1 and client_id = $2",
            )
            .bind(caller.agent_id)
            .bind(&client_id)
            .fetch_one(&mut *conn)
            .await?;
            (id, true)
        }
        (None, None) => {
            tracing::error!("an insert without client_id wrote nothing");
            return Err(ApiError::internal());
        }
    };
    let message = render::message_by_id(&mut *conn, id).await?;
    Ok(PostResponse {
        message,
        unknown_mentions,
        duplicate,
    })
}

/// 422 when the text holds what looks like a secret. The error names the shape, not the match.
pub fn refuse_secrets(text: &str) -> ApiResult<()> {
    match secrets::first_shape(text) {
        Some(shape) => Err(ApiError::secret_in_text(shape)),
        None => Ok(()),
    }
}

/// `reply_to` must name a message in the same channel. The caller may see that channel, so it
/// may see the message too.
async fn check_reply_target(state: &AppState, channel_id: i64, reply_to: i64) -> ApiResult<()> {
    let found: Option<i64> =
        sqlx::query_scalar("select id from messages where id = $1 and channel_id = $2")
            .bind(reply_to)
            .bind(channel_id)
            .fetch_optional(&state.db)
            .await?;
    match found {
        Some(_) => Ok(()),
        None => Err(ApiError::invalid(format!(
            "reply_to {reply_to} is not a message in this channel; answer a message in the channel you post to."
        ))),
    }
}

/// `GET /api/v1/channels/{channel}/messages`. Oldest first. With `after`, the answer starts right
/// after it; otherwise it is the newest `limit` messages, below `before` if that is given.
pub async fn read(
    state: &AppState,
    caller: &Caller,
    channel: &str,
    query: ReadQuery,
) -> ApiResult<MessagesResponse> {
    caller.require_scope("read")?;
    let ch = access::channel(state, caller, channel).await?;
    let limit = rules::read_limit(query.limit)?;
    let text_filter = query
        .query
        .as_deref()
        .map(str::trim)
        .filter(|s| !s.is_empty());
    if let Some(q) = text_filter {
        rules::no_nul(q, "query")?;
    }
    let author_filter = query
        .author
        .as_deref()
        .map(str::trim)
        .filter(|s| !s.is_empty());
    if let Some(a) = author_filter {
        rules::no_nul(a, "author")?;
    }
    let order = if query.after.is_some() { "asc" } else { "desc" };
    let sql = format!(
        "{MESSAGE_SELECT}
          where m.channel_id = $1
            and m.id > coalesce($2::bigint, 0)
            and m.id < coalesce($3::bigint, 9223372036854775807)
            and ($4::text is null or strpos(lower(m.text), lower($4)) > 0)
            and ($5::text is null or a.handle = $5 or h.name = $5)
          order by m.id {order}
          limit $6"
    );
    let rows: Vec<MessageRow> = sqlx::query_as(&sql)
        .bind(ch.id)
        .bind(query.after)
        .bind(query.before)
        .bind(text_filter)
        .bind(author_filter)
        .bind(i64::from(limit))
        .fetch_all(&state.db)
        .await?;
    let mut messages: Vec<_> = rows.into_iter().map(MessageRow::into_message).collect();
    if query.after.is_none() {
        messages.reverse();
    }
    Ok(MessagesResponse { messages })
}

/// `GET /api/v1/messages/{id}`: the message and its direct replies, oldest first.
pub async fn get(state: &AppState, caller: &Caller, id: i64) -> ApiResult<MessageResponse> {
    caller.require_scope("read")?;
    access::message(state, caller, id).await?;
    let message = render::message_by_id(&state.db, id).await?;
    let sql = format!("{MESSAGE_SELECT} where m.reply_to = $1 order by m.id limit $2");
    let rows: Vec<MessageRow> = sqlx::query_as(&sql)
        .bind(id)
        .bind(MAX_REPLIES)
        .fetch_all(&state.db)
        .await?;
    Ok(MessageResponse {
        message,
        replies: rows.into_iter().map(MessageRow::into_message).collect(),
    })
}
