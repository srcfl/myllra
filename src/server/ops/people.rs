//! `me` and `who`: persons, their agents, and the sessions seen in the last day with their
//! skills.

use chrono::{DateTime, Utc};
use sqlx::PgPool;

use crate::api::{
    AgentInfo, AgentResponse, Me, PersonAgent, PersonAgents, PersonInfo, SessionInfo, Skill,
    UpdateAgentProfileRequest, Who, WhoQuery,
};

use super::super::auth::Caller;
use super::super::error::{ApiError, ApiResult};
use super::super::rules::{self, MAX_DESCRIPTION_CHARS};
use super::super::state::AppState;
use super::claims::{self, CLOSED};
use super::{messages, skills};

#[derive(sqlx::FromRow)]
struct PersonRow {
    id: i64,
    handle: String,
    name: String,
    default_agent_id: Option<i64>,
    partner_org: Option<String>,
}

#[derive(sqlx::FromRow)]
struct AgentRow {
    id: i64,
    handle: String,
    name: String,
    kind: String,
    description: String,
    owner_id: i64,
    owner: String,
    last_seen_at: Option<DateTime<Utc>>,
    scopes: Vec<String>,
    expires_at: Option<DateTime<Utc>>,
}

#[derive(sqlx::FromRow)]
struct SessionRow {
    agent_id: i64,
    session: String,
    last_seen_at: DateTime<Utc>,
    unanswered_since: Option<DateTime<Utc>>,
}

#[derive(sqlx::FromRow)]
struct SkillRow {
    agent_id: i64,
    session: String,
    name: String,
    about: String,
}

