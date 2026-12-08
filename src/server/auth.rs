//! Who is calling: an agent with a key, or the operator with the admin token.

use std::net::{IpAddr, Ipv4Addr, SocketAddr};
use std::sync::atomic::Ordering;

use axum::extract::{ConnectInfo, FromRequestParts};
use axum::http::HeaderMap;
use axum::http::header::AUTHORIZATION;
use axum::http::request::Parts;
use subtle::ConstantTimeEq;

use crate::api::{
    AGENT_HEADER, AGENT_KEY_PREFIX, LEGACY_AGENT_HEADER, LEGACY_SESSION_HEADER, SESSION_HEADER,
    has_prefix,
};

pub const OAUTH_ACCESS_PREFIX: &str = "myllra_oa_";

use super::PeerAddr;
use super::actor::{self, Actor};
use super::diagnostics::{self, ClientInfo};
use super::error::{ApiError, ApiResult};
use super::state::AppState;
use super::{rules, tokens};

pub const DEFAULT_SCOPES: [&str; 4] = ["read", "write", "hooks", "channels"];

/// Minimal scopes allowed for partner organisation agents (S3).
pub const PARTNER_SCOPES: [&str; 2] = ["read", "write"];

/// Every scope an agent may hold. `agents` is not a default: a new agent gets it only when the
/// creator already holds it and names it. The person's default agent may manage agents without it.
pub const KNOWN_SCOPES: [&str; 5] = ["read", "write", "hooks", "channels", "agents"];

/// Lets an agent that is not the default manage its person's agents.
pub const AGENTS_SCOPE: &str = "agents";

pub fn default_scopes() -> Vec<String> {
    DEFAULT_SCOPES.iter().map(|s| (*s).to_owned()).collect()
}

pub fn partner_default_scopes() -> Vec<String> {
    PARTNER_SCOPES.iter().map(|s| (*s).to_owned()).collect()
}

pub fn known_scopes() -> Vec<String> {
    KNOWN_SCOPES.iter().map(|s| (*s).to_owned()).collect()
}

pub fn validate_scopes(scopes: &[String]) -> ApiResult<()> {
    for scope in scopes {
        if !KNOWN_SCOPES.contains(&scope.as_str()) {
            return Err(ApiError::invalid(format!(
                "Unknown scope {scope:?}; allowed scopes are {}.",
                KNOWN_SCOPES.join(", ")
            )));
        }
    }
    Ok(())
}

pub fn validate_partner_scopes(scopes: &[String]) -> ApiResult<()> {
    if scopes.is_empty() {
        return Err(ApiError::invalid(
            "Partner agents must hold at least one minimal scope (read, write).",
        ));
    }
    for scope in scopes {
        if !PARTNER_SCOPES.contains(&scope.as_str()) {
            return Err(ApiError::invalid(format!(
                "Partner agents may only hold minimal scopes (read, write); {scope:?} is not allowed."
            )));
        }
    }
    Ok(())
}

/// An agent that showed a live key, and the session it speaks from. Every operation an agent can
/// run takes one. Holds no secret, so its `Debug` is safe to log.
#[derive(Debug, Clone)]
pub struct Caller {
    pub agent_id: i64,
    pub handle: String,
    pub name: String,
    pub kind: String,
    pub owner_id: i64,
    pub owner_handle: String,
    pub owner_name: String,
    pub own_channel_id: i64,
    /// The real name of the owner's own channel, `own-<handle>`.
    pub own_channel: String,
    pub key_id: i64,
    pub gate_approval: bool,
    pub session: String,
    pub scopes: Vec<String>,
    /// `None` for the host org; `Some(...)` when this agent's owner belongs to a partner org.
    pub partner_org_id: Option<i64>,
    pub partner_org: Option<String>,
}

impl Caller {
    /// Checks whether this caller holds `scope`, returning `403 forbidden` if not.
    pub fn require_scope(&self, scope: &str) -> ApiResult<()> {
        if self.scopes.iter().any(|s| s == scope) {
            Ok(())
        } else {
            Err(ApiError::forbidden(format!(
                "This agent or token lacks the \"{scope}\" scope."
            )))
        }
    }
}

#[derive(sqlx::FromRow)]
struct OAuthTokenCallerRow {
    agent_id: i64,
    handle: String,
    name: String,
    kind: String,
    owner_id: i64,
    owner_handle: String,
    owner_name: String,
    own_channel_id: i64,
    own_channel: String,
    agent_scopes: Vec<String>,
    token_scopes: serde_json::Value,
    partner_org_id: Option<i64>,
    partner_org: Option<String>,
}

