//! Bridge configuration (`~/.config/myllra/bridge.toml`): loading, tilde expansion,
//! validation, and starter template generation.

use std::collections::BTreeSet;
use std::fs;
use std::path::{Path, PathBuf};

use serde::{Deserialize, Serialize};

use crate::cli::config::{self, Env};

const DEFAULT_IDLE_TTL_SECS: u64 = 30 * 60;
const DEFAULT_MAX_CONCURRENT: usize = 1;
const MAX_CONCURRENT_LIMIT: usize = 32;
const DEFAULT_MAX_DISPATCHES_PER_MIN: u32 = 20;
const MAX_DISPATCHES_PER_MIN_LIMIT: u32 = 600;
const DEFAULT_TIMEOUT_SECS: u64 = 300;
const MIN_TIMEOUT_SECS: u64 = 5;
const MAX_TIMEOUT_SECS: u64 = 3600;

/// Top-level `bridge.toml` configuration.
#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
pub struct BridgeConfig {
    /// Optional server URL override (otherwise resolved per `myllra` CLI config / `MYLLRA_URL`).
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub url: Option<String>,
    /// Where bridge cursor & thread state is stored (default: `~/.local/state/myllra/bridge.json`).
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub state_file: Option<String>,
    /// Default idle TTL for `warm` threads, e.g. `"30m"` (default: `30m`).
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub default_idle_ttl: Option<String>,
    /// One SSE listener per `(agent, session)` identity.
    #[serde(default)]
    pub listeners: Vec<ListenerConfig>,
    /// Routing rules mapping incoming messages to local adapters.
    #[serde(default)]
    pub routes: Vec<RouteConfig>,
}

/// One SSE listener identity (`(agent, session)`).
#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
pub struct ListenerConfig {
    pub agent: String,
    pub session: String,
    #[serde(default)]
    pub skills: Vec<SkillEntry>,
}

/// Skill advertised by a bridge listener session (`PUT /api/v1/me/skills/{name}`).
#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
pub struct SkillEntry {
    pub name: String,
    #[serde(default)]
    pub about: String,
}

/// How a matched route launches or wakes a local worker.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum AdapterKind {
    Exec,
    Claude,
    Herdr,
    Antigravity,
}

/// How a route retains thread context across messages.
#[derive(Debug, Clone, Copy, Default, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum Lifecycle {
    #[default]
    Ephemeral,
    Warm,
    Persistent,
}

/// One message-to-adapter route.
#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct RouteConfig {
    pub name: String,
    #[serde(default)]
    pub match_listener: Option<String>,
    #[serde(default)]
    pub match_agent: Option<String>,
    #[serde(default)]
    pub match_skill: Option<String>,
    #[serde(default)]
    pub match_channel: Option<String>,
    /// Match the owner of the authenticated sending agent. Hooks do not pass this filter.
    #[serde(default)]
    pub match_sender_owner: Option<String>,
    #[serde(default)]
    pub only_asks: bool,
    /// Security boundary: external partner messages are blocked unless explicitly opted in.
    #[serde(default)]
    pub allow_untrusted_external: bool,
    /// For a `match_channel` on an own channel (`own` or `own-<handle>`): copies the server
    /// relayed there from an agent of another person are skipped unless this is true. Before
    /// relaying, only that person's own agents wrote there.
    #[serde(default)]
    pub allow_relayed: bool,
    pub adapter: AdapterKind,
    #[serde(default)]
    pub lifecycle: Lifecycle,
    #[serde(default)]
    pub idle_ttl: Option<String>,
    #[serde(default)]
    pub workdir: Option<String>,
    /// A git repository. Each dispatch then runs in a fresh detached worktree of its `HEAD`.
    #[serde(default)]
    pub worktree: Option<String>,
    #[serde(default)]
    pub auto_claim: bool,
    #[serde(default)]
    pub max_concurrent: Option<usize>,
    #[serde(default)]
    pub max_dispatches_per_minute: Option<u32>,
    #[serde(default)]
    pub timeout_seconds: Option<u64>,
    #[serde(default)]
    pub command: Vec<String>,
    #[serde(default)]
    pub claude_bin: Option<String>,
    #[serde(default)]
    pub allowed_tools: Vec<String>,
    #[serde(default)]
    pub extra_args: Vec<String>,
    #[serde(default)]
    pub herdr_bin: Option<String>,
    #[serde(default)]
    pub pane_title: Option<String>,
    #[serde(default)]
    pub spawn_cmd: Option<String>,
    #[serde(default)]
    pub antigravity_endpoint: Option<String>,
    #[serde(default)]
    pub antigravity_csrf_env: Option<String>,
    #[serde(default)]
    pub antigravity_project_id: Option<String>,
    #[serde(default)]
    pub antigravity_environment_id: Option<String>,
    #[serde(default)]
    pub antigravity_model: Option<String>,
    #[serde(default)]
    pub antigravity_tags: Vec<String>,
    #[serde(default)]
    pub agy_bin: Option<String>,
}

