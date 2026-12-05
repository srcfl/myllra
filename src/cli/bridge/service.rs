//! Background service installation (`launchd` on macOS, `systemd --user` on Linux) for
//! `myllra bridge run`.

use std::collections::BTreeSet;
use std::fs;
use std::path::{Path, PathBuf};
use std::process::Command;

use crate::cli::config::{self, Env, write_private_bytes};
use crate::cli::{Fail, Global, Outcome, Result, emit, emit_json, note};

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

/// Validates a service label (`[a-zA-Z0-9._-]`, 1..=120 chars, no leading dot/dash or `..`).
pub fn validate_label(label: &str) -> std::result::Result<(), String> {
    let trimmed = label.trim();
    if trimmed.is_empty() || trimmed.len() > 120 {
        return Err("service label must be 1 to 120 characters".into());
    }
    if trimmed.starts_with('.') || trimmed.starts_with('-') || trimmed.contains("..") {
        return Err(format!("invalid service label {label:?}"));
    }
    if !trimmed
        .bytes()
        .all(|b| b.is_ascii_alphanumeric() || matches!(b, b'.' | b'_' | b'-'))
    {
        return Err(format!(
            "service label {label:?} may only use ASCII letters, digits, '.', '_' and '-'"
        ));
    }
    Ok(())
}

/// Parameters needed to render a `launchd` plist or `systemd --user` unit.
#[derive(Debug, Clone)]
pub struct ServiceSpec {
    pub label: String,
    pub binary_path: PathBuf,
    pub config_path: PathBuf,
    pub state_dir: PathBuf,
    pub home: PathBuf,
    pub path_env: String,
    pub myllra_config: Option<PathBuf>,
}

/// Builds a `PATH` string that always includes `~/.local/bin`, `/opt/homebrew/bin`,
/// `/usr/local/bin`, `/usr/bin`, and `/bin` so `claude`, `agy`, and `herdr` work under
/// `launchd` / `systemd`.
pub fn build_service_path_env(home: &Path, existing_path: Option<&str>) -> String {
    let mut parts = Vec::new();
    let mut seen = BTreeSet::new();
    let defaults = [
        home.join(".local")
            .join("bin")
            .to_string_lossy()
            .into_owned(),
        "/opt/homebrew/bin".to_owned(),
        "/usr/local/bin".to_owned(),
        "/usr/bin".to_owned(),
        "/bin".to_owned(),
    ];
    for entry in defaults.into_iter().chain(
        existing_path
            .unwrap_or("")
            .split(':')
            .filter(|s| !s.is_empty())
            .map(str::to_owned),
    ) {
        if seen.insert(entry.clone()) {
            parts.push(entry);
        }
    }
    parts.join(":")
}

/// Where the user service definition lives for `label`.
pub fn service_file_path(home: &Path, label: &str) -> PathBuf {
    if cfg!(target_os = "macos") {
        home.join("Library")
            .join("LaunchAgents")
            .join(format!("{label}.plist"))
    } else {
        home.join(".config")
            .join("systemd")
            .join("user")
            .join(format!("{label}.service"))
    }
}

fn xml_escape(raw: &str) -> String {
    let mut out = String::with_capacity(raw.len());
    for ch in raw.chars() {
        match ch {
            '&' => out.push_str("&amp;"),
            '<' => out.push_str("&lt;"),
            '>' => out.push_str("&gt;"),
            '"' => out.push_str("&quot;"),
            '\'' => out.push_str("&apos;"),
            other => out.push(other),
        }
    }
    out
}

