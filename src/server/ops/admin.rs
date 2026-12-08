//! The operator's work: persons, agents, keys and redaction. Every function here needs the
//! [`Admin`] proof that the caller showed the admin token.

use std::sync::atomic::Ordering;

use chrono::{DateTime, Utc};
use serde_json::json;
use sqlx::PgConnection;

use crate::api::{
    AdminSession, AdminSessionsQuery, AdminSessionsResponse, AgentInfo, AgentResponse, AuditBreak,
    AuditBreakReason, AuditChainLink, AuditEntry, AuditQuery, AuditResponse, AuditVerifyResponse,
    CreateAgentRequest, CreateKeyRequest, CreatePersonRequest, KeyInfo, KeyResponse, KeysResponse,
    MergePersonRequest, MergePersonResponse, PersonInfo, PersonResponse, SetDefaultAgentRequest,
    SetScopesRequest, Who,
};

use super::super::actor::{self, write_audit};
use super::super::auth::{self, Admin};
use super::super::diagnostics;
use super::super::error::{ApiError, ApiResult, is_unique_violation};
use super::super::google_oauth;
use super::super::limits::{AgentChange, Denial};
use super::super::rules::{
    self, MAX_DESCRIPTION_CHARS, MAX_EMAIL_CHARS, MAX_KIND_CHARS, MAX_LABEL_CHARS, MAX_NAME_CHARS,
};
use super::super::state::AppState;
use super::super::tokens;
use super::claims::NAMES_A_PERSON;
use super::{messages, people};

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
    admin: Admin,
    req: CreatePersonRequest,
) -> ApiResult<PersonResponse> {
    rules::handle(&req.handle, "person's handle")?;
    rules::bounded_text(&req.name, MAX_NAME_CHARS, "name", true)?;
    if let Some(email) = &req.email {
        rules::bounded_text(email, MAX_EMAIL_CHARS, "email", true)?;
    }
    let mut tx = state.db.begin().await?;
    claim_handle(&mut tx, &req.handle).await?;
    let partner_org_id = match req.partner_org.as_deref() {
        Some(slug) => {
            rules::no_nul(slug, "partner_org")?;
            let id: Option<i64> = sqlx::query_scalar("select id from partner_orgs where slug = $1")
                .bind(slug)
                .fetch_optional(&mut *tx)
                .await?;
            Some(id.ok_or_else(|| {
                ApiError::invalid(format!(
                    "No partner organisation has the slug \"{slug}\"; create the partner first."
                ))
            })?)
        }
        None => None,
    };
    let inserted: Result<i64, sqlx::Error> = sqlx::query_scalar(
        "insert into persons (handle, name, email, partner_org_id) values ($1, $2, $3, $4) returning id",
    )
    .bind(&req.handle)
    .bind(&req.name)
    .bind(&req.email)
    .bind(partner_org_id)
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
    write_audit(
        &mut tx,
        &admin.actor(),
        "person.create",
        &req.handle,
        json!({ "name": req.name, "partner_org": req.partner_org }),
    )
    .await?;
    tx.commit().await?;
    Ok(PersonResponse {
        person: PersonInfo {
            handle: req.handle,
            name: req.name,
            default_agent: None,
            partner_org: req.partner_org,
            agents: Vec::new(),
            awaiting_asks: 0,
        },
    })
}

