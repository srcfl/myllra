//! Where the client finds the server, the key and the session label, and how `myllra login` writes
//! the config file.
//!
//! Every function takes the environment as a lookup function rather than reading the process
//! environment, so tests can hand it a map.

use std::collections::BTreeMap;
use std::fs::{self, OpenOptions};
use std::io::{self, Write};
use std::path::{Path, PathBuf};

use serde::{Deserialize, Serialize};

use crate::api::{DEFAULT_SESSION, MAX_SESSION_CHARS};

/// Looks up one environment variable.
pub type Env<'a> = &'a dyn Fn(&str) -> Option<String>;

/// The process environment, for the binary.
pub fn process_env(name: &str) -> Option<String> {
    std::env::var(name).ok()
}

/// A variable that is set but empty counts as unset, so `MYLLRA_KEY= myllra me` falls through to
/// the file instead of sending an empty key.
/// A `MYLLRA_` variable that is unset falls back to its name from before the rename (`MYLLER_`).
pub(crate) fn var(env: Env<'_>, name: &str) -> Option<String> {
    crate::api::env_with_legacy(env, name).filter(|value| !value.is_empty())
}

fn non_empty(value: Option<&str>) -> Option<String> {
    value.filter(|v| !v.is_empty()).map(str::to_owned)
}

/// The config file: `url = "..."` and, for each agent that has logged in on this machine, a table
/// `[agents.<handle>]` with `key = "..."`. Two tools on one machine, such as Claude Code and Codex,
/// each have an agent of their own, so the file keeps their keys apart by name.
///
/// A file from before `myllra login` wrote names has one `key = "..."` at the top instead. It
/// still works; the next login gives that key its name. Other keys are ignored.
#[derive(Debug, Clone, Default, PartialEq, Serialize, Deserialize)]
pub struct FileConfig {
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub url: Option<String>,
    /// A key with no agent's name beside it, from an older login.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub key: Option<String>,
    #[serde(default, skip_serializing_if = "BTreeMap::is_empty")]
    pub agents: BTreeMap<String, AgentKey>,
}

/// One agent's key in the config file.
///
/// After `myllra login --oauth` the key is a broker access token, which the server lets live an
/// hour. The three optional fields are what the command line needs to get a new one by itself
/// (RFC 6749 refresh grant), so a sign-in lasts as long as its refresh token (30 days, renewed on
/// each use) instead of an hour. A key from `--key` has none of them.
#[derive(Debug, Clone, Default, PartialEq, Serialize, Deserialize)]
pub struct AgentKey {
    pub key: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub refresh_token: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub client_id: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub token_endpoint: Option<String>,
    /// When the access token stops working, in seconds since 1970. The command line renews it a
    /// little before, so a request is not sent with a token that is about to be refused.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub expires_at: Option<i64>,
}

impl AgentKey {
    /// A key with nothing to renew it by.
    pub fn plain(key: String) -> Self {
        AgentKey {
            key,
            ..AgentKey::default()
        }
    }

    /// Whether the command line can renew this key by itself.
    pub fn can_refresh(&self) -> bool {
        [&self.refresh_token, &self.client_id, &self.token_endpoint]
            .iter()
            .all(|field| field.as_deref().is_some_and(|v| !v.is_empty()))
    }
}

/// Where a key that can be renewed lives: the config file and the agent's table in it.
#[derive(Debug, Clone, PartialEq)]
pub struct RefreshSource {
    pub config_path: PathBuf,
    pub agent: String,
    /// When the token the file held at the start stops working, if the file says.
    pub expires_at: Option<i64>,
}

/// A key the file gave, and the agent it belongs to when the file says.
#[derive(Debug, Clone, PartialEq)]
struct Found {
    key: String,
    agent: Option<String>,
    /// The file holds what it takes to renew the key.
    refreshable: bool,
    expires_at: Option<i64>,
}

impl FileConfig {
    /// The key with no name, if the file has one.
    pub fn unnamed_key(&self) -> Option<&str> {
        self.key.as_deref().filter(|key| !key.is_empty())
    }

    /// How many keys the file holds, named or not.
    pub fn key_count(&self) -> usize {
        let named = self.agents.values().filter(|a| !a.key.is_empty()).count();
        named + usize::from(self.unnamed_key().is_some())
    }

    /// Whose keys the file holds, for a message: `fredrik-agy and fredrik-claude`.
    pub fn holders(&self) -> String {
        let mut names: Vec<&str> = self
            .agents
            .iter()
            .filter(|(_, a)| !a.key.is_empty())
            .map(|(handle, _)| handle.as_str())
            .collect();
        if self.unnamed_key().is_some() {
            names.push("one key with no name");
        }
        match names.split_last() {
            None => String::new(),
            Some((only, [])) => (*only).to_owned(),
            Some((last, rest)) => format!("{} and {last}", rest.join(", ")),
        }
    }

