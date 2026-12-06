//! A user background service (`launchd` on macOS, `systemd --user` on Linux) that keeps a
//! `myllra` command running: `myllra bridge run` and `myllra keeper run`.
//!
//! The service file holds the command, `HOME`, `PATH` and `MYLLRA_CONFIG`, and nothing else: no
//! key and no token. A worker's secrets come from a file of their own (`crate::cli::env_file`).

use std::collections::BTreeSet;
use std::fs;
use std::path::{Path, PathBuf};
use std::process::Command;

use crate::cli::config::{self, Env, write_private_bytes};
use crate::cli::{Fail, Global, Result, emit, emit_json, note};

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

/// `--label`, else `default`, trimmed and checked.
pub fn label_or(flag: Option<&str>, default: &str) -> std::result::Result<String, String> {
    let label = flag.unwrap_or(default).trim().to_owned();
    validate_label(&label)?;
    Ok(label)
}

/// Parameters needed to render a `launchd` plist or `systemd --user` unit.
#[derive(Debug, Clone)]
pub struct ServiceSpec {
    pub label: String,
    /// What runs, for the unit's `Description`, such as `Myllra keeper`.
    pub description: String,
    pub binary_path: PathBuf,
    /// The arguments after the binary, such as `keeper run --config /abs/keeper.toml`.
    pub args: Vec<String>,
    /// Where `launchd` writes `<log_name>.stdout.log` and `<log_name>.stderr.log`.
    pub log_dir: PathBuf,
    pub log_name: String,
    pub home: PathBuf,
    pub path_env: String,
    pub myllra_config: Option<PathBuf>,
}

impl ServiceSpec {
    /// A spec that runs this `myllra` binary with `args`, with `HOME`, a `PATH` that finds
    /// `claude`, `agy`, `gh` and `herdr`, and `MYLLRA_CONFIG` when it is set.
    pub fn for_this_binary(
        env: Env<'_>,
        label: String,
        description: &str,
        args: Vec<String>,
        log_dir: PathBuf,
        log_name: &str,
    ) -> std::result::Result<ServiceSpec, String> {
        let home = config::var(env, "HOME")
            .map(PathBuf::from)
            .ok_or("HOME must be set to install a user service")?;
        let binary_path = std::env::current_exe()
            .map_err(|err| format!("could not locate current myllra binary: {err}"))?;
        let myllra_config = match config::var(env, "MYLLRA_CONFIG") {
            Some(p) => Some(absolutize(Path::new(&p), env)?),
            None => None,
        };
        Ok(ServiceSpec {
            label,
            description: description.to_owned(),
            binary_path,
            args,
            log_dir,
            log_name: log_name.to_owned(),
            path_env: build_service_path_env(&home, config::var(env, "PATH").as_deref()),
            home,
            myllra_config,
        })
    }

    /// The plist or the unit, for the current OS.
    pub fn render(&self) -> String {
        if cfg!(target_os = "macos") {
            render_launchd_plist(self)
        } else {
            render_systemd_unit(self)
        }
    }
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
    let stdout_log = spec.log_dir.join(format!("{}.stdout.log", spec.log_name));
    let stderr_log = spec.log_dir.join(format!("{}.stderr.log", spec.log_name));
    let program = std::iter::once(spec.binary_path.to_string_lossy().into_owned())
        .chain(spec.args.iter().cloned())
        .map(|arg| format!("    <string>{}</string>", xml_escape(&arg)))
        .collect::<Vec<_>>()
        .join("\n");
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
{program}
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
        stdout_log = xml_escape(&stdout_log.to_string_lossy()),
        stderr_log = xml_escape(&stderr_log.to_string_lossy()),
    )
}

fn systemd_quote(raw: &str) -> String {
    let escaped = raw.replace('\\', "\\\\").replace('"', "\\\"");
    format!("\"{escaped}\"")
}

/// Renders a Linux `systemd --user` unit file.
pub fn render_systemd_unit(spec: &ServiceSpec) -> String {
    let exec_start = std::iter::once(spec.binary_path.to_string_lossy().into_owned())
        .chain(spec.args.iter().cloned())
        .map(|arg| systemd_quote(&arg))
        .collect::<Vec<_>>()
        .join(" ");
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
Description={description} ({label})
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
ExecStart={exec_start}
Restart=on-failure
RestartSec=5
{env_lines}

[Install]
WantedBy=default.target
"#,
        description = spec.description,
        label = spec.label,
    )
}