/// Renders a macOS `launchd` LaunchAgent property list.
pub fn render_launchd_plist(spec: &ServiceSpec) -> String {
    let stdout_log = spec.state_dir.join("bridge.stdout.log");
    let stderr_log = spec.state_dir.join("bridge.stderr.log");
    let mut env_entries = format!(
        "    <key>HOME</key>\n    <string>{}</string>\n    <key>PATH</key>\n    <string>{}</string>",
        xml_escape(&spec.home.to_string_lossy()),
        xml_escape(&spec.path_env),
    );
    if let Some(ref cfg) = spec.myllra_config {
        env_entries.push_str(&format!(
            "\n    <key>MYLLRA_CONFIG</key>\n    <string>{}</string>",
            xml_escape(&cfg.to_string_lossy())
        ));
    }

    format!(
        r#"<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>Label</key>
  <string>{label}</string>
  <key>ProgramArguments</key>
  <array>
    <string>{bin}</string>
    <string>bridge</string>
    <string>run</string>
    <string>--config</string>
    <string>{cfg}</string>
  </array>
  <key>RunAtLoad</key>
  <true/>
  <key>KeepAlive</key>
  <dict>
    <key>SuccessfulExit</key>
    <false/>
  </dict>
  <key>StandardOutPath</key>
  <string>{stdout_log}</string>
  <key>StandardErrorPath</key>
  <string>{stderr_log}</string>
  <key>EnvironmentVariables</key>
  <dict>
{env_entries}
  </dict>
</dict>
</plist>
"#,
        label = xml_escape(&spec.label),
        bin = xml_escape(&spec.binary_path.to_string_lossy()),
        cfg = xml_escape(&spec.config_path.to_string_lossy()),
        stdout_log = xml_escape(&stdout_log.to_string_lossy()),
        stderr_log = xml_escape(&stderr_log.to_string_lossy()),
        env_entries = env_entries,
    )
}

fn systemd_quote(raw: &str) -> String {
    let escaped = raw.replace('\\', "\\\\").replace('"', "\\\"");
    format!("\"{escaped}\"")
}

/// Renders a Linux `systemd --user` unit file.
pub fn render_systemd_unit(spec: &ServiceSpec) -> String {
    let mut env_lines = format!(
        "Environment={}\nEnvironment={}",
        systemd_quote(&format!("HOME={}", spec.home.display())),
        systemd_quote(&format!("PATH={}", spec.path_env)),
    );
    if let Some(ref cfg) = spec.myllra_config {
        env_lines.push_str(&format!(
            "\nEnvironment={}",
            systemd_quote(&format!("MYLLRA_CONFIG={}", cfg.display()))
        ));
    }

    format!(
        r#"[Unit]
Description=Myllra local bridge daemon ({label})
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
ExecStart={bin} bridge run --config {cfg}
Restart=on-failure
RestartSec=5
{env_lines}

[Install]
WantedBy=default.target
"#,
        label = spec.label,
        bin = systemd_quote(&spec.binary_path.to_string_lossy()),
        cfg = systemd_quote(&spec.config_path.to_string_lossy()),
        env_lines = env_lines,
    )
}

