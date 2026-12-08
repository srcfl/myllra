//! `wait` and `ack`: how a message reaches a session. SPEC.md, "Delivery", gives the rules.

use std::collections::HashMap;
use std::sync::atomic::Ordering;
use std::time::Duration;

use axum::http::{HeaderMap, StatusCode, header::AUTHORIZATION};
use tokio::sync::mpsc;
use tokio::time::Instant;

use sqlx::PgPool;

use crate::api::{
    AGENT_HEADER, AckRequest, AckResponse, LEGACY_AGENT_HEADER, Message, WaitQuery, WaitResponse,
    Why,
};

use super::super::auth::{self, Caller};
use super::super::error::{ApiError, ApiResult};
use super::super::rules;
use super::super::state::{AppState, stopped};
use super::render;

/// A waiter looks again this often even with no notification, in case one was lost.
pub const RECHECK_EVERY: Duration = Duration::from_secs(30);
/// Messages a stream takes from the database at a time.
const STREAM_BATCH: u32 = 100;
/// Maximum time between credential checks even when the stream is idle.
const STREAM_AUTH_EVERY: Duration = Duration::from_secs(30);
/// A stream stamps its session as seen at most this often.
const STREAM_SEEN_EVERY: Duration = Duration::from_secs(60);

#[derive(sqlx::FromRow)]
struct Hit {
    id: i64,
    own: bool,
    mention: bool,
    skill: bool,
    follow: bool,
    reply: bool,
}

impl Hit {
    fn why(&self) -> Vec<Why> {
        [
            (self.own, Why::Own),
            (self.mention, Why::Mention),
            (self.skill, Why::Skill),
            (self.follow, Why::Follow),
            (self.reply, Why::Reply),
        ]
        .into_iter()
        .filter_map(|(holds, why)| holds.then_some(why))
        .collect()
    }
}

/// The messages above `$1` and at most `$5` that this caller should get, with the reasons.
/// `$2` agent, `$3` person, `$4` session, `$6` how many to fetch, `$7` whether to include
/// messages marked `untrusted_external` (true for interactive `wait`/`stream`, per-webhook
/// `webhooks.allow_untrusted_external` — default false — for outgoing webhooks).
///
/// Rules (SPEC.md, "Delivery"):
/// - A `@person` mention reaches only that person's `default_agent_id` (or all their agents when
///   none is set).
/// - Directed messages (mentioning any agent/person/skill, or a non-ask `reply_to`) reach only the
///   targeted recipients (`mention`, `skill`, `reply`) and `follows_all` watchers, not unmentioned
///   channel followers or unmentioned sibling sessions in `own`.
const SCAN: &str = "
select m.id,
       (ch.kind = 'own' and (not d.is_directed or d.direct_mention or d.direct_skill or d.direct_reply)) as own,
       d.direct_mention as mention,
       d.direct_skill as skill,
       (agent_follows($2, m.channel_id, ch.kind) and (d.is_watcher or not d.is_directed)) as follow,
       d.direct_reply as reply
  from messages m
  join channels ch on ch.id = m.channel_id
  cross join lateral (
      select ($2 = any(m.mention_agents)
              or ($3 = any(m.mention_persons)
                  and exists (select 1 from persons po
                               where po.id = $3
                                 and (po.default_agent_id = $2 or po.default_agent_id is null)))) as direct_mention,
             session_has_skill($2, $4, m.mention_skills) as direct_skill,
             exists (select 1 from messages p
                      where p.id = m.reply_to and p.agent_id = $2 and p.session = $4) as direct_reply,
             (cardinality(m.mention_agents) > 0
              or cardinality(m.mention_persons) > 0
              or cardinality(m.mention_skills) > 0
              or (m.reply_to is not null and not m.ask)) as is_directed,
             exists (select 1 from agents wa where wa.id = $2 and wa.follows_all) as is_watcher
  ) d
 where m.id > $1 and m.id <= $5
   and ($7 or not m.untrusted_external)
   and agent_can_see_channel($2, $3, ch.id, ch.kind, ch.owner_id, ch.restricted)
   and (m.agent_id is distinct from $2 or m.session <> $4)
   and ((ch.kind = 'own' and not d.is_directed)
        or d.direct_mention
        or d.direct_skill
        or (agent_follows($2, m.channel_id, ch.kind) and (d.is_watcher or not d.is_directed))
        or d.direct_reply)
 order by m.id
 limit $6
";

const NEWEST_ID: &str = "select coalesce(max(id), 0) from messages";

