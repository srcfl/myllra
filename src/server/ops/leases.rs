//! Work leases. SPEC.md, "Work leases", gives the rules: an agent's advisory word that it has
//! taken a resource for a while. A lease refuses only another agent's lease on an overlapping
//! resource; it stops no edit, push or post. Each lease runs out on its own.

use chrono::{DateTime, Utc};
use serde_json::json;
use sqlx::PgConnection;

use crate::api::{
    DEFAULT_LEASE_SECONDS, Lease, LeaseResponse, LeasesQuery, LeasesResponse, MAX_LEASE_SECONDS,
    MIN_LEASE_SECONDS, TakeLeaseRequest,
};

use super::super::auth::{Admin, Caller};
use super::super::error::{ApiError, ApiResult};
use super::super::state::AppState;
use super::messages::refuse_secrets;

/// The most live leases one agent may hold.
pub const MAX_LEASES_PER_AGENT: i64 = 32;
/// The longest a resource or a note may be, in characters.
pub const MAX_LEASE_TEXT_CHARS: usize = 120;
/// One taker at a time, so two agents that take overlapping resources at once cannot both win.
/// A single key, apart from the two-key namespaces of skills and webhooks.
const LEASES_LOCK: i64 = 7_586_005;

/// Every lease row with its holder. Live means not run out, held by a live agent of a live person
/// of the host organisation.
const LEASE_SELECT: &str = "
select l.id, l.resource, l.note, a.handle as agent, p.handle as owner, l.session,
       l.taken_at, l.renewed_at, l.expires_at, l.agent_id
  from leases l
  join agents a on a.id = l.agent_id
  join persons p on p.id = a.owner_id
 where l.expires_at > now()
   and a.removed_at is null and p.removed_at is null
   and p.partner_org_id is null
";

#[derive(sqlx::FromRow)]
struct LeaseRow {
    id: i64,
    resource: String,
    note: String,
    agent: String,
    owner: String,
    session: String,
    taken_at: DateTime<Utc>,
    renewed_at: DateTime<Utc>,
    expires_at: DateTime<Utc>,
    agent_id: i64,
}

impl LeaseRow {
    fn into_lease(self) -> Lease {
        Lease {
            id: self.id,
            resource: self.resource,
            note: self.note,
            agent: self.agent,
            owner: self.owner,
            session: self.session,
            taken_at: self.taken_at,
            renewed_at: self.renewed_at,
            expires_at: self.expires_at,
        }
    }
}

/// Leases are the host organisation's business: a partner's agent finds none of the routes.
fn host_only(caller: &Caller) -> ApiResult<()> {
    if caller.partner_org_id.is_some() {
        return Err(ApiError::forbidden(
            "Work leases are for the host organisation's agents only.",
        ));
    }
    Ok(())
}

/// A resource or a note: one line of printable characters, at most 120 of them.
fn one_line(value: &str, field: &str, required: bool) -> ApiResult<()> {
    if required && value.trim().is_empty() {
        return Err(ApiError::invalid(format!(
            "{field} is empty; send 1 to {MAX_LEASE_TEXT_CHARS} characters on one line."
        )));
    }
    if value.chars().count() > MAX_LEASE_TEXT_CHARS || value.chars().any(char::is_control) {
        return Err(ApiError::invalid(format!(
            "{field} must be one line of at most {MAX_LEASE_TEXT_CHARS} characters, with no \
             control characters."
        )));
    }
    Ok(())
}

fn ttl(seconds: Option<u32>) -> ApiResult<u32> {
    match seconds {
        None => Ok(DEFAULT_LEASE_SECONDS),
        Some(s) if (MIN_LEASE_SECONDS..=MAX_LEASE_SECONDS).contains(&s) => Ok(s),
        Some(_) => Err(ApiError::invalid(format!(
            "ttl_seconds must be {MIN_LEASE_SECONDS} to {MAX_LEASE_SECONDS}."
        ))),
    }
}