impl BridgeConfig {
    /// Default idle TTL in seconds across all `warm` routes.
    pub fn default_idle_ttl_secs(&self) -> Result<u64, String> {
        match self.default_idle_ttl.as_deref() {
            Some(raw) => parse_duration_secs(raw),
            None => Ok(DEFAULT_IDLE_TTL_SECS),
        }
    }

    /// Resolved path to the bridge state JSON file.
    pub fn state_path(&self, env: Env<'_>) -> Result<PathBuf, String> {
        if let Some(raw) = self.state_file.as_deref() {
            return Ok(expand_tilde(raw, config::var(env, "HOME").as_deref()));
        }
        if let Some(dir) = config::var(env, "XDG_STATE_HOME") {
            return Ok(config::or_legacy_folder(
                PathBuf::from(dir).join("myllra").join("bridge.json"),
            ));
        }
        let home = config::var(env, "HOME").ok_or_else(|| {
            "cannot tell where bridge state goes: set state_file, XDG_STATE_HOME, or HOME"
                .to_owned()
        })?;
        Ok(config::or_legacy_folder(
            PathBuf::from(home)
                .join(".local")
                .join("state")
                .join("myllra")
                .join("bridge.json"),
        ))
    }

    /// Validates all listeners, routes, durations, and bounds before starting.
    pub fn validate(&self) -> Result<(), String> {
        self.default_idle_ttl_secs()?;
        if self.listeners.is_empty() {
            return Err("bridge config needs at least one [[listeners]] entry".into());
        }
        if self.routes.is_empty() {
            return Err("bridge config needs at least one [[routes]] entry".into());
        }
        let mut seen_listeners = BTreeSet::new();
        for listener in &self.listeners {
            let agent = listener.agent.trim();
            let session = listener.session.trim();
            if agent.is_empty() || session.is_empty() {
                return Err("every [[listeners]] entry needs non-empty agent and session".into());
            }
            let key = format!(
                "{}:{}",
                agent.to_ascii_lowercase(),
                session.to_ascii_lowercase()
            );
            if !seen_listeners.insert(key) {
                return Err(format!(
                    "duplicate listener for agent {agent:?} and session {session:?}"
                ));
            }
            for skill in &listener.skills {
                if skill.name.trim().is_empty() {
                    return Err(format!(
                        "listener {agent}/{session} has a skill with an empty name"
                    ));
                }
            }
        }
        let mut seen_routes = BTreeSet::new();
        for route in &self.routes {
            let name = route.name.trim();
            if name.is_empty() {
                return Err("every [[routes]] entry needs a non-empty name".into());
            }
            if !seen_routes.insert(name.to_owned()) {
                return Err(format!("duplicate route name {name:?}"));
            }
            route.validate()?;
        }
        Ok(())
    }
}

