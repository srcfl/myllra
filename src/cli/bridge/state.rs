//! Persistent bridge state (`bridge.json`): per-listener last-acked message IDs and
//! warm/persistent thread session continuity.

use std::collections::BTreeMap;
use std::fs;
use std::io;
use std::path::Path;

use chrono::{DateTime, Duration as ChronoDuration, Utc};
use serde::{Deserialize, Serialize};

use super::config::{Lifecycle, RouteConfig};

/// Current lifecycle status of a bridged local thread.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum ThreadStatus {
    Active,
    Closed,
}

/// Per-listener runtime counters and cursor progress.
#[derive(Debug, Clone, Default, PartialEq, Eq, Serialize, Deserialize)]
pub struct ListenerState {
    pub last_acked_id: i64,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub last_event_at: Option<DateTime<Utc>>,
    #[serde(default)]
    pub dispatched: u64,
    #[serde(default)]
    pub errors: u64,
}

/// One local thread mapped to a Myllra thread/route key.
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct ThreadRecord {
    pub route: String,
    pub listener: String,
    pub channel: String,
    pub thread_key: String,
    pub session_id: String,
    pub created_at: DateTime<Utc>,
    pub last_used_at: DateTime<Utc>,
    pub dispatches: u64,
    pub status: ThreadStatus,
}

const MAX_MESSAGE_THREADS: usize = 2000;

/// Full persisted bridge state stored in `bridge.json`.
#[derive(Debug, Clone, Default, PartialEq, Eq, Serialize, Deserialize)]
pub struct BridgeState {
    #[serde(default)]
    pub listeners: BTreeMap<String, ListenerState>,
    // Older records lack listener and channel provenance, so do not load them into this map.
    #[serde(default, rename = "scoped_threads")]
    pub threads: BTreeMap<String, ThreadRecord>,
    /// Maps Myllra message IDs to reply-chain roots, independent of the route's lifecycle.
    // The old map could record a persistent session key instead of a reply-chain root.
    #[serde(default, rename = "message_roots")]
    pub message_threads: BTreeMap<i64, String>,
}

/// Canonical state map key for a `(agent, session)` listener.
pub fn listener_key(agent: &str, session: &str) -> String {
    format!(
        "{}:{}",
        agent.trim().to_ascii_lowercase(),
        session.trim().to_ascii_lowercase()
    )
}

/// A worker's session belongs to one listener and channel, even on a shared route.
#[derive(Clone, Copy)]
pub struct ThreadScope<'a> {
    pub listener: &'a str,
    pub channel: &'a str,
}

impl ThreadScope<'_> {
    fn map_key(self, route: &str, thread_key: &str) -> String {
        let Self { listener, channel } = self;
        format!(
            "{}:{listener}:{}:{channel}:{}:{route}:{thread_key}",
            listener.len(),
            channel.len(),
            route.len()
        )
    }
}

/// Loads `bridge.json`, returning default empty state when the file does not exist yet.
pub fn load(path: &Path) -> Result<BridgeState, String> {
    let text = match fs::read_to_string(path) {
        Ok(text) => text,
        Err(err) if err.kind() == io::ErrorKind::NotFound => return Ok(BridgeState::default()),
        Err(err) => return Err(format!("could not read {}: {err}", path.display())),
    };
    serde_json::from_str(&text)
        .map_err(|err| format!("{} is not valid bridge state JSON: {err}", path.display()))
}

/// Atomically persists `state` to `path` with mode `0600` (`0700` dir).
pub fn save(path: &Path, state: &BridgeState) -> Result<(), String> {
    let bytes = serde_json::to_vec_pretty(state)
        .map_err(|err| format!("could not encode bridge state: {err}"))?;
    crate::cli::config::write_private_bytes(path, &bytes)
        .map_err(|err| format!("could not write {}: {err}", path.display()))
}

/// Generates a random RFC 4122 UUID v4 string without extra crate dependencies.
pub fn new_uuid_v4() -> String {
    let mut b: [u8; 16] = rand::random();
    b[6] = (b[6] & 0x0f) | 0x40;
    b[8] = (b[8] & 0x3f) | 0x80;
    format!(
        "{:02x}{:02x}{:02x}{:02x}-{:02x}{:02x}-{:02x}{:02x}-{:02x}{:02x}-{:02x}{:02x}{:02x}{:02x}{:02x}{:02x}",
        b[0],
        b[1],
        b[2],
        b[3],
        b[4],
        b[5],
        b[6],
        b[7],
        b[8],
        b[9],
        b[10],
        b[11],
        b[12],
        b[13],
        b[14],
        b[15]
    )
}

