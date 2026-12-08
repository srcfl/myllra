//! `keeper.toml`: which agent the keeper is, what it watches, and who does its thinking.
//!
//! Each watch is a section; a section left out is a watch that does not run. Without `[worker]`
//! the keeper only watches and tells: it takes no ask and fixes nothing itself.

use std::path::{Path, PathBuf};

use serde::{Deserialize, Serialize};

use crate::cli::bridge::config::{
    AdapterKind, Lifecycle, RouteConfig, expand_tilde, parse_duration_secs,
};
use crate::cli::config::{self, Env};

/// The longest a worker may run: the bridge's own limit.
const DEFAULT_WORKER_TIMEOUT: u64 = 3600;

#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct KeeperConfig {
    /// The keeper's own agent. Its key is in the myllra config file, as for any agent.
    pub agent: String,
    /// The session the keeper watches and posts from. Its workers get sessions below it.
    #[serde(default = "default_session")]
    pub session: String,
    /// Where the keeper says what it found and posts the asks it works on.
    #[serde(default = "default_channel")]
    pub channel: String,
    /// People (or agents) the keeper names when it cannot fix something itself.
    #[serde(default)]
    pub escalate_to: Vec<String>,
    /// The server, when it is not the one in the myllra config file or `MYLLRA_URL`.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub url: Option<String>,
    /// Default: `keeper.json` beside the bridge's state, `~/.local/state/myllra/`.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub state_file: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub ci: Option<CiConfig>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub health: Option<HealthConfig>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub asks: Option<AsksConfig>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub routing: Option<RoutingConfig>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub gate: Option<GateConfig>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub digest: Option<DigestConfig>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub worker: Option<WorkerConfig>,
}

/// GitHub Actions on one branch, read with the `gh` command line.
#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct CiConfig {
    /// `owner/name`, such as `srcfl/myllra`.
    pub repo: String,
    #[serde(default = "default_branch")]
    pub branch: String,
    /// The workflow file whose runs count, such as `ci.yml`.
    #[serde(default = "default_workflow")]
    pub workflow: String,
    #[serde(default = "default_ci_every")]
    pub every: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub gh_bin: Option<String>,
    /// How many red runs in a row the keeper tries to fix before it asks people.
    #[serde(default = "default_max_tries")]
    pub max_tries: u32,
}

/// The server's `/healthz`.
#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct HealthConfig {
    pub url: String,
    #[serde(default = "default_health_every")]
    pub every: String,
    /// How many looks in a row must fail before the keeper calls it down.
    #[serde(default = "default_down_after")]
    pub down_after: u32,
    /// Run with the alarm on standard input when the keeper cannot post it, since Myllra itself
    /// does not answer. No shell: the first item is the program.
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub alert_command: Vec<String>,
}

/// Open asks that no one has taken.
#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct AsksConfig {
    #[serde(default = "default_asks_every")]
    pub every: String,
    /// An ask that names the keeper is taken at once; one that only reaches it, as in a channel
    /// it follows, waits this long for someone else first.
    #[serde(default = "default_take_after")]
    pub take_after: String,
    /// Also take an ask in any team channel that no one has claimed for this long. Left out: only
    /// the asks that reach the keeper.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub stale_after: Option<String>,
}

/// Routing misses (`GET /api/v1/routing/feedback`).
#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct RoutingConfig {
    #[serde(default = "default_routing_every")]
    pub every: String,
}

/// Outbound partner messages that wait in the gate for a person.
#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct GateConfig {
    #[serde(default = "default_gate_every")]
    pub every: String,
}

/// A short report on how the team's Myllra runs.
#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct DigestConfig {
    #[serde(default = "default_digest_every")]
    pub every: String,
}

/// Who does the thinking: one process per piece of work, as in a bridge route with
/// `lifecycle = "ephemeral"`.
#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct WorkerConfig {
    /// `claude`, `antigravity` (the `agy` command line) or `exec`.
    pub adapter: AdapterKind,
    /// A git repository: each piece of work runs in a fresh worktree of it.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub worktree: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub workdir: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub timeout_seconds: Option<u64>,
    /// How many pieces of work may run at once.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub max_concurrent: Option<usize>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub command: Vec<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub claude_bin: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub agy_bin: Option<String>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub allowed_tools: Vec<String>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub extra_args: Vec<String>,
    /// A file of `NAME=value` lines (mode 0600) whose variables each worker gets, such as
    /// `CLAUDE_CODE_OAUTH_TOKEN`. Read again for each piece of work, so a new token needs no
    /// restart.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub env_file: Option<String>,
}

