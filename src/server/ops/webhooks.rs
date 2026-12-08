//! Outgoing webhooks: make, list and remove them. `server::outgoing` does the posting.

use chrono::{DateTime, Utc};

use crate::api::{CreateWebhookRequest, WebhookInfo, WebhookResponse, WebhooksResponse};

use super::super::auth::Caller;
use super::super::error::{ApiError, ApiResult, is_unique_violation};
use super::super::state::AppState;
use super::super::{outgoing, rules, tokens};

/// Webhooks one agent may have at most.
pub const MAX_PER_AGENT: i64 = 10;
const WEBHOOKS_LOCK_NAMESPACE: i32 = 7_586_004;

/// SQL, true when the agent of the webhook row `w` has acted since its wake: posted a message after
/// the ask, or claimed anything since. SPEC.md, "Webhooks".
macro_rules! answered {
    () => {
        "(exists (select 1 from messages m where m.agent_id = w.agent_id and m.id > w.woke_ask)
          or exists (select 1 from claims c where c.agent_id = w.agent_id
                                               and c.claimed_at >= w.woke_at))"
    };
}
pub(crate) use answered;

/// SQL, true when the webhook row `w` woke its agent for an ask at least
/// `UNANSWERED_AFTER_SECONDS` (600) ago and the agent has not answered.
macro_rules! unanswered {
    () => {
        concat!(
            "(w.woke_at is not null and w.woke_at <= now() - interval '600 seconds' and not ",
            crate::server::ops::webhooks::answered!(),
            ")"
        )
    };
}
pub(crate) use unanswered;