impl BridgeState {
    /// Resolves the canonical thread key for `msg`, chaining multi-hop `reply_to` references.
    pub fn resolve_thread_key(&self, msg_id: i64, reply_to: Option<i64>) -> String {
        if let Some(parent) = reply_to {
            if let Some(existing) = self.message_threads.get(&parent) {
                return existing.clone();
            }
            return format!("msg-{parent}");
        }
        format!("msg-{msg_id}")
    }

    /// Records `msg_id -> thread_key`, bounding the lookup table size.
    pub fn remember_message_thread(&mut self, msg_id: i64, thread_key: String) {
        self.message_threads.insert(msg_id, thread_key);
        while self.message_threads.len() > MAX_MESSAGE_THREADS {
            if let Some(oldest) = self.message_threads.keys().next().copied() {
                self.message_threads.remove(&oldest);
            } else {
                break;
            }
        }
    }

    /// Resolves `(session_id, is_resume)` for `(route, thread_key)` and records the dispatch.
    pub fn resolve_thread(
        &mut self,
        scope: ThreadScope<'_>,
        route: &RouteConfig,
        thread_key: &str,
        now: DateTime<Utc>,
        idle_ttl_secs: u64,
    ) -> (String, bool) {
        let key = scope.map_key(&route.name, thread_key);
        let ttl = ChronoDuration::seconds(i64::try_from(idle_ttl_secs).unwrap_or(i64::MAX));
        if let Some(existing) = self.threads.get_mut(&key)
            && existing.status != ThreadStatus::Closed
            && match route.lifecycle {
                Lifecycle::Ephemeral => false,
                Lifecycle::Warm => now.signed_duration_since(existing.last_used_at) <= ttl,
                Lifecycle::Persistent => true,
            }
        {
            existing.last_used_at = now;
            existing.dispatches = existing.dispatches.saturating_add(1);
            return (existing.session_id.clone(), true);
        }
        let session_id = new_uuid_v4();
        self.threads.insert(
            key,
            ThreadRecord {
                route: route.name.clone(),
                listener: scope.listener.to_owned(),
                channel: scope.channel.to_owned(),
                thread_key: thread_key.to_owned(),
                session_id: session_id.clone(),
                created_at: now,
                last_used_at: now,
                dispatches: 1,
                status: ThreadStatus::Active,
            },
        );
        (session_id, false)
    }

    /// Updates the persisted `session_id` for `(route_name, thread_key)` when the runtime
    /// assigns a real conversation/session identifier.
    pub fn update_session_id(
        &mut self,
        scope: ThreadScope<'_>,
        route_name: &str,
        thread_key: &str,
        session_id: String,
    ) {
        let key = scope.map_key(route_name, thread_key);
        if let Some(rec) = self.threads.get_mut(&key) {
            rec.session_id = session_id;
        }
    }

    /// Marks an `ephemeral` thread record closed after completion (or failed run).
    pub fn mark_closed(&mut self, scope: ThreadScope<'_>, route_name: &str, thread_key: &str) {
        let key = scope.map_key(route_name, thread_key);
        if let Some(rec) = self.threads.get_mut(&key) {
            rec.status = ThreadStatus::Closed;
        }
    }

