//! What a session says about its client: the `User-Agent`, the MCP `clientInfo`, and for the local
//! bridge its version and adapters. Kept in `client_sessions` for `GET /api/v1/admin/sessions`.
//!
//! All of it is client input, so every text is cleaned and cut here before it is stored, and one
//! that holds a key or token is dropped whole. Nothing about the connection (address, port,
//! headers other than these) is read. A write happens at most once a minute per session, or
//! sooner when the client says something new.

use std::collections::HashMap;
use std::sync::Mutex;
use std::time::{Duration, Instant};

use axum::http::HeaderMap;
use axum::http::header::USER_AGENT;
use serde_json::Value;

use crate::api::BRIDGE_HEADER;

use super::auth::Caller;
use super::limits::SEEN_EVERY;
use super::state::AppState;

pub const MAX_USER_AGENT_CHARS: usize = 200;
pub const MAX_CLIENT_NAME_CHARS: usize = 100;
pub const MAX_VERSION_CHARS: usize = 64;
pub const MAX_ADAPTER_CHARS: usize = 64;

/// Entries the in-memory cache holds before it drops the ones that are due anyway.
const PRUNE_ABOVE: usize = 10_000;

/// What one request says about its client. A field the request does not carry is `None`.
#[derive(Debug, Clone, Default, PartialEq, Eq)]
pub struct ClientInfo {
    pub user_agent: Option<String>,
    pub mcp_name: Option<String>,
    pub mcp_version: Option<String>,
    pub bridge_version: Option<String>,
    pub bridge_adapter: Option<String>,
}

impl ClientInfo {
    /// From `User-Agent` and `Myllra-Bridge`.
    pub fn from_headers(headers: &HeaderMap) -> Self {
        let user_agent = headers
            .get(USER_AGENT)
            .and_then(|v| clean_text(&String::from_utf8_lossy(v.as_bytes()), MAX_USER_AGENT_CHARS));
        let (bridge_version, bridge_adapter) = headers
            .get(BRIDGE_HEADER)
            .map(|v| parse_bridge(&String::from_utf8_lossy(v.as_bytes())))
            .unwrap_or_default();
        Self {
            user_agent,
            bridge_version,
            bridge_adapter,
            ..Self::default()
        }
    }

    /// From the `clientInfo` of an MCP `initialize`: `params.clientInfo.{name, version}`.
    pub fn from_initialize(params: Option<&Value>) -> Self {
        let info = params.and_then(|p| p.get("clientInfo"));
        let field = |key: &str| info.and_then(|i| i.get(key)).and_then(Value::as_str);
        Self {
            mcp_name: field("name").and_then(|n| clean_text(n, MAX_CLIENT_NAME_CHARS)),
            mcp_version: field("version").and_then(clean_version),
            ..Self::default()
        }
    }

    /// This request's fields over what the session said before: a field the request lacks keeps
    /// its old value, as in the database.
    pub fn over(&self, old: &ClientInfo) -> ClientInfo {
        let pick = |new: &Option<String>, old: &Option<String>| new.clone().or_else(|| old.clone());
        ClientInfo {
            user_agent: pick(&self.user_agent, &old.user_agent),
            mcp_name: pick(&self.mcp_name, &old.mcp_name),
            mcp_version: pick(&self.mcp_version, &old.mcp_version),
            bridge_version: pick(&self.bridge_version, &old.bridge_version),
            bridge_adapter: pick(&self.bridge_adapter, &old.bridge_adapter),
        }
    }
}

/// Every key, token and hook address the server hands out starts with one of these, under either
/// name (`myllra_sk_`, `myllra_oa_`, `myllra_in_`, ...), or arrives as `Bearer <token>`.
const SECRET_MARKERS: [&str; 3] = ["myllra_", "myller_", "bearer "];