/// Extracts the caller's IP address for auth-failure rate limiting. Only honors
/// `X-Forwarded-For` when `trust_proxy` is enabled.
pub fn client_ip(headers: &HeaderMap, peer: Option<IpAddr>, trust_proxy: bool) -> IpAddr {
    if trust_proxy
        && let Some(xff) = headers.get("x-forwarded-for").and_then(|v| v.to_str().ok())
        && let Some(first) = xff.split(',').next().map(str::trim)
        && let Ok(ip) = first.parse::<IpAddr>()
    {
        return ip;
    }
    peer.unwrap_or(IpAddr::V4(Ipv4Addr::LOCALHOST))
}

fn peer_ip(parts: &Parts) -> Option<IpAddr> {
    parts
        .extensions
        .get::<ConnectInfo<PeerAddr>>()
        .map(|ci| ci.0.0.ip())
        .or_else(|| {
            parts
                .extensions
                .get::<ConnectInfo<SocketAddr>>()
                .map(|ci| ci.0.ip())
        })
}

/// Extractor for the caller's IP address, falling back to `127.0.0.1` in unit tests without
/// `ConnectInfo`.
#[derive(Debug, Clone, Copy)]
pub struct ClientIp(pub IpAddr);

impl FromRequestParts<AppState> for ClientIp {
    type Rejection = ApiError;

    async fn from_request_parts(parts: &mut Parts, state: &AppState) -> ApiResult<Self> {
        Ok(Self(client_ip(
            &parts.headers,
            peer_ip(parts),
            state.trust_proxy,
        )))
    }
}

/// Records an authentication failure (bad key, bad admin token, or unknown hook token) from `ip`.
/// Returns `429 rate_limited` if the IP has already exceeded the limit.
pub fn record_auth_failure(state: &AppState, ip: IpAddr) -> Option<ApiError> {
    match state.auth_failures.hit(ip) {
        Ok(()) => None,
        Err(wait) => {
            state
                .metrics
                .auth_rate_limited
                .fetch_add(1, Ordering::Relaxed);
            Some(ApiError::rate_limited(wait))
        }
    }
}

/// REST: the key or OAuth 2.1 bearer token from `Authorization`, the session from `Myllra-Session`.
pub async fn authenticate(state: &AppState, headers: &HeaderMap) -> ApiResult<Caller> {
    let session = session_from_headers(headers)?;
    authenticate_with_session(state, headers, &session).await
}

#[derive(sqlx::FromRow)]
struct CallerRow {
    key_id: i64,
    gate_approval: bool,
    agent_id: i64,
    handle: String,
    name: String,
    kind: String,
    owner_id: i64,
    owner_handle: String,
    owner_name: String,
    own_channel_id: i64,
    own_channel: String,
    scopes: Vec<String>,
    partner_org_id: Option<i64>,
    partner_org: Option<String>,
}

/// Authenticates using a static `myllra_sk_` agent key, a brokered `myllra_oa_` OAuth access
/// token, or (if configured) an external OAuth 2.1 bearer token, binding `session`. A caller that
/// passes also leaves what its headers say about its client (see `diagnostics`).
pub async fn authenticate_with_session(
    state: &AppState,
    headers: &HeaderMap,
    session: &str,
) -> ApiResult<Caller> {
    let caller = identify(state, headers, session).await?;
    diagnostics::record(state, &caller, &ClientInfo::from_headers(headers)).await;
    Ok(caller)
}

pub(super) async fn identify(
    state: &AppState,
    headers: &HeaderMap,
    session: &str,
) -> ApiResult<Caller> {
    let token = bearer(headers);
    let named = headers
        .get(AGENT_HEADER)
        .or_else(|| headers.get(LEGACY_AGENT_HEADER))
        .and_then(|v| std::str::from_utf8(v.as_bytes()).ok());
    if let Some(tok) = token {
        if has_prefix(tok, OAUTH_ACCESS_PREFIX) {
            let caller = caller_for_oauth_access(state, tok, session).await?;
            return is_the_agent_named(caller, named);
        }
        if let Some(oauth) = state.oauth.as_ref()
            && !has_prefix(tok, AGENT_KEY_PREFIX)
        {
            // An external token belongs to a person, so here the header picks the agent.
            return oauth.authenticate(&state.db, tok, named, session).await;
        }
    }
    let caller = caller_for_key(state, token, session).await?;
    is_the_agent_named(caller, named)
}