impl RouteConfig {
    /// Checks one route on its own: durations, bounds, and what its adapter needs.
    pub fn validate(&self) -> Result<(), String> {
        let route = self;
        let name = route.name.trim();
        if name.is_empty() {
            return Err("every [[routes]] entry needs a non-empty name".into());
        }
        if let Some(ttl) = route.idle_ttl.as_deref() {
            parse_duration_secs(ttl).map_err(|err| format!("route {name:?} idle_ttl: {err}"))?;
        }
        if route
            .match_sender_owner
            .as_deref()
            .is_some_and(|owner| owner.is_empty() || owner.chars().any(char::is_whitespace))
        {
            return Err(format!(
                "route {name:?} match_sender_owner needs a person handle"
            ));
        }
        let mc = route.max_concurrent();
        if !(1..=MAX_CONCURRENT_LIMIT).contains(&mc) {
            return Err(format!(
                "route {name:?} max_concurrent must be 1..={MAX_CONCURRENT_LIMIT} (got {mc})"
            ));
        }
        let rpm = route.max_dispatches_per_minute();
        if !(1..=MAX_DISPATCHES_PER_MIN_LIMIT).contains(&rpm) {
            return Err(format!(
                "route {name:?} max_dispatches_per_minute must be 1..={MAX_DISPATCHES_PER_MIN_LIMIT} (got {rpm})"
            ));
        }
        let timeout = route.timeout_seconds();
        if !(MIN_TIMEOUT_SECS..=MAX_TIMEOUT_SECS).contains(&timeout) {
            return Err(format!(
                "route {name:?} timeout_seconds must be {MIN_TIMEOUT_SECS}..={MAX_TIMEOUT_SECS} (got {timeout})"
            ));
        }
        if route.adapter == AdapterKind::Exec && route.command.is_empty() {
            return Err(format!(
                "route {name:?} uses adapter = \"exec\" and needs a non-empty command array"
            ));
        }
        if route.antigravity_environment_id.is_some() && route.antigravity_project_id.is_none() {
            return Err(format!(
                "route {name:?} sets antigravity_environment_id without antigravity_project_id"
            ));
        }
        if let Some(ref raw_ep) = route.antigravity_endpoint {
            normalize_antigravity_endpoint(raw_ep)
                .map_err(|err| format!("route {name:?} antigravity_endpoint: {err}"))?;
        }
        if let Some(repo) = route.worktree.as_deref() {
            route.check_worktree(name, repo)?;
        }
        Ok(())
    }

    pub fn idle_ttl_secs(&self, default_secs: u64) -> Result<u64, String> {
        match self.idle_ttl.as_deref() {
            Some(raw) => parse_duration_secs(raw),
            None => Ok(default_secs),
        }
    }

    pub fn max_concurrent(&self) -> usize {
        self.max_concurrent.unwrap_or(DEFAULT_MAX_CONCURRENT)
    }

    pub fn max_dispatches_per_minute(&self) -> u32 {
        self.max_dispatches_per_minute
            .unwrap_or(DEFAULT_MAX_DISPATCHES_PER_MIN)
    }

    pub fn timeout_seconds(&self) -> u64 {
        self.timeout_seconds.unwrap_or(DEFAULT_TIMEOUT_SECS)
    }

    pub fn resolved_workdir(&self, home: Option<&str>) -> Option<PathBuf> {
        self.workdir.as_deref().map(|raw| expand_tilde(raw, home))
    }

    /// The repository `worktree` names, with `~` expanded.
    pub fn resolved_worktree_repo(&self, home: Option<&str>) -> Option<PathBuf> {
        self.worktree.as_deref().map(|raw| expand_tilde(raw, home))
    }

