//! Harness-independent local Myllra bridge daemon (`myllra bridge`).
//!
//! Holds persistent SSE streams outside coding harnesses and dispatches incoming messages to
//! local `exec`, `claude`, `herdr`, or `antigravity` threads. See `docs/LOCAL_BRIDGE_RFC.md`.

pub mod adapters;
pub mod config;
pub mod runner;
pub mod service;
pub mod state;

use std::collections::BTreeMap;
use std::fs;
use std::path::PathBuf;

use chrono::{DateTime, Utc};
use clap::{Args, Subcommand};
use serde::Serialize;

use crate::cli::config::{Env, write_private_bytes};
use crate::cli::{Fail, Global, Outcome, Result, emit, emit_json};

/// Arguments for `myllra bridge`.
#[derive(Debug, Args)]
pub(crate) struct BridgeArgs {
    #[command(subcommand)]
    pub command: BridgeCommand,
}

#[derive(Debug, Subcommand)]
pub(crate) enum BridgeCommand {
    /// Write a starter bridge.toml configuration file
    Init {
        /// Path to write [default: $MYLLRA_BRIDGE_CONFIG or ~/.config/myllra/bridge.toml]
        #[arg(long, value_name = "PATH")]
        config: Option<PathBuf>,
        /// Overwrite an existing bridge.toml
        #[arg(long)]
        force: bool,
    },
    /// Run the bridge daemon (or drain pending messages once with --once)
    Run {
        /// Path to bridge.toml [default: $MYLLRA_BRIDGE_CONFIG or ~/.config/myllra/bridge.toml]
        #[arg(long, value_name = "PATH")]
        config: Option<PathBuf>,
        /// Drain currently queued messages once and exit
        #[arg(long)]
        once: bool,
    },
    /// Show configured listeners, routes, and persisted bridge thread state
    Status {
        /// Path to bridge.toml [default: $MYLLRA_BRIDGE_CONFIG or ~/.config/myllra/bridge.toml]
        #[arg(long, value_name = "PATH")]
        config: Option<PathBuf>,
    },
    /// Install and load a user background service (`launchd` on macOS, `systemd --user` on Linux)
    InstallService {
        /// Path to bridge.toml [default: $MYLLRA_BRIDGE_CONFIG or ~/.config/myllra/bridge.toml]
        #[arg(long, value_name = "PATH")]
        config: Option<PathBuf>,
        /// Service label [default: dev.sourceful.myllra.bridge on macOS, myllra-bridge on Linux]
        #[arg(long, value_name = "LABEL")]
        label: Option<String>,
        /// Print the generated plist/unit file without writing or loading it
        #[arg(long)]
        dry_run: bool,
        /// Write the service file without calling `launchctl bootstrap` or `systemctl enable`
        #[arg(long)]
        no_load: bool,
    },
    /// Unload and remove the installed user background service
    UninstallService {
        /// Service label [default: dev.sourceful.myllra.bridge on macOS, myllra-bridge on Linux]
        #[arg(long, value_name = "LABEL")]
        label: Option<String>,
        /// Remove the service file without calling `launchctl bootout` or `systemctl disable`
        #[arg(long)]
        no_unload: bool,
    },
}

#[derive(Debug, Serialize)]
struct StatusReport {
    config_path: String,
    state_path: String,
    listeners: Vec<ListenerReport>,
    threads: Vec<ThreadReport>,
}

#[derive(Debug, Serialize)]
struct ListenerReport {
    agent: String,
    session: String,
    last_acked_id: i64,
    last_event_at: Option<DateTime<Utc>>,
    dispatched: u64,
    errors: u64,
}

#[derive(Debug, Serialize)]
struct ThreadReport {
    route: String,
    listener: String,
    channel: String,
    thread_key: String,
    session_id: String,
    status: state::ThreadStatus,
    dispatches: u64,
    last_used_at: DateTime<Utc>,
}

pub(crate) async fn run_command(
    global: &Global,
    env: Env<'_>,
    args: BridgeArgs,
) -> Result<Outcome> {
    match args.command {
        BridgeCommand::Init { config, force } => init(global, env, config, force),
        BridgeCommand::Run { config, once } => {
            let path = config::bridge_config_path(config.as_deref(), env).map_err(Fail)?;
            let cfg = config::load_config(&path).map_err(Fail)?;
            runner::run(global, env, cfg, once).await
        }
        BridgeCommand::Status { config } => status(global, env, config),
        BridgeCommand::InstallService {
            config,
            label,
            dry_run,
            no_load,
        } => service::install(global, env, config, label, dry_run, no_load),
        BridgeCommand::UninstallService { label, no_unload } => {
            service::uninstall(global, env, label, no_unload)
        }
    }
}

