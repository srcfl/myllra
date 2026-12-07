//! Posting and reading messages.

use crate::api::{
    ChannelKind, MessageResponse, MessagesResponse, PostRequest, PostResponse, ReadQuery,
    RouteStatus,
};

use super::super::auth::Caller;
use super::super::error::{ApiError, ApiResult};
use super::super::mentions;
use super::super::state::AppState;
use super::super::{rules, secrets};
use super::access;
use super::chain;
use super::partners;
use super::render::{self, MESSAGE_SELECT, MessageRow};
use super::write::{self, NewAuthor, NewMessage};
use super::{people, person_asks, reach, routing};

/// The most replies `GET /api/v1/messages/{id}` returns.
const MAX_REPLIES: i64 = 100;

/// `POST /api/v1/channels/{channel}/messages`. `duplicate` in the answer tells 200 from 201,
/// and `gate.status == Pending` tells 202 (outbound partner message held in approval queue).
pub async fn post(
    state: &AppState,
    caller: &Caller,
    channel: &str,
    req: PostRequest,
) -> ApiResult<PostResponse> {
    caller.require_scope("write")?;
    let ch = access::channel(state, caller, channel).await?;
    if ch.kind == ChannelKind::Partner {
        let (resp, _pending) = partners::post_message(state, caller, &ch, req).await?;
        return Ok(resp);
    }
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

    let mut routing_outcome = None;
    let mut routed_agent_id = None;
    let mut routed_person_id = None;
    let final_text = if let Some(raw_to) = req.to_person.as_deref() {
        let intent = req
            .intent
            .as_deref()
            .map(str::trim)
            .filter(|s| !s.is_empty())
            .unwrap_or(&req.text);
        let resolved = routing::resolve_and_record(state, Some(caller), raw_to, intent).await?;
        if resolved.response.outcome == RouteStatus::Unroutable {
            let suggestion = resolved
                .response
                .suggestion
                .as_deref()
                .map(|s| format!(" {s}"))
                .unwrap_or_default();
            return Err(ApiError::not_found(format!(
                "{}{suggestion}",
                resolved.response.reason
            )));
        }
        let target_id = resolved.target_agent_id.ok_or_else(ApiError::internal)?;
        let target_handle = resolved
            .response
            .target_agent
            .as_deref()
            .ok_or_else(ApiError::internal)?;
        let already_mentioned = mentions::parse(&req.text)
            .iter()
            .any(|h| h == target_handle);
        let assembled = if already_mentioned {
            req.text
        } else {
            match resolved.response.outcome {
                RouteStatus::Matched => format!("@{target_handle} {}", req.text),
                RouteStatus::FallbackDefault | RouteStatus::AmbiguousFallback => {
                    let person_label = resolved
                        .response
                        .person
                        .as_deref()
                        .unwrap_or_else(|| raw_to.trim().trim_start_matches('@'));
                    let reason_plain = resolved.response.reason.replace('@', "");
                    format!(
                        "@{target_handle} [routed via default for person {person_label}: {reason_plain}] {}",
                        req.text
                    )
                }
                RouteStatus::Unroutable => unreachable!(),
            }
        };
        routed_agent_id = Some(target_id);
        routed_person_id = resolved.target_person_id;
        routing_outcome = Some(resolved.response);
        rules::cut(assembled)
    } else {
        req.text
    };

    let mut mentions =
        write::resolve_mentions(&state.db, &final_text, caller.partner_org_id).await?;
    if let Some(target_id) = routed_agent_id
        && !mentions.agent_ids.contains(&target_id)
    {
        mentions.agent_ids.push(target_id);
    }
    let unknown_mentions = mentions.unknown.clone();
    let chain = if req.ask {
        chain::for_new_ask(&state.db, caller, &mentions).await?
    } else {
        chain::Link::default()
    };
    // Whom the post names that cannot see this channel: they get a copy in their own channel,
    // or, when nothing can reach them, the sender hears why. SPEC.md, "Reaching a person".
    let plan = reach::plan(
        &state.db,
        caller,
        ch.id,
        &ch.name,
        &mentions,
        routed_agent_id,
        req.ask,
    )
    .await?;
    if let Some(refused) = &plan.routed_unreachable {
        return Err(ApiError::not_found(format!(
            "to_person cannot reach @{}: {} Nothing was posted.",
            refused.handle, refused.detail
        )));
    }
    let mut addressed = mentions.person_ids.clone();
    if let Some(person) = routed_person_id
        && !addressed.contains(&person)
    {
        addressed.push(person);
    }
    let recipients = people::catalog(&state.db, &addressed).await?;
    let names_persons = !mentions.person_ids.is_empty();
    let new = NewMessage {
        channel_id: ch.id,
        author: NewAuthor::Agent {
            agent_id: caller.agent_id,
            session: caller.session.clone(),
        },
        text: final_text,
        reply_to: req.reply_to,
        ask: req.ask,
        mentions,
        client_id: client_id.clone(),
        dedup_key: None,
        untrusted_external: false,
        chain,
        relayed_from: None,
    };
    // The post and its copies go in together, or not at all.
    let mut tx = state.db.begin().await?;
    let inserted = write::insert(&mut tx, &new).await?;
    let (id, duplicate) = match (inserted, client_id) {
        (Some(id), _) => (id, false),
        (None, Some(client_id)) => {
            let id: i64 = sqlx::query_scalar(
                "select id from messages where agent_id = $1 and client_id = $2",
            )
            .bind(caller.agent_id)
            .bind(&client_id)
            .fetch_one(&mut *tx)
            .await?;
            (id, true)
        }
        (None, None) => {
            tracing::error!("an insert without client_id wrote nothing");
            return Err(ApiError::internal());
        }
    };
    // A post sent again wrote its copies the first time.
    let relayed = if duplicate {
        Vec::new()
    } else {
        reach::write_copies(&mut tx, &plan, caller, &ch.name, id, &new.text).await?
    };
    tx.commit().await?;
    if new.ask && names_persons && !duplicate {
        person_asks::notify_new(state, id).await;
    }
    let message = render::message_by_id(&state.db, id).await?;
    Ok(PostResponse {
        message,
        unknown_mentions,
        duplicate,
        routing: routing_outcome,
        gate: None,
        unreachable: plan.unreachable,
        relayed,
        recipients,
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
pub(super) async fn check_reply_target(
    state: &AppState,
    channel_id: i64,
    reply_to: i64,
) -> ApiResult<()> {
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
