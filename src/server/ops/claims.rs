//! Asks, claims and outcomes. SPEC.md, "Asks, claims and outcomes", gives the rules.

use crate::api::{
    Claim, ClaimRequest, ClaimResponse, ClaimState, DoneRequest, DoneResponse, MessagesResponse,
    OpenQuery,
};

use super::super::actor::{Actor, write_audit};
use super::super::auth::Caller;
use super::super::error::{ApiError, ApiResult};
use super::super::rules;
use super::super::state::AppState;
use super::access;
use super::chain;
use super::messages::refuse_secrets;
use super::partners;
use super::render::{self, MESSAGE_SELECT, MessageRow};
use super::write::{self, NewAuthor, NewMessage};

/// The most asks `open` lists.
const MAX_OPEN: i64 = 200;

/// Takes the claim when there is none, renews it for the agent that holds it, or takes over one
/// that ran out. A done claim, an answered one (it waits for a person) and a live claim of another
/// agent are left alone, and so is an ask a person acked; then no row comes back. One statement,
/// so of agents that claim at once exactly one wins.
const CLAIM_UPSERT: &str = "
insert into claims (message_id, agent_id, session, claimed_at, expires_at)
select $1, $2, $3, now(), now() + make_interval(secs => $4)
 where not exists (select 1 from person_acks pk where pk.message_id = $1)
on conflict (message_id) do update
   set agent_id = excluded.agent_id,
       session = excluded.session,
       claimed_at = case when claims.agent_id = excluded.agent_id
                         then claims.claimed_at else excluded.claimed_at end,
       expires_at = excluded.expires_at
 where claims.done_at is null
   and claims.answered_at is null
   and (claims.agent_id = excluded.agent_id or claims.expires_at <= now())
returning message_id
";

/// The ask `m` waits for a person: it named a person of the host organisation when it was
/// written (`waits_for_person`, migration 0017), and one it names is still here. Only their ack
/// in `/portal` closes it. An ask whose people were all merged away or removed is an ordinary
/// ask again. SPEC.md, "Asks to people".
pub const NAMES_A_PERSON: &str = "
(m.waits_for_person
 and exists (select 1 from persons pp
              where pp.id = any(m.mention_persons)
                and pp.partner_org_id is null and pp.removed_at is null))
";

/// The ask `m` is closed: its claim is done, or a person it names acked it in `/portal`.
pub const CLOSED: &str = "
(exists (select 1 from claims d where d.message_id = m.id and d.done_at is not null)
 or exists (select 1 from person_acks pk where pk.message_id = m.id))
";

/// An open ask that `wait` would hand this caller for being in the own channel (undirected),
/// mentioning it (with `@person` scoped to `default_agent_id` when set) or a skill of its session
/// (`session_has_skill`, migration 0005), or being in a channel it follows (`agent_follows`,
/// migration 0002; undirected asks for named followers, all asks for `follows_all` watchers).
/// `$1` agent, `$2` person, `$3` session; `m` message, `ch` channel. `open` and `Me.open_asks` both
/// use it, so they always agree. An ask an agent already answered, which now waits for the person
/// it names, is left out: it is for that person now, and agents that see it again would answer
/// it again.
const OPEN_FOR_CALLER: &str = "
m.ask and m.redacted_at is null
and not exists (select 1 from claims d where d.message_id = m.id
                 and (d.done_at is not null or d.answered_at is not null))
and not exists (select 1 from person_acks pk where pk.message_id = m.id)
and agent_can_see_channel($1, $2, ch.id, ch.kind, ch.owner_id, ch.restricted)
and ((ch.kind = 'own'
      and cardinality(m.mention_agents) = 0
      and cardinality(m.mention_persons) = 0
      and cardinality(m.mention_skills) = 0)
     or $1 = any(m.mention_agents)
     or ($2 = any(m.mention_persons)
         and exists (select 1 from persons po
                      where po.id = $2
                        and (po.default_agent_id = $1 or po.default_agent_id is null)))
     or session_has_skill($1, $3, m.mention_skills)
     or (agent_follows($1, m.channel_id, ch.kind)
         and (exists (select 1 from agents wa where wa.id = $1 and wa.follows_all)
              or (cardinality(m.mention_agents) = 0
                  and cardinality(m.mention_persons) = 0
                  and cardinality(m.mention_skills) = 0))))