fn init(global: &Global, env: Env<'_>, config: Option<PathBuf>, force: bool) -> Result<Outcome> {
    let path = config::bridge_config_path(config.as_deref(), env).map_err(Fail)?;
    if path.exists() && !force {
        return Err(Fail(format!(
            "{} already exists (pass --force to overwrite)",
            path.display()
        )));
    }
    write_private_bytes(&path, config::starter_toml().as_bytes())
        .map_err(|err| Fail(format!("could not write {}: {err}", path.display())))?;
    if global.json {
        let json = serde_json::json!({ "config_path": path.to_string_lossy() });
        emit_json(&json.to_string())?;
    } else {
        emit(&format!(
            "wrote starter bridge config to {}\n",
            path.display()
        ))?;
    }
    Ok(Outcome::Done)
}

fn status(global: &Global, env: Env<'_>, config: Option<PathBuf>) -> Result<Outcome> {
    let path = config::bridge_config_path(config.as_deref(), env).map_err(Fail)?;
    let cfg = config::load_config(&path).map_err(Fail)?;
    let state_path = cfg.state_path(env).map_err(Fail)?;
    let mut bridge_state = state::load(&state_path).map_err(Fail)?;

    let default_ttl = cfg.default_idle_ttl_secs().map_err(Fail)?;
    let mut route_ttls = BTreeMap::new();
    for route in &cfg.routes {
        if route.lifecycle == config::Lifecycle::Warm {
            route_ttls.insert(
                route.name.clone(),
                route.idle_ttl_secs(default_ttl).map_err(Fail)?,
            );
        }
    }
    bridge_state.prune_expired(Utc::now(), &route_ttls);

    let listeners: Vec<ListenerReport> = cfg
        .listeners
        .iter()
        .map(|l| {
            let key = state::listener_key(&l.agent, &l.session);
            let st = bridge_state
                .listeners
                .get(&key)
                .cloned()
                .unwrap_or_default();
            ListenerReport {
                agent: l.agent.clone(),
                session: l.session.clone(),
                last_acked_id: st.last_acked_id,
                last_event_at: st.last_event_at,
                dispatched: st.dispatched,
                errors: st.errors,
            }
        })
        .collect();

    let threads: Vec<ThreadReport> = bridge_state
        .threads
        .values()
        .map(|t| ThreadReport {
            route: t.route.clone(),
            listener: t.listener.clone(),
            channel: t.channel.clone(),
            thread_key: t.thread_key.clone(),
            session_id: t.session_id.clone(),
            status: t.status,
            dispatches: t.dispatches,
            last_used_at: t.last_used_at,
        })
        .collect();

    if global.json {
        let report = StatusReport {
            config_path: path.to_string_lossy().into_owned(),
            state_path: state_path.to_string_lossy().into_owned(),
            listeners,
            threads,
        };
        let encoded = serde_json::to_string(&report)
            .map_err(|err| Fail(format!("could not encode status JSON: {err}")))?;
        emit_json(&encoded)?;
        return Ok(Outcome::Done);
    }

    let mut out = format!(
        "config: {}\nstate:  {} ({})\nlisteners ({}):\n",
        path.display(),
        state_path.display(),
        if fs::metadata(&state_path).is_ok() {
            "present"
        } else {
            "not created yet"
        },
        listeners.len()
    );
    for l in &listeners {
        out.push_str(&format!(
            "  {} / {} — last_acked_id: {}, dispatched: {}, errors: {}\n",
            l.agent, l.session, l.last_acked_id, l.dispatched, l.errors
        ));
    }
    out.push_str(&format!("routes ({}):\n", cfg.routes.len()));
    for r in &cfg.routes {
        out.push_str(&format!(
            "  {} — adapter: {:?}, lifecycle: {:?}\n",
            r.name, r.adapter, r.lifecycle
        ));
    }
    out.push_str(&format!("threads ({}):\n", threads.len()));
    for t in &threads {
        out.push_str(&format!(
            "  {} [{} in #{} for {}] — session: {}, status: {:?}, dispatches: {}\n",
            t.route, t.thread_key, t.channel, t.listener, t.session_id, t.status, t.dispatches
        ));
    }
    emit(&out)?;
    Ok(Outcome::Done)
}