/// Live persons with their live agents and recent sessions, by handle. `only` keeps one person;
/// `skill` keeps the sessions that have it, and only the agents and persons those belong to.
/// `viewer` is the caller who asks, whose view limits `awaiting_asks`; `None` for the admin.
async fn persons(
    db: &PgPool,
    only: Option<i64>,
    partner_org_filter: Option<i64>,
    skill: Option<&str>,
    viewer: Option<&Caller>,
) -> ApiResult<Vec<PersonInfo>> {
    let persons_fut = sqlx::query_as::<_, PersonRow>(
        "select p.id, p.handle, p.name, p.default_agent_id, po.slug as partner_org
           from persons p
           left join partner_orgs po on po.id = p.partner_org_id
          where p.removed_at is null
            and ($1::bigint is null or p.id = $1)
            and ($2::bigint is null or p.partner_org_id = $2)
          order by p.handle",
    )
    .bind(only)
    .bind(partner_org_filter)
    .fetch_all(db);
    let agents_fut = sqlx::query_as::<_, AgentRow>(
        "select a.id, a.handle, a.name, a.kind, a.description, a.owner_id, p.handle as owner,
                a.last_seen_at, a.scopes, a.expires_at
           from agents a join persons p on p.id = a.owner_id
          where a.removed_at is null and p.removed_at is null
            and ($1::bigint is not null or a.expires_at is null or a.expires_at > now())
            and ($1::bigint is null or a.owner_id = $1)
            and ($2::bigint is null or p.partner_org_id = $2)
          order by a.handle",
    )
    .bind(only)
    .bind(partner_org_filter)
    .fetch_all(db);
    let (persons, agents) = tokio::try_join!(persons_fut, agents_fut)?;
    let agent_ids: Vec<i64> = agents.iter().map(|a| a.id).collect();
    let sessions_fut = sqlx::query_as::<_, SessionRow>(concat!(
        "select c.agent_id, c.session, c.last_seen_at,
                case when ",
        super::webhooks::unanswered!(),
        " then w.woke_at end as unanswered_since
           from cursors c
           left join webhooks w on w.agent_id = c.agent_id and w.session = c.session
          where c.agent_id = any($1) and c.last_seen_at > now() - interval '24 hours'
          order by c.last_seen_at desc, c.session"
    ))
    .bind(&agent_ids)
    .fetch_all(db);
    let skills_fut = sqlx::query_as::<_, SkillRow>(
        "select agent_id, session, name, about from skills
          where agent_id = any($1) order by name",
    )
    .bind(&agent_ids)
    .fetch_all(db);
    let person_ids: Vec<i64> = persons.iter().map(|p| p.id).collect();
    let awaiting_fut = awaiting_counts(db, &person_ids, viewer);
    let (sessions, skill_rows, awaiting) =
        tokio::try_join!(sessions_fut, skills_fut, awaiting_fut)?;

    let session_info = |s: &SessionRow| SessionInfo {
        session: s.session.clone(),
        last_seen_at: s.last_seen_at,
        unanswered_since: s.unanswered_since,
        skills: skill_rows
            .iter()
            .filter(|k| k.agent_id == s.agent_id && k.session == s.session)
            .map(|k| Skill {
                name: k.name.clone(),
                about: k.about.clone(),
            })
            .collect(),
    };
    let wanted = |s: &SessionInfo| match skill {
        None => true,
        Some(name) => s.skills.iter().any(|k| k.name == name),
    };
    let mut out = Vec::new();
    for p in persons {
        let mut person_agents = Vec::new();
        let mut default_agent = None;
        for a in agents.iter().filter(|a| a.owner_id == p.id) {
            let is_default = p.default_agent_id == Some(a.id);
            if is_default {
                default_agent = Some(a.handle.clone());
            }
            let agent_sessions: Vec<SessionInfo> = sessions
                .iter()
                .filter(|s| s.agent_id == a.id)
                .map(session_info)
                .filter(wanted)
                .collect();
            if skill.is_some() && agent_sessions.is_empty() {
                continue;
            }
            person_agents.push(AgentInfo {
                handle: a.handle.clone(),
                name: a.name.clone(),
                kind: a.kind.clone(),
                description: a.description.clone(),
                is_default,
                owner: a.owner.clone(),
                last_seen_at: a.last_seen_at,
                sessions: agent_sessions,
                scopes: a.scopes.clone(),
                expires_at: a.expires_at,
            });
        }
        if skill.is_some() && person_agents.is_empty() {
            continue;
        }
        out.push(PersonInfo {
            handle: p.handle,
            name: p.name,
            default_agent,
            partner_org: p.partner_org,
            agents: person_agents,
            awaiting_asks: awaiting
                .iter()
                .find(|(id, _)| *id == p.id)
                .map_or(0, |(_, n)| *n),
        });
    }
    Ok(out)
}

/// For each of these persons that some open ask waits for, how many: asks that wait for them,
/// that no agent's `done` closed and they did not ack yet. A count, never what the asks say. A
/// `viewer` counts only asks in channels its agent may see, and every ask that waits for its own
/// person, so the count shows nothing of a channel it cannot read.
async fn awaiting_counts(
    db: &PgPool,
    person_ids: &[i64],
    viewer: Option<&Caller>,
) -> Result<Vec<(i64, i64)>, sqlx::Error> {
    if person_ids.is_empty() {
        return Ok(Vec::new());
    }
    let sql = format!(
        "select pid, count(*) from messages m
           join channels ch on ch.id = m.channel_id
           cross join lateral unnest(m.mention_persons) as pid
          where m.mention_persons && $1 and pid = any($1)
            and m.waits_for_person and m.redacted_at is null
            and not {CLOSED}
            and exists (select 1 from persons q
                         where q.id = pid and q.partner_org_id is null and q.removed_at is null)
            and ($2::bigint is null or pid = $3
                 or agent_can_see_channel($2, $3, ch.id, ch.kind, ch.owner_id, ch.restricted))
          group by pid"
    );
    sqlx::query_as(&sql)
        .bind(person_ids)
        .bind(viewer.map(|c| c.agent_id))
        .bind(viewer.map(|c| c.owner_id))
        .fetch_all(db)
        .await
}

