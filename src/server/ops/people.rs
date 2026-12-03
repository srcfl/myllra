//! `me` and `who`: persons, their agents, and the sessions seen in the last day.

use chrono::{DateTime, Utc};
use sqlx::PgPool;

use crate::api::{AgentInfo, Me, PersonInfo, SessionInfo, Who};

use super::super::auth::Caller;
use super::super::error::ApiResult;
use super::super::state::AppState;
use super::claims;

#[derive(sqlx::FromRow)]
struct PersonRow {
    id: i64,
    handle: String,
    name: String,
}

#[derive(sqlx::FromRow)]
struct AgentRow {
    id: i64,
    handle: String,
    name: String,
    kind: String,
    owner_id: i64,
    owner: String,
    last_seen_at: Option<DateTime<Utc>>,
}

#[derive(sqlx::FromRow)]
struct SessionRow {
    agent_id: i64,
    session: String,
    last_seen_at: DateTime<Utc>,
}

/// Live persons with their live agents and recent sessions, by handle. `only` keeps one person.
async fn persons(db: &PgPool, only: Option<i64>) -> ApiResult<Vec<PersonInfo>> {
    let persons: Vec<PersonRow> = sqlx::query_as(
        "select id, handle, name from persons
          where removed_at is null and ($1::bigint is null or id = $1)
          order by handle",
    )
    .bind(only)
    .fetch_all(db)
    .await?;
    let agents: Vec<AgentRow> = sqlx::query_as(
        "select a.id, a.handle, a.name, a.kind, a.owner_id, p.handle as owner, a.last_seen_at
           from agents a join persons p on p.id = a.owner_id
          where a.removed_at is null and p.removed_at is null
            and ($1::bigint is null or a.owner_id = $1)
          order by a.handle",
    )
    .bind(only)
    .fetch_all(db)
    .await?;
    let agent_ids: Vec<i64> = agents.iter().map(|a| a.id).collect();
    let sessions: Vec<SessionRow> = sqlx::query_as(
        "select agent_id, session, last_seen_at from cursors
          where agent_id = any($1) and last_seen_at > now() - interval '24 hours'
          order by last_seen_at desc, session",
    )
    .bind(&agent_ids)
    .fetch_all(db)
    .await?;

    Ok(persons
        .into_iter()
        .map(|p| PersonInfo {
            agents: agents
                .iter()
                .filter(|a| a.owner_id == p.id)
                .map(|a| AgentInfo {
                    handle: a.handle.clone(),
                    name: a.name.clone(),
                    kind: a.kind.clone(),
                    owner: a.owner.clone(),
                    last_seen_at: a.last_seen_at,
                    sessions: sessions
                        .iter()
                        .filter(|s| s.agent_id == a.id)
                        .map(|s| SessionInfo {
                            session: s.session.clone(),
                            last_seen_at: s.last_seen_at,
                        })
                        .collect(),
                })
                .collect(),
            handle: p.handle,
            name: p.name,
        })
        .collect())
}

/// `GET /api/v1/who`, and the admin's list of persons.
pub async fn who(state: &AppState) -> ApiResult<Who> {
    Ok(Who {
        persons: persons(&state.db, None).await?,
    })
}

/// `GET /api/v1/me`.
pub async fn me(state: &AppState, caller: &Caller) -> ApiResult<Me> {
    let owner = persons(&state.db, Some(caller.owner_id))
        .await?
        .into_iter()
        .next()
        .unwrap_or_else(|| PersonInfo {
            handle: caller.owner_handle.clone(),
            name: caller.owner_name.clone(),
            agents: Vec::new(),
        });
    let agent = owner
        .agents
        .iter()
        .find(|a| a.handle == caller.handle)
        .cloned()
        .unwrap_or_else(|| AgentInfo {
            handle: caller.handle.clone(),
            name: caller.name.clone(),
            kind: caller.kind.clone(),
            owner: caller.owner_handle.clone(),
            last_seen_at: None,
            sessions: Vec::new(),
        });
    let follows: Vec<String> = sqlx::query_scalar(
        "select c.name from follows f join channels c on c.id = f.channel_id
          where f.agent_id = $1 order by c.name",
    )
    .bind(caller.agent_id)
    .fetch_all(&state.db)
    .await?;
    let follows_all: bool = sqlx::query_scalar("select follows_all from agents where id = $1")
        .bind(caller.agent_id)
        .fetch_one(&state.db)
        .await?;
    let open_asks = claims::open_count(state, caller).await?;
    Ok(Me {
        agent,
        owner,
        session: caller.session.clone(),
        own_channel: caller.own_channel.clone(),
        follows,
        follows_all,
        open_asks,
    })
}