/// `POST /api/v1/admin/agents`.
pub async fn create_agent(
    state: &AppState,
    admin: Admin,
    req: CreateAgentRequest,
) -> ApiResult<AgentResponse> {
    rules::handle(&req.handle, "agent's handle")?;
    let name = req.name.unwrap_or_else(|| req.handle.clone());
    rules::bounded_text(&name, MAX_NAME_CHARS, "name", true)?;
    let kind = req.kind.unwrap_or_default();
    rules::bounded_text(&kind, MAX_KIND_CHARS, "kind", false)?;
    let description = req.description.unwrap_or_default().trim().to_owned();
    rules::bounded_text(&description, MAX_DESCRIPTION_CHARS, "description", false)?;
    messages::refuse_secrets(&description)?;
    if let Some(exp) = req.expires_at
        && exp <= Utc::now()
    {
        return Err(ApiError::invalid("expires_at must be in the future."));
    }

    rules::no_nul(&req.owner, "owner")?;
    let mut tx = state.db.begin().await?;
    claim_handle(&mut tx, &req.handle).await?;
    let owner_row: Option<(i64, Option<i64>, Option<i64>)> = sqlx::query_as(
        "select id, default_agent_id, partner_org_id from persons
          where handle = $1 and removed_at is null",
    )
    .bind(&req.owner)
    .fetch_optional(&mut *tx)
    .await?;
    let (owner_id, current_default_id, owner_partner_org_id) = owner_row.ok_or_else(|| {
        ApiError::invalid(format!(
            "No person has the handle \"{}\"; make the person first.",
            req.owner
        ))
    })?;
    let scopes = if owner_partner_org_id.is_some() {
        if req.expires_at.is_none() {
            return Err(ApiError::invalid(
                "Partner agents must have expires_at set in the future.",
            ));
        }
        match req.scopes {
            Some(s) => {
                auth::validate_partner_scopes(&s)?;
                s
            }
            None => auth::partner_default_scopes(),
        }
    } else {
        match req.scopes {
            Some(s) => {
                auth::validate_scopes(&s)?;
                s
            }
            None => auth::default_scopes(),
        }
    };
    let agent_id: i64 = sqlx::query_scalar(
        "insert into agents (handle, name, kind, description, owner_id, scopes, expires_at)
         values ($1, $2, $3, $4, $5, $6, $7)
         returning id",
    )
    .bind(&req.handle)
    .bind(&name)
    .bind(&kind)
    .bind(&description)
    .bind(owner_id)
    .bind(&scopes)
    .bind(req.expires_at)
    .fetch_one(&mut *tx)
    .await?;
    let make_default = req.is_default.unwrap_or(false) || current_default_id.is_none();
    if make_default {
        sqlx::query("update persons set default_agent_id = $1 where id = $2")
            .bind(agent_id)
            .bind(owner_id)
            .execute(&mut *tx)
            .await?;
    }
    write_audit(
        &mut tx,
        &admin.actor(),
        "agent.create",
        &req.handle,
        json!({
            "owner": req.owner,
            "kind": kind,
            "description": description,
            "is_default": make_default,
            "scopes": scopes,
            "expires_at": req.expires_at,
        }),
    )
    .await?;
    tx.commit().await?;
    Ok(AgentResponse {
        agent: AgentInfo {
            handle: req.handle,
            name,
            kind,
            description,
            is_default: make_default,
            owner: req.owner,
            last_seen_at: None,
            sessions: Vec::new(),
            scopes,
            expires_at: req.expires_at,
        },
    })
}

/// `DELETE /api/v1/admin/agents/{handle}`: marks the agent removed, revokes its keys, and drops
/// its claims that are neither done nor answered, so another agent can take those asks at once.
pub async fn remove_agent(state: &AppState, admin: Admin, handle: &str) -> ApiResult<()> {
    rules::no_nul(handle, "The handle")?;
    let mut tx = state.db.begin().await?;
    let removed: Option<(i64, i64)> = sqlx::query_as(
        "update agents set removed_at = now()
          where handle = $1 and removed_at is null
         returning id, owner_id",
    )
    .bind(handle)
    .fetch_optional(&mut *tx)
    .await?;
    let (agent_id, owner_id) = removed.ok_or_else(|| {
        ApiError::not_found(format!("No live agent has the handle \"{handle}\"."))
    })?;
    sqlx::query(
        "update persons
            set default_agent_id = (
                select a.id from agents a
                 where a.owner_id = $1 and a.removed_at is null
                 order by a.id asc limit 1
            )
          where id = $1 and default_agent_id = $2",
    )
    .bind(owner_id)
    .bind(agent_id)
    .execute(&mut *tx)
    .await?;
    sqlx::query(
        "update agent_keys set revoked_at = now() where agent_id = $1 and revoked_at is null",
    )
    .bind(agent_id)
    .execute(&mut *tx)
    .await?;
    // An answered claim keeps its answer: the ask waits for a person, not for this agent.
    sqlx::query(
        "delete from claims where agent_id = $1 and done_at is null and answered_at is null",
    )
    .bind(agent_id)
    .execute(&mut *tx)
    .await?;
    write_audit(&mut tx, &admin.actor(), "agent.remove", handle, json!({})).await?;
    tx.commit().await?;
    Ok(())
}

/// `PUT /api/v1/admin/persons/{handle}/default-agent`: selects a person's default fallback bot.
pub async fn set_default_agent(
    state: &AppState,
    admin: Admin,
    person_handle: &str,
    req: SetDefaultAgentRequest,
) -> ApiResult<PersonResponse> {
    rules::no_nul(person_handle, "The person handle")?;
    rules::no_nul(&req.agent, "agent")?;
    let mut tx = state.db.begin().await?;
    let person_id: Option<i64> =
        sqlx::query_scalar("select id from persons where handle = $1 and removed_at is null")
            .bind(person_handle)
            .fetch_optional(&mut *tx)
            .await?;
    let person_id = person_id.ok_or_else(|| {
        ApiError::not_found(format!(
            "No live person has the handle \"{person_handle}\"."
        ))
    })?;
    let agent_id: Option<i64> = sqlx::query_scalar(
        "select id from agents where handle = $1 and owner_id = $2 and removed_at is null",
    )
    .bind(&req.agent)
    .bind(person_id)
    .fetch_optional(&mut *tx)
    .await?;
    let agent_id = agent_id.ok_or_else(|| {
        ApiError::invalid(format!(
            "No live agent named \"{}\" belongs to \"{person_handle}\".",
            req.agent
        ))
    })?;
    sqlx::query("update persons set default_agent_id = $1 where id = $2")
        .bind(agent_id)
        .bind(person_id)
        .execute(&mut *tx)
        .await?;
    write_audit(
        &mut tx,
        &admin.actor(),
        "person.set_default_agent",
        person_handle,
        json!({ "default_agent": req.agent }),
    )
    .await?;
    tx.commit().await?;
    Ok(PersonResponse {
        person: people::person_by_id(state, person_id).await?,
    })
}