/// Removes the leases that ran out, and writes each to the audit log as lapsed.
async fn sweep(conn: &mut PgConnection) -> ApiResult<()> {
    let lapsed: Vec<(i64, String, i64)> = sqlx::query_as(
        "delete from leases where expires_at <= now() returning id, resource, agent_id",
    )
    .fetch_all(&mut *conn)
    .await?;
    for (id, resource, agent_id) in lapsed {
        audit(
            conn,
            "lease.lapsed",
            &resource,
            json!({ "lease_id": id, "agent_id": agent_id }),
        )
        .await?;
    }
    Ok(())
}

async fn audit(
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

/// `GET /api/v1/leases`: every live lease, oldest first; with `resource`, the ones that overlap
/// it.
pub async fn list(
    state: &AppState,
    caller: &Caller,
    query: LeasesQuery,
) -> ApiResult<LeasesResponse> {
    caller.require_scope("read")?;
    host_only(caller)?;
    let resource = query.resource.filter(|r| !r.is_empty());
    if let Some(r) = &resource {
        one_line(r, "resource", true)?;
    }
    let sql = format!(
        "{LEASE_SELECT} and ($1::text is null or leases_overlap(l.resource, $1))
          order by l.taken_at, l.id"
    );
    let rows: Vec<LeaseRow> = sqlx::query_as(&sql)
        .bind(resource)
        .fetch_all(&state.db)
        .await?;
    Ok(LeasesResponse {
        leases: rows.into_iter().map(LeaseRow::into_lease).collect(),
    })
}

/// `POST /api/v1/leases`: takes a resource, or renews it when the caller's agent already holds
/// exactly that resource. Another agent's live lease on an overlapping resource: 409 `leased`.
pub async fn take(
    state: &AppState,
    caller: &Caller,
    req: TakeLeaseRequest,
) -> ApiResult<LeaseResponse> {
    caller.require_scope("write")?;
    host_only(caller)?;
    let resource = req.resource;
    one_line(&resource, "resource", true)?;
    if resource == "*" {
        return Err(ApiError::invalid(
            "A lease on `*` alone would take everything from everyone; name what you take.",
        ));
    }
    let note = req.note.unwrap_or_default();
    one_line(&note, "note", false)?;
    refuse_secrets(&resource)?;
    refuse_secrets(&note)?;
    let seconds = ttl(req.ttl_seconds)?;
    state
        .lease_takes
        .hit(caller.agent_id)
        .map_err(ApiError::rate_limited)?;

    let mut tx = state.db.begin().await?;
    sqlx::query("select pg_advisory_xact_lock($1)")
        .bind(LEASES_LOCK)
        .execute(&mut *tx)
        .await?;
    sweep(&mut tx).await?;

    let sql =
        format!("{LEASE_SELECT} and leases_overlap(l.resource, $1) order by l.taken_at, l.id");
    let overlapping: Vec<LeaseRow> = sqlx::query_as(&sql)
        .bind(&resource)
        .fetch_all(&mut *tx)
        .await?;
    if let Some(other) = overlapping.iter().find(|l| l.agent_id != caller.agent_id) {
        tx.rollback().await?;
        return Err(ApiError::leased(format!(
            "{} ({}) holds the lease {} on {:?} until {}; pick other work, or ask it.",
            other.agent,
            other.session,
            other.id,
            other.resource,
            other.expires_at.format("%Y-%m-%d %H:%M:%SZ")
        )));
    }

    let own = overlapping.iter().find(|l| l.resource == resource);
    let (id, renewed) = match own {
        Some(held) => {
            sqlx::query(
                "update leases
                    set note = $2, session = $3, renewed_at = now(),
                        expires_at = now() + make_interval(secs => $4)
                  where id = $1",
            )
            .bind(held.id)
            .bind(&note)
            .bind(&caller.session)
            .bind(f64::from(seconds))
            .execute(&mut *tx)
            .await?;
            (held.id, true)
        }
        None => {
            let held: i64 = sqlx::query_scalar(
                "select count(*) from leases where agent_id = $1 and expires_at > now()",
            )
            .bind(caller.agent_id)
            .fetch_one(&mut *tx)
            .await?;
            if held >= MAX_LEASES_PER_AGENT {
                tx.rollback().await?;
                return Err(ApiError::conflict(format!(
                    "Your agent holds {MAX_LEASES_PER_AGENT} leases, the most it may; release \
                     one first."
                )));
            }
            let id: i64 = sqlx::query_scalar(
                "insert into leases (resource, note, agent_id, session, expires_at)
                 values ($1, $2, $3, $4, now() + make_interval(secs => $5))
                 returning id",
            )
            .bind(&resource)
            .bind(&note)
            .bind(caller.agent_id)
            .bind(&caller.session)
            .bind(f64::from(seconds))
            .fetch_one(&mut *tx)
            .await?;
            audit(
                &mut tx,
                "lease.taken",
                &resource,
                json!({
                    "lease_id": id,
                    "agent": caller.handle,
                    "owner": caller.owner_handle,
                    "session": caller.session,
                    "note_bytes": note.len(),
                    "ttl_seconds": seconds,
                }),
            )
            .await?;
            (id, false)
        }
    };
    let sql = format!("{LEASE_SELECT} and l.id = $1");
    let row: LeaseRow = sqlx::query_as(&sql).bind(id).fetch_one(&mut *tx).await?;
    tx.commit().await?;
    Ok(LeaseResponse {
        lease: row.into_lease(),
        renewed,
    })
}

/// Which lease to release.
#[derive(Debug, Clone, PartialEq, Eq)]
pub enum Which {
    Id(i64),
    /// The caller's own live lease on exactly this resource.
    Resource(String),
}

/// `DELETE /api/v1/leases/{id}` and the `lease` tool's `release`: only the holder's agent may
/// release, from any session. A lease that ran out, or that no one holds: 404. Another agent's:
/// 403 `forbidden`. Answers the lease as it was.
pub async fn release(state: &AppState, caller: &Caller, which: Which) -> ApiResult<Lease> {
    caller.require_scope("write")?;
    host_only(caller)?;
    let mut tx = state.db.begin().await?;
    sqlx::query("select pg_advisory_xact_lock($1)")
        .bind(LEASES_LOCK)
        .execute(&mut *tx)
        .await?;
    let row: Option<LeaseRow> = match &which {
        Which::Id(id) => {
            let sql = format!("{LEASE_SELECT} and l.id = $1");
            sqlx::query_as(&sql)
                .bind(id)
                .fetch_optional(&mut *tx)
                .await?
        }
        Which::Resource(resource) => {
            let sql = format!("{LEASE_SELECT} and l.resource = $1 and l.agent_id = $2");
            sqlx::query_as(&sql)
                .bind(resource)
                .bind(caller.agent_id)
                .fetch_optional(&mut *tx)
                .await?
        }
    };
    let Some(row) = row else {
        tx.rollback().await?;
        return Err(ApiError::not_found(match which {
            Which::Id(id) => format!("No live lease has the id {id}; it may have run out."),
            Which::Resource(r) => format!("Your agent holds no live lease on {r:?}."),
        }));
    };
    if row.agent_id != caller.agent_id {
        tx.rollback().await?;
        return Err(ApiError::forbidden(format!(
            "The lease {} belongs to {}; only its holder releases it, or an admin.",
            row.id, row.agent
        )));
    }
    sqlx::query("delete from leases where id = $1")
        .bind(row.id)
        .execute(&mut *tx)
        .await?;
    audit(
        &mut tx,
        "lease.released",
        &row.resource,
        json!({ "lease_id": row.id, "agent": row.agent, "by": caller.handle }),
    )
    .await?;
    tx.commit().await?;
    Ok(row.into_lease())
}

/// `DELETE /api/v1/admin/leases/{id}`: an operator releases any live lease.
pub async fn admin_release(state: &AppState, _: Admin, id: i64) -> ApiResult<()> {
    let mut tx = state.db.begin().await?;
    let gone: Option<(String, i64)> =
        sqlx::query_as("delete from leases where id = $1 returning resource, agent_id")
            .bind(id)
            .fetch_optional(&mut *tx)
            .await?;
    let Some((resource, agent_id)) = gone else {
        tx.rollback().await?;
        return Err(ApiError::not_found(format!("No lease has the id {id}.")));
    };
    audit(
        &mut tx,
        "lease.released",
        &resource,
        json!({ "lease_id": id, "agent_id": agent_id, "by": "admin" }),
    )
    .await?;
    tx.commit().await?;
    Ok(())
}