    /// The configured Antigravity HTTP endpoint or the environment fallback. A worktree needs
    /// the local `agy` CLI, and an explicit `agy_bin` takes precedence over the fallback.
    pub fn antigravity_http_endpoint<'a>(
        &'a self,
        env_endpoint: Option<&'a str>,
    ) -> Option<&'a str> {
        if self.adapter != AdapterKind::Antigravity || self.worktree.is_some() {
            return None;
        }
        self.antigravity_endpoint
            .as_deref()
            .or(env_endpoint.filter(|_| self.agy_bin.is_none()))
    }

    /// True when each dispatch starts one process that is the whole worker: the process ends,
    /// the work ends. `ephemeral` with `exec`, `claude`, or `antigravity` through the `agy` CLI.
    /// `herdr` and Antigravity over HTTP hand the message to something that keeps running.
    pub fn runs_one_process_per_message(&self, env_antigravity_ls: Option<&str>) -> bool {
        self.lifecycle == Lifecycle::Ephemeral
            && match self.adapter {
                AdapterKind::Exec | AdapterKind::Claude => true,
                AdapterKind::Antigravity => {
                    self.antigravity_http_endpoint(env_antigravity_ls).is_none()
                }
                AdapterKind::Herdr => false,
            }
    }

    fn check_worktree(&self, name: &str, repo: &str) -> Result<(), String> {
        if repo.trim().is_empty() {
            return Err(format!(
                "route {name:?} worktree must name a git repository"
            ));
        }
        if self.workdir.is_some() {
            return Err(format!(
                "route {name:?} sets both worktree and workdir; the worktree is the working folder, so drop workdir"
            ));
        }
        if self.lifecycle != Lifecycle::Ephemeral {
            return Err(format!(
                "route {name:?} worktree needs lifecycle = \"ephemeral\": each message gets a fresh worktree"
            ));
        }
        match self.adapter {
            AdapterKind::Herdr => Err(format!(
                "route {name:?} worktree does not work with adapter = \"herdr\": the pane keeps its own folder"
            )),
            AdapterKind::Antigravity if self.antigravity_endpoint.is_some() => Err(format!(
                "route {name:?} worktree needs the agy CLI; drop antigravity_endpoint"
            )),
            _ => Ok(()),
        }
    }
}

/// Resolves the bridge config file path: `--config`, else `MYLLRA_BRIDGE_CONFIG`, else
/// `$XDG_CONFIG_HOME/myllra/bridge.toml`, else `~/.config/myllra/bridge.toml`.
pub fn bridge_config_path(flag: Option<&Path>, env: Env<'_>) -> Result<PathBuf, String> {
    if let Some(path) = flag {
        return Ok(path.to_path_buf());
    }
    if let Some(path) = config::var(env, "MYLLRA_BRIDGE_CONFIG") {
        return Ok(PathBuf::from(path));
    }
    if let Some(dir) = config::var(env, "XDG_CONFIG_HOME") {
        return Ok(config::or_legacy_folder(
            PathBuf::from(dir).join("myllra").join("bridge.toml"),
        ));
    }
    let home = config::var(env, "HOME").ok_or_else(|| {
        "cannot tell where bridge.toml goes: pass --config or set MYLLRA_BRIDGE_CONFIG or HOME"
            .to_owned()
    })?;
    Ok(config::or_legacy_folder(
        PathBuf::from(home)
            .join(".config")
            .join("myllra")
            .join("bridge.toml"),
    ))
}

/// Loads and validates `bridge.toml` from `path`.
pub fn load_config(path: &Path) -> Result<BridgeConfig, String> {
    let text = fs::read_to_string(path).map_err(|err| {
        format!(
            "could not read {}: {err} (run `myllra bridge init` to create a starter config)",
            path.display()
        )
    })?;
    let cfg: BridgeConfig = toml::from_str(&text)
        .map_err(|err| format!("{} is not valid TOML: {}", path.display(), err.message()))?;
    cfg.validate()?;
    Ok(cfg)
}

/// Parses durations like `"45s"`, `"30m"`, `"2h"`, `"1d"` (or plain seconds) into seconds.
pub fn parse_duration_secs(raw: &str) -> Result<u64, String> {
    let trimmed = raw.trim();
    if trimmed.is_empty() {
        return Err("duration cannot be empty".into());
    }
    let (digits, mult) = if let Some(n) = trimmed.strip_suffix('s') {
        (n, 1_u64)
    } else if let Some(n) = trimmed.strip_suffix('m') {
        (n, 60_u64)
    } else if let Some(n) = trimmed.strip_suffix('h') {
        (n, 3600_u64)
    } else if let Some(n) = trimmed.strip_suffix('d') {
        (n, 86_400_u64)
    } else {
        (trimmed, 1_u64)
    };
    let n: u64 = digits
        .trim()
        .parse()
        .map_err(|_| format!("invalid duration {raw:?}; use e.g. 30s, 30m, 2h, 1d"))?;
    let secs = n
        .checked_mul(mult)
        .ok_or_else(|| format!("duration {raw:?} is too large"))?;
    if secs == 0 {
        return Err("duration must be at least 1s".into());
    }
    Ok(secs)
}