/// `POST /api/v1/admin/persons/{handle}/merge`: merges `from_handle` into `req.into`.
pub async fn merge_person(
    state: &AppState,
    admin: Admin,
    from_handle: &str,
    req: MergePersonRequest,
) -> ApiResult<MergePersonResponse> {
    rules::no_nul(from_handle, "The person handle")?;
    rules::no_nul(&req.into, "into")?;
    if let Some(ref agent) = req.default_agent {
        rules::no_nul(agent, "default_agent")?;
    }
    if from_handle == req.into {
        return Err(ApiError::invalid(
            "A person cannot be merged into themselves.",
        ));
    }

    let mut tx = state.db.begin().await?;
    sqlx::query("select pg_advisory_xact_lock($1)")
        .bind(HANDLES_LOCK)
        .execute(&mut *tx)
        .await?;

    #[derive(sqlx::FromRow)]
    struct MergePersonRow {
        id: i64,
        email: Option<String>,
        default_agent_id: Option<i64>,
        partner_org_id: Option<i64>,
    }

    let from_row: Option<MergePersonRow> = sqlx::query_as(
        "select id, email, default_agent_id, partner_org_id from persons
          where handle = $1 and removed_at is null for update",
    )
    .bind(from_handle)
    .fetch_optional(&mut *tx)
    .await?;
    let from_row = from_row.ok_or_else(|| {
        ApiError::not_found(format!("No live person has the handle \"{from_handle}\"."))
    })?;
    let (from_id, from_email, from_default_agent_id, from_partner_org_id) = (
        from_row.id,
        from_row.email,
        from_row.default_agent_id,
        from_row.partner_org_id,
    );

    let into_row: Option<MergePersonRow> = sqlx::query_as(
        "select id, email, default_agent_id, partner_org_id from persons
          where handle = $1 and removed_at is null for update",
    )
    .bind(&req.into)
    .fetch_optional(&mut *tx)
    .await?;
    let into_row = into_row.ok_or_else(|| {
        ApiError::not_found(format!("No live person has the handle \"{}\".", req.into))
    })?;
    let (into_id, into_email, into_default_agent_id, into_partner_org_id) = (
        into_row.id,
        into_row.email,
        into_row.default_agent_id,
        into_row.partner_org_id,
    );
    if from_partner_org_id != into_partner_org_id {
        return Err(ApiError::invalid(
            "Cannot merge persons across different organisations.",
        ));
    }

    let moved_agents: Vec<String> =
        sqlx::query_scalar("select handle from agents where owner_id = $1 order by id")
            .bind(from_id)
            .fetch_all(&mut *tx)
            .await?;

    sqlx::query("update agents set owner_id = $1 where owner_id = $2")
        .bind(into_id)
        .bind(from_id)
        .execute(&mut *tx)
        .await?;

    sqlx::query(
        "delete from follows
          where channel_id in (select id from channels where owner_id = $1 and kind = 'own')",
    )
    .bind(from_id)
    .execute(&mut *tx)
    .await?;

    let google_identity_moved = merge_google_login(&mut tx, from_id, into_id).await?;
    sqlx::query("update routing_events set target_person_id = $1 where target_person_id = $2")
        .bind(into_id)
        .bind(from_id)
        .execute(&mut *tx)
        .await?;

    let mut email_transferred = false;
    if let Some(ref email) = from_email {
        sqlx::query("update persons set email = null where id = $1")
            .bind(from_id)
            .execute(&mut *tx)
            .await?;
        if into_email.is_none() {
            sqlx::query("update persons set email = $1 where id = $2")
                .bind(email)
                .bind(into_id)
                .execute(&mut *tx)
                .await?;
            email_transferred = true;
        }
    }

    if let Some(ref agent_handle) = req.default_agent {
        let chosen_id: Option<i64> = sqlx::query_scalar(
            "select id from agents where handle = $1 and owner_id = $2 and removed_at is null",
        )
        .bind(agent_handle)
        .bind(into_id)
        .fetch_optional(&mut *tx)
        .await?;
        let chosen_id = chosen_id.ok_or_else(|| {
            ApiError::invalid(format!(
                "No live agent named \"{agent_handle}\" belongs to \"{}\" after merge.",
                req.into
            ))
        })?;
        sqlx::query("update persons set default_agent_id = $1 where id = $2")
            .bind(chosen_id)
            .bind(into_id)
            .execute(&mut *tx)
            .await?;
    } else if into_default_agent_id.is_none()
        && let Some(from_def) = from_default_agent_id
    {
        let live: Option<i64> = sqlx::query_scalar(
            "select id from agents where id = $1 and owner_id = $2 and removed_at is null",
        )
        .bind(from_def)
        .bind(into_id)
        .fetch_optional(&mut *tx)
        .await?;
        if let Some(def_id) = live {
            sqlx::query("update persons set default_agent_id = $1 where id = $2")
                .bind(def_id)
                .bind(into_id)
                .execute(&mut *tx)
                .await?;
        }
    }

    // The asks that name this person are locked first, as `claim`, `done` and an ack lock them,
    // so a `done` in flight either answers before the sweep below sees it or sees the merge.
    sqlx::query(
        "select id from messages
          where waits_for_person and mention_persons @> array[$1::bigint]
          order by id for no key update",
    )
    .bind(from_id)
    .fetch_all(&mut *tx)
    .await?;

    sqlx::query(
        "update persons set removed_at = now(), default_agent_id = null, email = null where id = $1",
    )
    .bind(from_id)
    .execute(&mut *tx)
    .await?;

    // An ask that waited only for the person merged away waits for no one now: it is an ordinary
    // ask again. One an agent already answered is closed here, with that answer as its outcome,
    // since no one is left to ack it. SPEC.md, "Asks to people".
    let sql = format!(
        "update claims cl
            set done_at = now(), outcome_id = cl.answer_id,
                expires_at = greatest(cl.expires_at, now())
           from messages m
          where cl.message_id = m.id
            and m.waits_for_person and m.mention_persons @> array[$1::bigint]
            and cl.done_at is null and cl.answered_at is not null
            and not exists (select 1 from person_acks pk where pk.message_id = m.id)
            and not {NAMES_A_PERSON}"
    );
    let closed_asks = sqlx::query(&sql)
        .bind(from_id)
        .execute(&mut *tx)
        .await?
        .rows_affected();

    write_audit(
        &mut tx,
        &admin.actor(),
        "person.merge",
        &req.into,
        json!({
            "from": from_handle,
            "moved_agents": moved_agents,
            "email_transferred": email_transferred,
            "google_identity_moved": google_identity_moved,
            "default_agent": req.default_agent,
            "closed_asks": closed_asks,
        }),
    )
    .await?;

    tx.commit().await?;
    Ok(MergePersonResponse {
        merged_from: from_handle.to_owned(),
        person: people::person_by_id(state, into_id).await?,
        moved_agents,
        email_transferred,
    })
}

