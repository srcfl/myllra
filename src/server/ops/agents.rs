//! A person's default agent (or an agent that holds the `agents` scope) managing that person's
//! own agents: create, list, describe, mint a key, revoke a key. The admin API and the portal
//! stay the ways to change who is default, remove an agent, or reach another person.

use chrono::{DateTime, Utc};
use serde_json::json;
use sqlx::PgConnection;

use crate::api::{
    AgentInfo, AgentResponse, AgentsResponse, CreateKeyRequest, CreateOwnedAgentRequest,
    CreatedOwnedAgentResponse, KeyInfo, KeyResponse, KeysResponse, UpdateAgentProfileRequest,
};

use super::super::auth::{self, Caller};
use super::super::error::{ApiError, ApiResult, is_unique_violation};
use super::super::rules::{
    self, MAX_DESCRIPTION_CHARS, MAX_KIND_CHARS, MAX_LABEL_CHARS, MAX_NAME_CHARS,
};
use super::super::state::AppState;
use super::super::tokens;
use super::{messages, people};

/// Same lock as admin, the portal and OAuth provisioning (`7_586_002`): persons and agents share
/// one namespace of handles.
const HANDLES_LOCK: i64 = 7_586_002;

async fn write_audit(
    conn: &mut PgConnection,
    action: &str,
    target: &str,
    detail: serde_json::Value,
) -> ApiResult<()> {
    sqlx::query("insert into audit_log (action, target, detail) values ($1, $2, $3)")
        .bind(action)
        .bind(target)
        .bind(detail)
        .execute(&mut *conn)
        .await?;
    Ok(())
}

/// The caller may manage its person's agents when it is that person's default, or when its
/// effective scopes include `agents`. `agents` is not a default scope.
async fn require_manager(state: &AppState, caller: &Caller) -> ApiResult<()> {
    if caller.partner_org_id.is_some() {
        return Err(ApiError::forbidden(
            "Partner organisation agents cannot manage agents or keys; contact an administrator.",
        ));
    }
    if caller.scopes.iter().any(|s| s == auth::AGENTS_SCOPE) {
        return Ok(());
    }
    let is_default: Option<bool> = sqlx::query_scalar(
        "select coalesce(default_agent_id = $1, false)
           from persons
          where id = $2 and removed_at is null",
    )
    .bind(caller.agent_id)
    .bind(caller.owner_id)
    .fetch_optional(&state.db)
    .await?;
    match is_default {
        Some(true) => Ok(()),
        Some(false) | None => Err(ApiError::forbidden(
            "Only this person's default agent, or an agent with the \"agents\" scope, \
             may manage that person's agents.",
        )),
    }
}

fn charge(state: &AppState, caller: &Caller) -> ApiResult<()> {
    state
        .agent_management
        .hit(caller.owner_id)
        .map_err(ApiError::rate_limited)
}

/// A live agent of the caller's person, or 404. Another person's agent answers the same 404.
async fn owned_agent_id(conn: &mut PgConnection, handle: &str, owner_id: i64) -> ApiResult<i64> {
    rules::no_nul(handle, "agent handle")?;
    let id: Option<i64> = sqlx::query_scalar(
        "select id from agents
          where handle = $1 and owner_id = $2 and removed_at is null",
    )
    .bind(handle)
    .bind(owner_id)
    .fetch_optional(&mut *conn)
    .await?;
    id.ok_or_else(|| {
        ApiError::not_found(format!("No live agent named \"{handle}\" belongs to you."))
    })
}

async fn agent_info(state: &AppState, caller: &Caller, handle: &str) -> ApiResult<AgentInfo> {
    let person = people::person_by_id(state, caller.owner_id).await?;
    person
        .agents
        .into_iter()
        .find(|a| a.handle == handle)
        .ok_or_else(ApiError::internal)
}

