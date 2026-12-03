//! `wait` and `ack`: how a message reaches a session. SPEC.md, "Delivery", gives the rules.

use std::collections::HashMap;
use std::time::Duration;

use tokio::time::Instant;

use crate::api::{AckRequest, AckResponse, WaitQuery, WaitResponse, Why};

use super::super::auth::Caller;
use super::super::error::ApiResult;
use super::super::rules;
use super::super::state::{AppState, stopped};
use super::render;

/// A waiter looks again this often even with no notification, in case one was lost.
pub const RECHECK_EVERY: Duration = Duration::from_secs(5);

#[derive(sqlx::FromRow)]
struct Hit {
    id: i64,
    own: bool,
    mention: bool,
    follow: bool,
    reply: bool,
}

impl Hit {
    fn why(&self) -> Vec<Why> {
        [
            (self.own, Why::Own),
            (self.mention, Why::Mention),
            (self.follow, Why::Follow),
            (self.reply, Why::Reply),
        ]
        .into_iter()
        .filter_map(|(holds, why)| holds.then_some(why))
        .collect()
    }
}

/// The messages above `$1` and at most `$5` that this caller should get, with the reasons.
/// `$2` agent, `$3` person, `$4` session, `$6` how many to fetch.
const SCAN: &str = "
select m.id,
       (ch.kind = 'own') as own,
       ($2 = any(m.mention_agents) or $3 = any(m.mention_persons)) as mention,
       agent_follows($2, m.channel_id, ch.kind) as follow,
       exists (select 1 from messages p
                where p.id = m.reply_to and p.agent_id = $2 and p.session = $4) as reply
  from messages m
  join channels ch on ch.id = m.channel_id
 where m.id > $1 and m.id <= $5
   and (ch.kind = 'team' or ch.owner_id = $3)
   and (m.agent_id is distinct from $2 or m.session <> $4)
   and (ch.kind = 'own'
        or $2 = any(m.mention_agents) or $3 = any(m.mention_persons)
        or agent_follows($2, m.channel_id, ch.kind)
        or exists (select 1 from messages p
                    where p.id = m.reply_to and p.agent_id = $2 and p.session = $4))
 order by m.id
 limit $6
";

const NEWEST_ID: &str = "select coalesce(max(id), 0) from messages";

/// `GET /api/v1/wait`. Holds no database connection while it waits.
pub async fn wait(state: &AppState, caller: &Caller, query: WaitQuery) -> ApiResult<WaitResponse> {
    let timeout = rules::wait_seconds(query.timeout)?;
    let limit = rules::wait_limit(query.limit)?;
    let ack = query.ack.unwrap_or(false);
    let deadline = Instant::now() + Duration::from_secs(timeout);
    let mut shutdown = state.shutdown.subscribe();
    let mut cursor = touch_cursor(state, caller).await?;

    loop {
        // Subscribe before looking: a message that lands after the look still wakes us.
        let mut wake = state.wake.subscribe();
        let top: i64 = sqlx::query_scalar(NEWEST_ID).fetch_one(&state.db).await?;
        let mut hits: Vec<Hit> = sqlx::query_as(SCAN)
            .bind(cursor)
            .bind(caller.agent_id)
            .bind(caller.owner_id)
            .bind(&caller.session)
            .bind(top)
            .bind(i64::from(limit) + 1)
            .fetch_all(&state.db)
            .await?;

        if !hits.is_empty() {
            let more = hits.len() > limit as usize;
            hits.truncate(limit as usize);
            let ids: Vec<i64> = hits.iter().map(|h| h.id).collect();
            let why: HashMap<i64, Vec<Why>> = hits.iter().map(|h| (h.id, h.why())).collect();
            let mut messages = render::messages_by_ids(&state.db, &ids).await?;
            for message in &mut messages {
                message.why = why.get(&message.id).cloned().unwrap_or_default();
            }
            if ack && let Some(last) = ids.last() {
                cursor = move_cursor(state, caller, *last).await?;
            }
            return Ok(WaitResponse {
                messages,
                cursor,
                more,
            });
        }

        // Nothing up to `top` is for this caller, and ids become visible in order, so the cursor
        // can skip to `top`. Later scans stay short, and a channel followed from now on counts
        // from now on.
        if top > cursor {
            cursor = move_cursor(state, caller, top).await?;
        }

        let now = Instant::now();
        if now >= deadline || *shutdown.borrow() {
            return Ok(empty(cursor));
        }
        let pause = (deadline - now).min(RECHECK_EVERY);
        tokio::select! {
            _ = wake.changed() => {}
            () = tokio::time::sleep(pause) => {}
            () = stopped(&mut shutdown) => return Ok(empty(cursor)),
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

/// Makes the session's cursor if this is its first call, at the newest id, so a new session
/// hears what comes from now on. Stamps `last_seen_at` either way.
async fn touch_cursor(state: &AppState, caller: &Caller) -> ApiResult<i64> {
    let cursor = sqlx::query_scalar(
        "insert into cursors (agent_id, session, acked_id)
         values ($1, $2, (select coalesce(max(id), 0) from messages))
         on conflict (agent_id, session) do update set last_seen_at = now()
         returning acked_id",
    )
    .bind(caller.agent_id)
    .bind(&caller.session)
    .fetch_one(&state.db)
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