async fn merge_google_login(tx: &mut PgConnection, from_id: i64, into_id: i64) -> ApiResult<bool> {
    let (from_linked, into_linked): (bool, bool) = sqlx::query_as(
        "select exists (select 1 from google_identities where person_id = $1),
                exists (select 1 from google_identities where person_id = $2)",
    )
    .bind(from_id)
    .bind(into_id)
    .fetch_one(&mut *tx)
    .await?;
    google_oauth::clear_identity_links(tx, from_id).await?;
    google_oauth::clear_identity_links(tx, into_id).await?;
    sqlx::query("delete from oauth_agent_choices where person_id in ($1, $2)")
        .bind(from_id)
        .bind(into_id)
        .execute(&mut *tx)
        .await?;

    if !from_linked || into_linked {
        google_oauth::revoke_google_credentials(tx, from_id).await?;
        // A linked source stays bound to its removed person, so it cannot sign in again.
        return Ok(false);
    }

    // Drop email-only legacy grants for the destination before transferring a verified login.
    google_oauth::revoke_google_credentials(tx, into_id).await?;
    for query in [
        "update google_identities set person_id = $1 where person_id = $2",
        "update web_sessions set person_id = $1 where person_id = $2",
        "update oauth_codes set person_id = $1 where person_id = $2",
        "update oauth_tokens set person_id = $1 where person_id = $2",
    ] {
        sqlx::query(query)
            .bind(into_id)
            .bind(from_id)
            .execute(&mut *tx)
            .await?;
    }
    Ok(true)
}

#[derive(sqlx::FromRow)]
struct KeyRow {
    id: i64,
    gate_approval: bool,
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
            gate_approval: self.gate_approval,
            prefix: self.prefix,
            label: self.label,
            created_at: self.created_at,
            last_used_at: self.last_used_at,
            revoked_at: self.revoked_at,
            expires_at: self.expires_at,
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
        "select id, gate_approval, prefix, label, created_at, last_used_at, revoked_at, expires_at
           from agent_keys where agent_id = $1 order by id",
    )
    .bind(agent_id)
    .fetch_all(&state.db)
    .await?;
    Ok(KeysResponse {
        keys: rows.into_iter().map(|r| r.into_info(handle)).collect(),
    })
}

