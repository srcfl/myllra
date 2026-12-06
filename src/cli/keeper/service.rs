//! `myllra keeper install-service` and `uninstall-service`: `myllra keeper run` as a user
//! background service, through `crate::cli::service`, the way the bridge runs as one.
//!
//! The service file names keeper.toml and nothing secret. The worker's login comes from the
//! `env_file` that keeper.toml names: a file of mode 0600 the person fills in, which the keeper
//! reads for each piece of work and gives to that worker alone.

use std::path::{Path, PathBuf};

use crate::cli::bridge::config::AdapterKind;
use crate::cli::config::{Env, write_private_bytes};
use crate::cli::env_file;
use crate::cli::service::{self, ServiceSpec};
use crate::cli::{Fail, Global, Outcome, Result, note};

use super::config::{self as keeper_config, KeeperConfig};

/// The variable that gives Claude Code a login no one has to sit at.
pub const CLAUDE_TOKEN: &str = "CLAUDE_CODE_OAUTH_TOKEN";

/// Default service label for the current OS.
pub fn default_label() -> &'static str {
    if cfg!(target_os = "macos") {
        "dev.sourceful.myllra.keeper"
    } else {
        "myllra-keeper"
    }
}

/// What `install-service` writes to a new `env_file`. Every line is a comment, so the worker gets
/// nothing from it until the person fills it in.
pub fn env_file_template() -> &'static str {
    "# Variables for the workers of myllra keeper, one NAME=value per line. Keep this file\n\
     # mode 0600, out of every repository, and out of chats. No shell reads it.\n\
     #\n\
     # A login for Claude Code that needs no one at the keyboard: run `claude setup-token` and\n\
     # put what it prints after the = below, without the #.\n\
     # CLAUDE_CODE_OAUTH_TOKEN=\n"
}

/// What the service runs after the binary.
fn run_args(config_path: &Path) -> Vec<String> {
    vec![
        "keeper".to_owned(),
        "run".to_owned(),
        "--config".to_owned(),
        config_path.to_string_lossy().into_owned(),
    ]
}

/// What to tell the person before the keeper runs as a service, or nothing when its worker has a
/// login. A service gets none of the shell's environment, so only the `env_file` counts.
pub fn login_warning(cfg: &KeeperConfig, env: Env<'_>) -> Option<String> {
    let worker = cfg.worker.as_ref()?;
    let needs_token = worker.adapter == AdapterKind::Claude;
    let Some(path) = cfg.env_file_path(env) else {
        return needs_token.then(|| {
            format!(
                "the claude worker has no {CLAUDE_TOKEN} under a service: set [worker] env_file \
                 in keeper.toml to a file of mode 0600 and put the token from `claude setup-token` \
                 there"
            )
        });
    };
    match env_file::read(&path) {
        Err(err) => Some(format!("the worker's env_file: {err}")),
        Ok(vars) if needs_token && !vars.contains(CLAUDE_TOKEN) => Some(format!(
            "{} has no {CLAUDE_TOKEN} yet: run `claude setup-token` and put the token there as \
             {CLAUDE_TOKEN}=...; the keeper reads the file for each piece of work, so it needs \
             no restart",
            path.display()
        )),
        Ok(_) => None,
    }
}

/// Writes the starter `env_file` (mode 0600) when it does not exist yet. True when it did.
fn prepare_env_file(path: &Path) -> std::result::Result<bool, String> {
    if path.exists() {
        return Ok(false);
    }
    write_private_bytes(path, env_file_template().as_bytes())
        .map_err(|err| format!("could not write {}: {err}", path.display()))?;
    Ok(true)
}

