//! The operator's work: persons, agents, keys and redaction. Every function here needs the
//! [`Admin`] proof that the caller showed the admin token.

use chrono::{DateTime, Utc};
use sqlx::PgConnection;

use crate::api::{
    AgentInfo, AgentResponse, CreateAgentRequest, CreateKeyRequest, CreatePersonRequest, KeyInfo,
    KeyResponse, KeysResponse, PersonInfo, PersonResponse, Who,
};

use super::super::auth::Admin;
use super::super::error::{ApiError, ApiResult, is_unique_violation};
use super::super::rules::{self, MAX_EMAIL_CHARS, MAX_KIND_CHARS, MAX_LABEL_CHARS, MAX_NAME_CHARS};
use super::super::state::AppState;
use super::super::tokens;
use super::people;

/// Held while a handle is checked and taken, so persons and agents share one namespace.
const HANDLES_LOCK: i64 = 7_586_002;

/// `GET /api/v1/admin/persons`.
pub async fn persons(state: &AppState, _: Admin) -> ApiResult<Who> {
    people::who(state, crate::api::WhoQuery::default()).await
}

/// Takes the handles lock and fails with 409 when the handle belongs to anyone, live or removed.
async fn claim_handle(conn: &mut PgConnection, handle: &str) -> ApiResult<()> {
    sqlx::query("select pg_advisory_xact_lock($1)")
        .bind(HANDLES_LOCK)
        .execute(&mut *conn)
        .await?;
    let taken: bool = sqlx::query_scalar(
        "select exists (select 1 from persons where handle = $1)
             or exists (select 1 from agents where handle = $1)",
    )
    .bind(handle)
    .fetch_one(&mut *conn)
    .await?;
    if taken {
        return Err(ApiError::conflict(format!(
            "The handle \"{handle}\" is taken by a person or an agent; pick another."
        )));
    }
    Ok(())
}

/// `POST /api/v1/admin/persons`: the person and their own channel, together.
pub async fn create_person(
    state: &AppState,
    _: Admin,
    req: CreatePersonRequest,
) -> ApiResult<PersonResponse> {
    rules::handle(&req.handle, "person's handle")?;
    rules::bounded_text(&req.name, MAX_NAME_CHARS, "name", true)?;
    if let Some(email) = &req.email {
        rules::bounded_text(email, MAX_EMAIL_CHARS, "email", true)?;
    }
    let mut tx = state.db.begin().await?;
    claim_handle(&mut tx, &req.handle).await?;
    let inserted: Result<i64, sqlx::Error> = sqlx::query_scalar(
        "insert into persons (handle, name, email) values ($1, $2, $3) returning id",
    )
    .bind(&req.handle)
    .bind(&req.name)
    .bind(&req.email)
    .fetch_one(&mut *tx)
    .await;
    let person_id = match inserted {
        Ok(id) => id,
        Err(err) if is_unique_violation(&err) => {
            return Err(ApiError::conflict(
                "That e-mail address belongs to another person; use another or none.",
            ));
        }
        Err(err) => return Err(err.into()),
    };
    sqlx::query("insert into channels (name, kind, owner_id) values ($1, 'own', $2)")
        .bind(format!("own-{}", req.handle))
        .bind(person_id)
        .execute(&mut *tx)
        .await?;
    tx.commit().await?;
    Ok(PersonResponse {
        person: PersonInfo {
            handle: req.handle,
            name: req.name,
            agents: Vec::new(),
        },
    })
}

/// `POST /api/v1/admin/agents`.
pub async fn create_agent(
    state: &AppState,
    _: Admin,
    req: CreateAgentRequest,
) -> ApiResult<AgentResponse> {
    rules::handle(&req.handle, "agent's handle")?;
    let name = req.name.unwrap_or_else(|| req.handle.clone());
    rules::bounded_text(&name, MAX_NAME_CHARS, "name", true)?;
    let kind = req.kind.unwrap_or_default();
    rules::bounded_text(&kind, MAX_KIND_CHARS, "kind", false)?;

    rules::no_nul(&req.owner, "owner")?;
    let mut tx = state.db.begin().await?;
    claim_handle(&mut tx, &req.handle).await?;
    let owner_id: Option<i64> =
        sqlx::query_scalar("select id from persons where handle = $1 and removed_at is null")
            .bind(&req.owner)
            .fetch_optional(&mut *tx)
            .await?;
    let owner_id = owner_id.ok_or_else(|| {
        ApiError::invalid(format!(
            "No person has the handle \"{}\"; make the person first.",
            req.owner
        ))
    })?;
    sqlx::query("insert into agents (handle, name, kind, owner_id) values ($1, $2, $3, $4)")
        .bind(&req.handle)
        .bind(&name)
        .bind(&kind)
        .bind(owner_id)
        .execute(&mut *tx)
        .await?;
    tx.commit().await?;
    Ok(AgentResponse {
        agent: AgentInfo {
            handle: req.handle,
            name,
            kind,
            owner: req.owner,
            last_seen_at: None,
            sessions: Vec::new(),
        },
    })
}