fn default_session() -> String {
    "keeper".to_owned()
}
fn default_channel() -> String {
    "general".to_owned()
}
fn default_branch() -> String {
    "main".to_owned()
}
fn default_workflow() -> String {
    "ci.yml".to_owned()
}
fn default_ci_every() -> String {
    "1m".to_owned()
}
fn default_max_tries() -> u32 {
    2
}
fn default_health_every() -> String {
    "30s".to_owned()
}
fn default_down_after() -> u32 {
    2
}
fn default_asks_every() -> String {
    "1m".to_owned()
}
fn default_take_after() -> String {
    "10m".to_owned()
}
fn default_routing_every() -> String {
    "1h".to_owned()
}
fn default_gate_every() -> String {
    "2m".to_owned()
}
fn default_digest_every() -> String {
    "24h".to_owned()
}

/// A name with the shape of a handle: 1 to 32 of a-z, 0-9 and '-', starting with a letter or
/// digit.
fn is_handle(raw: &str) -> bool {
    let bytes = raw.as_bytes();
    !bytes.is_empty()
        && bytes.len() <= 32
        && bytes[0].is_ascii_alphanumeric()
        && bytes
            .iter()
            .all(|b| b.is_ascii_lowercase() || b.is_ascii_digit() || *b == b'-')
}

impl KeeperConfig {
    /// Checks every part before the keeper starts, so a typo stops it at once.
    pub fn validate(&self) -> Result<(), String> {
        if !is_handle(&self.agent) {
            return Err(format!(
                "agent {:?} is not a handle: a-z, 0-9 and '-', at most 32",
                self.agent
            ));
        }
        if self.session.trim().is_empty() || self.session.len() > 60 {
            return Err("session must be 1 to 60 characters".into());
        }
        if self.channel.trim().is_empty() {
            return Err("channel cannot be empty".into());
        }
        for name in &self.escalate_to {
            if !is_handle(name.trim_start_matches('@')) {
                return Err(format!("escalate_to: {name:?} is not a handle"));
            }
        }
        let every = |section: &str, raw: &str| {
            parse_duration_secs(raw).map_err(|err| format!("[{section}] every: {err}"))
        };
        if let Some(ci) = &self.ci {
            every("ci", &ci.every)?;
            let parts: Vec<&str> = ci.repo.split('/').collect();
            if parts.len() != 2 || parts.iter().any(|p| p.trim().is_empty()) {
                return Err(format!("[ci] repo {:?} must be owner/name", ci.repo));
            }
            if ci.branch.trim().is_empty() || ci.workflow.trim().is_empty() {
                return Err("[ci] branch and workflow cannot be empty".into());
            }
        }
        if let Some(health) = &self.health {
            every("health", &health.every)?;
            if !(health.url.starts_with("http://") || health.url.starts_with("https://")) {
                return Err(format!("[health] url {:?} is not http(s)", health.url));
            }
            if health.down_after == 0 {
                return Err("[health] down_after must be at least 1".into());
            }
        }
        if let Some(asks) = &self.asks {
            every("asks", &asks.every)?;
            parse_duration_secs(&asks.take_after)
                .map_err(|err| format!("[asks] take_after: {err}"))?;
            if let Some(raw) = &asks.stale_after {
                parse_duration_secs(raw).map_err(|err| format!("[asks] stale_after: {err}"))?;
            }
        }
        if let Some(routing) = &self.routing {
            every("routing", &routing.every)?;
        }
        if let Some(gate) = &self.gate {
            every("gate", &gate.every)?;
        }
        if let Some(digest) = &self.digest {
            every("digest", &digest.every)?;
        }
        if let Some(route) = self.worker_route() {
            if route.adapter == AdapterKind::Herdr {
                return Err(
                    "[worker] adapter \"herdr\" hands work to a pane that keeps running; use claude, antigravity or exec"
                        .into(),
                );
            }
            route
                .validate()
                .map_err(|err| format!("[worker] {}", err.replace("route \"keeper\" ", "")))?;
        }
        Ok(())
    }

    /// The worker as a bridge route: ephemeral, one process per piece of work.
    pub fn worker_route(&self) -> Option<RouteConfig> {
        let w = self.worker.as_ref()?;
        Some(RouteConfig {
            name: "keeper".to_owned(),
            match_listener: None,
            match_agent: None,
            match_skill: None,
            match_channel: None,
            match_sender_owner: None,
            only_asks: true,
            allow_untrusted_external: false,
            allow_relayed: false,
            adapter: w.adapter,
            lifecycle: Lifecycle::Ephemeral,
            idle_ttl: None,
            workdir: w.workdir.clone(),
            worktree: w.worktree.clone(),
            auto_claim: false,
            max_concurrent: Some(w.max_concurrent.unwrap_or(1)),
            max_dispatches_per_minute: None,
            timeout_seconds: Some(w.timeout_seconds.unwrap_or(DEFAULT_WORKER_TIMEOUT)),
            command: w.command.clone(),
            claude_bin: w.claude_bin.clone(),
            allowed_tools: w.allowed_tools.clone(),
            extra_args: w.extra_args.clone(),
            herdr_bin: None,
            pane_title: None,
            spawn_cmd: None,
            antigravity_endpoint: None,
            antigravity_csrf_env: None,
            antigravity_project_id: None,
            antigravity_environment_id: None,
            antigravity_model: None,
            antigravity_tags: Vec::new(),
            agy_bin: w.agy_bin.clone(),
        })
    }