/// The service for keeper.toml at `config_path`.
fn spec(
    env: Env<'_>,
    label: String,
    config_path: &Path,
    cfg: &KeeperConfig,
) -> std::result::Result<ServiceSpec, String> {
    let config_path = service::absolutize(config_path, env)?;
    let state_path = service::absolutize(&cfg.state_path(env)?, env)?;
    let log_dir = state_path
        .parent()
        .map(PathBuf::from)
        .unwrap_or_else(|| PathBuf::from("."));
    ServiceSpec::for_this_binary(
        env,
        label,
        "Myllra keeper",
        run_args(&config_path),
        log_dir,
        "keeper",
    )
}

/// Installs (or previews with `dry_run`) the OS background service for `myllra keeper run`.
pub(crate) fn install(
    global: &Global,
    env: Env<'_>,
    config_flag: Option<PathBuf>,
    label_flag: Option<String>,
    dry_run: bool,
    no_load: bool,
) -> Result<Outcome> {
    let label = service::label_or(label_flag.as_deref(), default_label()).map_err(Fail)?;
    let config_path = keeper_config::config_path(config_flag.as_deref(), env).map_err(Fail)?;
    let cfg = keeper_config::load(&config_path).map_err(Fail)?;
    let spec = spec(env, label, &config_path, &cfg).map_err(Fail)?;

    let mut wrote_env_file = None;
    if !dry_run && let Some(path) = cfg.env_file_path(env) {
        let path = service::absolutize(&path, env).map_err(Fail)?;
        if prepare_env_file(&path).map_err(Fail)? {
            wrote_env_file = Some(path);
        }
    }
    service::install(global, &spec, dry_run, no_load)?;

    if let Some(path) = &wrote_env_file {
        note(&format!(
            "wrote {} (mode 0600) for the worker's login: run `claude setup-token` and put the \
             token there as {CLAUDE_TOKEN}=...",
            path.display()
        ));
    } else if let Some(warning) = login_warning(&cfg, env) {
        note(&format!("myllra keeper: {warning}"));
    }
    if !dry_run {
        note(&format!(
            "the keeper logs to {}",
            spec.log_dir.join("keeper.stderr.log").display()
        ));
    }
    Ok(Outcome::Done)
}