/// Scopes the new agent may have. An omitted list copies the caller's ordinary scopes and never
/// `agents`. An explicit list must be a subset of the caller's scopes, with duplicates dropped.
fn scopes_for_new_agent(caller: &Caller, requested: Option<Vec<String>>) -> ApiResult<Vec<String>> {
    let Some(requested) = requested else {
        return Ok(caller
            .scopes
            .iter()
            .filter(|s| s.as_str() != auth::AGENTS_SCOPE)
            .cloned()
            .collect());
    };
    auth::validate_scopes(&requested)?;
    let mut scopes = Vec::new();
    for scope in requested {
        if !caller.scopes.iter().any(|held| held == &scope) {
            return Err(ApiError::forbidden(format!(
                "Scope \"{scope}\" is not one you hold. A new agent can only receive scopes you \
                 hold ({}).",
                caller.scopes.join(", ")
            )));
        }
        if !scopes.iter().any(|kept| kept == &scope) {
            scopes.push(scope);
        }
    }
    Ok(scopes)
}

#[derive(sqlx::FromRow)]
struct KeyRow {
    id: i64,
    prefix: String,
    label: String,
    created_at: DateTime<Utc>,
    last_used_at: Option<DateTime<Utc>>,
    revoked_at: Option<DateTime<Utc>>,
    expires_at: Option<DateTime<Utc>>,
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
            expires_at: self.expires_at,
        }
    }
}

/// `GET /api/v1/agents`.
pub async fn list(state: &AppState, caller: &Caller) -> ApiResult<AgentsResponse> {
    require_manager(state, caller).await?;
    let person = people::person_by_id(state, caller.owner_id).await?;
    Ok(AgentsResponse {
        agents: person.agents,
    })
}

/// `POST /api/v1/agents`: a named agent of the caller's person, never the default, and one key.
/// The secret is returned once and is not written to the audit log.
pub async fn create(
    state: &AppState,
    caller: &Caller,
    req: CreateOwnedAgentRequest,
) -> ApiResult<CreatedOwnedAgentResponse> {
    require_manager(state, caller).await?;
    if req.is_default == Some(true) {
        return Err(ApiError::invalid(
            "This route never changes who is default. Leave is_default out, or send false.",
        ));
    }
    rules::handle(&req.handle, "agent's handle")?;
    let name = req
        .name
        .as_deref()
        .map(str::trim)
        .filter(|s| !s.is_empty())
        .unwrap_or(req.handle.as_str())
        .to_owned();
    rules::bounded_text(&name, MAX_NAME_CHARS, "name", true)?;
    let kind = req.kind.unwrap_or_default().trim().to_owned();
    rules::bounded_text(&kind, MAX_KIND_CHARS, "kind", false)?;
    let description = req.description.unwrap_or_default().trim().to_owned();
    rules::bounded_text(&description, MAX_DESCRIPTION_CHARS, "description", false)?;
    messages::refuse_secrets(&description)?;
    let scopes = scopes_for_new_agent(caller, req.scopes)?;
    let label = req.label.unwrap_or_else(|| "delegated".to_owned());
    rules::bounded_text(&label, MAX_LABEL_CHARS, "label", false)?;
    if let Some(exp) = req.expires_at
        && exp <= Utc::now()
    {
        return Err(ApiError::invalid("expires_at must be in the future."));
    }
    charge(state, caller)?;

    let key = tokens::new_agent_key().map_err(|err| {
        tracing::error!(error = %err, "the OS random source failed");
        ApiError::internal()
    })?;
    let prefix = key.prefix();

    let mut tx = state.db.begin().await?;
    sqlx::query("select pg_advisory_xact_lock($1)")
        .bind(HANDLES_LOCK)
        .execute(&mut *tx)
        .await?;
    let taken: bool = sqlx::query_scalar(
        "select exists (select 1 from persons where handle = $1)
             or exists (select 1 from agents where handle = $1)",
    )
    .bind(&req.handle)
    .fetch_one(&mut *tx)
    .await?;
    if taken {
        return Err(ApiError::conflict(format!(
            "The handle \"{}\" is taken by a person or an agent; pick another.",
            req.handle
        )));
    }
    let inserted: Result<i64, sqlx::Error> = sqlx::query_scalar(
        "insert into agents (handle, name, kind, description, owner_id, scopes, expires_at)
         values ($1, $2, $3, $4, $5, $6, $7)
         returning id",
    )
    .bind(&req.handle)
    .bind(&name)
    .bind(&kind)
    .bind(&description)
    .bind(caller.owner_id)
    .bind(&scopes)
    .bind(req.expires_at)
    .fetch_one(&mut *tx)
    .await;
    let agent_id = match inserted {
        Ok(id) => id,
        Err(err) if is_unique_violation(&err) => {
            return Err(ApiError::conflict(format!(
                "The handle \"{}\" is taken by a person or an agent; pick another.",
                req.handle
            )));
        }
        Err(err) => return Err(err.into()),
    };
    let row: KeyRow = sqlx::query_as(
        "insert into agent_keys (agent_id, hash, prefix, label, expires_at)
         values ($1, $2, $3, $4, $5)
         returning id, prefix, label, created_at, last_used_at, revoked_at, expires_at",
    )
    .bind(agent_id)
    .bind(key.hash.as_slice())
    .bind(&prefix)
    .bind(&label)
    .bind(req.expires_at)
    .fetch_one(&mut *tx)
    .await?;
    write_audit(
        &mut tx,
        "agent.delegate_create",
        &req.handle,
        json!({
            "actor": caller.handle,
            "owner": caller.owner_handle,
            "kind": kind,
            "description": description,
            "scopes": scopes,
            "key_id": row.id,
            "prefix": row.prefix,
            "label": label,
        }),
    )
    .await?;
    tx.commit().await?;

    let secret = key.value.clone();
    let agent = agent_info(state, caller, &req.handle).await?;
    Ok(CreatedOwnedAgentResponse {
        agent,
        key: row.into_info(&req.handle),
        secret,
    })
}