/// `path` as an absolute path, against the working folder (else `HOME`).
pub fn absolutize(path: &Path, env: Env<'_>) -> std::result::Result<PathBuf, String> {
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

/// Writes the service file for `spec` and loads it, or with `dry_run` prints it and does
/// nothing else.
pub(crate) fn install(
    global: &Global,
    spec: &ServiceSpec,
    dry_run: bool,
    no_load: bool,
) -> Result<()> {
    let content = spec.render();
    let label = &spec.label;
    let service_path = service_file_path(&spec.home, label);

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
        return Ok(());
    }

    write_private_bytes(&service_path, content.as_bytes()).map_err(|err| {
        Fail(format!(
            "could not write service file {}: {err}",
            service_path.display()
        ))
    })?;
    // `launchd` does not make the folder for the log files.
    let log_dir = &spec.log_dir;
    if !log_dir.exists() {
        let sentinel = log_dir.join(".keep");
        write_private_bytes(&sentinel, b"").map_err(|err| {
            Fail(format!(
                "could not prepare state directory {}: {err}",
                log_dir.display()
            ))
        })?;
        let _ = fs::remove_file(&sentinel);
    }

    let loaded = if no_load {
        false
    } else {
        load_service(label, &service_path).map_err(Fail)?;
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
    Ok(())
}

/// Unloads and removes the service `label`.
pub(crate) fn uninstall(global: &Global, env: Env<'_>, label: &str, no_unload: bool) -> Result<()> {
    let home = config::var(env, "HOME")
        .map(PathBuf::from)
        .ok_or_else(|| Fail("HOME must be set to uninstall a user service".into()))?;
    let service_path = service_file_path(&home, label);

    if !no_unload {
        unload_service(label, &service_path);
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
    Ok(())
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
            Err(err) => note(&format!("myllra: {err}")),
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
        assert_eq!(
            label_or(Some(" my-label "), "x").unwrap(),
            "my-label",
            "a label is trimmed"
        );
        assert_eq!(label_or(None, "dflt").unwrap(), "dflt");
        assert!(label_or(Some("a b"), "x").is_err());
    }

    #[test]
    fn launchd_plist_and_systemd_unit_render_cleanly_with_escaping() {
        let spec = ServiceSpec {
            label: "dev.sourceful.myllra.bridge".to_owned(),
            description: "Myllra local bridge daemon".to_owned(),
            binary_path: PathBuf::from("/Users/fredde/.local/bin/myllra"),
            args: vec![
                "bridge".to_owned(),
                "run".to_owned(),
                "--config".to_owned(),
                "/Users/fredde/.config/myllra/bridge&1 \"q\".toml".to_owned(),
            ],
            log_dir: PathBuf::from("/Users/fredde/.local/state/myllra"),
            log_name: "bridge".to_owned(),
            home: PathBuf::from("/Users/fredde"),
            path_env: build_service_path_env(
                Path::new("/Users/fredde"),
                Some("/usr/local/bin:/custom/bin"),
            ),
            myllra_config: Some(PathBuf::from("/Users/fredde/.config/myllra/config.toml")),
        };

        let plist = render_launchd_plist(&spec);
        assert!(plist.contains("<string>dev.sourceful.myllra.bridge</string>"));
        assert!(plist.contains(
            "    <string>/Users/fredde/.local/bin/myllra</string>\n    <string>bridge</string>\n    <string>run</string>\n    <string>--config</string>\n"
        ));
        assert!(plist.contains("bridge&amp;1 &quot;q&quot;.toml"));
        assert!(plist.contains("<key>KeepAlive</key>"));
        assert!(plist.contains("<key>MYLLRA_CONFIG</key>"));
        assert!(plist.contains("/Users/fredde/.local/state/myllra/bridge.stdout.log"));
        assert!(plist.contains("/opt/homebrew/bin"));
        assert!(plist.contains("/custom/bin"));

        let unit = render_systemd_unit(&spec);
        assert!(unit.contains(
            "ExecStart=\"/Users/fredde/.local/bin/myllra\" \"bridge\" \"run\" \"--config\" \"/Users/fredde/.config/myllra/bridge&1 \\\"q\\\".toml\"\n"
        ));
        assert!(
            unit.contains("Description=Myllra local bridge daemon (dev.sourceful.myllra.bridge)")
        );
        assert!(unit.contains("Restart=on-failure"));
        assert!(
            unit.contains("Environment=\"MYLLRA_CONFIG=/Users/fredde/.config/myllra/config.toml\"")
        );
    }
}