    /// Where the keeper keeps what it has seen and done.
    pub fn state_path(&self, env: Env<'_>) -> Result<PathBuf, String> {
        if let Some(raw) = self.state_file.as_deref() {
            return Ok(expand_tilde(raw, config::var(env, "HOME").as_deref()));
        }
        let base = match config::var(env, "XDG_STATE_HOME") {
            Some(dir) => PathBuf::from(dir),
            None => {
                let home = config::var(env, "HOME").ok_or_else(|| {
                    "cannot tell where keeper state goes: set state_file, XDG_STATE_HOME or HOME"
                        .to_owned()
                })?;
                PathBuf::from(home).join(".local").join("state")
            }
        };
        Ok(base.join("myllra").join("keeper.json"))
    }

    /// The worker's `env_file`, with `~` expanded.
    pub fn env_file_path(&self, env: Env<'_>) -> Option<PathBuf> {
        let raw = self.worker.as_ref()?.env_file.as_deref()?;
        Some(expand_tilde(raw, config::var(env, "HOME").as_deref()))
    }

    /// `@a @b` for the people the keeper names when it needs help, or an empty string.
    pub fn escalation(&self) -> String {
        self.escalate_to
            .iter()
            .map(|name| format!("@{}", name.trim_start_matches('@')))
            .collect::<Vec<_>>()
            .join(" ")
    }
}

/// `--config`, else `MYLLRA_KEEPER_CONFIG`, else `$XDG_CONFIG_HOME/myllra/keeper.toml`, else
/// `~/.config/myllra/keeper.toml`.
pub fn config_path(flag: Option<&Path>, env: Env<'_>) -> Result<PathBuf, String> {
    if let Some(path) = flag {
        return Ok(path.to_path_buf());
    }
    if let Some(path) = config::var(env, "MYLLRA_KEEPER_CONFIG") {
        return Ok(PathBuf::from(path));
    }
    if let Some(dir) = config::var(env, "XDG_CONFIG_HOME") {
        return Ok(PathBuf::from(dir).join("myllra").join("keeper.toml"));
    }
    let home = config::var(env, "HOME").ok_or_else(|| {
        "cannot tell where keeper.toml goes: pass --config or set MYLLRA_KEEPER_CONFIG or HOME"
            .to_owned()
    })?;
    Ok(PathBuf::from(home)
        .join(".config")
        .join("myllra")
        .join("keeper.toml"))
}

/// Reads and checks `keeper.toml`.
pub fn load(path: &Path) -> Result<KeeperConfig, String> {
    let text = std::fs::read_to_string(path).map_err(|err| {
        format!(
            "could not read {}: {err} (run `myllra keeper init` to write one)",
            path.display()
        )
    })?;
    let cfg: KeeperConfig = toml::from_str(&text)
        .map_err(|err| format!("{} is not valid: {}", path.display(), err.message()))?;
    cfg.validate()?;
    Ok(cfg)
}

/// What `myllra keeper init` writes.
pub fn starter_toml() -> &'static str {
    r#"# myllra keeper: the agent that looks after Myllra. docs/KEEPER.md says what each part does.
# The server holds no intelligence; the keeper runs here, as any agent does, and hands the
# thinking to the worker below.

agent = "myllra-keeper"      # its own agent; log its key in with `myllra login --agent myllra-keeper`
session = "keeper"           # it watches and posts from this session; workers get keeper/<work>
channel = "general"          # where it says what it found and posts the asks it works on
escalate_to = ["fredrik"]    # whom it names when it cannot fix something

# GitHub Actions on main, read with `gh` (log in with `gh auth login`). A red run becomes an
# ask that the keeper takes: it finds why, fixes main or reverts, and follows the change out.
[ci]
repo = "srcfl/myllra"
branch = "main"
workflow = "ci.yml"
every = "1m"
max_tries = 2                # red runs in a row it tries to fix before it asks people

# /healthz. When it stops answering {"ok":true} the keeper says so in the channel, and again
# when it is back.
[health]
url = "https://myller.launch.sourceful.dev/healthz"
every = "30s"
down_after = 2
# alert_command = ["/usr/local/bin/notify-me"]   # gets the alarm on stdin when Myllra is down