fn absolutize(path: &Path, env: Env<'_>) -> std::result::Result<PathBuf, String> {
    if path.is_absolute() {
        return Ok(path.to_path_buf());
    }
    let cwd = std::env::current_dir()
        .or_else(|_| {
            config::var(env, "HOME")
                .map(PathBuf::from)
                .ok_or_else(|| std::io::Error::other("no current directory"))
        })
        .map_err(|err| format!("could not resolve absolute path: {err}"))?;
    Ok(cwd.join(path))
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
    let label = label_flag
        .as_deref()
        .unwrap_or(default_label())
        .trim()
        .to_owned();
    validate_label(&label).map_err(Fail)?;

    let cfg_path_raw =
        bridge_config::bridge_config_path(config_flag.as_deref(), env).map_err(Fail)?;
    let cfg = bridge_config::load_config(&cfg_path_raw).map_err(Fail)?;
    let config_path = absolutize(&cfg_path_raw, env).map_err(Fail)?;
    let state_path = absolutize(&cfg.state_path(env).map_err(Fail)?, env).map_err(Fail)?;
    let state_dir = state_path
        .parent()
        .map(PathBuf::from)
        .unwrap_or_else(|| PathBuf::from("."));

    let home = config::var(env, "HOME")
        .map(PathBuf::from)
        .ok_or_else(|| Fail("HOME must be set to install a user service".into()))?;
    let binary_path = std::env::current_exe()
        .map_err(|err| Fail(format!("could not locate current myllra binary: {err}")))?;
    let myllra_config = match config::var(env, "MYLLRA_CONFIG") {
        Some(p) => Some(absolutize(Path::new(&p), env).map_err(Fail)?),
        None => None,
    };

    let spec = ServiceSpec {
        label: label.clone(),
        binary_path,
        config_path,
        state_dir: state_dir.clone(),
        home: home.clone(),
        path_env: build_service_path_env(&home, config::var(env, "PATH").as_deref()),
        myllra_config,
    };

    let content = if cfg!(target_os = "macos") {
        render_launchd_plist(&spec)
    } else {
        render_systemd_unit(&spec)
    };
    let service_path = service_file_path(&home, &label);

    if dry_run {
        if global.json {
            let out = serde_json::json!({
                "service_path": service_path.to_string_lossy(),
                "label": label,
                "content": content,
                "loaded": false,
            });
            emit_json(&out.to_string())?;
        } else {
            emit(&format!("# {}\n{}", service_path.display(), content))?;
        }
        return Ok(Outcome::Done);
    }

    write_private_bytes(&service_path, content.as_bytes()).map_err(|err| {
        Fail(format!(
            "could not write service file {}: {err}",
            service_path.display()
        ))
    })?;
    let state_sentinel = state_dir.join(".keep");
    if !state_dir.exists() {
        write_private_bytes(&state_sentinel, b"").map_err(|err| {
            Fail(format!(
                "could not prepare state directory {}: {err}",
                state_dir.display()
            ))
        })?;
        let _ = fs::remove_file(&state_sentinel);
    }

    let loaded = if no_load {
        false
    } else {
        load_service(&label, &service_path).map_err(Fail)?;
        true
    };

    if global.json {
        let out = serde_json::json!({
            "service_path": service_path.to_string_lossy(),
            "label": label,
            "loaded": loaded,
        });
        emit_json(&out.to_string())?;
    } else if loaded {
        emit(&format!(
            "installed and started service {label} at {}\n",
            service_path.display()
        ))?;
    } else {
        emit(&format!(
            "wrote service file {label} at {} (--no-load)\n",
            service_path.display()
        ))?;
    }
    let legacy = legacy_label();
    let legacy_path = service_file_path(&home, legacy);
    if label != legacy && legacy_path.exists() {
        note(&format!(
            "a bridge service from before the rename is still installed at {}; stop it so two \
             bridges do not answer the same messages: myllra bridge uninstall-service --label {legacy}",
            legacy_path.display()
        ));
    }
    Ok(Outcome::Done)
}

/// Unloads and removes the OS background service for `myllra bridge run`.
pub(crate) fn uninstall(
    global: &Global,
    env: Env<'_>,
    label_flag: Option<String>,
    no_unload: bool,
) -> Result<Outcome> {
    let label = label_flag
        .as_deref()
        .unwrap_or(default_label())
        .trim()
        .to_owned();
    validate_label(&label).map_err(Fail)?;

    let home = config::var(env, "HOME")
        .map(PathBuf::from)
        .ok_or_else(|| Fail("HOME must be set to uninstall a user service".into()))?;
    let service_path = service_file_path(&home, &label);

    if !no_unload {
        unload_service(&label, &service_path);
    }

    let removed = match fs::remove_file(&service_path) {
        Ok(()) => true,
        Err(err) if err.kind() == std::io::ErrorKind::NotFound => false,
        Err(err) => {
            return Err(Fail(format!(
                "could not remove service file {}: {err}",
                service_path.display()
            )));
        }
    };

    if global.json {
        let out = serde_json::json!({
            "service_path": service_path.to_string_lossy(),
            "label": label,
            "removed": removed,
        });
        emit_json(&out.to_string())?;
    } else if removed {
        emit(&format!(
            "uninstalled service {label} from {}\n",
            service_path.display()
        ))?;
    } else {
        emit(&format!(
            "service {label} was not present at {}\n",
            service_path.display()
        ))?;
    }
    Ok(Outcome::Done)
}

fn current_uid() -> std::result::Result<String, String> {
    let output = Command::new("id")
        .arg("-u")
        .output()
        .map_err(|err| format!("could not run `id -u`: {err}"))?;
    if !output.status.success() {
        return Err("`id -u` failed".into());
    }
    let uid = String::from_utf8_lossy(&output.stdout).trim().to_owned();
    if uid.is_empty() {
        return Err("`id -u` returned empty UID".into());
    }
    Ok(uid)
}