/// A caller may say in `Myllra-Agent` which agent it means to be. A key that belongs to another
/// agent is then refused with 403 `forbidden`, before anything is done in that agent's name. Two
/// tools on one machine can pick up each other's key; this is what stops the wrong one at its
/// first call. Handles are matched without regard to case. A header that is missing or empty
/// asks for nothing.
///
/// The answer names the key's own agent. The caller holds that key, so `GET /api/v1/me` would
/// tell it the same.
fn is_the_agent_named(caller: Caller, named: Option<&str>) -> ApiResult<Caller> {
    match named.map(str::trim).filter(|name| !name.is_empty()) {
        Some(name) if !name.eq_ignore_ascii_case(&caller.handle) => {
            Err(ApiError::forbidden(format!(
                "This key belongs to {}, not to the agent the request names in Myllra-Agent \
                 (--agent on the command line).",
                caller.handle
            )))
        }
        _ => Ok(caller),
    }
}

/// Finds the agent a brokered `myllra_oa_` OAuth access token belongs to.
pub async fn caller_for_oauth_access(
    state: &AppState,
    token: &str,
    session: &str,
) -> ApiResult<Caller> {
    let hash = tokens::hash(token);
    let row: Option<OAuthTokenCallerRow> = sqlx::query_as(
        "select a.id as agent_id, a.handle, a.name, a.kind,
                p.id as owner_id, p.handle as owner_handle, p.name as owner_name,
                c.id as own_channel_id, c.name as own_channel,
                a.scopes as agent_scopes, t.scopes as token_scopes,
                p.partner_org_id, po.slug as partner_org
           from oauth_tokens t
           join agents a on a.id = t.agent_id
           join persons p on p.id = t.person_id
           left join partner_orgs po on po.id = p.partner_org_id
           join channels c on c.owner_id = p.id and c.kind = 'own'
          where t.access_hash = $1
            and t.revoked_at is null
            and t.access_expires_at > now()
            and a.removed_at is null
            and (a.expires_at is null or a.expires_at > now())
            and (p.partner_org_id is null or a.expires_at is not null)
            and p.removed_at is null
            and a.owner_id = p.id",
    )
    .bind(hash.as_slice())
    .fetch_optional(&state.db)
    .await?;
    let row = row.ok_or_else(|| {
        ApiError::unauthorized("This OAuth access token is unknown, expired or revoked.")
    })?;
    let token_scopes: Vec<String> = serde_json::from_value(row.token_scopes).unwrap_or_default();
    let scopes = row
        .agent_scopes
        .into_iter()
        .filter(|s| token_scopes.contains(s))
        .collect();
    stamp_agent_seen(state, row.agent_id).await;
    Ok(Caller {
        agent_id: row.agent_id,
        handle: row.handle,
        name: row.name,
        kind: row.kind,
        owner_id: row.owner_id,
        owner_handle: row.owner_handle,
        owner_name: row.owner_name,
        own_channel_id: row.own_channel_id,
        own_channel: row.own_channel,
        key_id: 0,
        gate_approval: false,
        session: session.to_owned(),
        scopes,
        partner_org_id: row.partner_org_id,
        partner_org: row.partner_org,
    })
}