/// Unloads and removes the OS background service for `myllra keeper run`. keeper.toml, the
/// env_file and the state stay for the next run.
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
    use std::collections::HashMap;

    use super::*;

    const SECRET: &str = "sk-ant-oat01-must-never-show";

    fn env_of<'a>(vars: &'a HashMap<&'static str, String>) -> impl Fn(&str) -> Option<String> + 'a {
        move |k: &str| vars.get(k).cloned()
    }

    fn starter() -> KeeperConfig {
        toml::from_str(keeper_config::starter_toml()).unwrap()
    }

    #[test]
    fn the_keeper_runs_keeper_run_with_its_config_and_no_token() {
        assert!(service::validate_label(default_label()).is_ok());
        assert_ne!(
            default_label(),
            crate::cli::bridge::service::default_label()
        );

        let vars = HashMap::from([
            ("HOME", "/Users/k".to_owned()),
            ("PATH", "/usr/bin:/custom/bin".to_owned()),
            (
                "MYLLRA_CONFIG",
                "/Users/k/.config/myllra/config.toml".to_owned(),
            ),
            // In the shell that installs it, but never in the service file.
            (CLAUDE_TOKEN, SECRET.to_owned()),
        ]);
        let env = env_of(&vars);
        let cfg = starter();
        let spec = spec(
            &env,
            default_label().to_owned(),
            Path::new("/Users/k/.config/myllra/keeper & co.toml"),
            &cfg,
        )
        .unwrap();
        assert_eq!(spec.log_dir, PathBuf::from("/Users/k/.local/state/myllra"));
        assert_eq!(
            spec.args,
            [
                "keeper",
                "run",
                "--config",
                "/Users/k/.config/myllra/keeper & co.toml"
            ]
        );

        let plist = service::render_launchd_plist(&spec);
        assert!(plist.contains(&format!("<string>{}</string>", default_label())));
        assert!(plist.contains(
            "    <string>keeper</string>\n    <string>run</string>\n    <string>--config</string>\n    <string>/Users/k/.config/myllra/keeper &amp; co.toml</string>\n"
        ));
        assert!(plist.contains("/Users/k/.local/state/myllra/keeper.stderr.log"));
        assert!(plist.contains("<key>MYLLRA_CONFIG</key>"));
        assert!(plist.contains("/custom/bin"));

        let unit = service::render_systemd_unit(&spec);
        assert!(unit.contains(
            "\"keeper\" \"run\" \"--config\" \"/Users/k/.config/myllra/keeper & co.toml\"\n"
        ));
        assert!(unit.contains("Description=Myllra keeper ("));
        assert!(unit.contains("Restart=on-failure"));

        for text in [&plist, &unit] {
            assert!(!text.contains(SECRET), "{text}");
            assert!(!text.contains(CLAUDE_TOKEN), "{text}");
        }
    }

    #[test]
    fn the_template_gives_the_worker_nothing_until_it_is_filled_in() {
        let vars = env_file::parse(env_file_template()).unwrap();
        assert!(vars.names().is_empty(), "{vars:?}");
        assert!(env_file_template().contains("claude setup-token"));
        let filled = env_file_template().replace(
            &format!("# {CLAUDE_TOKEN}="),
            &format!("{CLAUDE_TOKEN}={SECRET}"),
        );
        let vars = env_file::parse(&filled).unwrap();
        assert_eq!(vars.names(), [CLAUDE_TOKEN]);
    }

    #[cfg(unix)]
    #[test]
    fn the_login_warning_reads_the_env_file_and_not_the_shell() {
        use std::os::unix::fs::PermissionsExt;
        let home =
            std::env::temp_dir().join(format!("myllra-keeper-svc-{}", rand::random::<u64>()));
        let vars = HashMap::from([
            ("HOME", home.to_string_lossy().into_owned()),
            (CLAUDE_TOKEN, SECRET.to_owned()),
        ]);
        let env = env_of(&vars);
        let cfg = starter();
        let path = cfg.env_file_path(&env).unwrap();
        assert_eq!(path, home.join(".config/myllra/keeper.env"));

        let warning = login_warning(&cfg, &env).unwrap();
        assert!(warning.contains("does not exist"), "{warning}");

        assert!(prepare_env_file(&path).unwrap());
        assert!(!prepare_env_file(&path).unwrap(), "an existing file stays");
        let mode = std::fs::metadata(&path).unwrap().permissions().mode() & 0o777;
        assert_eq!(mode, 0o600);
        let warning = login_warning(&cfg, &env).unwrap();
        assert!(
            warning.contains("has no CLAUDE_CODE_OAUTH_TOKEN yet"),
            "{warning}"
        );

        std::fs::write(&path, format!("{CLAUDE_TOKEN}={SECRET}\n")).unwrap();
        assert_eq!(login_warning(&cfg, &env), None);

        std::fs::set_permissions(&path, std::fs::Permissions::from_mode(0o640)).unwrap();
        let warning = login_warning(&cfg, &env).unwrap();
        assert!(warning.contains("chmod 600"), "{warning}");
        assert!(!warning.contains(SECRET), "{warning}");

        // An exec worker needs no Claude login, and no worker needs nothing.
        let exec: KeeperConfig = toml::from_str(
            "agent = \"k\"\n[worker]\nadapter = \"exec\"\ncommand = [\"/bin/true\"]",
        )
        .unwrap();
        assert_eq!(login_warning(&exec, &env), None);
        let bare: KeeperConfig = toml::from_str("agent = \"k\"").unwrap();
        assert_eq!(login_warning(&bare, &env), None);
        let no_file: KeeperConfig =
            toml::from_str("agent = \"k\"\n[worker]\nadapter = \"claude\"").unwrap();
        assert!(login_warning(&no_file, &env).unwrap().contains("env_file"));
        let _ = std::fs::remove_dir_all(&home);
    }
}