/// The text with control characters and bidi overrides turned to spaces, spaces collapsed, cut to
/// `max` characters. `None` when nothing is left, or when it holds something that looks like a key
/// or token: such a value is dropped whole rather than stored in part.
pub fn clean_text(raw: &str, max: usize) -> Option<String> {
    let spaced: String = raw
        .chars()
        .map(|c| {
            if c.is_control() || matches!(c, '\u{202A}'..='\u{202E}' | '\u{2066}'..='\u{2069}') {
                ' '
            } else {
                c
            }
        })
        .collect();
    let joined = spaced.split_whitespace().collect::<Vec<_>>().join(" ");
    let lower = joined.to_ascii_lowercase();
    if joined.is_empty() || SECRET_MARKERS.iter().any(|m| lower.contains(m)) {
        return None;
    }
    Some(joined.chars().take(max).collect())
}

/// A version string: letters, digits and `. + - _`, at most 64 of them.
pub fn clean_version(raw: &str) -> Option<String> {
    let text = clean_text(raw, MAX_VERSION_CHARS + 1)?;
    (text.chars().count() <= MAX_VERSION_CHARS
        && text
            .chars()
            .all(|c| c.is_ascii_alphanumeric() || matches!(c, '.' | '+' | '-' | '_')))
    .then_some(text)
}

/// `Myllra-Bridge: <version>; adapter=<name>[,<name>]` into the version and the adapters, each
/// `None` when missing or not well formed.
pub fn parse_bridge(raw: &str) -> (Option<String>, Option<String>) {
    let mut parts = raw.split(';');
    let version = parts.next().and_then(clean_version);
    let adapter = parts
        .filter_map(|part| part.trim().strip_prefix("adapter="))
        .find_map(|list| {
            let names: Vec<String> = list
                .split(',')
                .map(|n| n.trim().to_ascii_lowercase())
                .filter(|n| {
                    !n.is_empty()
                        && n.chars().all(|c| {
                            c.is_ascii_lowercase() || c.is_ascii_digit() || c == '_' || c == '-'
                        })
                })
                .collect();
            let joined = names.join(",");
            (!joined.is_empty()).then(|| joined.chars().take(MAX_ADAPTER_CHARS).collect())
        });
    (version, adapter)
}

/// The version of the `myllra` command line or bridge behind a session: the bridge's own, else the
/// number in a `myllra/<version>` (or `myller/<version>`, from before the rename) User-Agent.
pub fn cli_version(user_agent: Option<&str>, bridge_version: Option<&str>) -> Option<String> {
    if let Some(v) = bridge_version {
        return Some(v.to_owned());
    }
    let product = user_agent?.split_whitespace().next()?;
    let (name, version) = product.split_once('/')?;
    matches!(name.to_ascii_lowercase().as_str(), "myllra" | "myller")
        .then(|| clean_version(version))
        .flatten()
}

/// What was last written per `(agent, session)`, so a request that adds nothing and comes within
/// a minute writes nothing. Per process, like the other "seen" throttles.
pub struct ClientSeen {
    every: Duration,
    last: Mutex<HashMap<(i64, String), (Instant, ClientInfo)>>,
}

impl ClientSeen {
    pub fn new(every: Duration) -> Self {
        Self {
            every,
            last: Mutex::new(HashMap::new()),
        }
    }

    /// True when the row is due: never written by this process, written a minute ago or more, or
    /// `info` adds something the row does not hold yet. Marks it written when true.
    pub fn due_at(&self, agent_id: i64, session: &str, info: &ClientInfo, now: Instant) -> bool {
        let mut map = self
            .last
            .lock()
            .unwrap_or_else(std::sync::PoisonError::into_inner);
        if map.len() > PRUNE_ABOVE {
            let every = self.every;
            map.retain(|_, (at, _)| now.saturating_duration_since(*at) < every);
        }
        let key = (agent_id, session.to_owned());
        match map.get(&key) {
            Some((at, old))
                if now.saturating_duration_since(*at) < self.every && &info.over(old) == old =>
            {
                false
            }
            Some((_, old)) => {
                let merged = info.over(old);
                map.insert(key, (now, merged));
                true
            }
            None => {
                map.insert(key, (now, info.clone()));
                true
            }
        }
    }
}