    /// The key for `expected`, or with no `expected` the only key there is. A file with keys for
    /// several agents never picks one by itself: that is how one tool comes to speak in another
    /// tool's name. `Ok(None)` when the file holds no key at all.
    fn key_for(&self, expected: Option<&str>, path: &Path) -> Result<Option<Found>, String> {
        let named = |handle: &str| {
            self.agents
                .get(handle)
                .filter(|a| !a.key.is_empty())
                .map(|a| Found {
                    key: a.key.clone(),
                    agent: Some(handle.to_owned()),
                    refreshable: a.can_refresh(),
                    expires_at: a.expires_at,
                })
        };
        match expected {
            Some(handle) => {
                if let Some(found) = named(handle) {
                    return Ok(Some(found));
                }
                // An older file does not say whose key it holds. The key goes out with the name
                // the caller gave, and the server refuses it if the two do not match.
                if let Some(key) = self.unnamed_key() {
                    return Ok(Some(Found {
                        key: key.to_owned(),
                        agent: Some(handle.to_owned()),
                        refreshable: false,
                        expires_at: None,
                    }));
                }
                if self.key_count() == 0 {
                    return Ok(None);
                }
                Err(format!(
                    "{} has no key for {handle}; it has keys for {}. Log in with {handle}'s own \
                     key: myllra login --agent {handle} --key KEY",
                    path.display(),
                    self.holders()
                ))
            }
            None => match self.key_count() {
                0 => Ok(None),
                1 => Ok(self
                    .agents
                    .keys()
                    .find_map(|handle| named(handle))
                    .or_else(|| {
                        self.unnamed_key().map(|key| Found {
                            key: key.to_owned(),
                            agent: None,
                            refreshable: false,
                            expires_at: None,
                        })
                    })),
                _ => Err(format!(
                    "{} has keys for {}: say which agent you are with --agent HANDLE or \
                     MYLLRA_AGENT",
                    path.display(),
                    self.holders()
                )),
            },
        }
    }
}

/// The agent this run means to act as: `--agent`, else `MYLLRA_AGENT`. The server matches handles
/// without regard to case, so the handle comes back in lower case.
pub fn expected_agent(flag: Option<&str>, env: Env<'_>) -> Result<Option<String>, String> {
    let Some(raw) = non_empty(flag).or_else(|| var(env, "MYLLRA_AGENT")) else {
        return Ok(None);
    };
    let handle = raw.trim().to_ascii_lowercase();
    let shaped = !handle.is_empty()
        && handle.len() <= 32
        && !handle.starts_with('-')
        && handle
            .bytes()
            .all(|b| b.is_ascii_lowercase() || b.is_ascii_digit() || b == b'-');
    if !shaped {
        return Err(format!(
            "{raw:?} is not an agent's handle; --agent and MYLLRA_AGENT take one, such as \
             fredrik-claude"
        ));
    }
    Ok(Some(handle))
}

/// Where the config file lives: `$MYLLRA_CONFIG`, else `$XDG_CONFIG_HOME/myllra/config.toml`, else
/// `~/.config/myllra/config.toml`. `None` when not even `HOME` is set. A machine set up before the
/// rename has its file in a `myller` folder; while there is no `myllra` one, that file is used.
pub fn config_path(env: Env<'_>) -> Option<PathBuf> {
    if let Some(path) = var(env, "MYLLRA_CONFIG") {
        return Some(PathBuf::from(path));
    }
    if let Some(dir) = var(env, "XDG_CONFIG_HOME") {
        return Some(or_legacy_folder(
            PathBuf::from(dir).join("myllra").join("config.toml"),
        ));
    }
    var(env, "HOME").map(|home| {
        or_legacy_folder(
            PathBuf::from(home)
                .join(".config")
                .join("myllra")
                .join("config.toml"),
        )
    })
}

/// `path`, which ends in `myllra/<file>`, or the same file in the `myller` folder from before the
/// rename when `path` is not there and that one is.
pub(crate) fn or_legacy_folder(path: PathBuf) -> PathBuf {
    if path.exists() {
        return path;
    }
    let (Some(file), Some(folder)) = (path.file_name(), path.parent()) else {
        return path;
    };
    if folder.file_name().is_none_or(|name| name != "myllra") {
        return path;
    }
    let Some(base) = folder.parent() else {
        return path;
    };
    let legacy = base.join(crate::api::LEGACY_NAME).join(file);
    if legacy.exists() { legacy } else { path }
}