";

/// An open ask in channel `$1`, answered asks that wait for a person included.
const OPEN_IN_CHANNEL: &str = "
m.channel_id = $1 and m.ask and m.redacted_at is null
and not exists (select 1 from claims d where d.message_id = m.id and d.done_at is not null)
and not exists (select 1 from person_acks pk where pk.message_id = m.id)
";

/// How many times `claim` tries again when the claim changed under it.
const CLAIM_TRIES: usize = 3;

/// `POST /api/v1/messages/{id}/claim`.
pub async fn claim(
    state: &AppState,
    caller: &Caller,
    id: i64,
    req: ClaimRequest,
) -> ApiResult<ClaimResponse> {
    caller.require_scope("write")?;
    let ttl = rules::claim_seconds(req.ttl_seconds)?;
    let msg = access::message(state, caller, id).await?;
    if !msg.is_open_to_claims() {
        return Err(ApiError::not_an_ask());
    }
    for _ in 0..CLAIM_TRIES {
        // The lock `done` and a person's ack take first: a claim never lands on an ask that a
        // person acks at the same moment, and an ack always sees a claim made before it.
        let mut tx = state.db.begin().await?;
        lock_ask(&mut tx, id).await?;
        let won: Option<i64> = sqlx::query_scalar(CLAIM_UPSERT)
            .bind(id)
            .bind(caller.agent_id)
            .bind(&caller.session)
            .bind(f64::from(ttl))
            .fetch_optional(&mut *tx)
            .await?;
        tx.commit().await?;
        let current = render::claim_of(&state.db, id).await?;
        if won.is_some() {
            return current.map(|claim| ClaimResponse { claim }).ok_or_else(|| {
                tracing::error!(id, "a claim the server just made is gone");
                ApiError::internal()
            });
        }
        match current {
            Some(c) if c.state == ClaimState::Done => return Err(ApiError::already_done(c)),
            Some(c) if c.state == ClaimState::AwaitingPerson => {
                return Err(awaiting_person(state, c).await);
            }
            Some(c) if c.state == ClaimState::Held && c.agent != caller.handle => {
                return Err(ApiError::claimed(c));
            }
            None => {
                if let Some(person) = acked_by(&state.db, id).await? {
                    return Err(ApiError::closed_by_person(&person));
                }
            }
            // It ran out, went away or turned ours since the statement ran: try again.
            _ => {}
        }
    }
    match render::claim_of(&state.db, id).await? {
        Some(c) => Err(ApiError::claimed(c)),
        None => Err(ApiError::conflict(
            "The claim kept changing while you claimed it; try again.",
        )),
    }
}

#[derive(sqlx::FromRow)]
struct LockedClaim {
    agent_id: i64,
    done: bool,
    expired: bool,
    answered: bool,
}

/// The handle of the person who acked ask `id` in `/portal`, if one did.
async fn acked_by(db: impl sqlx::PgExecutor<'_>, id: i64) -> ApiResult<Option<String>> {
    Ok(sqlx::query_scalar(
        "select p.handle from person_acks pk join persons p on p.id = pk.person_id
          where pk.message_id = $1",
    )
    .bind(id)
    .fetch_optional(db)
    .await?)
}

/// Locks ask `id` for the rest of the transaction and says whether it waits for a person, so
/// that an agent's `done` answers it and leaves it open. `claim`, `done` and a person's ack all
/// take this lock first, so they never cross. It locks the message, not its key: replies to it can still
/// be written meanwhile.
async fn lock_ask(conn: &mut sqlx::PgConnection, id: i64) -> ApiResult<bool> {
    let locked: Option<i64> =
        sqlx::query_scalar("select id from messages where id = $1 for no key update")
            .bind(id)
            .fetch_optional(&mut *conn)
            .await?;
    locked.ok_or_else(|| ApiError::not_found(format!("No message {id}.")))?;
    // A second statement, after the lock: it sees a merge that held the lock first and committed
    // (`admin::merge_person` locks the asks that name the person before it removes them).
    let sql = format!("select {NAMES_A_PERSON} from messages m where m.id = $1");
    Ok(sqlx::query_scalar(&sql)
        .bind(id)
        .fetch_one(&mut *conn)
        .await?)
}