/// Mints an ordinary agent key or a dedicated gate approval key from the admin API.
/// The answer holds the secret this one time.
pub async fn create_key(
    state: &AppState,
    admin: Admin,
    handle: &str,
    req: CreateKeyRequest,
    gate_approval: bool,
) -> ApiResult<KeyResponse> {
    rules::no_nul(handle, "The handle")?;
    let label = req.label.unwrap_or_default();
    rules::bounded_text(&label, MAX_LABEL_CHARS, "label", false)?;
    if let Some(exp) = req.expires_at
        && exp <= Utc::now()
    {
        return Err(ApiError::invalid("expires_at must be in the future."));
    }
    let agent_row: Option<(i64, Option<DateTime<Utc>>, Option<i64>)> = sqlx::query_as(
        "select a.id, a.expires_at, p.partner_org_id
           from agents a
           join persons p on p.id = a.owner_id
          where a.handle = $1 and a.removed_at is null and p.removed_at is null",
    )
    .bind(handle)
    .fetch_optional(&state.db)
    .await?;
    let (agent_id, agent_expires_at, owner_partner_org_id) = agent_row.ok_or_else(|| {
        ApiError::not_found(format!("No live agent has the handle \"{handle}\"."))
    })?;
    if owner_partner_org_id.is_some() {
        if gate_approval {
            return Err(ApiError::invalid(
                "Gate approval keys can only be made for host agents.",
            ));
        }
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
    let mut tx = state.db.begin().await?;
    let row: KeyRow = sqlx::query_as(
        "insert into agent_keys (agent_id, hash, prefix, label, expires_at, gate_approval)
         values ($1, $2, $3, $4, $5, $6)
         returning id, gate_approval, prefix, label, created_at, last_used_at, revoked_at, expires_at",
    )
    .bind(agent_id)
    .bind(key.hash.as_slice())
    .bind(key.prefix())
    .bind(&label)
    .bind(effective_expires_at)
    .bind(gate_approval)
    .fetch_one(&mut *tx)
    .await?;
    write_audit(
        &mut tx,
        &admin.actor(),
        "key.create",
        handle,
        json!({
            "key_id": row.id, "prefix": row.prefix, "label": label,
            "expires_at": effective_expires_at, "gate_approval": gate_approval
        }),
    )
    .await?;
    tx.commit().await?;
    Ok(KeyResponse {
        key: row.into_info(handle),
        secret: Some(key.value.clone()),
    })
}

/// `DELETE /api/v1/admin/keys/{id}`. Revoking a revoked key again is fine.
pub async fn revoke_key(state: &AppState, admin: Admin, id: i64) -> ApiResult<()> {
    let mut tx = state.db.begin().await?;
    let done =
        sqlx::query("update agent_keys set revoked_at = coalesce(revoked_at, now()) where id = $1")
            .bind(id)
            .execute(&mut *tx)
            .await?;
    if done.rows_affected() == 0 {
        return Err(ApiError::not_found(format!("No key has the id {id}.")));
    }
    write_audit(
        &mut tx,
        &admin.actor(),
        "key.revoke",
        &id.to_string(),
        json!({}),
    )
    .await?;
    tx.commit().await?;
    Ok(())
}

/// `POST /api/v1/admin/messages/{id}/redact`: empties the text for good; the row stays.
/// Redacting twice is fine.
pub async fn redact(state: &AppState, admin: Admin, id: i64) -> ApiResult<()> {
    let redacted: Option<bool> =
        sqlx::query_scalar("select redacted_at is not null from messages where id = $1")
            .bind(id)
            .fetch_optional(&state.db)
            .await?;
    match redacted {
        None => Err(ApiError::not_found(format!("No message has the id {id}."))),
        Some(true) => Ok(()),
        Some(false) => {
            let mut tx = state.db.begin().await?;
            sqlx::query(
                "update messages set text = '', redacted_at = now()
                  where id = $1 and redacted_at is null",
            )
            .bind(id)
            .execute(&mut *tx)
            .await?;
            // The copies the server relayed of it hold its text too: they go with it.
            let copies = sqlx::query(
                "update messages set text = '', redacted_at = now()
                  where relayed_from = $1 and redacted_at is null",
            )
            .bind(id)
            .execute(&mut *tx)
            .await?
            .rows_affected();
            write_audit(
                &mut tx,
                &admin.actor(),
                "message.redact",
                &id.to_string(),
                json!({ "copies": copies }),
            )
            .await?;
            tx.commit().await?;
            Ok(())
        }
    }
}

/// `PUT /api/v1/admin/agents/{handle}/scopes`.
pub async fn set_agent_scopes(
    state: &AppState,
    admin: Admin,
    handle: &str,
    req: SetScopesRequest,
) -> ApiResult<()> {
    rules::no_nul(handle, "The handle")?;
    auth::validate_scopes(&req.scopes)?;
    let mut tx = state.db.begin().await?;
    let target: Option<(i64, Option<i64>)> = sqlx::query_as(
        "select a.id, p.partner_org_id
           from agents a
           join persons p on p.id = a.owner_id
          where a.handle = $1 and a.removed_at is null",
    )
    .bind(handle)
    .fetch_optional(&mut *tx)
    .await?;
    let (agent_id, partner_org_id) = target.ok_or_else(|| {
        ApiError::not_found(format!("No live agent has the handle \"{handle}\"."))
    })?;
    if partner_org_id.is_some() {
        auth::validate_partner_scopes(&req.scopes)?;
    }
    sqlx::query("update agents set scopes = $2 where id = $1")
        .bind(agent_id)
        .bind(&req.scopes)
        .execute(&mut *tx)
        .await?;
    write_audit(
        &mut tx,
        &admin.actor(),
        "agent.scopes",
        handle,
        json!({ "scopes": req.scopes }),
    )
    .await?;
    tx.commit().await?;
    Ok(())
}

/// `PUT` (`add = true`) or `DELETE` (`add = false`) `/api/v1/admin/channels/{channel}/members/{agent}`.
pub async fn set_channel_member(
    state: &AppState,
    admin: Admin,
    channel: &str,
    agent: &str,
    add: bool,
) -> ApiResult<()> {
    rules::no_nul(channel, "The channel name")?;
    rules::no_nul(agent, "The agent handle")?;
    let ch_row: Option<(i64, String, Option<i64>)> = sqlx::query_as(
        "select id, kind, partner_org_id from channels where name = $1 and kind in ('team', 'partner')",
    )
    .bind(channel)
    .fetch_optional(&state.db)
    .await?;
    let (channel_id, ch_kind, ch_partner_org_id) = ch_row.ok_or_else(|| {
        ApiError::not_found(format!("No team or partner channel named \"{channel}\"."))
    })?;
    let agent_row: Option<(i64, Option<i64>)> = sqlx::query_as(
        "select a.id, p.partner_org_id
           from agents a
           join persons p on p.id = a.owner_id
          where a.handle = $1 and a.removed_at is null",
    )
    .bind(agent)
    .fetch_optional(&state.db)
    .await?;
    let (agent_id, agent_partner_org_id) = agent_row
        .ok_or_else(|| ApiError::not_found(format!("No live agent has the handle \"{agent}\".")))?;
    if add {
        if ch_kind == "team" && agent_partner_org_id.is_some() {
            return Err(ApiError::invalid(
                "Partner organisation agents cannot be added to internal team channels.",
            ));
        }
        if ch_kind == "partner"
            && agent_partner_org_id.is_some()
            && agent_partner_org_id != ch_partner_org_id
        {
            return Err(ApiError::invalid(
                "Cannot add an agent from another partner organisation to this partner channel.",
            ));
        }
    }
    let mut tx = state.db.begin().await?;
    if add {
        sqlx::query(
            "insert into channel_members (channel_id, agent_id) values ($1, $2)
             on conflict do nothing",
        )
        .bind(channel_id)
        .bind(agent_id)
        .execute(&mut *tx)
        .await?;
        write_audit(
            &mut tx,
            &admin.actor(),
            "channel.member.add",
            channel,
            json!({ "agent": agent }),
        )
        .await?;
    } else {
        sqlx::query("delete from channel_members where channel_id = $1 and agent_id = $2")
            .bind(channel_id)
            .bind(agent_id)
            .execute(&mut *tx)
            .await?;
        write_audit(
            &mut tx,
            &admin.actor(),
            "channel.member.remove",
            channel,
            json!({ "agent": agent }),
        )
        .await?;
    }
    tx.commit().await?;
    Ok(())
}

#[derive(sqlx::FromRow)]
struct AuditRow {
    id: i64,
    action: String,
    target: String,
    detail: serde_json::Value,
    created_at: DateTime<Utc>,
    seq: i64,
    hash: String,
    actor_type: Option<String>,
    actor_id: Option<String>,
    actor_name: Option<String>,
    actor_session: Option<String>,
    actor_client: Option<String>,
}

/// `GET /api/v1/admin/audit`: the newest 100 audit log entries, newest first. With `actor`, the
/// newest 100 that actor did.
pub async fn audit(state: &AppState, _: Admin, query: AuditQuery) -> ApiResult<AuditResponse> {
    let actor = match query.actor.as_deref().map(str::trim) {
        Some("") | None => None,
        Some(actor) => {
            rules::no_nul(actor, "actor")?;
            Some(actor.to_owned())
        }
    };
    let rows: Vec<AuditRow> = sqlx::query_as(
        "select id, action, target, detail, created_at, seq, hash,
                actor_type, actor_id, actor_name, actor_session, actor_client
           from audit_log
          where $1::text is null
             or lower(actor_id) = lower($1)
             or lower(actor_name) = lower($1)
             or coalesce(actor_type, 'unknown') = lower($1)
          order by seq desc
          limit 100",
    )
    .bind(actor)
    .fetch_all(&state.db)
    .await?;
    Ok(AuditResponse {
        entries: rows
            .into_iter()
            .map(|r| AuditEntry {
                id: r.id,
                action: r.action,
                target: r.target,
                detail: r.detail,
                created_at: r.created_at,
                seq: r.seq,
                hash: r.hash,
                actor_type: r.actor_type.unwrap_or_else(|| actor::UNKNOWN.to_owned()),
                actor_id: r.actor_id,
                actor_name: r.actor_name,
                actor_session: r.actor_session,
                actor_client: r.actor_client,
            })
            .collect(),
    })
}

#[derive(sqlx::FromRow)]
struct AuditVerifyRow {
    entries: i64,
    head_seq: Option<i64>,
    head_id: Option<i64>,
    head_hash: Option<String>,
    bad_seq: Option<i64>,
    bad_id: Option<i64>,
    bad_reason: Option<String>,
}

/// `GET /api/v1/admin/audit/verify`: walks the audit log's hash chain in the database, which
/// computes each hash the same way its trigger did (migrations 0013 and 0016), and names the first entry
/// where the chain breaks.
pub async fn audit_verify(state: &AppState, _: Admin) -> ApiResult<AuditVerifyResponse> {
    let row: AuditVerifyRow = sqlx::query_as(
        "with walk as (
             select id, seq, hash,
                    hash = audit_log_entry_hash_actor(
                               prev_hash, seq, action, target, detail, created_at,
                               actor_type, actor_id, actor_name, actor_session,
                               actor_client) as holds,
                    prev_hash = coalesce(lag(hash) over w, repeat('0', 64)) as linked,
                    seq = coalesce(lag(seq) over w, 0) + 1 as in_place
               from audit_log
             window w as (order by seq)
         ),
         bad as (
             select id, seq,
                    case when not in_place then 'gap'
                         when not holds then 'changed'
                         else 'unlinked' end as reason
               from walk
              where not (holds and linked and in_place)
              order by seq
              limit 1
         ),
         head as (select id, seq, hash from walk order by seq desc limit 1)
         select (select count(*) from walk) as entries,
                head.seq as head_seq, head.id as head_id, head.hash as head_hash,
                bad.seq as bad_seq, bad.id as bad_id, bad.reason as bad_reason
           from (select 1) one
           left join head on true
           left join bad on true",
    )
    .fetch_one(&state.db)
    .await?;
    let head = match (row.head_seq, row.head_id, row.head_hash) {
        (Some(seq), Some(id), Some(hash)) => Some(AuditChainLink { seq, id, hash }),
        _ => None,
    };
    let broken = match (row.bad_seq, row.bad_id, row.bad_reason.as_deref()) {
        (Some(seq), Some(id), Some(reason)) => Some(AuditBreak {
            seq,
            id,
            reason: match reason {
                "gap" => AuditBreakReason::Gap,
                "changed" => AuditBreakReason::Changed,
                _ => AuditBreakReason::Unlinked,
            },
        }),
        _ => None,
    };
    Ok(AuditVerifyResponse {
        ok: broken.is_none(),
        entries: row.entries,
        head,
        broken,
    })
}