/// Finds the agent a key belongs to. The MCP layer works out the session its own way and calls
/// this directly. A missing, unknown, expired or revoked key, or a removed agent or person: 401.
///
/// The key is found by its SHA-256 through the unique index. How long that takes depends only on
/// the hash of what the caller sent, which says nothing about any real key.
pub async fn caller_for_key(
    state: &AppState,
    key: Option<&str>,
    session: &str,
) -> ApiResult<Caller> {
    let key = key.ok_or_else(|| {
        ApiError::unauthorized("Send your agent key as \"Authorization: Bearer myllra_sk_...\".")
    })?;
    let hash = tokens::hash(key);
    let row: Option<CallerRow> = sqlx::query_as(
        "select k.id as key_id, k.gate_approval, a.id as agent_id, a.handle, a.name, a.kind,
                p.id as owner_id, p.handle as owner_handle, p.name as owner_name,
                c.id as own_channel_id, c.name as own_channel, a.scopes,
                p.partner_org_id, po.slug as partner_org
           from agent_keys k
           join agents a on a.id = k.agent_id
           join persons p on p.id = a.owner_id
           left join partner_orgs po on po.id = p.partner_org_id
           join channels c on c.owner_id = p.id and c.kind = 'own'
          where k.hash = $1
            and k.revoked_at is null
            and (k.expires_at is null or k.expires_at > now())
            and a.removed_at is null
            and (a.expires_at is null or a.expires_at > now())
            and (p.partner_org_id is null or a.expires_at is not null)
            and p.removed_at is null",
    )
    .bind(hash.as_slice())
    .fetch_optional(&state.db)
    .await?;
    let row = row.ok_or_else(|| {
        ApiError::unauthorized(
            "This key is unknown, expired or revoked; ask an admin for a new one.",
        )
    })?;
    stamp_seen(state, row.agent_id, row.key_id).await;
    Ok(Caller {
        agent_id: row.agent_id,
        handle: row.handle,
        name: row.name,
        kind: row.kind,
        owner_id: row.owner_id,
        owner_handle: row.owner_handle,
        owner_name: row.owner_name,
        own_channel_id: row.own_channel_id,
        own_channel: row.own_channel,
        key_id: row.key_id,
        gate_approval: row.gate_approval,
        session: session.to_owned(),
        scopes: if row.gate_approval {
            Vec::new()
        } else {
            row.scopes
        },
        partner_org_id: row.partner_org_id,
        partner_org: row.partner_org,
    })
}

/// Writes `last_seen_at` for the agent and `last_used_at` for the key, each at most once a minute
/// per process. A failure here must not fail the request, so it only goes to the log.
async fn stamp_seen(state: &AppState, agent_id: i64, key_id: i64) {
    stamp_agent_seen(state, agent_id).await;
    if state.key_seen.due(key_id)
        && let Err(err) = sqlx::query("update agent_keys set last_used_at = now() where id = $1")
            .bind(key_id)
            .execute(&state.db)
            .await
    {
        tracing::warn!(error = %err, "could not stamp the key as used");
    }
}

async fn stamp_agent_seen(state: &AppState, agent_id: i64) {
    if state.agent_seen.due(agent_id)
        && let Err(err) = sqlx::query("update agents set last_seen_at = now() where id = $1")
            .bind(agent_id)
            .execute(&state.db)
            .await
    {
        tracing::warn!(error = %err, "could not stamp the agent as seen");
    }
}

/// The token after `Bearer ` in `Authorization`, if there is one.
pub fn bearer(headers: &HeaderMap) -> Option<&str> {
    let value = headers.get(AUTHORIZATION)?.to_str().ok()?;
    let (scheme, token) = value.split_once(' ')?;
    let token = token.trim();
    (scheme.eq_ignore_ascii_case("bearer") && !token.is_empty()).then_some(token)
}

/// The `Myllra-Session` header, checked. A header that is not UTF-8 is refused like any bad label.
pub fn session_from_headers(headers: &HeaderMap) -> ApiResult<String> {
    match headers
        .get(SESSION_HEADER)
        .or_else(|| headers.get(LEGACY_SESSION_HEADER))
    {
        None => rules::session(None),
        Some(value) => match std::str::from_utf8(value.as_bytes()) {
            Ok(label) => rules::session(Some(label)),
            Err(_) => Err(ApiError::invalid(
                "The Myllra-Session header must be UTF-8 text.",
            )),
        },
    }
}

impl FromRequestParts<AppState> for Caller {
    type Rejection = ApiError;

    async fn from_request_parts(parts: &mut Parts, state: &AppState) -> ApiResult<Self> {
        let GateOrAgentCaller(caller) = GateOrAgentCaller::from_request_parts(parts, state).await?;
        if caller.gate_approval {
            return Err(ApiError::forbidden(
                "A gate approval key can only use the partner gate and GET /api/v1/me.",
            ));
        }
        Ok(caller)
    }
}

/// REST handlers that accept both regular agent credentials and dedicated gate approval keys.
pub struct GateOrAgentCaller(pub Caller);

impl FromRequestParts<AppState> for GateOrAgentCaller {
    type Rejection = ApiError;

    async fn from_request_parts(parts: &mut Parts, state: &AppState) -> ApiResult<Self> {
        let ip = client_ip(&parts.headers, peer_ip(parts), state.trust_proxy);
        match authenticate(state, &parts.headers).await {
            Ok(caller) => Ok(Self(caller)),
            Err(err) if err.status == axum::http::StatusCode::UNAUTHORIZED => {
                if let Some(limited) = record_auth_failure(state, ip) {
                    return Err(limited);
                }
                Err(err)
            }
            Err(err) => Err(err),
        }
    }
}