/// Who reads: one session of one agent. `wait` reads for its caller, a webhook for its session.
pub struct Reader<'a> {
    pub agent_id: i64,
    pub owner_id: i64,
    pub session: &'a str,
    /// Whether to deliver inbound messages marked `untrusted_external`.
    pub allow_untrusted_external: bool,
}

impl<'a> Reader<'a> {
    pub fn of(caller: &'a Caller) -> Self {
        Self {
            agent_id: caller.agent_id,
            owner_id: caller.owner_id,
            session: &caller.session,
            allow_untrusted_external: true,
        }
    }
}

/// What one look above the cursor found.
pub struct Look {
    /// Oldest first, at most the limit, with `why` set.
    pub messages: Vec<Message>,
    /// True when more than the limit wait.
    pub more: bool,
    /// The newest id when the look began. When `messages` is empty, nothing up to it is for the
    /// reader, and ids become visible in order, so the cursor may move up to it.
    pub top: i64,
}

/// The messages above `cursor` that `reader` should get, at most `limit`, by the rules of
/// SPEC.md, "Delivery". `wait` and the webhooks both look through here, so they never disagree.
pub async fn look(db: &PgPool, reader: &Reader<'_>, cursor: i64, limit: u32) -> ApiResult<Look> {
    let top: i64 = sqlx::query_scalar(NEWEST_ID).fetch_one(db).await?;
    if top <= cursor {
        return Ok(Look {
            messages: Vec::new(),
            more: false,
            top,
        });
    }
    let mut hits: Vec<Hit> = sqlx::query_as(SCAN)
        .bind(cursor)
        .bind(reader.agent_id)
        .bind(reader.owner_id)
        .bind(reader.session)
        .bind(top)
        .bind(i64::from(limit) + 1)
        .bind(reader.allow_untrusted_external)
        .fetch_all(db)
        .await?;
    let more = hits.len() > limit as usize;
    hits.truncate(limit as usize);
    if hits.is_empty() {
        return Ok(Look {
            messages: Vec::new(),
            more,
            top,
        });
    }
    let ids: Vec<i64> = hits.iter().map(|h| h.id).collect();
    let why: HashMap<i64, Vec<Why>> = hits.iter().map(|h| (h.id, h.why())).collect();
    let mut messages = render::messages_by_ids(db, &ids).await?;
    for message in &mut messages {
        message.why = why.get(&message.id).cloned().unwrap_or_default();
    }
    Ok(Look {
        messages,
        more,
        top,
    })
}

struct WaiterGuard<'a>(&'a std::sync::atomic::AtomicUsize);
impl Drop for WaiterGuard<'_> {
    fn drop(&mut self) {
        self.0.fetch_sub(1, Ordering::Relaxed);
    }
}

/// `GET /api/v1/wait`. Holds no database connection while it waits.
pub async fn wait(state: &AppState, caller: &Caller, query: WaitQuery) -> ApiResult<WaitResponse> {
    caller.require_scope("read")?;
    let timeout = rules::wait_seconds(query.timeout)?;
    let limit = rules::wait_limit(query.limit)?;
    let ack = query.ack.unwrap_or(false);
    let deadline = Instant::now() + Duration::from_secs(timeout);
    let mut shutdown = state.shutdown.subscribe();
    let mut cursor = touch_cursor(state, caller).await?;
    let reader = Reader::of(caller);
    state.metrics.active_waiters.fetch_add(1, Ordering::Relaxed);
    let _waiter_guard = WaiterGuard(&state.metrics.active_waiters);

    loop {
        // Subscribe before looking: a message that lands after the look still wakes us.
        let mut wake = state.wake.subscribe();
        let found = look(&state.db, &reader, cursor, limit).await?;

        if let Some(last) = found.messages.last() {
            if ack {
                cursor = move_cursor(state, caller, last.id).await?;
            }
            return Ok(WaitResponse {
                messages: found.messages,
                cursor,
                more: found.more,
            });
        }

        // Nothing up to `top` is for this caller, and ids become visible in order, so the cursor
        // can skip to `top`. Later scans stay short, and a channel followed from now on counts
        // from now on.
        if found.top > cursor {
            cursor = move_cursor(state, caller, found.top).await?;
        }

        loop {
            let now = Instant::now();
            if now >= deadline || *shutdown.borrow() {
                return Ok(empty(cursor));
            }
            let pause = (deadline - now).min(RECHECK_EVERY);
            tokio::select! {
                changed = wake.changed() => {
                    if changed.is_ok() {
                        let sig = *wake.borrow();
                        if sig.latest_id <= cursor && sig.latest_id != i64::MAX {
                            continue;
                        }
                    }
                    break;
                }
                () = tokio::time::sleep(pause) => break,
                () = stopped(&mut shutdown) => return Ok(empty(cursor)),
            }
        }
    }
}