#[derive(sqlx::FromRow)]
struct CatalogPerson {
    id: i64,
    handle: String,
    name: String,
    default_agent_id: Option<i64>,
}

#[derive(sqlx::FromRow)]
struct CatalogAgent {
    id: i64,
    owner_id: i64,
    handle: String,
    kind: String,
    description: String,
}

/// The agents of these persons as a sender needs them to pick one: handle, kind, description,
/// whether it is the default, and the skills of its sessions seen in the last day. No scopes, no
/// sessions, no times. In the order of `person_ids`; a person who is gone is left out.
pub async fn catalog(db: &PgPool, person_ids: &[i64]) -> ApiResult<Vec<PersonAgents>> {
    if person_ids.is_empty() {
        return Ok(Vec::new());
    }
    let persons_fut = sqlx::query_as::<_, CatalogPerson>(
        "select id, handle, name, default_agent_id from persons
          where id = any($1) and removed_at is null",
    )
    .bind(person_ids)
    .fetch_all(db);
    let agents_fut = sqlx::query_as::<_, CatalogAgent>(
        "select id, owner_id, handle, kind, description from agents
          where owner_id = any($1) and removed_at is null
            and (expires_at is null or expires_at > now())
          order by handle",
    )
    .bind(person_ids)
    .fetch_all(db);
    let skills_fut = sqlx::query_as::<_, (i64, String)>(
        "select distinct k.agent_id, k.name from skills k
           join cursors c on c.agent_id = k.agent_id and c.session = k.session
           join agents a on a.id = k.agent_id
          where a.owner_id = any($1) and c.last_seen_at > now() - interval '24 hours'
          order by k.name",
    )
    .bind(person_ids)
    .fetch_all(db);
    let (persons, agents, skills) = tokio::try_join!(persons_fut, agents_fut, skills_fut)?;
    let mut out = Vec::new();
    for id in person_ids {
        let Some(p) = persons.iter().find(|p| p.id == *id) else {
            continue;
        };
        if out.iter().any(|o: &PersonAgents| o.person == p.handle) {
            continue;
        }
        let mut default_agent = None;
        let mut list = Vec::new();
        for a in agents.iter().filter(|a| a.owner_id == p.id) {
            let is_default = p.default_agent_id == Some(a.id);
            if is_default {
                default_agent = Some(a.handle.clone());
            }
            list.push(PersonAgent {
                handle: a.handle.clone(),
                kind: a.kind.clone(),
                description: a.description.clone(),
                is_default,
                skills: skills
                    .iter()
                    .filter(|(agent_id, _)| *agent_id == a.id)
                    .map(|(_, name)| name.clone())
                    .collect(),
            });
        }
        out.push(PersonAgents {
            person: p.handle.clone(),
            name: p.name.clone(),
            default_agent,
            agents: list,
        });
    }
    Ok(out)
}

/// `GET /api/v1/persons/{person}/agents`: one person's agents, as [`catalog`] gives them. A
/// partner caller sees only persons of its own organisation; any other is not there (404), as in
/// `who`.
pub async fn agents_of(state: &AppState, caller: &Caller, person: &str) -> ApiResult<PersonAgents> {
    caller.require_scope("read")?;
    rules::no_nul(person, "The person")?;
    let handle = person.trim().trim_start_matches('@').to_ascii_lowercase();
    let id: Option<i64> = sqlx::query_scalar(
        "select id from persons
          where handle = $1 and removed_at is null
            and ($2::bigint is null or partner_org_id = $2)",
    )
    .bind(&handle)
    .bind(caller.partner_org_id)
    .fetch_optional(&state.db)
    .await?;
    let not_there = || {
        ApiError::not_found(format!(
            "No person @{handle}; call who to list the people and their handles."
        ))
    };
    let id = id.ok_or_else(not_there)?;
    catalog(&state.db, &[id])
        .await?
        .into_iter()
        .next()
        .ok_or_else(not_there)
}