/// Keeps what `caller`'s session says about its client, and when it was last seen. A failure only
/// goes to the log; it must not fail the request.
pub async fn record(state: &AppState, caller: &Caller, info: &ClientInfo) {
    if !state
        .client_seen
        .due_at(caller.agent_id, &caller.session, info, Instant::now())
    {
        return;
    }
    let key_id = (caller.key_id > 0).then_some(caller.key_id);
    let result = sqlx::query(
        "insert into client_sessions
             (agent_id, session, key_id, user_agent, mcp_client_name, mcp_client_version,
              bridge_version, bridge_adapter)
         values ($1, $2, $3, $4, $5, $6, $7, $8)
         on conflict (agent_id, session) do update set
             key_id = coalesce(excluded.key_id, client_sessions.key_id),
             user_agent = coalesce(excluded.user_agent, client_sessions.user_agent),
             mcp_client_name = coalesce(excluded.mcp_client_name, client_sessions.mcp_client_name),
             mcp_client_version =
                 coalesce(excluded.mcp_client_version, client_sessions.mcp_client_version),
             bridge_version = coalesce(excluded.bridge_version, client_sessions.bridge_version),
             bridge_adapter = coalesce(excluded.bridge_adapter, client_sessions.bridge_adapter),
             last_seen_at = now()",
    )
    .bind(caller.agent_id)
    .bind(&caller.session)
    .bind(key_id)
    .bind(&info.user_agent)
    .bind(&info.mcp_name)
    .bind(&info.mcp_version)
    .bind(&info.bridge_version)
    .bind(&info.bridge_adapter)
    .execute(&state.db)
    .await;
    if let Err(err) = result {
        tracing::warn!(error = %err, "could not record what the client says about itself");
    }
}

/// The default minute between writes for one session.
pub fn default_seen() -> ClientSeen {
    ClientSeen::new(SEEN_EVERY)
}

#[cfg(test)]
mod tests {
    use super::*;
    use axum::http::HeaderValue;
    use serde_json::json;

