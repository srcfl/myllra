//! Asks to people: an ask that names a person waits for that person. An agent's `done` posts its
//! answer and leaves it open; only the person closes it, by acking it in `/portal`, their own
//! browser. SPEC.md, "Asks to people", gives the rules.
//!
//! An OAuth access token is never the person: the command line (`myllra login --oauth`) and MCP
//! agents hold those too. So the ack is a portal form and nothing else.

use chrono::{DateTime, Utc};
use serde_json::json;
use sqlx::PgPool;

use super::super::actor::{Actor, write_audit};
use super::super::error::{ApiError, ApiResult};
use super::super::outgoing;
use super::super::state::AppState;
use super::claims::CLOSED;

/// The most asks the portal lists for one person.
const MAX_LISTED: i64 = 100;

/// One open ask that names a person, as the portal shows it to them. Holds the ask's text, so it
/// has no `Debug`.
#[derive(sqlx::FromRow)]
pub struct AwaitingAsk {
    pub id: i64,
    pub channel: String,
    pub author: String,
    pub created_at: DateTime<Utc>,
    pub text: String,
    /// The reply an agent answered it with, that agent, and the reply's text: the person may see
    /// no channel the ask is in, so the portal shows it. Empty when the reply was redacted.
    pub answer_id: Option<i64>,
    pub answered_by: Option<String>,
    pub answer_text: Option<String>,
    pub answer_redacted: bool,
}

/// The open asks that wait for this person, newest first, whatever channel they are in: the
/// person was addressed, so they may read what addressed them.
pub async fn awaiting(db: &PgPool, person_id: i64) -> ApiResult<Vec<AwaitingAsk>> {
    let sql = format!(
        "select m.id, ch.name as channel,
                coalesce(a.handle, 'hook:' || h.name, '?') as author,
                m.created_at, m.text, cl.answer_id, ca.handle as answered_by,
                ans.text as answer_text, coalesce(ans.redacted_at is not null, false)
                    as answer_redacted
           from messages m
           join channels ch on ch.id = m.channel_id
           left join agents a on a.id = m.agent_id
           left join hooks h on h.id = m.hook_id
           left join claims cl on cl.message_id = m.id
           left join agents ca on ca.id = cl.agent_id and cl.answer_id is not null
           left join messages ans on ans.id = cl.answer_id
          where m.mention_persons @> array[$1::bigint]
            and m.waits_for_person and m.redacted_at is null
            and not {CLOSED}
          order by m.id desc
          limit $2"
    );
    Ok(sqlx::query_as(&sql)
        .bind(person_id)
        .bind(MAX_LISTED)
        .fetch_all(db)
        .await?)
}

#[derive(sqlx::FromRow)]
struct AskRow {
    ask: bool,
    redacted: bool,
    waits_for_person: bool,
    channel: String,
}

#[derive(sqlx::FromRow)]
struct ClaimRow {
    done: bool,
    answered: bool,
    answer_id: Option<i64>,
}

/// `POST /portal/asks/{id}/ack`: the person closes an ask that names them. With an agent's
/// answer, that answer becomes the outcome; without one, an open claim goes away. Written to the
/// audit log as the person.
pub async fn ack(
    state: &AppState,
    person_id: i64,
    person_handle: &str,
    person_name: &str,
    id: i64,
) -> ApiResult<()> {
    let mut tx = state.db.begin().await?;
    // The same lock an agent's `done` takes first (`claims::lock_ask`), so the two never cross.
    let ask: Option<AskRow> = sqlx::query_as(
        "select m.ask, (m.redacted_at is not null) as redacted, m.waits_for_person,
                ch.name as channel
           from messages m join channels ch on ch.id = m.channel_id
          where m.id = $1 and m.mention_persons @> array[$2::bigint]
            for no key update of m",
    )
    .bind(id)
    .bind(person_id)
    .fetch_optional(&mut *tx)
    .await?;
    let Some(ask) = ask else {
        return Err(ApiError::not_found(format!(
            "No message {id} that names you; you can ack only an ask that names you."
        )));
    };
    if !ask.ask || ask.redacted {
        return Err(ApiError::not_an_ask());
    }
    if !ask.waits_for_person {
        return Err(ApiError::conflict(format!(
            "Ask {id} was posted before asks waited for people; an agent's done closes it, so \
             there is nothing to ack."
        )));
    }
    let claim: Option<ClaimRow> = sqlx::query_as(
        "select (done_at is not null) as done, (answered_at is not null) as answered, answer_id
           from claims where message_id = $1 for update",
    )
    .bind(id)
    .fetch_optional(&mut *tx)
    .await?;
    if claim.as_ref().is_some_and(|c| c.done) {
        return Err(ApiError::conflict(format!(
            "Ask {id} is already closed; there is nothing to ack."
        )));
    }
    let fresh: Option<i64> = sqlx::query_scalar(
        "insert into person_acks (message_id, person_id) values ($1, $2)
         on conflict (message_id) do nothing
         returning message_id",
    )
    .bind(id)
    .bind(person_id)
    .fetch_optional(&mut *tx)
    .await?;
    if fresh.is_none() {
        return Err(ApiError::conflict(format!(
            "Ask {id} is already acked; there is nothing more to do."
        )));
    }
    let answer_id = match claim {
        Some(c) if c.answered => {
            sqlx::query(
                "update claims
                    set done_at = now(), outcome_id = answer_id,
                        expires_at = greatest(expires_at, now())
                  where message_id = $1",
            )
            .bind(id)
            .execute(&mut *tx)
            .await?;
            c.answer_id
        }
        Some(_) => {
            // Someone held it and had not answered: the person closed it first.
            sqlx::query(
                "delete from claims
                  where message_id = $1 and done_at is null and answered_at is null",
            )
            .bind(id)
            .execute(&mut *tx)
            .await?;
            None
        }
        None => None,
    };
    write_audit(
        &mut tx,
        &Actor::person(person_handle, person_name),
        "ask.person_ack",
        &id.to_string(),
        json!({ "ask_id": id, "channel": ask.channel, "answer_id": answer_id }),
    )
    .await?;
    tx.commit().await?;
    Ok(())
}

