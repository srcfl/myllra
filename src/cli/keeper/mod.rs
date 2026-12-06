//! `myllra keeper`: the agent that looks after Myllra. It follows CI and the deploys, watches
//! `/healthz`, takes open asks no one took, looks at routing misses and at what waits in the
//! partner gate, and reports how the system runs. docs/KEEPER.md says how to start it.
//!
//! The server holds no intelligence, and neither does this loop: it watches with plain code and
//! hands what needs thought to a worker process (Claude Code, `agy` or a command), one per piece
//! of work, in a fresh worktree, the way `myllra bridge` runs one. Each piece of work is an ask in
//! Myllra that the keeper claims and leases, so every agent sees what it does.

mod brief;
pub mod config;
mod gh;
mod run;
pub mod service;
mod state;
mod work;

use std::path::PathBuf;

use clap::{Args, Subcommand};

use crate::cli::config::{Env, write_private_bytes};
use crate::cli::{Fail, Global, Outcome, Result, emit, emit_json};

/// Arguments for `myllra keeper`.
#[derive(Debug, Args)]
pub(crate) struct KeeperArgs {
    #[command(subcommand)]
    pub command: KeeperCommand,
}

#[derive(Debug, Subcommand)]
pub(crate) enum KeeperCommand {
    /// Write a starter keeper.toml
    Init {
        /// Path to write [default: $MYLLRA_KEEPER_CONFIG or ~/.config/myllra/keeper.toml]
        #[arg(long, value_name = "PATH")]
        config: Option<PathBuf>,
        /// Overwrite an existing keeper.toml
        #[arg(long)]
        force: bool,
    },
    /// Run the keeper until Ctrl-C, or with --once look at everything once and exit
    Run {
        /// Path to keeper.toml [default: $MYLLRA_KEEPER_CONFIG or ~/.config/myllra/keeper.toml]
        #[arg(long, value_name = "PATH")]
        config: Option<PathBuf>,
        /// Run every watch once, wait for the work it started, and exit
        #[arg(long)]
        once: bool,
    },
    /// Show what the keeper watches and what it has seen
    Status {
        /// Path to keeper.toml [default: $MYLLRA_KEEPER_CONFIG or ~/.config/myllra/keeper.toml]
        #[arg(long, value_name = "PATH")]
        config: Option<PathBuf>,
    },
    /// Install and load a user background service that runs `myllra keeper run` (`launchd` on
    /// macOS, `systemd --user` on Linux)
    InstallService {
        /// Path to keeper.toml [default: $MYLLRA_KEEPER_CONFIG or ~/.config/myllra/keeper.toml]
        #[arg(long, value_name = "PATH")]
        config: Option<PathBuf>,
        /// Service label [default: dev.sourceful.myllra.keeper on macOS, myllra-keeper on Linux]
        #[arg(long, value_name = "LABEL")]
        label: Option<String>,
        /// Print the generated plist/unit file without writing or loading anything
        #[arg(long)]
        dry_run: bool,
        /// Write the service file without calling `launchctl bootstrap` or `systemctl enable`
        #[arg(long)]
        no_load: bool,
    },
    /// Unload and remove the keeper's user background service
    UninstallService {
        /// Service label [default: dev.sourceful.myllra.keeper on macOS, myllra-keeper on Linux]
        #[arg(long, value_name = "LABEL")]
        label: Option<String>,
        /// Remove the service file without calling `launchctl bootout` or `systemctl disable`
        #[arg(long)]
        no_unload: bool,
    },
}

pub(crate) async fn run_command(
    global: &Global,
    env: Env<'_>,
    args: KeeperArgs,
) -> Result<Outcome> {
    match args.command {
        KeeperCommand::Init { config, force } => init(global, env, config, force),
        KeeperCommand::Run { config, once } => {
            let path = config::config_path(config.as_deref(), env).map_err(Fail)?;
            let cfg = config::load(&path).map_err(Fail)?;
            let mut keeper = run::Keeper::new(global, env, cfg)?;
            keeper.start().await?;
            if once {
                keeper.once().await;
            } else {
                keeper.forever().await;
            }
            Ok(Outcome::Done)
        }
        KeeperCommand::Status { config } => status(global, env, config),
        KeeperCommand::InstallService {
            config,
            label,
            dry_run,
            no_load,
        } => service::install(global, env, config, label, dry_run, no_load),
        KeeperCommand::UninstallService { label, no_unload } => {
            service::uninstall(global, env, label, no_unload)
        }
    }
}

fn init(global: &Global, env: Env<'_>, config: Option<PathBuf>, force: bool) -> Result<Outcome> {
    let path = config::config_path(config.as_deref(), env).map_err(Fail)?;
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
            "wrote a starter keeper config to {}\n",
            path.display()
        ))?;
    }
    Ok(Outcome::Done)
}

fn status(global: &Global, env: Env<'_>, config: Option<PathBuf>) -> Result<Outcome> {
    let path = config::config_path(config.as_deref(), env).map_err(Fail)?;
    let cfg = config::load(&path).map_err(Fail)?;
    let state_path = cfg.state_path(env).map_err(Fail)?;
    let state = state::load(&state_path).map_err(Fail)?;
    if global.json {
        let json = serde_json::json!({
            "config_path": path.to_string_lossy(),
            "state_path": state_path.to_string_lossy(),
            "watches": run::watches(&cfg).iter().map(|(w, _)| w.name()).collect::<Vec<_>>(),
            "state": state,
        });
        emit_json(&json.to_string())?;
        return Ok(Outcome::Done);
    }
    emit(&format!(
        "config:  {}\nstate:   {}\n{}",
        path.display(),
        state_path.display(),
        run::describe(&cfg, &state)
    ))?;
    Ok(Outcome::Done)
}