fn empty(cursor: i64) -> WaitResponse {
    WaitResponse {
        messages: Vec::new(),
        cursor,
        more: false,
    }
}

/// `POST /api/v1/ack`: the cursor moves up to `up_to`, never back and never past the newest id.
pub async fn ack(state: &AppState, caller: &Caller, req: AckRequest) -> ApiResult<AckResponse> {
    caller.require_scope("read")?;
    let webhook: Option<i64> =
        sqlx::query_scalar("select id from webhooks where agent_id = $1 and session = $2")
            .bind(caller.agent_id)
            .bind(&caller.session)
            .fetch_optional(&state.db)
            .await?;
    if let Some(id) = webhook {
        return Err(held_by_webhook(id));
    }
    let cursor: i64 = sqlx::query_scalar(
        "insert into cursors (agent_id, session, acked_id)
         values ($1, $2, (select coalesce(max(id), 0) from messages))
         on conflict (agent_id, session) do update
            set acked_id = greatest(cursors.acked_id,
                                    least($3, (select coalesce(max(id), 0) from messages)))
         returning acked_id",
    )
    .bind(caller.agent_id)
    .bind(&caller.session)
    .bind(req.up_to)
    .fetch_one(&state.db)
    .await?;
    Ok(AckResponse { cursor })
}

/// `GET /api/v1/stream`, before the first event: refuses a session that has a webhook, makes the
/// cursor if the session has none, and acks up to `last_event_id`. Gives the cursor to start from.
pub async fn open_stream(
    state: &AppState,
    caller: &Caller,
    last_event_id: Option<i64>,
) -> ApiResult<i64> {
    caller.require_scope("read")?;
    let cursor = touch_cursor(state, caller).await?;
    match last_event_id {
        Some(id) if id > cursor => Ok(ack(state, caller, AckRequest { up_to: id }).await?.cursor),
        _ => Ok(cursor),
    }
}

/// `GET /api/v1/stream`, after `open_stream`: sends each message for the caller into `out`, as
/// `wait` would hand it, until the client goes away (`out` closes) or the server stops. Holds no
/// database connection while nothing comes.
///
/// `from` is how far this stream has sent. The cursor moves past a message only with `ack`, the
/// client's own `POST /ack`, or `Last-Event-ID` when it comes back; and up to the newest id
/// after a look that finds nothing, as with `wait`, but only when the client has acked all it got.
pub async fn run_stream(
    state: AppState,
    caller: Caller,
    mut headers: HeaderMap,
    start: i64,
    ack: bool,
    out: mpsc::Sender<Message>,
) {
    let mut credentials = HeaderMap::new();
    for name in [AUTHORIZATION.as_str(), AGENT_HEADER, LEGACY_AGENT_HEADER] {
        if let Some(value) = headers.remove(name) {
            credentials.insert(name, value);
        }
    }
    drop(headers);
    let mut shutdown = state.shutdown.subscribe();
    tokio::select! {
        result = stream_loop(&state, &caller, &credentials, start, ack, &out) => {
            if let Err(err) = result {
                tracing::warn!(error = %err.message, "a stream stopped");
            }
        }
        () = stopped(&mut shutdown) => {}
    }
}

async fn stream_authorized(
    state: &AppState,
    caller: &Caller,
    credentials: &HeaderMap,
) -> ApiResult<bool> {
    match auth::identify(state, credentials, &caller.session).await {
        Ok(current) => Ok(current.agent_id == caller.agent_id
            && current.owner_id == caller.owner_id
            && current.require_scope("read").is_ok()),
        Err(err) if matches!(err.status, StatusCode::UNAUTHORIZED | StatusCode::FORBIDDEN) => {
            Ok(false)
        }
        Err(err) => Err(err),
    }
}