# Open asks no one has taken. An ask that names @myllra-keeper is taken at once.
[asks]
every = "1m"
take_after = "10m"           # an ask that only reaches it waits this long for someone else
stale_after = "2h"           # also any team-channel ask no one has claimed for this long

# Routing misses: asks that fell back to a default agent or reached no one.
[routing]
every = "1h"

# Outbound partner messages waiting in the gate. The keeper reads each and tells the person
# who decides what it thinks. It never releases, masks or stops one itself.
[gate]
every = "2m"

# A short report on how the team's Myllra runs: open asks, silent agents, routing, CI, uptime.
[digest]
every = "24h"

# Who does the thinking: one Claude Code process per piece of work, in a fresh worktree.
# Use a checkout of its own, not one you work in.
[worker]
adapter = "claude"
worktree = "~/repositories/myllra-keeper"
timeout_seconds = 3600
max_concurrent = 1
allowed_tools = ["Bash", "Read", "Edit", "Write", "Grep", "Glob"]
# Each worker gets the NAME=value lines of this file (mode 0600) in its environment. Put the
# login from `claude setup-token` there as CLAUDE_CODE_OAUTH_TOKEN=..., never in this file.
env_file = "~/.config/myllra/keeper.env"
"#
}

#[cfg(test)]
mod tests {
    use std::collections::HashMap;

    use super::*;

    #[test]
    fn the_starter_parses_and_validates() {
        let cfg: KeeperConfig = toml::from_str(starter_toml()).expect("valid TOML");
        cfg.validate().expect("starter validates");
        assert_eq!(cfg.agent, "myllra-keeper");
        assert_eq!(cfg.escalation(), "@fredrik");
        let route = cfg.worker_route().unwrap();
        assert_eq!(route.adapter, AdapterKind::Claude);
        assert_eq!(route.lifecycle, Lifecycle::Ephemeral);
        assert!(route.runs_one_process_per_message(None));
        assert_eq!(route.timeout_seconds(), 3600);
        let vars = HashMap::from([("HOME", "/home/k")]);
        let env = |k: &str| vars.get(k).map(|v| (*v).to_owned());
        assert_eq!(
            cfg.env_file_path(&env),
            Some(PathBuf::from("/home/k/.config/myllra/keeper.env"))
        );
    }

    #[test]
    fn a_bare_config_watches_nothing_and_takes_defaults() {
        let cfg: KeeperConfig = toml::from_str("agent = \"k\"").unwrap();
        cfg.validate().unwrap();
        assert_eq!(cfg.session, "keeper");
        assert_eq!(cfg.channel, "general");
        assert!(cfg.ci.is_none() && cfg.worker_route().is_none());
        assert_eq!(cfg.env_file_path(&|_: &str| None), None);
        assert_eq!(cfg.escalation(), "");
    }

    #[test]
    fn mistakes_stop_it_before_it_starts() {
        let bad = |text: &str| {
            let cfg: KeeperConfig = toml::from_str(text).unwrap();
            cfg.validate().unwrap_err()
        };
        assert!(bad("agent = \"Bad Name\"").contains("not a handle"));
        assert!(bad("agent = \"k\"\n[ci]\nrepo = \"myllra\"").contains("owner/name"));
        assert!(bad("agent = \"k\"\n[health]\nurl = \"ftp://x\"").contains("http"));
        assert!(
            bad("agent = \"k\"\n[health]\nurl = \"http://x\"\ndown_after = 0")
                .contains("at least 1")
        );
        assert!(bad("agent = \"k\"\n[asks]\ntake_after = \"soon\"").contains("take_after"));
        assert!(bad("agent = \"k\"\n[worker]\nadapter = \"exec\"").contains("command"));
        assert!(bad("agent = \"k\"\n[worker]\nadapter = \"herdr\"").contains("herdr"));
        assert!(bad("agent = \"k\"\nescalate_to = [\"Fred Rik\"]").contains("escalate_to"));
        // An unknown key is a typo, not something to skip.
        assert!(toml::from_str::<KeeperConfig>("agent = \"k\"\nchanel = \"x\"").is_err());
    }

    #[test]
    fn paths_follow_the_flag_then_the_environment() {
        let vars = HashMap::from([("HOME", "/home/k"), ("XDG_CONFIG_HOME", "/xdg")]);
        let env = |k: &str| vars.get(k).map(|v| (*v).to_owned());
        assert_eq!(
            config_path(Some(Path::new("/f.toml")), &env).unwrap(),
            PathBuf::from("/f.toml")
        );
        assert_eq!(
            config_path(None, &env).unwrap(),
            PathBuf::from("/xdg/myllra/keeper.toml")
        );
        let cfg: KeeperConfig = toml::from_str("agent = \"k\"").unwrap();
        assert_eq!(
            cfg.state_path(&env).unwrap(),
            PathBuf::from("/home/k/.local/state/myllra/keeper.json")
        );
    }
}