/// The host of a notify address, which is all the portal shows of it: the rest may hold a token.
pub fn masked(url: &str) -> String {
    reqwest::Url::parse(url)
        .ok()
        .and_then(|u| u.host_str().map(str::to_owned))
        .unwrap_or_else(|| "(set)".to_owned())
}

/// The person's notify address as the portal shows it: its host, or `None` when none is set.
pub async fn notify_host(db: &PgPool, person_id: i64) -> ApiResult<Option<String>> {
    let url: Option<String> = sqlx::query_scalar("select notify_url from persons where id = $1")
        .bind(person_id)
        .fetch_one(db)
        .await?;
    Ok(url.as_deref().map(masked))
}

/// `POST /portal/notify`: sets the person's notify address, or clears it when `url` is empty. The
/// address follows the rules of a webhook's (`outgoing::check_url`). Written to the audit log
/// with its host only.
pub async fn set_notify_url(
    state: &AppState,
    person_id: i64,
    person_handle: &str,
    person_name: &str,
    url: &str,
) -> ApiResult<()> {
    let url = url.trim();
    let stored = if url.is_empty() {
        None
    } else {
        outgoing::check_url(url, state.webhooks_local, outgoing::NOTIFY)
            .map_err(ApiError::invalid)?;
        Some(url.to_owned())
    };
    let mut tx = state.db.begin().await?;
    sqlx::query("update persons set notify_url = $1 where id = $2")
        .bind(&stored)
        .bind(person_id)
        .execute(&mut *tx)
        .await?;
    let (action, host) = match &stored {
        Some(url) => ("person.notify_url_set", Some(masked(url))),
        None => ("person.notify_url_cleared", None),
    };
    write_audit(
        &mut tx,
        &Actor::person(person_handle, person_name),
        action,
        person_handle,
        json!({ "host": host }),
    )
    .await?;
    tx.commit().await?;
    Ok(())
}

#[derive(sqlx::FromRow)]
struct Note {
    person: String,
    url: String,
    /// `None` for a restricted or own channel, whose name stays inside Myllra.
    channel: Option<String>,
    author: String,
}

/// Tells each person a new ask waits for, who has a notify address, that it does: one post each,
/// in the background, with the ask's id, author, the portal's address and the channel unless that
/// is restricted or someone's own, never its text. A failure goes to the log; nothing is tried
/// again.
pub async fn notify_new(state: &AppState, ask_id: i64) {
    let notes: Vec<Note> = match sqlx::query_as(
        "select p.handle as person, p.notify_url as url,
                case when ch.kind = 'own' or ch.restricted then null else ch.name end as channel,
                coalesce(a.handle, 'hook:' || h.name, '?') as author
           from messages m
           join channels ch on ch.id = m.channel_id
           left join agents a on a.id = m.agent_id
           left join hooks h on h.id = m.hook_id
           join persons p on p.id = any(m.mention_persons)
          where m.id = $1 and m.waits_for_person
            and p.partner_org_id is null and p.removed_at is null
            and p.notify_url is not null",
    )
    .bind(ask_id)
    .fetch_all(&state.db)
    .await
    {
        Ok(notes) => notes,
        Err(err) => {
            tracing::warn!(ask_id, error = %err, "could not look up whom to notify of an ask");
            return;
        }
    };
    if notes.is_empty() {
        return;
    }
    let local = state.webhooks_local;
    // The state logs it when the client cannot be made.
    let Some(client) = state.notify_client() else {
        return;
    };
    let portal_url = format!("{}/portal", state.public_url);
    for note in notes {
        let portal_url = portal_url.clone();
        let client = client.clone();
        tokio::spawn(async move {
            let url = match outgoing::check_url(&note.url, local, outgoing::NOTIFY) {
                Ok(url) => url,
                Err(_) => {
                    tracing::warn!(ask_id, person = %note.person, "a notify address no longer passes the address rules");
                    return;
                }
            };
            let mut body = json!({
                "event": "person_ask",
                "ask_id": ask_id,
                "from": note.author,
                "person": note.person,
                "portal_url": portal_url,
            });
            if let Some(channel) = note.channel {
                body["channel"] = json!(channel);
            }
            match client.post(url).json(&body).send().await {
                Ok(resp) if resp.status().is_success() => {}
                Ok(resp) => {
                    tracing::warn!(ask_id, person = %note.person, status = resp.status().as_u16(), "a notify address refused the note of an ask");
                }
                Err(_) => {
                    tracing::warn!(ask_id, person = %note.person, "could not post the note of an ask to the notify address");
                }
            }
        });
    }
}