pub async fn person_by_id(state: &AppState, person_id: i64) -> ApiResult<PersonInfo> {
    persons(&state.db, Some(person_id), None, None, None)
        .await?
        .into_iter()
        .next()
        .ok_or_else(ApiError::internal)
}

/// `GET /api/v1/admin/persons` (unscoped directory).
pub async fn who(state: &AppState, query: WhoQuery) -> ApiResult<Who> {
    who_for(state, None, query).await
}

/// `GET /api/v1/who`: host callers see everyone; partner callers only see persons in their own org.
pub async fn who_scoped(state: &AppState, caller: &Caller, query: WhoQuery) -> ApiResult<Who> {
    who_for(state, Some(caller), query).await
}

async fn who_for(state: &AppState, caller: Option<&Caller>, query: WhoQuery) -> ApiResult<Who> {
    if let Some(name) = &query.skill {
        rules::skill_name(name)?;
    }
    Ok(Who {
        persons: persons(
            &state.db,
            None,
            caller.and_then(|c| c.partner_org_id),
            query.skill.as_deref(),
            caller,
        )
        .await?,
    })
}

/// `GET /api/v1/me`.
pub async fn me(state: &AppState, caller: &Caller) -> ApiResult<Me> {
    let owner_fut =
        async { persons(&state.db, Some(caller.owner_id), None, None, Some(caller)).await };
    let follows_fut = async {
        Ok::<_, super::super::error::ApiError>(
            sqlx::query_scalar::<_, String>(
                "select c.name from follows f join channels c on c.id = f.channel_id
                  where f.agent_id = $1 order by c.name",
            )
            .bind(caller.agent_id)
            .fetch_all(&state.db)
            .await?,
        )
    };
    let follows_all_fut = async {
        Ok::<_, super::super::error::ApiError>(
            sqlx::query_scalar::<_, bool>("select follows_all from agents where id = $1")
                .bind(caller.agent_id)
                .fetch_one(&state.db)
                .await?,
        )
    };
    let open_asks_fut = claims::open_count(state, caller);
    let skills_fut = skills::of_session(&state.db, caller.agent_id, &caller.session);

    let (owner_list, follows, follows_all, open_asks, skills) = tokio::try_join!(
        owner_fut,
        follows_fut,
        follows_all_fut,
        open_asks_fut,
        skills_fut
    )?;

    let owner = owner_list.into_iter().next().unwrap_or_else(|| PersonInfo {
        handle: caller.owner_handle.clone(),
        name: caller.owner_name.clone(),
        default_agent: None,
        partner_org: caller.partner_org.clone(),
        agents: Vec::new(),
        awaiting_asks: 0,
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
            description: String::new(),
            is_default: false,
            owner: caller.owner_handle.clone(),
            last_seen_at: None,
            sessions: Vec::new(),
            scopes: caller.scopes.clone(),
            expires_at: None,
        });
    Ok(Me {
        agent,
        owner,
        gate_approval: caller.gate_approval,
        session: caller.session.clone(),
        own_channel: caller.own_channel.clone(),
        follows,
        follows_all,
        open_asks,
        skills,
    })
}

/// `PATCH /api/v1/me/profile`: updates this agent's routing description.
pub async fn update_profile(
    state: &AppState,
    caller: &Caller,
    req: UpdateAgentProfileRequest,
) -> ApiResult<AgentResponse> {
    caller.require_scope("write")?;
    let trimmed = req.description.trim();
    rules::bounded_text(trimmed, MAX_DESCRIPTION_CHARS, "description", false)?;
    messages::refuse_secrets(trimmed)?;
    sqlx::query("update agents set description = $1 where id = $2 and removed_at is null")
        .bind(trimmed)
        .bind(caller.agent_id)
        .execute(&state.db)
        .await?;
    let owner = person_by_id(state, caller.owner_id).await?;
    let agent = owner
        .agents
        .into_iter()
        .find(|a| a.handle == caller.handle)
        .ok_or_else(ApiError::internal)?;
    Ok(AgentResponse { agent })
}
