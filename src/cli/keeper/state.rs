//! `keeper.json`: what the keeper has seen and done, so that a restart neither repeats a post nor
//! starts the same work twice.

use std::collections::BTreeMap;
use std::fs;
use std::io;
use std::path::Path;

use chrono::{DateTime, Duration, Utc};
use serde::{Deserialize, Serialize};

use crate::cli::config::write_private_bytes;

/// How long the keeper remembers that it handled something.
const REMEMBER_DAYS: i64 = 30;

#[derive(Debug, Clone, Default, PartialEq, Serialize, Deserialize)]
pub struct KeeperState {
    /// Things handled, by key (`ci:123`, `ask:42`, `gate:7`), with when.
    #[serde(default)]
    pub handled: BTreeMap<String, DateTime<Utc>>,
    #[serde(default)]
    pub ci: CiState,
    #[serde(default)]
    pub health: HealthState,
    /// The newest routing event the keeper has looked at.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub routing_cursor: Option<i64>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub last_digest_at: Option<DateTime<Utc>>,
    /// Counts since the last digest.
    #[serde(default)]
    pub tally: Tally,
}

#[derive(Debug, Clone, Default, PartialEq, Eq, Serialize, Deserialize)]
pub struct CiState {
    /// The newest finished run on the branch failed.
    #[serde(default)]
    pub red: bool,
    /// Red runs in a row the keeper took on.
    #[serde(default)]
    pub tries: u32,
    /// It has asked people, since its tries ran out.
    #[serde(default)]
    pub escalated: bool,
    /// The run the keeper last looked at the result of.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub last_run: Option<i64>,
}

#[derive(Debug, Clone, Default, PartialEq, Eq, Serialize, Deserialize)]
pub struct HealthState {
    /// Failed looks in a row.
    #[serde(default)]
    pub fails: u32,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub first_fail_at: Option<DateTime<Utc>>,
    /// Set once `fails` reached `down_after`: the server is down since then.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub down_since: Option<DateTime<Utc>>,
    /// The first healthy response after an outage, while its recovery report is pending.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub recovered_at: Option<DateTime<Utc>>,
    /// What the last failed look saw, such as `HTTP 503`.
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub reason: String,
    /// The alarm, once it got out.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub alarm_id: Option<i64>,
    /// The alarm could not be posted in this outage, and the keeper said so and ran its
    /// `alert_command`.
    #[serde(default)]
    pub alerted: bool,
    /// Seconds down since the last digest.
    #[serde(default)]
    pub down_secs: i64,
}

impl HealthState {
    pub fn outage_seconds(&self, now: DateTime<Utc>) -> i64 {
        self.down_since.map_or(0, |since| {
            (self.recovered_at.unwrap_or(now) - since)
                .num_seconds()
                .max(0)
        })
    }
}

#[derive(Debug, Clone, Default, PartialEq, Eq, Serialize, Deserialize)]
pub struct Tally {
    /// Things it found: red runs, outages, routing misses, gate items.
    #[serde(default)]
    pub found: u64,
    /// Pieces of work it started.
    #[serde(default)]
    pub took: u64,
    /// Work that ended with the ask done.
    #[serde(default)]
    pub done: u64,
    /// Work that ended with the ask still open, released for someone else.
    #[serde(default)]
    pub handed_back: u64,
}

impl KeeperState {
    pub fn was_handled(&self, key: &str) -> bool {
        self.handled.contains_key(key)
    }

    pub fn mark_handled(&mut self, key: String, now: DateTime<Utc>) {
        self.handled.insert(key, now);
    }

    /// Forgets what was handled more than a month ago.
    pub fn prune(&mut self, now: DateTime<Utc>) {
        let cutoff = now - Duration::days(REMEMBER_DAYS);
        self.handled.retain(|_, at| *at >= cutoff);
    }
}

pub fn load(path: &Path) -> Result<KeeperState, String> {
    match fs::read(path) {
        Ok(bytes) => serde_json::from_slice(&bytes)
            .map_err(|err| format!("{} is not valid keeper state: {err}", path.display())),
        Err(err) if err.kind() == io::ErrorKind::NotFound => Ok(KeeperState::default()),
        Err(err) => Err(format!("could not read {}: {err}", path.display())),
    }
}

pub fn save(path: &Path, state: &KeeperState) -> Result<(), String> {
    let bytes = serde_json::to_vec_pretty(state)
        .map_err(|err| format!("could not encode keeper state: {err}"))?;
    write_private_bytes(path, &bytes)
        .map_err(|err| format!("could not write {}: {err}", path.display()))
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn handled_things_are_remembered_for_a_month() {
        let now = Utc::now();
        let mut state = KeeperState::default();
        state.mark_handled("ci:1".into(), now - Duration::days(40));
        state.mark_handled("ask:2".into(), now - Duration::days(2));
        state.prune(now);
        assert!(!state.was_handled("ci:1"));
        assert!(state.was_handled("ask:2"));
    }

    #[test]
    fn state_survives_a_round_trip_and_a_missing_file_is_empty() {
        let dir = std::env::temp_dir().join(format!(
            "myllra-keeper-state-{}-{:x}",
            std::process::id(),
            rand::random::<u64>()
        ));
        let path = dir.join("keeper.json");
        assert_eq!(load(&path).unwrap(), KeeperState::default());
        let mut state = KeeperState::default();
        state.ci.red = true;
        state.routing_cursor = Some(9);
        state.mark_handled("gate:3".into(), Utc::now());
        save(&path, &state).unwrap();
        assert_eq!(load(&path).unwrap(), state);
        let _ = fs::remove_dir_all(&dir);
    }
}