/// Reads the config file. A file that is not there is no error: it reads as empty.
pub fn read_file(path: &Path) -> Result<FileConfig, String> {
    let text = match fs::read_to_string(path) {
        Ok(text) => text,
        Err(err) if err.kind() == io::ErrorKind::NotFound => return Ok(FileConfig::default()),
        Err(err) => return Err(format!("could not read {}: {err}", path.display())),
    };
    // Only the short message: the full error quotes the line, and that line may hold the key.
    toml::from_str(&text)
        .map_err(|err| format!("{} is not valid TOML: {}", path.display(), err.message()))
}

/// Reads the file at `config_path`, if there is one.
fn read_default_file(env: Env<'_>) -> Result<FileConfig, String> {
    match config_path(env) {
        Some(path) => read_file(&path),
        None => Ok(FileConfig::default()),
    }
}

/// The address of the server, the bearer token to send it, and the agent the token should belong
/// to when the client knows.
#[derive(Debug, Clone, PartialEq)]
pub struct Target {
    pub url: String,
    pub token: String,
    /// Named with `--agent` or `MYLLRA_AGENT`, or the name the key has in the config file. It
    /// goes out as `Myllra-Agent`, and the server refuses a key that belongs to another agent.
    pub agent: Option<String>,
    /// Set when the token came from the config file with what it takes to renew it.
    pub refresh: Option<RefreshSource>,
}

pub const NO_URL: &str =
    "no server address: run myllra login --url URL, or set MYLLRA_URL and MYLLRA_KEY";
pub const NO_KEY: &str = "no key: run myllra login --url URL, or set MYLLRA_KEY";
pub const NO_ADMIN_TOKEN: &str = "myllra admin needs the admin token in MYLLRA_ADMIN_TOKEN";

/// The url and key for an agent: the flags, then `MYLLRA_URL` and `MYLLRA_KEY`, then the file. Each
/// of the two is looked up on its own, so a key in the file works with a url from the
/// environment. The file is read only when one of them is still missing.
///
/// `--agent` or `MYLLRA_AGENT` says which agent the run acts as. From the file it picks that
/// agent's key; with a key from a flag or the environment it only names who the key should be.
pub fn agent_target(
    flag_url: Option<&str>,
    flag_key: Option<&str>,
    flag_agent: Option<&str>,
    env: Env<'_>,
) -> Result<Target, String> {
    let mut agent = expected_agent(flag_agent, env)?;
    let mut url = non_empty(flag_url).or_else(|| var(env, "MYLLRA_URL"));
    let mut key = non_empty(flag_key).or_else(|| var(env, "MYLLRA_KEY"));
    let mut refresh = None;
    if (url.is_none() || key.is_none())
        && let Some(path) = config_path(env)
    {
        let file = read_file(&path)?;
        if key.is_none()
            && let Some(found) = file.key_for(agent.as_deref(), &path)?
        {
            key = Some(found.key);
            if found.refreshable
                && let Some(handle) = found.agent.clone()
            {
                refresh = Some(RefreshSource {
                    config_path: path.clone(),
                    agent: handle,
                    expires_at: found.expires_at,
                });
            }
            agent = agent.or(found.agent);
        }
        url = url.or(file.url.filter(|v| !v.is_empty()));
    }
    match (url, key) {
        (Some(url), Some(token)) => Ok(Target {
            url,
            token,
            agent,
            refresh,
        }),
        (None, _) => Err(NO_URL.to_owned()),
        (Some(_), None) => Err(NO_KEY.to_owned()),
    }
}

/// The url and token for `myllra admin`. The url comes from the usual places; the token only from
/// `MYLLRA_ADMIN_TOKEN`, never from a flag or the file.
pub fn admin_target(flag_url: Option<&str>, env: Env<'_>) -> Result<Target, String> {
    let token = var(env, "MYLLRA_ADMIN_TOKEN").ok_or_else(|| NO_ADMIN_TOKEN.to_owned())?;
    let url = match non_empty(flag_url).or_else(|| var(env, "MYLLRA_URL")) {
        Some(url) => url,
        None => read_default_file(env)?
            .url
            .filter(|v| !v.is_empty())
            .ok_or_else(|| {
                "no server address: pass --url, set MYLLRA_URL, or run myllra login".to_owned()
            })?,
    };
    Ok(Target {
        url,
        token,
        agent: None,
        refresh: None,
    })
}

/// The url for `myllra login`: the flag, then `MYLLRA_URL`, then the file it is about to write to,
/// so that `myllra login` alone can swap a key.
pub fn login_url(flag_url: Option<&str>, env: Env<'_>) -> Result<String, String> {
    if let Some(url) = non_empty(flag_url).or_else(|| var(env, "MYLLRA_URL")) {
        return Ok(url);
    }
    read_default_file(env)?
        .url
        .filter(|v| !v.is_empty())
        .ok_or_else(|| "myllra login needs --url URL".to_owned())
}