const SELECT: &str = concat!(
    "select w.id, a.handle as agent, w.session, w.url, w.created_at, w.last_delivered_at,
       w.failures, w.failing_since, w.last_error, w.next_try_at, w.allow_untrusted_external,
       case when u.yes then w.woke_at end as unanswered_since,
       case when u.yes then w.woke_ask end as unanswered_ask
  from webhooks w join agents a on a.id = w.agent_id
  cross join lateral (select ",
    unanswered!(),
    " as yes) u"
);

#[derive(sqlx::FromRow)]
struct Row {
    id: i64,
    agent: String,
    session: String,
    url: String,
    created_at: DateTime<Utc>,
    last_delivered_at: Option<DateTime<Utc>>,
    failures: i32,
    failing_since: Option<DateTime<Utc>>,
    last_error: Option<String>,
    next_try_at: Option<DateTime<Utc>>,
    allow_untrusted_external: bool,
    unanswered_since: Option<DateTime<Utc>>,
    unanswered_ask: Option<i64>,
}

impl From<Row> for WebhookInfo {
    fn from(r: Row) -> Self {
        Self {
            id: r.id,
            agent: r.agent,
            session: r.session,
            url: r.url,
            created_at: r.created_at,
            last_delivered_at: r.last_delivered_at,
            failures: u32::try_from(r.failures).unwrap_or(0),
            failing_since: r.failing_since,
            last_error: r.last_error,
            next_try_at: r.next_try_at,
            allow_untrusted_external: r.allow_untrusted_external,
            unanswered_since: r.unanswered_since,
            unanswered_ask: r.unanswered_ask,
        }
    }
}

/// `POST /api/v1/webhooks`: the caller's session gets a webhook. The answer holds the secret,
/// this one time.
pub async fn create(
    state: &AppState,
    caller: &Caller,
    req: CreateWebhookRequest,
) -> ApiResult<WebhookResponse> {
    caller.require_scope("read")?;
    rules::no_nul(&req.url, "url")?;
    let url = outgoing::check_url(req.url.trim(), state.webhooks_local, outgoing::WEBHOOK)
        .map_err(ApiError::invalid)?
        .to_string();
    let secret = match req.secret {
        Some(raw) => {
            rules::no_nul(&raw, "secret")?;
            let trimmed = raw.trim();
            if trimmed.chars().any(char::is_control) {
                return Err(ApiError::invalid(
                    "Webhook secret cannot contain control characters.",
                ));
            }
            let len = trimmed.chars().count();
            if !(8..=512).contains(&len) {
                return Err(ApiError::invalid(
                    "Webhook secret must be 8 to 512 characters.",
                ));
            }
            trimmed.to_owned()
        }
        None => tokens::new_webhook_secret()
            .map_err(|err| {
                tracing::error!(error = %err, "the OS random source failed");
                ApiError::internal()
            })?
            .value
            .clone(),
    };
    let authorization = match req.authorization {
        Some(raw) => {
            rules::no_nul(&raw, "authorization")?;
            let trimmed = raw.trim();
            if trimmed.is_empty() || trimmed.chars().count() > 2048 {
                return Err(ApiError::invalid(
                    "Webhook authorization header must be 1 to 2048 characters.",
                ));
            }
            if trimmed.chars().any(char::is_control)
                || axum::http::HeaderValue::from_str(trimmed).is_err()
            {
                return Err(ApiError::invalid(
                    "Webhook authorization must be a valid HTTP header value.",
                ));
            }
            Some(trimmed.to_owned())
        }
        None => None,
    };
    let stored_secret = match &state.cipher {
        Some(cipher) => {
            let aad = format!("webhook:{}:{}", caller.agent_id, caller.session);
            cipher.encrypt(&secret, aad.as_bytes()).map_err(|err| {
                tracing::error!(error = %err, "could not encrypt webhook secret");
                ApiError::internal()
            })?
        }
        None => secret.clone(),
    };
    let stored_authorization = match (&state.cipher, authorization.as_deref()) {
        (Some(cipher), Some(auth)) => {
            let aad = format!("webhook-auth:{}:{}", caller.agent_id, caller.session);
            Some(cipher.encrypt(auth, aad.as_bytes()).map_err(|err| {
                tracing::error!(error = %err, "could not encrypt webhook authorization");
                ApiError::internal()
            })?)
        }
        (None, Some(auth)) => Some(auth.to_owned()),
        (_, None) => None,
    };
    let mut tx = state.db.begin().await?;
    sqlx::query("select pg_advisory_xact_lock($1, $2)")
        .bind(WEBHOOKS_LOCK_NAMESPACE)
        .bind((caller.agent_id & 0x7fff_ffff) as i32)
        .execute(&mut *tx)
        .await?;
    let count: i64 = sqlx::query_scalar("select count(*) from webhooks where agent_id = $1")
        .bind(caller.agent_id)
        .fetch_one(&mut *tx)
        .await?;
    if count >= MAX_PER_AGENT {
        return Err(ApiError::conflict(format!(
            "An agent has at most {MAX_PER_AGENT} webhooks; remove one first."
        )));
    }
    let inserted: Result<i64, sqlx::Error> = sqlx::query_scalar(
        "insert into webhooks (agent_id, session, url, secret, auth_header, allow_untrusted_external)
         values ($1, $2, $3, $4, $5, $6)
         returning id",
    )
    .bind(caller.agent_id)
    .bind(&caller.session)
    .bind(&url)
    .bind(&stored_secret)
    .bind(&stored_authorization)
    .bind(req.allow_untrusted_external)
    .fetch_one(&mut *tx)
    .await;
    let id = match inserted {
        Ok(id) => id,
        Err(err) if is_unique_violation(&err) => {
            return Err(ApiError::conflict(format!(
                "The session \"{}\" has a webhook already; remove it first, or make this one \
                 from another session.",
                caller.session
            )));
        }
        Err(err) => return Err(err.into()),
    };
    // Publish the webhook with its cursor so delivery cannot see one without the other.
    sqlx::query(
        "insert into cursors (agent_id, session, acked_id)
         values ($1, $2, (select coalesce(max(id), 0) from messages))
         on conflict (agent_id, session) do nothing",
    )
    .bind(caller.agent_id)
    .bind(&caller.session)
    .execute(&mut *tx)
    .await?;
    let row: Row = sqlx::query_as(&format!("{SELECT} where w.id = $1"))
        .bind(id)
        .fetch_one(&mut *tx)
        .await?;
    tx.commit().await?;
    Ok(WebhookResponse {
        webhook: row.into(),
        secret: Some(secret),
    })
}

/// `GET /api/v1/webhooks`: the webhooks of every agent of the caller's person, without secrets.
pub async fn list(state: &AppState, caller: &Caller) -> ApiResult<WebhooksResponse> {
    caller.require_scope("read")?;
    let rows: Vec<Row> = sqlx::query_as(&format!("{SELECT} where a.owner_id = $1 order by w.id"))
        .bind(caller.owner_id)
        .fetch_all(&state.db)
        .await?;
    Ok(WebhooksResponse {
        webhooks: rows.into_iter().map(WebhookInfo::from).collect(),
    })
}

/// `DELETE /api/v1/webhooks/{id}`: any agent of the same person may remove it. The session's
/// cursor stays where the webhook left it, so `wait` there goes on from that point.
pub async fn remove(state: &AppState, caller: &Caller, id: i64) -> ApiResult<()> {
    caller.require_scope("read")?;
    let gone = sqlx::query(
        "delete from webhooks w using agents a
          where w.id = $1 and a.id = w.agent_id and a.owner_id = $2",
    )
    .bind(id)
    .bind(caller.owner_id)
    .execute(&state.db)
    .await?
    .rows_affected();
    if gone == 0 {
        return Err(ApiError::not_found(format!(
            "No webhook {id} of yours or of another agent of your person."
        )));
    }
    Ok(())
}