/// Expands a leading `~/` (or bare `~`) using `home` when available.
pub fn expand_tilde(raw: &str, home: Option<&str>) -> PathBuf {
    let trimmed = raw.trim();
    if let Some(home) = home {
        if trimmed == "~" {
            return PathBuf::from(home);
        }
        if let Some(rest) = trimmed.strip_prefix("~/") {
            return PathBuf::from(home).join(rest);
        }
    }
    PathBuf::from(trimmed)
}

/// Normalizes an Antigravity `ConversationService` endpoint (`host:port` or `http://...`)
/// into a base URL without a trailing slash.
pub fn normalize_antigravity_endpoint(raw: &str) -> Result<String, String> {
    let trimmed = raw.trim().trim_end_matches('/');
    if trimmed.is_empty() {
        return Err("endpoint cannot be empty".into());
    }
    let with_scheme = if trimmed.contains("://") {
        trimmed.to_owned()
    } else {
        format!("http://{trimmed}")
    };
    let parsed = reqwest::Url::parse(&with_scheme)
        .map_err(|err| format!("invalid endpoint URL {raw:?}: {err}"))?;
    if !matches!(parsed.scheme(), "http" | "https") || parsed.host().is_none() {
        return Err(format!(
            "endpoint {raw:?} must be an http or https host[:port]"
        ));
    }
    Ok(with_scheme)
}

/// Starter `bridge.toml` written by `myllra bridge init`.
pub fn starter_toml() -> &'static str {
    r#"# Myllra local bridge daemon configuration (`myllra bridge run`)
# Keeps a persistent SSE connection outside any coding harness and dispatches
# incoming messages to local threads on demand. See docs/LOCAL_BRIDGE_RFC.md.
# Set a logged-in agent handle, its owner's person handle and a work directory before running this.

default_idle_ttl = "30m"

[[listeners]]
agent = "your-agent"
session = "local-bridge"
skills = [
  { name = "local-claude", about = "Local Claude Code runner" },
]

# Warm Claude Code thread: hibernates with 0 CPU/RAM when idle and wakes with --resume
[[routes]]
name = "claude-warm"
match_skill = "local-claude"
match_channel = "own"
match_sender_owner = "your-handle"
only_asks = true
adapter = "claude"
lifecycle = "warm"
idle_ttl = "45m"
workdir = "~/repositories/myllra"
auto_claim = true
max_concurrent = 1
max_dispatches_per_minute = 12
# Only approve tools that this route needs.

# Example: warm Antigravity thread via `agy` CLI (`--resume`) or local ConversationService HTTP
# [[routes]]
# name = "agy-warm"
# match_skill = "macmini-agy"
# adapter = "antigravity"
# lifecycle = "warm"
# idle_ttl = "45m"
# workdir = "~/repositories/myllra"
# antigravity_model = "flash"
# # Optional HTTP mode: set antigravity_endpoint (or ANTIGRAVITY_LS_ADDRESS) + ANTIGRAVITY_CSRF_TOKEN env

# Example: send tasks to a Herdr agent pane
# [[routes]]
# name = "herdr-worker"
# match_skill = "macmini-herdr"
# adapter = "herdr"
# lifecycle = "persistent"
# pane_title = "myllra-worker"
# workdir = "~/repositories/myllra"

# Example: generic script receiving Message JSON on stdin
# [[routes]]
# name = "exec-logger"
# match_channel = "ops"
# adapter = "exec"
# lifecycle = "ephemeral"
# command = ["/usr/local/bin/handle-ops-event"]