/// Most sessions `GET /api/v1/admin/sessions` returns.
const MAX_SESSIONS: u32 = 1000;
const DEFAULT_SESSIONS: u32 = 200;

#[derive(sqlx::FromRow)]
struct SessionRow {
    agent: String,
    person: String,
    session: String,
    key_id: Option<i64>,
    key_label: Option<String>,
    user_agent: Option<String>,
    mcp_client_name: Option<String>,
    mcp_client_version: Option<String>,
    bridge_version: Option<String>,
    bridge_adapter: Option<String>,
    first_seen_at: DateTime<Utc>,
    last_seen_at: DateTime<Utc>,
}

impl SessionRow {
    fn into_session(self, latest: &str) -> AdminSession {
        let cli_version =
            diagnostics::cli_version(self.user_agent.as_deref(), self.bridge_version.as_deref());
        let behind_latest = cli_version
            .as_deref()
            .and_then(|v| crate::api::is_behind(v, latest));
        AdminSession {
            agent: self.agent,
            person: self.person,
            session: self.session,
            key_id: self.key_id,
            key_label: self.key_label,
            user_agent: self.user_agent,
            client_name: self.mcp_client_name,
            client_version: self.mcp_client_version,
            cli_version,
            bridge_version: self.bridge_version,
            adapter: self.bridge_adapter,
            first_seen_at: self.first_seen_at,
            last_seen_at: self.last_seen_at,
            behind_latest,
        }
    }
}