/// `PATCH /api/v1/agents/{handle}`: the routing description of one of the caller's person's agents.
pub async fn update_description(
    state: &AppState,
    caller: &Caller,
    handle: &str,
    req: UpdateAgentProfileRequest,
) -> ApiResult<AgentResponse> {
    require_manager(state, caller).await?;
    let description = req.description.trim().to_owned();
    rules::bounded_text(&description, MAX_DESCRIPTION_CHARS, "description", false)?;
    messages::refuse_secrets(&description)?;
    charge(state, caller)?;

    let mut tx = state.db.begin().await?;
    let agent_id = owned_agent_id(&mut tx, handle, caller.owner_id).await?;
    sqlx::query("update agents set description = $1 where id = $2")
        .bind(&description)
        .bind(agent_id)
        .execute(&mut *tx)
        .await?;
    write_audit(
        &mut tx,
        "agent.delegate_description",
        handle,
        json!({
            "actor": caller.handle,
            "owner": caller.owner_handle,
            "description": description,
        }),
    )
    .await?;
    tx.commit().await?;
    Ok(AgentResponse {
        agent: agent_info(state, caller, handle).await?,
    })
}

/// `GET /api/v1/agents/{handle}/keys`. Revoked keys stay in the list. No secret.
pub async fn list_keys(state: &AppState, caller: &Caller, handle: &str) -> ApiResult<KeysResponse> {
    require_manager(state, caller).await?;
    rules::no_nul(handle, "agent handle")?;
    let agent_id: Option<i64> = sqlx::query_scalar(
        "select id from agents
          where handle = $1 and owner_id = $2 and removed_at is null",
    )
    .bind(handle)
    .bind(caller.owner_id)
    .fetch_optional(&state.db)
    .await?;
    let agent_id = agent_id.ok_or_else(|| {
        ApiError::not_found(format!("No live agent named \"{handle}\" belongs to you."))
    })?;
    let rows: Vec<KeyRow> = sqlx::query_as(
        "select id, prefix, label, created_at, last_used_at, revoked_at, expires_at
           from agent_keys where agent_id = $1 order by id",
    )
    .bind(agent_id)
    .fetch_all(&state.db)
    .await?;
    Ok(KeysResponse {
        keys: rows.into_iter().map(|r| r.into_info(handle)).collect(),
    })
}