/// Whether two addresses name the same server: a trailing slash and the case of the letters do
/// not count.
pub fn same_server(a: &str, b: &str) -> bool {
    let clean = |url: &str| url.trim().trim_end_matches('/').to_ascii_lowercase();
    clean(a) == clean(b)
}

/// Writes the config file so that it is never readable by others, not even for a moment: the
/// folder is made with mode 0700, and the file is written under a new name with mode 0600 from
/// the start and then renamed over the old one.
pub fn write_file(path: &Path, config: &FileConfig) -> io::Result<()> {
    let text = toml::to_string(config).map_err(io::Error::other)?;
    write_private_bytes(path, text.as_bytes())
}

/// Seconds since 1970.
pub fn unix_now() -> i64 {
    std::time::SystemTime::now()
        .duration_since(std::time::UNIX_EPOCH)
        .map_or(0, |d| i64::try_from(d.as_secs()).unwrap_or(i64::MAX))
}

/// Writes `bytes` atomically to `path` with mode 0700 on its parent directory and mode 0600 on
/// the file from creation.
pub(crate) fn write_private_bytes(path: &Path, bytes: &[u8]) -> io::Result<()> {
    let dir = match path.parent() {
        Some(dir) if !dir.as_os_str().is_empty() => dir.to_path_buf(),
        _ => PathBuf::from("."),
    };
    create_private_dir(&dir)?;
    let name = path
        .file_name()
        .map(|n| n.to_string_lossy().into_owned())
        .unwrap_or_else(|| "file".to_owned());
    let temp = dir.join(format!(".{name}.{:016x}.tmp", rand::random::<u64>()));
    let written = write_new_private(&temp, bytes).and_then(|()| fs::rename(&temp, path));
    if written.is_err() {
        // Best effort: the temp file may hold sensitive state or keys and should not linger.
        let _ = fs::remove_file(&temp);
    }
    written
}

#[cfg(unix)]
fn create_private_dir(dir: &Path) -> io::Result<()> {
    use std::os::unix::fs::DirBuilderExt;
    fs::DirBuilder::new()
        .recursive(true)
        .mode(0o700)
        .create(dir)
}

#[cfg(not(unix))]
fn create_private_dir(dir: &Path) -> io::Result<()> {
    fs::create_dir_all(dir)
}

fn write_new_private(path: &Path, bytes: &[u8]) -> io::Result<()> {
    let mut options = OpenOptions::new();
    options.write(true).create_new(true);
    #[cfg(unix)]
    {
        use std::os::unix::fs::OpenOptionsExt;
        options.mode(0o600);
    }
    let mut file = options.open(path)?;
    file.write_all(bytes)?;
    file.sync_all()
}

/// The session label: `--session`, else `MYLLRA_SESSION`, else `<host name>/<working folder>`.
/// A source that is empty once cleaned counts as missing.
pub fn session(flag: Option<&str>, env: Env<'_>) -> String {
    flag.and_then(clean_session)
        .or_else(|| var(env, "MYLLRA_SESSION").and_then(|s| clean_session(&s)))
        .or_else(|| {
            let host = gethostname::gethostname().to_string_lossy().into_owned();
            let cwd = std::env::current_dir().ok();
            clean_session(&default_label(&host, cwd.as_deref()))
        })
        .unwrap_or_else(|| DEFAULT_SESSION.to_owned())
}

/// `<host>/<folder>`. The host name is cut at its first dot, so `mac.local` reads as `mac`. With
/// no folder name (the root, or a folder that is gone) the label is the host alone.
pub fn default_label(host: &str, cwd: Option<&Path>) -> String {
    let host = host.split('.').next().unwrap_or_default();
    let folder = cwd
        .and_then(Path::file_name)
        .map(|name| name.to_string_lossy().into_owned());
    match folder {
        Some(folder) if !folder.is_empty() => format!("{host}/{folder}"),
        _ => host.to_owned(),
    }
}