/// 409 `awaiting_person` for an answered ask, naming the people it waits for.
async fn awaiting_person(state: &AppState, claim: Claim) -> ApiError {
    let persons = match render::message_by_id(&state.db, claim.message_id).await {
        Ok(message) => message.awaiting_person,
        Err(err) => return err,
    };
    ApiError::awaiting_person(claim, &persons)
}

/// `POST /api/v1/messages/{id}/done`: posts the outcome as a reply and closes the ask, both in
/// one transaction. The caller need not have claimed first.
pub async fn done(
    state: &AppState,
    caller: &Caller,
    id: i64,
    req: DoneRequest,
) -> ApiResult<DoneResponse> {
    caller.require_scope("write")?;
    let msg = access::message(state, caller, id).await?;
    if !msg.is_open_to_claims() {
        return Err(ApiError::not_an_ask());
    }
    rules::text(&req.text)?;
    let partner_check =
        partners::check_partner_done_reply(state, caller, msg.channel_id, &req.text).await?;
    let untrusted_external = match &partner_check {
        Some((_, _, inbound)) => *inbound,
        None => {
            refuse_secrets(&req.text)?;
            false
        }
    };
    if untrusted_external {
        refuse_secrets(&req.text)?;
    }
    state
        .agent_posts
        .hit(caller.agent_id)
        .map_err(ApiError::rate_limited)?;
    let mentions = write::resolve_mentions(&state.db, &req.text, caller.partner_org_id).await?;

    let mut tx = state.db.begin().await?;
    // An ask that waits for a person: the answer goes out, and the ask stays open until the
    // person acks it in `/portal`.
    let for_a_person = lock_ask(&mut tx, id).await?;
    // Make sure a row exists, then lock it. A row this inserts is gone again on rollback.
    sqlx::query(
        "insert into claims (message_id, agent_id, session, expires_at)
         values ($1, $2, $3, now())
         on conflict (message_id) do nothing",
    )
    .bind(id)
    .bind(caller.agent_id)
    .bind(&caller.session)
    .execute(&mut *tx)
    .await?;
    let locked: Option<LockedClaim> = sqlx::query_as(
        "select agent_id, (done_at is not null) as done, (expires_at <= now()) as expired,
                (answered_at is not null) as answered
           from claims where message_id = $1 for update",
    )
    .bind(id)
    .fetch_optional(&mut *tx)
    .await?;
    let Some(locked) = locked else {
        tx.rollback().await?;
        return Err(ApiError::conflict(
            "The claim on this ask changed while you closed it; try again.",
        ));
    };
    if !locked.done && !locked.answered {
        // A person acked it in `/portal` before any agent answered: it is closed.
        if let Some(person) = acked_by(&mut *tx, id).await? {
            tx.rollback().await?;
            return Err(ApiError::closed_by_person(&person));
        }
    }
    if locked.done || locked.answered || (locked.agent_id != caller.agent_id && !locked.expired) {
        tx.rollback().await?;
        let claim = render::claim_of(&state.db, id).await?.ok_or_else(|| {
            tracing::error!(id, "a claim that stood in the way is gone");
            ApiError::internal()
        })?;
        return Err(match claim.state {
            ClaimState::Done => ApiError::already_done(claim),
            ClaimState::AwaitingPerson => awaiting_person(state, claim).await,
            _ => ApiError::claimed(claim),
        });
    }
    let new = NewMessage {
        channel_id: msg.channel_id,
        author: NewAuthor::Agent {
            agent_id: caller.agent_id,
            session: caller.session.clone(),
        },
        text: req.text,
        reply_to: Some(id),
        ask: false,
        mentions,
        client_id: None,
        dedup_key: None,
        untrusted_external,
        chain: chain::Link::default(),
        relayed_from: None,
    };
    let outcome_id = write::insert(&mut tx, &new).await?.ok_or_else(|| {
        tracing::error!(id, "the outcome insert wrote nothing");
        ApiError::internal()
    })?;
    // For a person the claim keeps the answer and stays open; otherwise it is done.
    let close = if for_a_person {
        "answered_at = now(), answer_id = $4"
    } else {
        "done_at = now(), outcome_id = $4"
    };
    sqlx::query(&format!(
        "update claims
            set agent_id = $2,
                session = $3,
                claimed_at = case when agent_id = $2 then claimed_at else now() end,
                expires_at = greatest(expires_at, now()),
                {close}
          where message_id = $1"
    ))
    .bind(id)
    .bind(caller.agent_id)
    .bind(&caller.session)
    .bind(outcome_id)
    .execute(&mut *tx)
    .await?;
    if let Some((partner_org, channel_name, inbound)) = partner_check {
        let action = if inbound {
            "partner.inbound_message"
        } else {
            "gate.auto_released"
        };
        write_audit(
            &mut tx,
            &Actor::agent(caller),
            action,
            &channel_name,
            serde_json::json!({
                "message_id": outcome_id,
                "partner_org": partner_org,
                "channel": channel_name,
                "author_agent": caller.handle,
                "author_owner": caller.owner_handle,
                "via": "done",
                "untrusted_external": inbound,
            }),
        )
        .await?;
    }
    tx.commit().await?;

    let message = render::message_by_id(&state.db, outcome_id).await?;
    let claim = render::claim_of(&state.db, id).await?.ok_or_else(|| {
        tracing::error!(id, "a claim the server just closed is gone");
        ApiError::internal()
    })?;
    Ok(DoneResponse { message, claim })
}