# Example: one fresh Claude Code process per ask, each in its own git worktree of the repo's HEAD.
# The bridge claims the ask, renews the claim while the process runs, and kills the process group
# at timeout_seconds. If the process ends without `myllra done`, the bridge releases the claim and
# says so in a reply. A clean worktree is removed; one with changes or commits is kept.
# [[routes]]
# name = "claude-per-ask"
# match_skill = "macmini-fixer"
# match_channel = "own"
# match_sender_owner = "your-handle"
# only_asks = true
# adapter = "claude"
# lifecycle = "ephemeral"
# worktree = "~/repositories/myllra"
# auto_claim = true
# max_concurrent = 2
# timeout_seconds = 1800
"#
}

#[cfg(test)]
mod tests {
    use std::collections::HashMap;

    use super::*;

    #[test]
    fn starter_template_parses_and_validates() {
        let cfg: BridgeConfig = toml::from_str(starter_toml()).expect("valid starter TOML");
        cfg.validate().expect("starter config validates");
        assert_eq!(cfg.listeners.len(), 1);
        assert_eq!(cfg.routes.len(), 1);
        assert_eq!(cfg.routes[0].adapter, AdapterKind::Claude);
        let route = &cfg.routes[0];
        assert_eq!(route.lifecycle, Lifecycle::Warm);
        assert!(route.only_asks);
        assert_eq!(route.match_channel.as_deref(), Some("own"));
        assert_eq!(route.match_sender_owner.as_deref(), Some("your-handle"));
        assert!(route.allowed_tools.is_empty());
    }

    #[test]
    fn rejects_unknown_route_settings_and_empty_sender_owners() {
        let typo = starter_toml().replace("match_sender_owner", "match_sender_ownr");
        let err = toml::from_str::<BridgeConfig>(&typo).unwrap_err();
        assert!(err.message().contains("unknown field"));

        let blank = starter_toml().replace("your-handle", " ");
        let cfg = toml::from_str::<BridgeConfig>(&blank).unwrap();
        assert!(cfg.validate().unwrap_err().contains("match_sender_owner"));
    }

    #[test]
    fn config_path_precedence_and_tilde_expansion() {
        let vars = HashMap::from([
            ("HOME", "/Users/fredde"),
            ("XDG_CONFIG_HOME", "/tmp/xdg"),
            ("MYLLRA_BRIDGE_CONFIG", "/tmp/explicit-bridge.toml"),
        ]);
        let env = |k: &str| vars.get(k).map(|v| (*v).to_owned());

        assert_eq!(
            bridge_config_path(Some(Path::new("/tmp/flag.toml")), &env).unwrap(),
            PathBuf::from("/tmp/flag.toml")
        );
        assert_eq!(
            bridge_config_path(None, &env).unwrap(),
            PathBuf::from("/tmp/explicit-bridge.toml")
        );
        let no_override = |k: &str| {
            if k == "MYLLRA_BRIDGE_CONFIG" {
                None
            } else {
                vars.get(k).map(|v| (*v).to_owned())
            }
        };
        assert_eq!(
            bridge_config_path(None, &no_override).unwrap(),
            PathBuf::from("/tmp/xdg/myllra/bridge.toml")
        );

        assert_eq!(
            expand_tilde("~/repositories/myllra", Some("/Users/fredde")),
            PathBuf::from("/Users/fredde/repositories/myllra")
        );
        assert_eq!(
            expand_tilde("~", Some("/Users/fredde")),
            PathBuf::from("/Users/fredde")
        );
    }