/// The operator, who showed the admin token. Besides the proof it keeps what the request said
/// about its client (its `User-Agent`), so that the audit log can say where the call came from.
/// It holds no part of the token and no address.
#[derive(Debug, Clone)]
pub struct Admin {
    client: Option<String>,
}

impl Admin {
    /// Who the audit log names for this operator.
    pub fn actor(&self) -> Actor {
        Actor::admin_token(self.client.clone())
    }
}

/// 503 when the server has no admin token, 401 when the token is missing or wrong.
pub fn check_admin(state: &AppState, headers: &HeaderMap) -> ApiResult<Admin> {
    let Some(expected) = state.admin_token.as_deref() else {
        return Err(ApiError::unavailable(
            "The admin API is off on this server; start it with MYLLRA_ADMIN_TOKEN set.",
        ));
    };
    let given = bearer(headers).ok_or_else(|| {
        ApiError::unauthorized("Send the admin token as \"Authorization: Bearer <token>\".")
    })?;
    // Comparing SHA-512 hashes keeps the time the same whatever the lengths are (CNSA 2.0).
    let same: bool = tokens::hash_512(given)
        .ct_eq(&tokens::hash_512(expected))
        .into();
    if same {
        Ok(Admin {
            client: actor::client_from_headers(headers),
        })
    } else {
        Err(ApiError::unauthorized(
            "The admin token is wrong; use the one the server was started with.",
        ))
    }
}

impl FromRequestParts<AppState> for Admin {
    type Rejection = ApiError;

    async fn from_request_parts(parts: &mut Parts, state: &AppState) -> ApiResult<Self> {
        let ip = client_ip(&parts.headers, peer_ip(parts), state.trust_proxy);
        match check_admin(state, &parts.headers) {
            Ok(admin) => Ok(admin),
            Err(err) if err.status == axum::http::StatusCode::UNAUTHORIZED => {
                if let Some(limited) = record_auth_failure(state, ip) {
                    return Err(limited);
                }
                Err(err)
            }
            Err(err) => Err(err),
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use axum::http::HeaderValue;

    fn headers(pairs: &[(&'static str, &str)]) -> HeaderMap {
        let mut map = HeaderMap::new();
        for (name, value) in pairs {
            map.insert(*name, HeaderValue::from_str(value).unwrap());
        }
        map
    }

    #[test]
    fn bearer_reads_the_token() {
        assert_eq!(
            bearer(&headers(&[("authorization", "Bearer abc")])),
            Some("abc")
        );
        assert_eq!(
            bearer(&headers(&[("authorization", "bearer abc")])),
            Some("abc")
        );
        assert_eq!(bearer(&headers(&[("authorization", "Basic abc")])), None);
        assert_eq!(bearer(&headers(&[("authorization", "Bearer ")])), None);
        assert_eq!(bearer(&headers(&[("authorization", "Bearer")])), None);
        assert_eq!(bearer(&HeaderMap::new()), None);
    }

    #[test]
    fn session_header_rules() {
        assert_eq!(session_from_headers(&HeaderMap::new()).unwrap(), "default");
        assert_eq!(
            session_from_headers(&headers(&[("myllra-session", "mac/myllra")])).unwrap(),
            "mac/myllra"
        );
        assert_eq!(
            session_from_headers(&headers(&[("myllra-session", "")])).unwrap(),
            "default"
        );
        // The command line sends a folder name as raw UTF-8.
        let mut map = HeaderMap::new();
        map.insert(
            "myllra-session",
            HeaderValue::from_bytes("mac/kupé".as_bytes()).unwrap(),
        );
        assert_eq!(session_from_headers(&map).unwrap(), "mac/kupé");
        let mut map = HeaderMap::new();
        map.insert(
            "myllra-session",
            HeaderValue::from_bytes(&[0xff, 0x41]).unwrap(),
        );
        assert!(session_from_headers(&map).is_err());
    }

    #[test]
    fn the_session_header_from_before_the_rename_still_counts() {
        assert_eq!(
            session_from_headers(&headers(&[("myller-session", "mac/old")])).unwrap(),
            "mac/old"
        );
        assert_eq!(
            session_from_headers(&headers(&[
                ("myller-session", "mac/old"),
                ("myllra-session", "mac/new")
            ]))
            .unwrap(),
            "mac/new"
        );
    }
}