/// `POST /api/v1/messages/{id}/release`: drops a claim the caller's agent holds and that is not
/// done. An answered claim keeps its answer while the ask waits for a person. Anything else is
/// 409 `conflict`.
pub async fn release(state: &AppState, caller: &Caller, id: i64) -> ApiResult<()> {
    release_inner(state, caller, id, None).await
}

pub async fn release_in_session(state: &AppState, caller: &Caller, id: i64) -> ApiResult<()> {
    release_inner(state, caller, id, Some(&caller.session)).await
}

async fn release_inner(
    state: &AppState,
    caller: &Caller,
    id: i64,
    session: Option<&str>,
) -> ApiResult<()> {
    caller.require_scope("write")?;
    access::message(state, caller, id).await?;
    let gone = sqlx::query(
        "delete from claims
          where message_id = $1 and agent_id = $2 and done_at is null and answered_at is null
            and ($3::text is null or session = $3)",
    )
    .bind(id)
    .bind(caller.agent_id)
    .bind(session)
    .execute(&state.db)
    .await?;
    if gone.rows_affected() == 0 {
        if let Some(claim) = render::claim_of(&state.db, id).await?
            && claim.state == ClaimState::AwaitingPerson
            && claim.agent == caller.handle
        {
            return Err(ApiError::conflict(
                "Your agent answered this ask, and it waits for the person it names to ack it in \
                 /portal; the answer stays, so there is nothing to release.",
            ));
        }
        return Err(ApiError::conflict(
            "Your agent holds no open claim on this message, so there is nothing to release.",
        ));
    }
    Ok(())
}

/// `GET /api/v1/open`: open asks, oldest first, at most 200.
pub async fn open(
    state: &AppState,
    caller: &Caller,
    query: OpenQuery,
) -> ApiResult<MessagesResponse> {
    caller.require_scope("read")?;
    let rows: Vec<MessageRow> = match query.channel {
        Some(name) => {
            let ch = access::channel(state, caller, &name).await?;
            let sql = format!("{MESSAGE_SELECT} where {OPEN_IN_CHANNEL} order by m.id limit $2");
            sqlx::query_as(&sql)
                .bind(ch.id)
                .bind(MAX_OPEN)
                .fetch_all(&state.db)
                .await?
        }
        None => {
            let sql = format!("{MESSAGE_SELECT} where {OPEN_FOR_CALLER} order by m.id limit $4");
            sqlx::query_as(&sql)
                .bind(caller.agent_id)
                .bind(caller.owner_id)
                .bind(&caller.session)
                .bind(MAX_OPEN)
                .fetch_all(&state.db)
                .await?
        }
    };
    Ok(MessagesResponse {
        messages: rows.into_iter().map(MessageRow::into_message).collect(),
    })
}

/// How many asks `open` without a channel would list, before its cap of 200.
pub async fn open_count(state: &AppState, caller: &Caller) -> ApiResult<i64> {
    let sql = format!(
        "select count(*) from messages m join channels ch on ch.id = m.channel_id
          where {OPEN_FOR_CALLER}"
    );
    let count = sqlx::query_scalar(&sql)
        .bind(caller.agent_id)
        .bind(caller.owner_id)
        .bind(&caller.session)
        .fetch_one(&state.db)
        .await?;
    Ok(count)
}