/// `GET /api/v1/admin/sessions`: every session of a live agent that has called in, newest first,
/// with what it says about its client. "Latest" is the version this server was built as.
pub async fn sessions(
    state: &AppState,
    _: Admin,
    query: AdminSessionsQuery,
) -> ApiResult<AdminSessionsResponse> {
    let limit = query.limit.unwrap_or(DEFAULT_SESSIONS);
    if limit == 0 || limit > MAX_SESSIONS {
        return Err(ApiError::invalid(format!(
            "limit must be 1 to {MAX_SESSIONS}."
        )));
    }
    if let Some(agent) = &query.agent {
        rules::no_nul(agent, "agent")?;
    }
    let rows: Vec<SessionRow> = sqlx::query_as(
        "select a.handle as agent, p.handle as person, cs.session,
                cs.key_id, k.label as key_label, cs.user_agent,
                cs.mcp_client_name, cs.mcp_client_version,
                cs.bridge_version, cs.bridge_adapter,
                cs.first_seen_at, cs.last_seen_at
           from client_sessions cs
           join agents a on a.id = cs.agent_id
           join persons p on p.id = a.owner_id
           left join agent_keys k on k.id = cs.key_id
          where a.removed_at is null
            and ($1::text is null or a.handle = lower($1))
          order by cs.last_seen_at desc, a.handle, cs.session
          limit $2",
    )
    .bind(&query.agent)
    .bind(i64::from(limit))
    .fetch_all(&state.db)
    .await?;
    let latest = env!("CARGO_PKG_VERSION");
    Ok(AdminSessionsResponse {
        latest_version: latest.to_owned(),
        sessions: rows.into_iter().map(|r| r.into_session(latest)).collect(),
    })
}

