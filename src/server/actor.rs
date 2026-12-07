//! Who did it: the actor every `audit_log` entry names, and the one place entries are written.
//!
//! An entry says what happened (`action`, `target`, `detail`) and who did it:
//!
//! - `admin_token`: the operator, who showed the admin token. Only that is recorded, under the
//!   fixed label `admin-token`, plus the client it came from. Never the token, never an address.
//! - `agent`: an agent that showed a key or an OAuth access token. Its handle, its name, the
//!   session it speaks from and the client that session reported (see `diagnostics`).
//! - `person`: a person in their own browser, signed in with Google (the portal and the sign-in
//!   itself). Their handle and name.
//! - `system`: the server itself, with no caller: a lease that ran out.
//!
//! Entries from before migration 0016 have no actor at all; they read as `unknown`.
//!
//! Every text is cleaned and cut by [`diagnostics::clean_text`] before it is stored, and one that
//! looks like a key or token is dropped whole. No IP address is read anywhere in this file.

use axum::http::HeaderMap;
use axum::http::header::USER_AGENT;
use sqlx::PgConnection;

use super::auth::Caller;
use super::diagnostics::{self, MAX_USER_AGENT_CHARS};

/// What `actor_type` holds for an actor kind, as migration 0016 allows it.
pub const ADMIN_TOKEN: &str = "admin_token";
pub const AGENT: &str = "agent";
pub const PERSON: &str = "person";
pub const SYSTEM: &str = "system";

/// What the API says for an entry written before actors were recorded.
pub const UNKNOWN: &str = "unknown";

/// The fixed, non-secret label of the admin token in the log.
pub const ADMIN_TOKEN_LABEL: &str = "admin-token";

const MAX_ID_CHARS: usize = 100;
const MAX_NAME_CHARS: usize = 100;
const MAX_SESSION_CHARS: usize = 100;
const MAX_CLIENT_CHARS: usize = 200;

/// Who did one thing. Holds no secret, so its `Debug` is safe to log.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct Actor {
    kind: &'static str,
    /// The agent's row id, to find what its session reported; `None` for every other kind.
    agent_id: Option<i64>,
    /// The session label exactly as the agent sent it, for the same lookup.
    raw_session: Option<String>,
    id: Option<String>,
    name: Option<String>,
    session: Option<String>,
    client: Option<String>,
}

impl Actor {
    /// The operator behind the admin token. `client` is what the request said about itself
    /// (see [`client_from_headers`]).
    pub fn admin_token(client: Option<String>) -> Self {
        Self {
            kind: ADMIN_TOKEN,
            agent_id: None,
            raw_session: None,
            id: Some(ADMIN_TOKEN_LABEL.to_owned()),
            name: None,
            session: None,
            client,
        }
    }

    /// The agent behind `caller`. Its client is looked up from `client_sessions` when the entry is
    /// written.
    pub fn agent(caller: &Caller) -> Self {
        Self {
            kind: AGENT,
            agent_id: Some(caller.agent_id),
            raw_session: Some(caller.session.clone()),
            id: clean(&caller.handle, MAX_ID_CHARS),
            name: clean(&caller.name, MAX_NAME_CHARS),
            session: clean(&caller.session, MAX_SESSION_CHARS),
            client: None,
        }
    }

    /// A person in the portal or at Google sign-in.
    pub fn person(handle: &str, name: &str) -> Self {
        Self {
            kind: PERSON,
            agent_id: None,
            raw_session: None,
            id: clean(handle, MAX_ID_CHARS),
            name: clean(name, MAX_NAME_CHARS),
            session: None,
            client: None,
        }
    }

    /// The server itself.
    pub fn system() -> Self {
        Self {
            kind: SYSTEM,
            agent_id: None,
            raw_session: None,
            id: None,
            name: None,
            session: None,
            client: None,
        }
    }

    pub fn kind(&self) -> &'static str {
        self.kind
    }

    pub fn id(&self) -> Option<&str> {
        self.id.as_deref()
    }
}

fn clean(raw: &str, max: usize) -> Option<String> {
    diagnostics::clean_text(raw, max)
}

/// The client of a request, from its `User-Agent` alone: `myllra/<version>` for the command line,
/// else the User-Agent as it is. `None` without one. Nothing else about the connection is read.
pub fn client_from_headers(headers: &HeaderMap) -> Option<String> {
    let ua = headers
        .get(USER_AGENT)
        .and_then(|v| clean(&String::from_utf8_lossy(v.as_bytes()), MAX_USER_AGENT_CHARS));
    describe_client(ua.as_deref(), None, None, None)
}