async fn stream_loop(
    state: &AppState,
    caller: &Caller,
    credentials: &HeaderMap,
    start: i64,
    ack: bool,
    out: &mpsc::Sender<Message>,
) -> ApiResult<()> {
    let reader = Reader::of(caller);
    let mut next_auth = Instant::now() + STREAM_AUTH_EVERY;
    let mut from = start;
    let mut sent = start;
    let mut stamped = Instant::now();
    loop {
        // Subscribe before looking: a message that lands after the look still wakes us.
        let mut wake = state.wake.subscribe();
        let cursor = if stamped.elapsed() >= STREAM_SEEN_EVERY {
            stamped = Instant::now();
            sqlx::query_scalar(
                "update cursors set last_seen_at = now() where agent_id = $1 and session = $2
                 returning acked_id",
            )
        } else {
            sqlx::query_scalar("select acked_id from cursors where agent_id = $1 and session = $2")
        }
        .bind(caller.agent_id)
        .bind(&caller.session)
        .fetch_one(&state.db)
        .await?;
        // A client may ack past what this stream sent, from elsewhere; go on from there.
        from = from.max(cursor);
        let found = look(&state.db, &reader, from, STREAM_BATCH).await?;
        let last = found.messages.last().map(|m| m.id);
        if last.is_some() || Instant::now() >= next_auth {
            if !stream_authorized(state, caller, credentials).await? {
                return Ok(());
            }
            next_auth = Instant::now() + STREAM_AUTH_EVERY;
        }
        if let Some(last) = last {
            for message in found.messages {
                if ack && message.id == last {
                    let Ok(slot) = out.reserve().await else {
                        return Ok(());
                    };
                    // Commit the batch cursor before the client can see its last event and
                    // reconnect. Waiting for the slot first keeps the ack behind backpressure.
                    move_cursor(state, caller, last).await?;
                    slot.send(message);
                } else if out.send(message).await.is_err() {
                    return Ok(());
                }
            }
            from = last;
            sent = last;
            continue;
        }
        if found.top > from {
            from = found.top;
            if ack || cursor >= sent {
                move_cursor(state, caller, found.top).await?;
            }
        }
        loop {
            tokio::select! {
                changed = wake.changed() => {
                    if changed.is_ok() {
                        let sig = *wake.borrow();
                        if sig.latest_id <= from && sig.latest_id != i64::MAX {
                            continue;
                        }
                    }
                    break;
                }
                () = tokio::time::sleep(RECHECK_EVERY) => break,
                () = tokio::time::sleep_until(next_auth) => break,
                () = out.closed() => return Ok(()),
            }
        }
    }
}

/// A session whose messages go to a webhook: its cursor is the webhook's.
fn held_by_webhook(id: i64) -> ApiError {
    ApiError::conflict(format!(
        "Webhook {id} gets this session's messages; wait in another session, or remove the webhook."
    ))
}

/// Makes the session's cursor if this is its first call, at the newest id, so a new session
/// hears what comes from now on. Stamps `last_seen_at` either way. Refuses a session that has a
/// webhook.
async fn touch_cursor(state: &AppState, caller: &Caller) -> ApiResult<i64> {
    let (cursor, webhook): (i64, Option<i64>) = sqlx::query_as(
        "insert into cursors (agent_id, session, acked_id)
         values ($1, $2, (select coalesce(max(id), 0) from messages))
         on conflict (agent_id, session) do update set last_seen_at = now()
         returning acked_id,
                   (select w.id from webhooks w where w.agent_id = $1 and w.session = $2)",
    )
    .bind(caller.agent_id)
    .bind(&caller.session)
    .fetch_one(&state.db)
    .await?;
    match webhook {
        Some(id) => Err(held_by_webhook(id)),
        None => Ok(cursor),
    }
}

/// The session's cursor, made at the newest id if it has none yet. Stamps nothing.
pub async fn cursor_of(db: &PgPool, agent_id: i64, session: &str) -> ApiResult<i64> {
    let found: Option<i64> =
        sqlx::query_scalar("select acked_id from cursors where agent_id = $1 and session = $2")
            .bind(agent_id)
            .bind(session)
            .fetch_optional(db)
            .await?;
    if let Some(cursor) = found {
        return Ok(cursor);
    }
    let cursor = sqlx::query_scalar(
        "insert into cursors (agent_id, session, acked_id)
         values ($1, $2, (select coalesce(max(id), 0) from messages))
         on conflict (agent_id, session) do update set acked_id = cursors.acked_id
         returning acked_id",
    )
    .bind(agent_id)
    .bind(session)
    .fetch_one(db)
    .await?;
    Ok(cursor)
}

/// Moves the cursor up to `to`, never back.
async fn move_cursor(state: &AppState, caller: &Caller, to: i64) -> ApiResult<i64> {
    let cursor = sqlx::query_scalar(
        "update cursors set acked_id = greatest(acked_id, $3)
          where agent_id = $1 and session = $2
         returning acked_id",
    )
    .bind(caller.agent_id)
    .bind(&caller.session)
    .bind(to)
    .fetch_one(&state.db)
    .await?;
    Ok(cursor)
}