    fn headers(pairs: &[(&'static str, &str)]) -> HeaderMap {
        let mut map = HeaderMap::new();
        for (name, value) in pairs {
            map.insert(*name, HeaderValue::from_str(value).unwrap());
        }
        map
    }

    #[test]
    fn text_is_cleaned_and_cut() {
        assert_eq!(
            clean_text("  claude-code/2.1\u{1b}[31m\n\t(cli)  ", 100).as_deref(),
            Some("claude-code/2.1 [31m (cli)")
        );
        assert_eq!(
            clean_text(&"ä".repeat(300), 200).unwrap().chars().count(),
            200
        );
        assert_eq!(clean_text("a\u{202E}b", 10).as_deref(), Some("a b"));
        assert_eq!(clean_text(" \n\0 ", 10), None);
    }

    #[test]
    fn a_text_that_holds_a_secret_is_dropped_whole() {
        for bad in [
            "tool myllra_sk_abc123",
            "MYLLRA_OA_xyz",
            "x myller_sk_old",
            "Bearer abc.def",
            "hook myllra_in_zzz",
        ] {
            assert_eq!(clean_text(bad, 200), None, "{bad}");
        }
    }

    #[test]
    fn versions_are_plain() {
        assert_eq!(clean_version("0.4.0").as_deref(), Some("0.4.0"));
        assert_eq!(
            clean_version("1.2.3-rc.1+b5").as_deref(),
            Some("1.2.3-rc.1+b5")
        );
        assert_eq!(clean_version("1.0 <script>"), None);
        assert_eq!(clean_version(&"1".repeat(65)), None);
        assert_eq!(clean_version(&"1".repeat(64)).unwrap().len(), 64);
    }

    #[test]
    fn the_bridge_header_is_read() {
        assert_eq!(
            parse_bridge("0.4.0; adapter=claude,antigravity"),
            (Some("0.4.0".into()), Some("claude,antigravity".into()))
        );
        assert_eq!(
            parse_bridge("0.4.0"),
            (Some("0.4.0".into()), None),
            "no adapter"
        );
        assert_eq!(
            parse_bridge("0.4.0; adapter=Claude, bad name,exec"),
            (Some("0.4.0".into()), Some("claude,exec".into()))
        );
        assert_eq!(parse_bridge("; adapter=x"), (None, Some("x".into())));
        assert_eq!(parse_bridge("<b>; adapter=<b>"), (None, None));
    }

    #[test]
    fn headers_give_the_user_agent_and_the_bridge() {
        let info = ClientInfo::from_headers(&headers(&[
            ("user-agent", "myllra/0.4.0"),
            ("myllra-bridge", "0.4.0; adapter=claude"),
        ]));
        assert_eq!(info.user_agent.as_deref(), Some("myllra/0.4.0"));
        assert_eq!(info.bridge_version.as_deref(), Some("0.4.0"));
        assert_eq!(info.bridge_adapter.as_deref(), Some("claude"));
        assert_eq!(
            ClientInfo::from_headers(&HeaderMap::new()),
            ClientInfo::default()
        );
    }

    #[test]
    fn initialize_gives_the_client_info() {
        let params = json!({
            "protocolVersion": "2025-03-26",
            "clientInfo": { "name": "claude-code", "version": "2.1.0" },
        });
        let info = ClientInfo::from_initialize(Some(&params));
        assert_eq!(info.mcp_name.as_deref(), Some("claude-code"));
        assert_eq!(info.mcp_version.as_deref(), Some("2.1.0"));
        // A client info of the wrong shape says nothing, and fails nothing.
        for odd in [
            json!({ "clientInfo": "x" }),
            json!({ "clientInfo": { "name": 7, "version": [] } }),
            json!({}),
        ] {
            assert_eq!(
                ClientInfo::from_initialize(Some(&odd)),
                ClientInfo::default()
            );
        }
        assert_eq!(ClientInfo::from_initialize(None), ClientInfo::default());
    }

    #[test]
    fn the_cli_version_comes_from_the_bridge_or_our_user_agent() {
        assert_eq!(
            cli_version(Some("myllra/0.4.0"), None).as_deref(),
            Some("0.4.0")
        );
        assert_eq!(
            cli_version(Some("myller/0.3.1"), None).as_deref(),
            Some("0.3.1")
        );
        assert_eq!(
            cli_version(Some("curl/8.0"), Some("0.4.0")).as_deref(),
            Some("0.4.0")
        );
        assert_eq!(cli_version(Some("curl/8.0"), None), None);
        assert_eq!(cli_version(Some("myllra"), None), None);
        assert_eq!(cli_version(None, None), None);
    }

    #[test]
    fn a_session_is_written_once_a_minute_unless_it_says_something_new() {
        let seen = ClientSeen::new(Duration::from_secs(60));
        let t0 = Instant::now();
        let ua = ClientInfo {
            user_agent: Some("myllra/0.4.0".into()),
            ..ClientInfo::default()
        };
        let mcp = ClientInfo {
            mcp_name: Some("claude-code".into()),
            ..ClientInfo::default()
        };
        assert!(seen.due_at(1, "default", &ua, t0));
        assert!(!seen.due_at(1, "default", &ua, t0 + Duration::from_secs(5)));
        // The MCP client info is new.
        assert!(seen.due_at(1, "default", &mcp, t0 + Duration::from_secs(6)));
        // Both again, without it flapping: the row already holds both.
        assert!(!seen.due_at(1, "default", &ua, t0 + Duration::from_secs(7)));
        assert!(!seen.due_at(1, "default", &mcp, t0 + Duration::from_secs(8)));
        // Another session, another agent.
        assert!(seen.due_at(1, "other", &ua, t0));
        assert!(seen.due_at(2, "default", &ua, t0));
        // A new version is new too, and a minute later it is due anyway.
        let newer = ClientInfo {
            user_agent: Some("myllra/0.5.0".into()),
            ..ClientInfo::default()
        };
        assert!(seen.due_at(1, "default", &newer, t0 + Duration::from_secs(9)));
        assert!(!seen.due_at(1, "default", &newer, t0 + Duration::from_secs(10)));
        assert!(seen.due_at(1, "default", &newer, t0 + Duration::from_secs(70)));
    }
}