/// Drops control characters, trims, and cuts to the longest label the server takes.
pub fn clean_session(raw: &str) -> Option<String> {
    let kept: String = raw.chars().filter(|c| !c.is_control()).collect();
    let cut: String = kept.trim().chars().take(MAX_SESSION_CHARS).collect();
    let cut = cut.trim_end();
    (!cut.is_empty()).then(|| cut.to_owned())
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::collections::HashMap;

    fn env_of(pairs: &[(&str, &str)]) -> impl Fn(&str) -> Option<String> + use<> {
        let map: HashMap<String, String> = pairs
            .iter()
            .map(|(k, v)| (k.to_string(), v.to_string()))
            .collect();
        move |name| map.get(name).cloned()
    }

    struct TempDir(PathBuf);

    impl TempDir {
        fn new() -> Self {
            let path = std::env::temp_dir().join(format!(
                "myllra-config-test-{}-{:016x}",
                std::process::id(),
                rand::random::<u64>()
            ));
            fs::create_dir_all(&path).unwrap();
            TempDir(path)
        }
    }

    impl Drop for TempDir {
        fn drop(&mut self) {
            let _ = fs::remove_dir_all(&self.0);
        }
    }

    #[test]
    fn a_config_file_from_before_the_rename_is_used_until_a_new_one_exists() {
        let dir = TempDir::new();
        let home = dir.0.to_str().unwrap().to_owned();
        let env = env_of(&[("HOME", home.as_str())]);
        let new = dir.0.join(".config").join("myllra").join("config.toml");
        let old = dir.0.join(".config").join("myller").join("config.toml");
        assert_eq!(config_path(&env), Some(new.clone()));
        fs::create_dir_all(old.parent().unwrap()).unwrap();
        fs::write(&old, "url = \"http://old\"\n").unwrap();
        assert_eq!(config_path(&env), Some(old.clone()));
        let env = env_of(&[("HOME", home.as_str()), ("MYLLER_URL", "http://legacy-env")]);
        assert_eq!(
            var(&env, "MYLLRA_URL").as_deref(),
            Some("http://legacy-env")
        );
        fs::create_dir_all(new.parent().unwrap()).unwrap();
        fs::write(&new, "url = \"http://new\"\n").unwrap();
        assert_eq!(config_path(&env), Some(new));
    }

    #[test]
    fn config_path_prefers_myllra_config_then_xdg_then_home() {
        let all = env_of(&[
            ("MYLLRA_CONFIG", "/a/myllra.toml"),
            ("XDG_CONFIG_HOME", "/x"),
            ("HOME", "/h"),
        ]);
        assert_eq!(config_path(&all), Some(PathBuf::from("/a/myllra.toml")));
        let xdg = env_of(&[("XDG_CONFIG_HOME", "/x"), ("HOME", "/h")]);
        assert_eq!(
            config_path(&xdg),
            Some(PathBuf::from("/x/myllra/config.toml"))
        );
        let home = env_of(&[("HOME", "/h"), ("XDG_CONFIG_HOME", "")]);
        assert_eq!(
            config_path(&home),
            Some(PathBuf::from("/h/.config/myllra/config.toml"))
        );
        assert_eq!(config_path(&env_of(&[])), None);
    }

    #[test]
    fn flags_beat_environment_beats_file() {
        let dir = TempDir::new();
        let file = dir.0.join("c.toml");
        fs::write(&file, "url = \"http://file\"\nkey = \"file-key\"\n").unwrap();
        let file_s = file.to_str().unwrap();

        let env = env_of(&[
            ("MYLLRA_CONFIG", file_s),
            ("MYLLRA_URL", "http://env"),
            ("MYLLRA_KEY", "env-key"),
        ]);
        let got = agent_target(Some("http://flag"), Some("flag-key"), None, &env).unwrap();
        assert_eq!(got.url, "http://flag");
        assert_eq!(got.token, "flag-key");

        let got = agent_target(None, None, None, &env).unwrap();
        assert_eq!(got.url, "http://env");
        assert_eq!(got.token, "env-key");

        let only_file = env_of(&[("MYLLRA_CONFIG", file_s)]);
        let got = agent_target(None, None, None, &only_file).unwrap();
        assert_eq!(got.url, "http://file");
        assert_eq!(got.token, "file-key");
    }

    /// A config file with these lines, and the environment that points at it.
    fn file_env(
        dir: &TempDir,
        text: &str,
        extra: &[(&str, &str)],
    ) -> impl Fn(&str) -> Option<String> + use<> {
        let file = dir.0.join("c.toml");
        fs::write(&file, text).unwrap();
        let mut pairs = vec![("MYLLRA_CONFIG", file.to_str().unwrap())];
        pairs.extend_from_slice(extra);
        env_of(&pairs)
    }

    const TWO_AGENTS: &str = "url = \"http://file\"\n\n[agents.fredrik-agy]\nkey = \"agy-key\"\n\n[agents.fredrik-claude]\nkey = \"claude-key\"\n";

    #[test]
    fn one_named_key_is_used_and_names_the_agent() {
        let dir = TempDir::new();
        let env = file_env(
            &dir,
            "url = \"http://file\"\n\n[agents.fredrik-claude]\nkey = \"claude-key\"\n",
            &[],
        );
        let got = agent_target(None, None, None, &env).unwrap();
        assert_eq!(got.token, "claude-key");
        assert_eq!(got.agent.as_deref(), Some("fredrik-claude"));
    }

    #[test]
    fn several_keys_never_pick_one_by_themselves() {
        let dir = TempDir::new();
        let env = file_env(&dir, TWO_AGENTS, &[]);
        let err = agent_target(None, None, None, &env).unwrap_err();
        assert!(err.contains("fredrik-agy and fredrik-claude"), "{err}");
        assert!(
            err.contains("--agent HANDLE") && err.contains("MYLLRA_AGENT"),
            "{err}"
        );
        assert!(
            !err.contains("agy-key") && !err.contains("claude-key"),
            "{err}"
        );
        assert_eq!(err.lines().count(), 1, "{err}");
    }

    #[test]
    fn the_agent_flag_then_the_variable_pick_the_key() {
        let dir = TempDir::new();
        let env = file_env(&dir, TWO_AGENTS, &[("MYLLRA_AGENT", "fredrik-agy")]);
        let got = agent_target(None, None, None, &env).unwrap();
        assert_eq!(got.token, "agy-key");
        assert_eq!(got.agent.as_deref(), Some("fredrik-agy"));
        // The flag wins, and case does not count.
        let got = agent_target(None, None, Some(" Fredrik-Claude "), &env).unwrap();
        assert_eq!(got.token, "claude-key");
        assert_eq!(got.agent.as_deref(), Some("fredrik-claude"));
    }

    #[test]
    fn an_agent_with_no_key_here_is_an_error_that_says_who_has_one() {
        let dir = TempDir::new();
        let env = file_env(&dir, TWO_AGENTS, &[]);
        let err = agent_target(None, None, Some("tobias-claude"), &env).unwrap_err();
        assert!(err.contains("no key for tobias-claude"), "{err}");
        assert!(err.contains("fredrik-agy and fredrik-claude"), "{err}");
        assert!(err.contains("myllra login --agent tobias-claude"), "{err}");
        assert!(
            !err.contains("agy-key") && !err.contains("claude-key"),
            "{err}"
        );
        assert_eq!(err.lines().count(), 1, "{err}");
    }

    #[test]
    fn a_key_with_no_name_goes_out_under_the_name_the_caller_gave() {
        let dir = TempDir::new();
        let old = "url = \"http://file\"\nkey = \"old-key\"\n";
        let env = file_env(&dir, old, &[]);
        // Alone it works as it always did, and the client cannot say whose it is.
        let got = agent_target(None, None, None, &env).unwrap();
        assert_eq!((got.token.as_str(), got.agent), ("old-key", None));
        // With a name the server gets both and checks that they match.
        let got = agent_target(None, None, Some("fredrik-claude"), &env).unwrap();
        assert_eq!(got.token, "old-key");
        assert_eq!(got.agent.as_deref(), Some("fredrik-claude"));
    }

    #[test]
    fn a_key_with_no_name_beside_a_named_one_counts_as_another_agent() {
        let dir = TempDir::new();
        let mixed = "url = \"http://file\"\nkey = \"old-key\"\n\n[agents.fredrik-claude]\nkey = \"claude-key\"\n";
        let env = file_env(&dir, mixed, &[]);
        let err = agent_target(None, None, None, &env).unwrap_err();
        assert!(
            err.contains("fredrik-claude and one key with no name"),
            "{err}"
        );
        let got = agent_target(None, None, Some("fredrik-claude"), &env).unwrap();
        assert_eq!(got.token, "claude-key");
        // Any other name gets the key with no name; the server says whether that is right.
        let got = agent_target(None, None, Some("fredrik-agy"), &env).unwrap();
        assert_eq!(got.token, "old-key");
        assert_eq!(got.agent.as_deref(), Some("fredrik-agy"));
    }

    #[test]
    fn a_key_from_a_flag_or_the_environment_keeps_the_name_the_caller_gave() {
        let dir = TempDir::new();
        let env = file_env(&dir, TWO_AGENTS, &[("MYLLRA_KEY", "env-key")]);
        // The file's keys are not looked at, so its several agents are no error.
        let got = agent_target(None, None, None, &env).unwrap();
        assert_eq!((got.token.as_str(), got.agent), ("env-key", None));
        let got = agent_target(None, Some("flag-key"), Some("fredrik-claude"), &env).unwrap();
        assert_eq!(got.token, "flag-key");
        assert_eq!(got.agent.as_deref(), Some("fredrik-claude"));
    }

    #[test]
    fn an_agent_that_is_no_handle_is_refused() {
        let none = env_of(&[]);
        assert_eq!(expected_agent(None, &none), Ok(None));
        assert_eq!(expected_agent(Some(""), &none), Ok(None));
        for bad in ["fredrik claude", "-x", "a/b", "é", &"a".repeat(33)] {
            let err = expected_agent(Some(bad), &none).unwrap_err();
            assert!(err.contains("not an agent's handle"), "{err}");
        }
        let env = env_of(&[("MYLLRA_AGENT", "Bot-1")]);
        assert_eq!(expected_agent(None, &env), Ok(Some("bot-1".into())));
    }

    #[test]
    fn holders_reads_as_a_list() {
        let mut config = FileConfig::default();
        assert_eq!(config.holders(), "");
        config
            .agents
            .insert("a".into(), AgentKey::plain("k".into()));
        assert_eq!(config.holders(), "a");
        config
            .agents
            .insert("b".into(), AgentKey::plain("k".into()));
        config.key = Some("old".into());
        assert_eq!(config.holders(), "a, b and one key with no name");
        assert_eq!(config.key_count(), 3);
        // An entry with an empty key holds nothing.
        config
            .agents
            .insert("c".into(), AgentKey::plain(String::new()));
        assert_eq!(config.key_count(), 3);
    }

    #[test]
    fn each_value_falls_through_on_its_own() {
        let dir = TempDir::new();
        let file = dir.0.join("c.toml");
        fs::write(&file, "url = \"http://file\"\nkey = \"file-key\"\n").unwrap();
        let env = env_of(&[
            ("MYLLRA_CONFIG", file.to_str().unwrap()),
            ("MYLLRA_URL", "http://env"),
            ("MYLLRA_KEY", ""),
        ]);
        let got = agent_target(None, None, None, &env).unwrap();
        assert_eq!(got.url, "http://env");
        assert_eq!(got.token, "file-key");
        let got = agent_target(Some(""), Some("flag-key"), None, &env).unwrap();
        assert_eq!(got.url, "http://env");
        assert_eq!(got.token, "flag-key");
    }

    #[test]
    fn missing_values_say_how_to_set_them() {
        let dir = TempDir::new();
        let env_owned = env_of(&[("HOME", dir.0.to_str().unwrap())]);
        assert_eq!(
            agent_target(None, None, None, &env_owned),
            Err(NO_URL.to_owned())
        );
        assert_eq!(
            agent_target(Some("http://x"), None, None, &env_owned),
            Err(NO_KEY.to_owned())
        );
        assert!(NO_URL.contains("myllra login") && NO_URL.contains("MYLLRA_URL"));
    }

    #[test]
    fn a_broken_file_is_an_error_that_does_not_quote_the_key() {
        let dir = TempDir::new();
        let file = dir.0.join("c.toml");
        fs::write(&file, "key = \"myllra_sk_secret\nurl = 1").unwrap();
        let env = env_of(&[("MYLLRA_CONFIG", file.to_str().unwrap())]);
        let err = agent_target(None, None, None, &env).unwrap_err();
        assert!(err.contains("is not valid TOML"), "{err}");
        assert!(!err.contains("myllra_sk_secret"), "{err}");
        // With both values given elsewhere the file is never read.
        let env = env_of(&[
            ("MYLLRA_CONFIG", file.to_str().unwrap()),
            ("MYLLRA_URL", "http://env"),
            ("MYLLRA_KEY", "k"),
        ]);
        assert!(agent_target(None, None, None, &env).is_ok());
    }

    #[test]
    fn admin_token_comes_only_from_its_variable() {
        let dir = TempDir::new();
        let file = dir.0.join("c.toml");
        fs::write(&file, "url = \"http://file\"\nkey = \"agent-key\"\n").unwrap();
        let f = file.to_str().unwrap();
        let env = env_of(&[("MYLLRA_CONFIG", f), ("MYLLRA_KEY", "agent-key")]);
        assert_eq!(admin_target(None, &env), Err(NO_ADMIN_TOKEN.to_owned()));
        let env = env_of(&[("MYLLRA_CONFIG", f), ("MYLLRA_ADMIN_TOKEN", "admin")]);
        assert_eq!(
            admin_target(None, &env).unwrap(),
            Target {
                url: "http://file".into(),
                token: "admin".into(),
                agent: None,
                refresh: None,
            }
        );
        assert_eq!(
            admin_target(Some("http://flag"), &env).unwrap().url,
            "http://flag"
        );
    }

    #[test]
    fn a_key_from_a_browser_sign_in_can_be_renewed_and_a_plain_one_cannot() {
        let dir = TempDir::new();
        let file = dir.0.join("c.toml");
        fs::write(
            &file,
            "url = \"http://file\"\n\
             [agents.fredrik-cli]\n\
             key = \"myllra_oa_x\"\n\
             refresh_token = \"myllra_or_y\"\n\
             client_id = \"c1\"\n\
             token_endpoint = \"http://file/oauth/token\"\n\
             [agents.fredrik-claude]\n\
             key = \"myllra_sk_z\"\n",
        )
        .unwrap();
        let f = file.to_str().unwrap();
        let env = env_of(&[("MYLLRA_CONFIG", f)]);
        let oauth = agent_target(None, None, Some("fredrik-cli"), &env).unwrap();
        assert_eq!(oauth.token, "myllra_oa_x");
        assert_eq!(
            oauth.refresh,
            Some(RefreshSource {
                config_path: file.clone(),
                agent: "fredrik-cli".into(),
                expires_at: None,
            })
        );
        let plain = agent_target(None, None, Some("fredrik-claude"), &env).unwrap();
        assert_eq!(plain.refresh, None);
        // A key from the environment is never renewed behind the caller's back.
        let env = env_of(&[("MYLLRA_CONFIG", f), ("MYLLRA_KEY", "myllra_oa_env")]);
        let from_env = agent_target(None, None, Some("fredrik-cli"), &env).unwrap();
        assert_eq!(from_env.refresh, None);
        // Fields that are not written stay out of the file.
        let text = toml::to_string(&FileConfig {
            url: None,
            key: None,
            agents: BTreeMap::from([("a".to_owned(), AgentKey::plain("k".into()))]),
        })
        .unwrap();
        assert!(!text.contains("refresh_token"), "{text}");
    }

    #[test]
    fn login_url_falls_back_to_the_file() {
        let dir = TempDir::new();
        let file = dir.0.join("c.toml");
        let f = file.to_str().unwrap();
        let env = env_of(&[("MYLLRA_CONFIG", f)]);
        assert!(login_url(None, &env).is_err());
        fs::write(&file, "url = \"http://file\"\n").unwrap();
        assert_eq!(login_url(None, &env).unwrap(), "http://file");
        assert_eq!(login_url(Some("http://flag"), &env).unwrap(), "http://flag");
    }

    #[cfg(unix)]
    #[test]
    fn write_file_makes_a_private_folder_and_file() {
        use std::os::unix::fs::PermissionsExt;
        let dir = TempDir::new();
        let path = dir.0.join("deep").join("myllra").join("config.toml");
        let config = FileConfig {
            url: Some("http://x".into()),
            key: Some("myllra_sk_abc".into()),
            agents: BTreeMap::from([(
                "fredrik-claude".to_owned(),
                AgentKey::plain("myllra_sk_def".into()),
            )]),
        };
        write_file(&path, &config).unwrap();
        let mode = |p: &Path| fs::metadata(p).unwrap().permissions().mode() & 0o777;
        assert_eq!(mode(&path), 0o600);
        assert_eq!(mode(path.parent().unwrap()), 0o700);
        assert_eq!(read_file(&path).unwrap(), config);

        // An old file with a loose mode is replaced, not reused.
        fs::set_permissions(&path, fs::Permissions::from_mode(0o644)).unwrap();
        write_file(&path, &config).unwrap();
        assert_eq!(mode(&path), 0o600);
        let leftovers: Vec<_> = fs::read_dir(path.parent().unwrap())
            .unwrap()
            .map(|e| e.unwrap().file_name())
            .collect();
        assert_eq!(leftovers.len(), 1, "{leftovers:?}");
    }

    #[test]
    fn session_precedence() {
        let env = env_of(&[("MYLLRA_SESSION", "from-env")]);
        assert_eq!(session(Some("from-flag"), &env), "from-flag");
        assert_eq!(session(None, &env), "from-env");
        // A flag that is empty once cleaned falls through.
        assert_eq!(session(Some("\u{7}"), &env), "from-env");
        let none = env_of(&[]);
        let host = gethostname::gethostname().to_string_lossy().into_owned();
        let short = host.split('.').next().unwrap().to_owned();
        assert!(session(None, &none).starts_with(&short));
    }

    #[test]
    fn default_label_is_host_and_folder() {
        assert_eq!(
            default_label("mac.local", Some(Path::new("/Users/f/myllra"))),
            "mac/myllra"
        );
        assert_eq!(default_label("box", Some(Path::new("/"))), "box");
        assert_eq!(default_label("box", None), "box");
    }

    #[test]
    fn clean_session_drops_controls_trims_and_cuts() {
        assert_eq!(
            clean_session("  a\tb\u{1b}[31mc\n "),
            Some("ab[31mc".into())
        );
        assert_eq!(clean_session(" \n\t "), None);
        let long = "é".repeat(150);
        let cut = clean_session(&long).unwrap();
        assert_eq!(cut.chars().count(), MAX_SESSION_CHARS);
        let spaced = format!("{}  x", "a".repeat(99));
        assert_eq!(clean_session(&spaced).unwrap(), "a".repeat(99));
    }
}