/// One line for what a client reported: the command line's version (`myllra/0.7.1`) and the MCP
/// client (`Claude Code/2.1`), joined by ` · `; else the User-Agent. `None` when it said nothing.
pub fn describe_client(
    user_agent: Option<&str>,
    mcp_name: Option<&str>,
    mcp_version: Option<&str>,
    bridge_version: Option<&str>,
) -> Option<String> {
    let mut parts: Vec<String> = Vec::new();
    if let Some(v) = diagnostics::cli_version(user_agent, bridge_version) {
        parts.push(format!("myllra/{v}"));
    }
    if let Some(name) = mcp_name {
        parts.push(match mcp_version {
            Some(v) => format!("{name}/{v}"),
            None => name.to_owned(),
        });
    }
    if parts.is_empty() {
        parts.extend(user_agent.map(str::to_owned));
    }
    let joined = parts.join(" · ");
    clean(&joined, MAX_CLIENT_CHARS)
}

#[derive(sqlx::FromRow)]
struct SessionClient {
    user_agent: Option<String>,
    mcp_client_name: Option<String>,
    mcp_client_version: Option<String>,
    bridge_version: Option<String>,
}

/// What the agent's session has said about its client (`client_sessions`, merged over the
/// session's calls); `None` when it has said nothing yet.
async fn session_client(
    conn: &mut PgConnection,
    agent_id: i64,
    session: &str,
) -> Result<Option<String>, sqlx::Error> {
    let row: Option<SessionClient> = sqlx::query_as(
        "select user_agent, mcp_client_name, mcp_client_version, bridge_version
           from client_sessions
          where agent_id = $1 and session = $2",
    )
    .bind(agent_id)
    .bind(session)
    .fetch_optional(&mut *conn)
    .await?;
    let Some(row) = row else {
        return Ok(None);
    };
    Ok(describe_client(
        row.user_agent.as_deref(),
        row.mcp_client_name.as_deref(),
        row.mcp_client_version.as_deref(),
        row.bridge_version.as_deref(),
    ))
}

/// Appends one entry to the audit log, naming `actor`. The hash chain's trigger takes it from
/// there (migration 0016).
pub async fn write_audit(
    conn: &mut PgConnection,
    actor: &Actor,
    action: &str,
    target: &str,
    detail: serde_json::Value,
) -> Result<(), sqlx::Error> {
    let client = match (&actor.client, actor.agent_id, &actor.raw_session) {
        (Some(client), ..) => Some(client.clone()),
        (None, Some(agent_id), Some(session)) => {
            session_client(&mut *conn, agent_id, session).await?
        }
        _ => None,
    };
    sqlx::query(
        "insert into audit_log
             (action, target, detail,
              actor_type, actor_id, actor_name, actor_session, actor_client)
         values ($1, $2, $3, $4, $5, $6, $7, $8)",
    )
    .bind(action)
    .bind(target)
    .bind(detail)
    .bind(actor.kind)
    .bind(&actor.id)
    .bind(&actor.name)
    .bind(&actor.session)
    .bind(client)
    .execute(&mut *conn)
    .await?;
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::*;
    use axum::http::HeaderValue;

    #[test]
    fn the_admin_token_is_a_label_never_a_secret() {
        let actor = Actor::admin_token(None);
        assert_eq!(actor.kind(), ADMIN_TOKEN);
        assert_eq!(actor.id(), Some("admin-token"));
        assert_eq!(actor.name, None);
    }

    #[test]
    fn a_client_is_the_cli_version_and_the_mcp_client_else_the_user_agent() {
        assert_eq!(
            describe_client(Some("myllra/0.7.1 (linux)"), None, None, None).as_deref(),
            Some("myllra/0.7.1")
        );
        assert_eq!(
            describe_client(Some("node"), Some("Claude Code"), Some("2.1.0"), None).as_deref(),
            Some("Claude Code/2.1.0")
        );
        assert_eq!(
            describe_client(None, Some("Claude Code"), Some("2.1.0"), Some("0.7.1")).as_deref(),
            Some("myllra/0.7.1 · Claude Code/2.1.0")
        );
        assert_eq!(
            describe_client(Some("curl/8.5"), None, None, None).as_deref(),
            Some("curl/8.5")
        );
        assert_eq!(describe_client(None, None, None, None), None);
    }

    #[test]
    fn a_client_that_looks_like_a_token_is_dropped() {
        assert_eq!(
            describe_client(Some("agent myllra_sk_abc"), None, None, None),
            None
        );
    }

    #[test]
    fn the_client_of_a_request_comes_from_its_user_agent_alone() {
        let mut headers = HeaderMap::new();
        headers.insert(USER_AGENT, HeaderValue::from_static("myllra/0.7.1"));
        headers.insert("x-forwarded-for", HeaderValue::from_static("203.0.113.9"));
        let client = client_from_headers(&headers);
        assert_eq!(client.as_deref(), Some("myllra/0.7.1"));
        assert_eq!(client_from_headers(&HeaderMap::new()), None);
    }
}
