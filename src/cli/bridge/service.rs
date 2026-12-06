//! `myllra bridge install-service` and `uninstall-service`: `myllra bridge run` as a user
//! background service, through `crate::cli::service`.

use std::path::{Path, PathBuf};

use crate::cli::config::Env;
use crate::cli::service::{self, ServiceSpec};
use crate::cli::{Fail, Global, Outcome, Result, note};

use super::config as bridge_config;

/// Default service label for the current OS.
pub fn default_label() -> &'static str {
    if cfg!(target_os = "macos") {
        "dev.sourceful.myllra.bridge"
    } else {
        "myllra-bridge"
    }
}

/// [`default_label`] before the rename; a bridge installed then still runs under it.
pub fn legacy_label() -> &'static str {
    if cfg!(target_os = "macos") {
        "dev.sourceful.myller.bridge"
    } else {
        "myller-bridge"
    }
}

/// Installs (or previews with `dry_run`) the OS background service for `myllra bridge run`.
pub(crate) fn install(
    global: &Global,
    env: Env<'_>,
    config_flag: Option<PathBuf>,
    label_flag: Option<String>,
    dry_run: bool,
    no_load: bool,
) -> Result<Outcome> {
    let label = service::label_or(label_flag.as_deref(), default_label()).map_err(Fail)?;
    let cfg_path_raw =
        bridge_config::bridge_config_path(config_flag.as_deref(), env).map_err(Fail)?;
    let cfg = bridge_config::load_config(&cfg_path_raw).map_err(Fail)?;
    let config_path = service::absolutize(&cfg_path_raw, env).map_err(Fail)?;
    let state_path = service::absolutize(&cfg.state_path(env).map_err(Fail)?, env).map_err(Fail)?;
    let state_dir = state_path
        .parent()
        .map(PathBuf::from)
        .unwrap_or_else(|| PathBuf::from("."));

    let spec = ServiceSpec::for_this_binary(
        env,
        label.clone(),
        "Myllra local bridge daemon",
        run_args(&config_path),
        state_dir,
        "bridge",
    )
    .map_err(Fail)?;
    service::install(global, &spec, dry_run, no_load)?;

    let legacy = legacy_label();
    let legacy_path = service::service_file_path(&spec.home, legacy);
    if !dry_run && label != legacy && legacy_path.exists() {
        note(&format!(
            "a bridge service from before the rename is still installed at {}; stop it so two \
             bridges do not answer the same messages: myllra bridge uninstall-service --label {legacy}",
            legacy_path.display()
        ));
    }
    Ok(Outcome::Done)
}

/// What the service runs after the binary.
fn run_args(config_path: &Path) -> Vec<String> {
    vec![
        "bridge".to_owned(),
        "run".to_owned(),
        "--config".to_owned(),
        config_path.to_string_lossy().into_owned(),
    ]
}

/// Unloads and removes the OS background service for `myllra bridge run`.
pub(crate) fn uninstall(
    global: &Global,
    env: Env<'_>,
    label_flag: Option<String>,
    no_unload: bool,
) -> Result<Outcome> {
    let label = service::label_or(label_flag.as_deref(), default_label()).map_err(Fail)?;
    service::uninstall(global, env, &label, no_unload)?;
    Ok(Outcome::Done)
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn the_bridge_runs_bridge_run_with_its_config() {
        assert_eq!(
            run_args(Path::new("/h/.config/myllra/bridge.toml")),
            ["bridge", "run", "--config", "/h/.config/myllra/bridge.toml"]
        );
        assert!(service::validate_label(default_label()).is_ok());
        assert!(service::validate_label(legacy_label()).is_ok());
        assert_ne!(default_label(), legacy_label());
    }
}