/// `POST /api/v1/agents/{handle}/keys`. The answer holds the key, this one time.
pub async fn create_key(
    state: &AppState,
    caller: &Caller,
    handle: &str,
    req: CreateKeyRequest,
) -> ApiResult<KeyResponse> {
    require_manager(state, caller).await?;
    rules::no_nul(handle, "agent handle")?;
    let label = req.label.unwrap_or_default();
    rules::bounded_text(&label, MAX_LABEL_CHARS, "label", false)?;
    if let Some(exp) = req.expires_at
        && exp <= Utc::now()
    {
        return Err(ApiError::invalid("expires_at must be in the future."));
    }
    charge(state, caller)?;

    let mut tx = state.db.begin().await?;
    let agent_id = owned_agent_id(&mut tx, handle, caller.owner_id).await?;
    let (agent_expires_at, owner_partner_org_id): (Option<DateTime<Utc>>, Option<i64>) =
        sqlx::query_as(
            "select a.expires_at, p.partner_org_id
               from agents a
               join persons p on p.id = a.owner_id
              where a.id = $1",
        )
        .bind(agent_id)
        .fetch_one(&mut *tx)
        .await?;
    if owner_partner_org_id.is_some() {
        if agent_expires_at.is_none() {
            return Err(ApiError::invalid("Partner agent has no expires_at."));
        }
        if req.expires_at.is_none() {
            return Err(ApiError::invalid(
                "Partner agent keys must have an explicit expires_at in the future; it is not inherited from the agent.",
            ));
        }
    }
    if let Some(agent_exp) = agent_expires_at {
        if agent_exp <= Utc::now() {
            return Err(ApiError::invalid(
                "Cannot create a key for an expired agent.",
            ));
        }
        if let Some(req_exp) = req.expires_at
            && req_exp > agent_exp
        {
            return Err(ApiError::invalid(
                "Key expires_at cannot exceed the agent's expires_at.",
            ));
        }
    }
    let effective_expires_at = req.expires_at.or(agent_expires_at);
    let key = tokens::new_agent_key().map_err(|err| {
        tracing::error!(error = %err, "the OS random source failed");
        ApiError::internal()
    })?;
    let prefix = key.prefix();
    let row: KeyRow = sqlx::query_as(
        "insert into agent_keys (agent_id, hash, prefix, label, expires_at)
         values ($1, $2, $3, $4, $5)
         returning id, prefix, label, created_at, last_used_at, revoked_at, expires_at",
    )
    .bind(agent_id)
    .bind(key.hash.as_slice())
    .bind(&prefix)
    .bind(&label)
    .bind(effective_expires_at)
    .fetch_one(&mut *tx)
    .await?;
    write_audit(
        &mut tx,
        "key.delegate_create",
        handle,
        json!({
            "actor": caller.handle,
            "owner": caller.owner_handle,
            "key_id": row.id,
            "prefix": row.prefix,
            "label": label,
            "expires_at": effective_expires_at,
        }),
    )
    .await?;
    tx.commit().await?;
    Ok(KeyResponse {
        key: row.into_info(handle),
        secret: Some(key.value.clone()),
    })
}

/// `DELETE /api/v1/agents/{handle}/keys/{id}`. Revoking a revoked key of that agent again is fine.
pub async fn revoke_key(state: &AppState, caller: &Caller, handle: &str, id: i64) -> ApiResult<()> {
    require_manager(state, caller).await?;
    rules::no_nul(handle, "agent handle")?;
    charge(state, caller)?;

    let mut tx = state.db.begin().await?;
    let revoked: Option<i64> = sqlx::query_scalar(
        "update agent_keys k
            set revoked_at = coalesce(k.revoked_at, now())
           from agents a
          where k.id = $1
            and k.agent_id = a.id
            and a.handle = $2
            and a.owner_id = $3
            and a.removed_at is null
         returning k.id",
    )
    .bind(id)
    .bind(handle)
    .bind(caller.owner_id)
    .fetch_optional(&mut *tx)
    .await?;
    if revoked.is_none() {
        return Err(ApiError::not_found(format!(
            "No key {id} belongs to your agent \"{handle}\"."
        )));
    }
    write_audit(
        &mut tx,
        "key.delegate_revoke",
        handle,
        json!({
            "actor": caller.handle,
            "owner": caller.owner_handle,
            "key_id": id,
        }),
    )
    .await?;
    tx.commit().await?;
    Ok(())
}
