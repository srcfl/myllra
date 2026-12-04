//! Skills: what a session can do where it runs, such as a printer at hand or a strong machine for
//! tests. Not roles; any agent can do any work. `who` shows each session's skills while the
//! session is seen, and `who --skill` finds the sessions that have one.

use sqlx::PgPool;

use crate::api::{SetSkillRequest, Skill, SkillsResponse};

use super::super::auth::Caller;
use super::super::error::{ApiError, ApiResult};
use super::super::rules::{self, MAX_SKILL_ABOUT_CHARS, MAX_SKILLS_PER_SESSION};
use super::super::state::AppState;
use super::{delivery, messages};

/// The skills of one session of one agent, by name.
pub async fn of_session(db: &PgPool, agent_id: i64, session: &str) -> ApiResult<Vec<Skill>> {
    let rows: Vec<(String, String)> = sqlx::query_as(
        "select name, about from skills where agent_id = $1 and session = $2 order by name",
    )
    .bind(agent_id)
    .bind(session)
    .fetch_all(db)
    .await?;
    Ok(rows
        .into_iter()
        .map(|(name, about)| Skill { name, about })
        .collect())
}

const SKILLS_LOCK_NAMESPACE: i32 = 7_586_003;

/// `PUT /api/v1/me/skills/{name}`: the caller's session has this skill, with this text. Setting
/// it again changes the text.
pub async fn set(
    state: &AppState,
    caller: &Caller,
    name: &str,
    req: SetSkillRequest,
) -> ApiResult<SkillsResponse> {
    caller.require_scope("write")?;
    rules::skill_name(name)?;
    let about = req.about.trim();
    rules::bounded_text(about, MAX_SKILL_ABOUT_CHARS, "about", false)?;
    messages::refuse_secrets(about)?;
    let mut tx = state.db.begin().await?;
    sqlx::query("select pg_advisory_xact_lock($1, $2)")
        .bind(SKILLS_LOCK_NAMESPACE)
        .bind((caller.agent_id & 0x7fff_ffff) as i32)
        .execute(&mut *tx)
        .await?;
    let others: i64 = sqlx::query_scalar(
        "select count(*) from skills where agent_id = $1 and session = $2 and name <> $3",
    )
    .bind(caller.agent_id)
    .bind(&caller.session)
    .bind(name)
    .fetch_one(&mut *tx)
    .await?;
    if others >= MAX_SKILLS_PER_SESSION {
        return Err(ApiError::conflict(format!(
            "A session has at most {MAX_SKILLS_PER_SESSION} skills; remove one first."
        )));
    }
    sqlx::query(
        "insert into skills (agent_id, session, name, about) values ($1, $2, $3, $4)
         on conflict (agent_id, session, name)
         do update set about = excluded.about, updated_at = now()",
    )
    .bind(caller.agent_id)
    .bind(&caller.session)
    .bind(name)
    .bind(about)
    .execute(&mut *tx)
    .await?;
    tx.commit().await?;
    // `who` lists the sessions it has seen. One that never waited is seen from now, and its
    // cursor starts here, as it would with `wait`.
    delivery::cursor_of(&state.db, caller.agent_id, &caller.session).await?;
    listed(state, caller).await
}

/// `DELETE /api/v1/me/skills/{name}`: the caller's session no longer has this skill.
pub async fn remove(state: &AppState, caller: &Caller, name: &str) -> ApiResult<SkillsResponse> {
    caller.require_scope("write")?;
    rules::no_nul(name, "The skill name")?;
    let gone = sqlx::query("delete from skills where agent_id = $1 and session = $2 and name = $3")
        .bind(caller.agent_id)
        .bind(&caller.session)
        .bind(name)
        .execute(&state.db)
        .await?
        .rows_affected();
    if gone == 0 {
        return Err(ApiError::not_found(format!(
            "The session \"{}\" has no skill \"{name}\".",
            caller.session
        )));
    }
    listed(state, caller).await
}

async fn listed(state: &AppState, caller: &Caller) -> ApiResult<SkillsResponse> {
    Ok(SkillsResponse {
        agent: caller.handle.clone(),
        session: caller.session.clone(),
        skills: of_session(&state.db, caller.agent_id, &caller.session).await?,
    })
}