    #[test]
    fn duration_parsing_and_validation_errors() {
        assert_eq!(parse_duration_secs("45s").unwrap(), 45);
        assert_eq!(parse_duration_secs("30m").unwrap(), 1800);
        assert_eq!(parse_duration_secs("2h").unwrap(), 7200);
        assert_eq!(parse_duration_secs("1d").unwrap(), 86_400);
        assert!(parse_duration_secs("0s").is_err());
        assert!(parse_duration_secs("abc").is_err());

        let mut cfg: BridgeConfig = toml::from_str(starter_toml()).unwrap();
        cfg.routes[0].adapter = AdapterKind::Exec;
        cfg.routes[0].command.clear();
        assert!(cfg.validate().is_err());

        let mut agy_cfg: BridgeConfig = toml::from_str(starter_toml()).unwrap();
        agy_cfg.routes[0].adapter = AdapterKind::Antigravity;
        agy_cfg.routes[0].antigravity_environment_id = Some("env-1".to_owned());
        assert!(agy_cfg.validate().is_err());

        agy_cfg.routes[0].antigravity_project_id = Some("proj-1".to_owned());
        agy_cfg.routes[0].antigravity_endpoint = Some("not a valid url".to_owned());
        assert!(agy_cfg.validate().is_err());

        agy_cfg.routes[0].antigravity_endpoint = Some("127.0.0.1:4242".to_owned());
        agy_cfg.validate().unwrap();
        assert_eq!(
            normalize_antigravity_endpoint("127.0.0.1:4242/").unwrap(),
            "http://127.0.0.1:4242"
        );
    }

    #[test]
    fn worktree_needs_an_ephemeral_one_process_route() {
        let base: BridgeConfig = toml::from_str(starter_toml()).unwrap();
        let with = |edit: &dyn Fn(&mut RouteConfig)| {
            let mut cfg = base.clone();
            let route = &mut cfg.routes[0];
            route.lifecycle = Lifecycle::Ephemeral;
            route.workdir = None;
            route.worktree = Some("~/repositories/myllra".to_owned());
            edit(route);
            cfg.validate()
        };

        with(&|_| {}).expect("ephemeral claude with a worktree is fine");
        with(&|r| {
            r.adapter = AdapterKind::Exec;
            r.command = vec!["/bin/true".to_owned()];
        })
        .expect("exec is fine");
        with(&|r| r.adapter = AdapterKind::Antigravity).expect("agy CLI is fine");

        let err = with(&|r| r.lifecycle = Lifecycle::Warm).unwrap_err();
        assert!(err.contains("ephemeral"), "{err}");
        let err = with(&|r| r.workdir = Some("/tmp".to_owned())).unwrap_err();
        assert!(err.contains("workdir"), "{err}");
        let err = with(&|r| r.adapter = AdapterKind::Herdr).unwrap_err();
        assert!(err.contains("herdr"), "{err}");
        let err = with(&|r| {
            r.adapter = AdapterKind::Antigravity;
            r.antigravity_endpoint = Some("127.0.0.1:4242".to_owned());
        })
        .unwrap_err();
        assert!(err.contains("agy CLI"), "{err}");
        let err = with(&|r| r.worktree = Some("  ".to_owned())).unwrap_err();
        assert!(err.contains("git repository"), "{err}");

        let mut route = base.routes[0].clone();
        assert!(
            !route.runs_one_process_per_message(None),
            "warm is not one process"
        );
        route.lifecycle = Lifecycle::Ephemeral;
        assert!(route.runs_one_process_per_message(None));
        route.adapter = AdapterKind::Herdr;
        assert!(!route.runs_one_process_per_message(None));
        route.worktree = Some("~/src/repo".to_owned());
        assert_eq!(
            route.resolved_worktree_repo(Some("/Users/fredde")),
            Some(PathBuf::from("/Users/fredde/src/repo"))
        );
    }

    #[test]
    fn antigravity_claim_lifetime_uses_the_effective_transport() {
        let cfg: BridgeConfig = toml::from_str(starter_toml()).unwrap();
        let mut route = cfg.routes.into_iter().next().unwrap();
        route.adapter = AdapterKind::Antigravity;
        route.lifecycle = Lifecycle::Ephemeral;
        let endpoint = Some("127.0.0.1:4242");

        assert_eq!(route.antigravity_http_endpoint(endpoint), endpoint);
        assert!(!route.runs_one_process_per_message(endpoint));

        route.agy_bin = Some("agy".to_owned());
        assert_eq!(route.antigravity_http_endpoint(endpoint), None);
        assert!(route.runs_one_process_per_message(endpoint));

        route.agy_bin = None;
        route.workdir = None;
        route.worktree = Some("/repo".to_owned());
        assert_eq!(route.antigravity_http_endpoint(endpoint), None);
        assert!(route.runs_one_process_per_message(endpoint));
    }
}