    /// Marks expired `warm` threads as `Closed` based on `idle_ttl` per route.
    pub fn prune_expired(&mut self, now: DateTime<Utc>, route_ttls: &BTreeMap<String, u64>) {
        for rec in self.threads.values_mut() {
            if rec.status == ThreadStatus::Closed {
                continue;
            }
            if let Some(&ttl_secs) = route_ttls.get(&rec.route) {
                let ttl = ChronoDuration::seconds(i64::try_from(ttl_secs).unwrap_or(i64::MAX));
                if now.signed_duration_since(rec.last_used_at) > ttl {
                    rec.status = ThreadStatus::Closed;
                }
            }
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::cli::bridge::config::AdapterKind;

    const SCOPE: ThreadScope<'_> = ThreadScope {
        listener: "alice:bridge",
        channel: "own-alice",
    };

    fn test_route(name: &str, lifecycle: Lifecycle) -> RouteConfig {
        RouteConfig {
            name: name.to_owned(),
            match_listener: None,
            match_agent: None,
            match_skill: None,
            match_channel: None,
            match_sender_owner: None,
            only_asks: false,
            allow_untrusted_external: false,
            allow_relayed: false,
            adapter: AdapterKind::Claude,
            lifecycle,
            idle_ttl: None,
            workdir: None,
            worktree: None,
            auto_claim: false,
            max_concurrent: None,
            max_dispatches_per_minute: None,
            timeout_seconds: None,
            command: Vec::new(),
            claude_bin: None,
            allowed_tools: Vec::new(),
            extra_args: Vec::new(),
            herdr_bin: None,
            pane_title: None,
            spawn_cmd: None,
            antigravity_endpoint: None,
            antigravity_csrf_env: None,
            antigravity_project_id: None,
            antigravity_environment_id: None,
            antigravity_model: None,
            antigravity_tags: Vec::new(),
            agy_bin: None,
        }
    }

    #[test]
    fn uuid_v4_has_valid_shape_and_version_bits() {
        let u = new_uuid_v4();
        assert_eq!(u.len(), 36);
        let bytes: Vec<&str> = u.split('-').collect();
        assert_eq!(bytes.len(), 5);
        assert!(bytes[2].starts_with('4'), "version 4 expected: {u}");
        let variant = bytes[3].chars().next().unwrap();
        assert!(
            matches!(variant, '8' | '9' | 'a' | 'b'),
            "RFC 4122 variant expected: {u}"
        );
    }

    #[test]
    fn warm_thread_resumes_within_ttl_and_rotates_after_expiry() {
        let mut state = BridgeState::default();
        let warm = test_route("claude-warm", Lifecycle::Warm);
        let t0 = Utc::now();

        let (id1, resume1) = state.resolve_thread(SCOPE, &warm, "thread-10", t0, 60);
        assert!(!resume1);

        let (id2, resume2) = state.resolve_thread(
            SCOPE,
            &warm,
            "thread-10",
            t0 + ChronoDuration::seconds(30),
            60,
        );
        assert!(resume2);
        assert_eq!(id2, id1);

        let (id3, resume3) = state.resolve_thread(
            SCOPE,
            &warm,
            "thread-10",
            t0 + ChronoDuration::seconds(95),
            60,
        );
        assert!(!resume3);
        assert_ne!(id3, id1);
    }

    #[test]
    fn ephemeral_never_resumes_and_persistent_survives_long_idle() {
        let mut state = BridgeState::default();
        let eph = test_route("eph", Lifecycle::Ephemeral);
        let pers = test_route("pers", Lifecycle::Persistent);
        let t0 = Utc::now();

        let (e1, r1) = state.resolve_thread(SCOPE, &eph, "msg-1", t0, 60);
        let (e2, r2) =
            state.resolve_thread(SCOPE, &eph, "msg-1", t0 + ChronoDuration::seconds(1), 60);
        assert!(!r1 && !r2);
        assert_ne!(e1, e2);

        let (p1, pr1) = state.resolve_thread(SCOPE, &pers, "main", t0, 60);
        let (p2, pr2) =
            state.resolve_thread(SCOPE, &pers, "main", t0 + ChronoDuration::days(10), 60);
        assert!(!pr1 && pr2);
        assert_eq!(p1, p2);
    }

    #[test]
    fn persistent_threads_resume_only_in_their_listener_and_channel() {
        let mut state = BridgeState::default();
        let route = test_route("pers", Lifecycle::Persistent);
        let t0 = Utc::now();
        let team = ThreadScope {
            channel: "general",
            ..SCOPE
        };
        let other_listener = ThreadScope {
            listener: "alice-dev:bridge",
            ..SCOPE
        };
        let (own, _) = state.resolve_thread(SCOPE, &route, "persistent", t0, 60);
        let (team_id, same_team) = state.resolve_thread(team, &route, "persistent", t0, 60);
        let (other, same_listener) =
            state.resolve_thread(other_listener, &route, "persistent", t0, 60);

        assert!(!same_team && !same_listener);
        assert_ne!(own, team_id);
        assert_ne!(own, other);
        assert_eq!(
            state.resolve_thread(SCOPE, &route, "persistent", t0, 60),
            (own, true)
        );
    }

    #[test]
    fn old_state_keeps_cursors_and_starts_fresh_conversations() {
        let old_json = serde_json::json!({
            "listeners": { "alice:bridge": { "last_acked_id": 7 } },
            "threads": {
                "worker:persistent": {
                    "route": "worker", "thread_key": "persistent", "session_id": "old-session",
                    "created_at": "2026-12-07T10:00:00Z", "last_used_at": "2026-12-07T10:15:00Z",
                    "dispatches": 2, "status": "Active"
                }
            },
            "message_threads": { "7": "persistent" }
        });
        let state: BridgeState = serde_json::from_value(old_json).unwrap();

        assert_eq!(state.listeners["alice:bridge"].last_acked_id, 7);
        assert!(state.threads.is_empty());
        assert_eq!(state.resolve_thread_key(8, Some(7)), "msg-7");
    }
}