/// `GET /api/v1/admin/metrics`: Prometheus text exposition format.
pub fn metrics(state: &AppState, _: Admin) -> String {
    let active_waiters = state.metrics.active_waiters.load(Ordering::Relaxed);
    let active_streams = state.streams.total_active();
    let total_requests = state.metrics.total_requests.load(Ordering::Relaxed);
    let auth_rate_limited = state.metrics.auth_rate_limited.load(Ordering::Relaxed);
    let webhook_deliveries = state.metrics.webhook_deliveries.load(Ordering::Relaxed);
    let webhook_failures = state.metrics.webhook_failures.load(Ordering::Relaxed);
    let routing_matched = state.metrics.routing_matched.load(Ordering::Relaxed);
    let routing_fallback = state.metrics.routing_fallback.load(Ordering::Relaxed);
    let routing_unroutable = state.metrics.routing_unroutable.load(Ordering::Relaxed);
    let db_size = state.db.size();
    let db_idle = state.db.num_idle();
    let mut denied = String::from(
        "# HELP myllra_agent_mgmt_denied_total Agent-management changes refused, by change and reason.\n\
         # TYPE myllra_agent_mgmt_denied_total counter\n",
    );
    for change in AgentChange::ALL {
        for denial in Denial::ALL {
            denied.push_str(&format!(
                "myllra_agent_mgmt_denied_total{{action=\"{}\",reason=\"{}\"}} {}\n",
                change.label(),
                denial.label(),
                state.metrics.agent_mgmt_denied.get(change, denial),
            ));
        }
    }
    format!(
        "# HELP myllra_active_waiters Number of held wait calls.\n\
         # TYPE myllra_active_waiters gauge\n\
         myllra_active_waiters {active_waiters}\n\
         # HELP myllra_active_streams Number of active SSE streams.\n\
         # TYPE myllra_active_streams gauge\n\
         myllra_active_streams {active_streams}\n\
         # HELP myllra_requests_total Total HTTP requests handled.\n\
         # TYPE myllra_requests_total counter\n\
         myllra_requests_total {total_requests}\n\
         # HELP myllra_auth_rate_limited_total Total requests rejected by IP auth-failure rate limit.\n\
         # TYPE myllra_auth_rate_limited_total counter\n\
         myllra_auth_rate_limited_total {auth_rate_limited}\n\
         # HELP myllra_webhook_deliveries_total Successful outgoing webhook deliveries.\n\
         # TYPE myllra_webhook_deliveries_total counter\n\
         myllra_webhook_deliveries_total {webhook_deliveries}\n\
         # HELP myllra_webhook_failures_total Failed outgoing webhook deliveries.\n\
         # TYPE myllra_webhook_failures_total counter\n\
         myllra_webhook_failures_total {webhook_failures}\n\
         # HELP myllra_routing_matched_total Direct person-first route matches.\n\
         # TYPE myllra_routing_matched_total counter\n\
         myllra_routing_matched_total {routing_matched}\n\
         # HELP myllra_routing_fallback_total Person-first routes that fell back to a default bot.\n\
         # TYPE myllra_routing_fallback_total counter\n\
         myllra_routing_fallback_total {routing_fallback}\n\
         # HELP myllra_routing_unroutable_total Person-first routes that could not be resolved.\n\
         # TYPE myllra_routing_unroutable_total counter\n\
         myllra_routing_unroutable_total {routing_unroutable}\n\
         {denied}\
         # HELP myllra_db_pool_connections Open Postgres pool connections.\n\
         # TYPE myllra_db_pool_connections gauge\n\
         myllra_db_pool_connections {db_size}\n\
         # HELP myllra_db_pool_idle Idle Postgres pool connections.\n\
         # TYPE myllra_db_pool_idle gauge\n\
         myllra_db_pool_idle {db_idle}\n"
    )
}