/// `DELETE /api/v1/admin/agents/{handle}`: marks the agent removed, revokes its keys, and drops
/// its claims that are not done, so another agent can take those asks at once.
pub async fn remove_agent(state: &AppState, _: Admin, handle: &str) -> ApiResult<()> {
    rules::no_nul(handle, "The handle")?;
    let mut tx = state.db.begin().await?;
    let agent_id: Option<i64> = sqlx::query_scalar(
        "update agents set removed_at = now()
          where handle = $1 and removed_at is null
         returning id",
    )
    .bind(handle)
    .fetch_optional(&mut *tx)
    .await?;
    let agent_id = agent_id.ok_or_else(|| {
        ApiError::not_found(format!("No live agent has the handle \"{handle}\"."))
    })?;
    sqlx::query(
        "update agent_keys set revoked_at = now() where agent_id = $1 and revoked_at is null",
    )
    .bind(agent_id)
    .execute(&mut *tx)
    .await?;
    sqlx::query("delete from claims where agent_id = $1 and done_at is null")
        .bind(agent_id)
        .execute(&mut *tx)
        .await?;
    tx.commit().await?;
    Ok(())
}

#[derive(sqlx::FromRow)]
struct KeyRow {
    id: i64,
    prefix: String,
    label: String,
    created_at: DateTime<Utc>,
    last_used_at: Option<DateTime<Utc>>,
    revoked_at: Option<DateTime<Utc>>,
}

impl KeyRow {
    fn into_info(self, agent: &str) -> KeyInfo {
        KeyInfo {
            id: self.id,
            agent: agent.to_owned(),
            prefix: self.prefix,
            label: self.label,
            created_at: self.created_at,
            last_used_at: self.last_used_at,
            revoked_at: self.revoked_at,
        }
    }
}

/// `GET /api/v1/admin/agents/{handle}/keys`: every key, revoked ones too, oldest first. Works for
/// a removed agent, so its keys can still be looked at.
pub async fn list_keys(state: &AppState, _: Admin, handle: &str) -> ApiResult<KeysResponse> {
    rules::no_nul(handle, "The handle")?;
    let agent_id: Option<i64> = sqlx::query_scalar("select id from agents where handle = $1")
        .bind(handle)
        .fetch_optional(&state.db)
        .await?;
    let agent_id = agent_id
        .ok_or_else(|| ApiError::not_found(format!("No agent has the handle \"{handle}\".")))?;
    let rows: Vec<KeyRow> = sqlx::query_as(
        "select id, prefix, label, created_at, last_used_at, revoked_at
           from agent_keys where agent_id = $1 order by id",
    )
    .bind(agent_id)
    .fetch_all(&state.db)
    .await?;
    Ok(KeysResponse {
        keys: rows.into_iter().map(|r| r.into_info(handle)).collect(),
    })
}

/// `POST /api/v1/admin/agents/{handle}/keys`: the answer holds the key, this one time.
pub async fn create_key(
    state: &AppState,
    _: Admin,
    handle: &str,
    req: CreateKeyRequest,
) -> ApiResult<KeyResponse> {
    rules::no_nul(handle, "The handle")?;
    let label = req.label.unwrap_or_default();
    rules::bounded_text(&label, MAX_LABEL_CHARS, "label", false)?;
    let agent_id: Option<i64> =
        sqlx::query_scalar("select id from agents where handle = $1 and removed_at is null")
            .bind(handle)
            .fetch_optional(&state.db)
            .await?;
    let agent_id = agent_id.ok_or_else(|| {
        ApiError::not_found(format!("No live agent has the handle \"{handle}\"."))
    })?;
    let key = tokens::new_agent_key().map_err(|err| {
        tracing::error!(error = %err, "the OS random source failed");
        ApiError::internal()
    })?;
    let row: KeyRow = sqlx::query_as(
        "insert into agent_keys (agent_id, hash, prefix, label) values ($1, $2, $3, $4)
         returning id, prefix, label, created_at, last_used_at, revoked_at",
    )
    .bind(agent_id)
    .bind(key.hash.as_slice())
    .bind(key.prefix())
    .bind(&label)
    .fetch_one(&state.db)
    .await?;
    Ok(KeyResponse {
        key: row.into_info(handle),
        secret: Some(key.value),
    })
}

/// `DELETE /api/v1/admin/keys/{id}`. Revoking a revoked key again is fine.
pub async fn revoke_key(state: &AppState, _: Admin, id: i64) -> ApiResult<()> {
    let done =
        sqlx::query("update agent_keys set revoked_at = coalesce(revoked_at, now()) where id = $1")
            .bind(id)
            .execute(&state.db)
            .await?;
    if done.rows_affected() == 0 {
        return Err(ApiError::not_found(format!("No key has the id {id}.")));
    }
    Ok(())
}

/// `POST /api/v1/admin/messages/{id}/redact`: empties the text for good; the row stays.
/// Redacting twice is fine.
pub async fn redact(state: &AppState, _: Admin, id: i64) -> ApiResult<()> {
    let redacted: Option<bool> =
        sqlx::query_scalar("select redacted_at is not null from messages where id = $1")
            .bind(id)
            .fetch_optional(&state.db)
            .await?;
    match redacted {
        None => Err(ApiError::not_found(format!("No message has the id {id}."))),
        Some(true) => Ok(()),
        Some(false) => {
            sqlx::query(
                "update messages set text = '', redacted_at = now()
                  where id = $1 and redacted_at is null",
            )
            .bind(id)
            .execute(&state.db)
            .await?;
            Ok(())
        }
    }
}