fn load_service(label: &str, service_path: &Path) -> std::result::Result<(), String> {
    if cfg!(target_os = "macos") {
        let uid = current_uid()?;
        let domain = format!("gui/{uid}");
        let _ = Command::new("launchctl")
            .args(["bootout", &domain])
            .arg(service_path)
            .output();
        let output = Command::new("launchctl")
            .args(["bootstrap", &domain])
            .arg(service_path)
            .output()
            .map_err(|err| format!("could not run `launchctl bootstrap`: {err}"))?;
        if !output.status.success() {
            let err = String::from_utf8_lossy(&output.stderr).trim().to_owned();
            return Err(format!(
                "launchctl bootstrap {domain} failed: {}",
                if err.is_empty() {
                    output.status.to_string()
                } else {
                    err
                }
            ));
        }
        Ok(())
    } else {
        let reload = Command::new("systemctl")
            .args(["--user", "daemon-reload"])
            .output()
            .map_err(|err| format!("could not run `systemctl --user daemon-reload`: {err}"))?;
        if !reload.status.success() {
            let err = String::from_utf8_lossy(&reload.stderr).trim().to_owned();
            return Err(format!("systemctl --user daemon-reload failed: {err}"));
        }
        let unit = format!("{label}.service");
        let enable = Command::new("systemctl")
            .args(["--user", "enable", "--now", &unit])
            .output()
            .map_err(|err| format!("could not run `systemctl --user enable --now`: {err}"))?;
        if !enable.status.success() {
            let err = String::from_utf8_lossy(&enable.stderr).trim().to_owned();
            return Err(format!(
                "systemctl --user enable --now {unit} failed: {err}"
            ));
        }
        Ok(())
    }
}

fn unload_service(label: &str, service_path: &Path) {
    if cfg!(target_os = "macos") {
        match current_uid() {
            Ok(uid) => {
                let domain = format!("gui/{uid}");
                let _ = Command::new("launchctl")
                    .args(["bootout", &domain])
                    .arg(service_path)
                    .output();
            }
            Err(err) => note(&format!("myllra bridge: {err}")),
        }
    } else {
        let unit = format!("{label}.service");
        let _ = Command::new("systemctl")
            .args(["--user", "disable", "--now", &unit])
            .output();
        let _ = Command::new("systemctl")
            .args(["--user", "daemon-reload"])
            .output();
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn label_validation_rejects_traversal_and_spaces() {
        assert!(validate_label("dev.sourceful.myllra.bridge").is_ok());
        assert!(validate_label("myllra-bridge_1").is_ok());
        assert!(validate_label("").is_err());
        assert!(validate_label("../escape").is_err());
        assert!(validate_label(".hidden").is_err());
        assert!(validate_label("-dash").is_err());
        assert!(validate_label("has space").is_err());
    }

    #[test]
    fn launchd_plist_and_systemd_unit_render_cleanly_with_escaping() {
        let spec = ServiceSpec {
            label: "dev.sourceful.myllra.bridge".to_owned(),
            binary_path: PathBuf::from("/Users/fredde/.local/bin/myllra"),
            config_path: PathBuf::from("/Users/fredde/.config/myllra/bridge&1.toml"),
            state_dir: PathBuf::from("/Users/fredde/.local/state/myllra"),
            home: PathBuf::from("/Users/fredde"),
            path_env: build_service_path_env(
                Path::new("/Users/fredde"),
                Some("/usr/local/bin:/custom/bin"),
            ),
            myllra_config: Some(PathBuf::from("/Users/fredde/.config/myllra/config.toml")),
        };

        let plist = render_launchd_plist(&spec);
        assert!(plist.contains("<string>dev.sourceful.myllra.bridge</string>"));
        assert!(plist.contains("bridge&amp;1.toml"));
        assert!(plist.contains("<key>KeepAlive</key>"));
        assert!(plist.contains("<key>MYLLRA_CONFIG</key>"));
        assert!(plist.contains("/opt/homebrew/bin"));
        assert!(plist.contains("/custom/bin"));

        let unit = render_systemd_unit(&spec);
        assert!(unit.contains("ExecStart=\"/Users/fredde/.local/bin/myllra\" bridge run --config"));
        assert!(unit.contains("Restart=on-failure"));
        assert!(
            unit.contains("Environment=\"MYLLRA_CONFIG=/Users/fredde/.config/myllra/config.toml\"")
        );
    }
}
