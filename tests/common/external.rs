//! The server under test as a child process: `$MYLLRA_TEST_BIN serve`, set up through the
//! environment that SPEC.md, "Config", describes, so the tests can check another build of
//! `myllra` from the outside.
//!
//! The child gets an empty environment but for `PATH`, `HOME` and its config. Its standard
//! output and error go to `target/oracle/server-logs/<database>.log`.

use std::fs::OpenOptions;
use std::io::{Read, Seek, SeekFrom};
use std::net::{IpAddr, Ipv4Addr, SocketAddr, TcpListener};
use std::path::{Path, PathBuf};
use std::process::{Child, Command, ExitStatus, Stdio};
use std::time::Duration;

use myllra::server::Config;

use super::binary;

/// How long a new server may take before `/healthz` answers.
const READY_LIMIT: Duration = Duration::from_secs(20);
/// How long a server may take to exit after SIGTERM. SPEC.md promises 10 seconds.
const STOP_LIMIT: Duration = Duration::from_secs(15);
/// How often to look at a starting or stopping server.
const POLL: Duration = Duration::from_millis(25);
/// How many free ports to try when another process takes the one picked first.
const PORT_TRIES: usize = 5;

/// Where the child's output goes, one file per test database.
pub fn log_path(db_name: &str) -> PathBuf {
    Path::new(env!("CARGO_MANIFEST_DIR"))
        .join("target/oracle/server-logs")
        .join(format!("{db_name}.log"))
}

/// A `myllra serve` this test started. Dropped, it is killed.
pub struct Process {
    child: Child,
    log: PathBuf,
    /// Where in the log this start's output begins; a restart adds to the same file.
    from: u64,
}

/// Why a child that was started did not come up.
enum NotUp {
    /// Something else listens on the port that was picked.
    PortTaken,
    Failed(String),
}

impl Process {
    /// Starts `bin serve` with `config`, and waits until it answers. Port 0 in `config.bind`
    /// becomes a free port, which is written back, so a restart comes back on the same one.
    pub async fn start(bin: &Path, config: &mut Config, log: PathBuf) -> Process {
        let pick_port = config.bind.port() == 0;
        let mut tries = 0;
        loop {
            tries += 1;
            if pick_port {
                config.bind.set_port(free_port(config.bind.ip()));
            }
            match Self::try_start(bin, config, &log).await {
                Ok(process) => return process,
                Err(NotUp::PortTaken) if pick_port && tries < PORT_TRIES => continue,
                Err(NotUp::PortTaken) => panic!(
                    "{} serve could not listen on {}: another process holds the port; the \
                     server's output is in {}",
                    bin.display(),
                    config.bind,
                    log.display()
                ),
                Err(NotUp::Failed(why)) => panic!("{} serve did not start: {why}", bin.display()),
            }
        }
    }

    async fn try_start(bin: &Path, config: &Config, log: &Path) -> Result<Process, NotUp> {
        let env = environment(config);
        if let Some(dir) = log.parent() {
            std::fs::create_dir_all(dir)
                .unwrap_or_else(|err| panic!("cannot make {}: {err}", dir.display()));
        }
        let file = OpenOptions::new()
            .create(true)
            .append(true)
            .open(log)
            .unwrap_or_else(|err| panic!("cannot open {}: {err}", log.display()));
        let from = file.metadata().map(|m| m.len()).unwrap_or(0);
        let mut command = Command::new(bin);
        command.arg("serve").env_clear();
        for name in ["PATH", "HOME"] {
            if let Some(value) = std::env::var_os(name) {
                command.env(name, value);
            }
        }
        command
            .envs(env)
            .stdin(Stdio::null())
            .stdout(file.try_clone().expect("a second handle on the log"))
            .stderr(file);
        let child = command
            .spawn()
            .unwrap_or_else(|err| panic!("cannot start {}: {err}", bin.display()));
        let mut process = Process {
            child,
            log: log.to_owned(),
            from,
        };
        let probe = probe_url(config);
        let client = reqwest::Client::builder()
            .no_proxy()
            .timeout(Duration::from_secs(2))
            .danger_accept_invalid_certs(true)
            .build()
            .expect("an HTTP client for the probe");
        let end = tokio::time::Instant::now() + READY_LIMIT;
        loop {
            if let Some(status) = process.child.try_wait().expect("the child's status") {
                let output = read_from(&process.log, process.from);
                return Err(
                    if output
                        .to_ascii_lowercase()
                        .contains("address already in use")
                    {
                        NotUp::PortTaken
                    } else {
                        NotUp::Failed(format!("it exited ({status}) and wrote:\n{output}"))
                    },
                );
            }
            // Any answer will do: the tests themselves judge what it says. It must come from
            // this child, though: between `free_port` and the child's bind, another process may
            // have taken the port, and then the child fails to bind but the probe gets an answer.
            if client.get(&probe).send().await.is_ok() {
                return match holder(process.child.id(), config.bind.port()) {
                    Holder::Child => Ok(process),
                    Holder::Other => {
                        process.kill();
                        Err(NotUp::PortTaken)
                    }
                    Holder::Descendant(pid) => {
                        // A wrapper that started the server as its own child. Signals to the
                        // wrapper would not reach the server, so it cannot be stopped as a deploy
                        // stops it; and killed, the wrapper would leave the server behind.
                        // SAFETY: kill(2) on a process this test's child started a moment ago.
                        unsafe { libc::kill(pid, libc::SIGKILL) };
                        process.kill();
                        Err(NotUp::Failed(format!(
                            "{probe} answered from process {pid}, which {} started as a child; \
                             {} must be the server itself, or a script that execs it",
                            bin.display(),
                            binary::TEST_BIN
                        )))
                    }
                };
            }
            if tokio::time::Instant::now() >= end {
                process.kill();
                let output = read_from(&process.log, process.from);
                return Err(NotUp::Failed(format!(
                    "{probe} did not answer within {READY_LIMIT:?}; it wrote:\n{output}"
                )));
            }
            tokio::time::sleep(POLL).await;
        }
    }

    /// Sends SIGTERM and waits for the exit, as a deploy stops the server. A server that is
    /// still there after `STOP_LIMIT`, or that exits with an error, fails the test.
    pub async fn shutdown(mut self) {
        // SAFETY: kill(2) on our own child's pid, which has not been reaped, so it is still ours.
        let sent = unsafe { libc::kill(self.pid(), libc::SIGTERM) };
        assert_eq!(sent, 0, "cannot send SIGTERM to the server");
        let end = tokio::time::Instant::now() + STOP_LIMIT;
        let status: ExitStatus = loop {
            if let Some(status) = self.child.try_wait().expect("the child's status") {
                break status;
            }
            if tokio::time::Instant::now() >= end {
                self.kill();
                panic!(
                    "the server did not exit within {STOP_LIMIT:?} of SIGTERM; it wrote:\n{}",
                    read_from(&self.log, self.from)
                );
            }
            tokio::time::sleep(POLL).await;
        };
        assert!(
            status.success(),
            "the server exited with {status} after SIGTERM; its output is in {}",
            self.log.display()
        );
    }

    fn pid(&self) -> libc::pid_t {
        libc::pid_t::try_from(self.child.id()).expect("a pid fits in pid_t")
    }

    fn kill(&mut self) {
        if let Ok(None) = self.child.try_wait() {
            let _ = self.child.kill();
            let _ = self.child.wait();
        }
    }
}

impl Drop for Process {
    fn drop(&mut self) {
        self.kill();
        // A failing test shows what it printed, so this tells where to look on the server's side.
        if std::thread::panicking() {
            eprintln!("the server's output is in {}", self.log.display());
        }
    }
}

/// The environment that gives `myllra serve` this config. Every field is named, so a field added
/// to `Config` does not compile here until the harness passes it on.
///
/// Options and lists are set only when they hold something; flags only when they differ from the
/// server's default. Anything that does not survive the trip through the environment fails the
/// test here, before a server starts with a config the test did not ask for.
pub fn environment(config: &Config) -> Vec<(&'static str, String)> {
    let env = to_env(config);
    let back = Config::from_lookup(|name| {
        env.iter()
            .find(|(n, _)| *n == name)
            .map(|(_, value)| value.clone())
    })
    .unwrap_or_else(|err| panic!("the server would refuse this config: {err:#}"));
    let again = to_env(&back);
    assert!(
        again == env,
        "this config does not survive the environment; the test asked for one thing and the \
         server would get another. Set the fields the way `myllra serve` would read them \
         (no trailing slash, lowercase domains, no empty values).\n{:#?}",
        names_that_differ(&env, &again)
    );
    env
}

fn to_env(config: &Config) -> Vec<(&'static str, String)> {
    let Config {
        database_url,
        bind,
        admin_token,
        public_url,
        pool_size,
        webhooks_local,
        encryption_key,
        tls_cert,
        tls_key,
        tls_13_only,
        trust_proxy,
        allowed_origins,
        auth_fail_limit,
        oauth_issuer,
        oauth_jwks_url,
        oauth_introspection_url,
        oauth_client_id,
        oauth_client_secret,
        oauth_audience,
        oauth_max_token_age_secs,
        oauth_allowed_domains,
        google_client_id,
        google_client_secret,
        google_allowed_domains,
        google_auto_provision,
        google_issuer_url,
        google_auth_url,
        google_token_url,
        google_jwks_url,
    } = config;
    let mut env = vec![
        ("DATABASE_URL", database_url.clone()),
        ("MYLLRA_BIND", bind.ip().to_string()),
        ("PORT", bind.port().to_string()),
        ("MYLLRA_PUBLIC_URL", public_url.clone()),
        ("MYLLRA_AUTH_FAIL_LIMIT", auth_fail_limit.to_string()),
        (
            "MYLLRA_OAUTH_MAX_TOKEN_AGE_SECS",
            oauth_max_token_age_secs.to_string(),
        ),
        ("MYLLRA_GOOGLE_ISSUER_URL", google_issuer_url.clone()),
        ("MYLLRA_GOOGLE_AUTH_URL", google_auth_url.clone()),
        ("MYLLRA_GOOGLE_TOKEN_URL", google_token_url.clone()),
        ("MYLLRA_GOOGLE_JWKS_URL", google_jwks_url.clone()),
    ];
    let optional = [
        ("MYLLRA_ADMIN_TOKEN", admin_token.clone()),
        ("MYLLRA_DB_POOL", pool_size.map(|n| n.to_string())),
        ("MYLLRA_ENCRYPTION_KEY", encryption_key.clone()),
        ("MYLLRA_TLS_CERT", tls_cert.clone()),
        ("MYLLRA_TLS_KEY", tls_key.clone()),
        ("MYLLRA_OAUTH_ISSUER", oauth_issuer.clone()),
        ("MYLLRA_OAUTH_JWKS_URL", oauth_jwks_url.clone()),
        (
            "MYLLRA_OAUTH_INTROSPECTION_URL",
            oauth_introspection_url.clone(),
        ),
        ("MYLLRA_OAUTH_CLIENT_ID", oauth_client_id.clone()),
        ("MYLLRA_OAUTH_CLIENT_SECRET", oauth_client_secret.clone()),
        ("MYLLRA_OAUTH_AUDIENCE", oauth_audience.clone()),
        ("MYLLRA_GOOGLE_CLIENT_ID", google_client_id.clone()),
        ("MYLLRA_GOOGLE_CLIENT_SECRET", google_client_secret.clone()),
    ];
    let lists = [
        ("MYLLRA_ALLOWED_ORIGINS", allowed_origins),
        ("MYLLRA_OAUTH_ALLOWED_DOMAINS", oauth_allowed_domains),
        ("MYLLRA_GOOGLE_ALLOWED_DOMAINS", google_allowed_domains),
    ];
    // Each flag with the value that is not the server's default.
    let flags = [
        ("MYLLRA_WEBHOOKS_LOCAL", *webhooks_local, "1"),
        ("MYLLRA_TLS_13_ONLY", *tls_13_only, "1"),
        ("MYLLRA_TRUST_PROXY", *trust_proxy, "1"),
        ("MYLLRA_GOOGLE_AUTO_PROVISION", !*google_auto_provision, "0"),
    ];
    env.extend(
        optional
            .into_iter()
            .filter_map(|(name, value)| value.map(|v| (name, v))),
    );
    env.extend(
        lists
            .into_iter()
            .filter(|(_, items)| !items.is_empty())
            .map(|(name, items)| (name, items.join(","))),
    );
    env.extend(
        flags
            .into_iter()
            .filter(|(_, set, _)| *set)
            .map(|(name, _, value)| (name, value.to_owned())),
    );
    env
}

/// The names whose values differ between two environments; never the values, which may be
/// secrets.
fn names_that_differ(
    a: &[(&'static str, String)],
    b: &[(&'static str, String)],
) -> Vec<&'static str> {
    let value = |env: &[(&'static str, String)], name: &str| {
        env.iter().find(|(n, _)| *n == name).map(|(_, v)| v.clone())
    };
    let mut names: Vec<&'static str> = a.iter().chain(b).map(|(n, _)| *n).collect();
    names.sort_unstable();
    names.dedup();
    names.retain(|name| value(a, name) != value(b, name));
    names
}

/// A port that is free right now: bind it, read it, let it go. Another process may take it before
/// the server does; `Process::start` then tries another.
fn free_port(ip: IpAddr) -> u16 {
    TcpListener::bind(SocketAddr::new(ip, 0))
        .and_then(|listener| listener.local_addr())
        .unwrap_or_else(|err| panic!("cannot find a free port on {ip}: {err}"))
        .port()
}

/// Who holds the socket that listens on the server's port.
enum Holder {
    /// The child itself.
    Child,
    /// A process the child started, as a wrapper script does that does not exec.
    Descendant(libc::pid_t),
    /// Someone else, or no one this user may see.
    Other,
}

/// Who holds the socket that listens on `port`. Only Linux can tell, through /proc; elsewhere this
/// trusts that whoever answered on the port is the child.
#[cfg(target_os = "linux")]
fn holder(child: u32, port: u16) -> Holder {
    let sockets = listening_sockets(port);
    if holds(child, &sockets) {
        return Holder::Child;
    }
    let Ok(procs) = std::fs::read_dir("/proc") else {
        return Holder::Other;
    };
    for entry in procs.flatten() {
        let Some(pid) = entry
            .file_name()
            .to_str()
            .and_then(|n| n.parse::<u32>().ok())
        else {
            continue;
        };
        if holds(pid, &sockets) {
            return match libc::pid_t::try_from(pid) {
                Ok(pid_t) if descends_from(pid, child) => Holder::Descendant(pid_t),
                _ => Holder::Other,
            };
        }
    }
    Holder::Other
}

#[cfg(not(target_os = "linux"))]
fn holder(_child: u32, _port: u16) -> Holder {
    Holder::Child
}

/// The sockets that listen on `port`, as /proc/<pid>/fd names them: `socket:[<inode>]`.
#[cfg(target_os = "linux")]
fn listening_sockets(port: u16) -> Vec<String> {
    let mut sockets = Vec::new();
    for table in ["/proc/net/tcp", "/proc/net/tcp6"] {
        let Ok(text) = std::fs::read_to_string(table) else {
            continue;
        };
        // sl local_address rem_address st tx_queue:rx_queue tr:tm->when retrnsmt uid timeout inode
        for line in text.lines().skip(1) {
            let fields: Vec<&str> = line.split_whitespace().collect();
            let (Some(local), Some(state), Some(inode)) =
                (fields.get(1), fields.get(3), fields.get(9))
            else {
                continue;
            };
            let local_port = local
                .rsplit(':')
                .next()
                .and_then(|hex| u16::from_str_radix(hex, 16).ok());
            // 0A is LISTEN.
            if *state == "0A" && local_port == Some(port) {
                sockets.push(format!("socket:[{inode}]"));
            }
        }
    }
    sockets
}

/// Whether the process `pid` has one of `sockets` open.
#[cfg(target_os = "linux")]
fn holds(pid: u32, sockets: &[String]) -> bool {
    let Ok(fds) = std::fs::read_dir(format!("/proc/{pid}/fd")) else {
        return false;
    };
    fds.flatten().any(|fd| {
        std::fs::read_link(fd.path())
            .is_ok_and(|target| sockets.iter().any(|s| target.as_os_str() == s.as_str()))
    })
}

/// Whether `ancestor` started `pid`, or started a process that did.
#[cfg(target_os = "linux")]
fn descends_from(mut pid: u32, ancestor: u32) -> bool {
    while pid > 1 {
        // /proc/<pid>/stat is "pid (comm) state ppid ..."; comm may hold spaces and parentheses.
        let parent = std::fs::read_to_string(format!("/proc/{pid}/stat"))
            .ok()
            .and_then(|stat| {
                let (_, rest) = stat.rsplit_once(')')?;
                rest.split_whitespace().nth(1)?.parse::<u32>().ok()
            });
        match parent {
            Some(parent) if parent == ancestor => return true,
            Some(parent) => pid = parent,
            None => return false,
        }
    }
    false
}

/// `/healthz` at the address the server listens on; an unspecified address is reached on the
/// loopback.
fn probe_url(config: &Config) -> String {
    let ip = match config.bind.ip() {
        ip if ip.is_unspecified() => IpAddr::V4(Ipv4Addr::LOCALHOST),
        ip => ip,
    };
    let scheme = if config.tls_cert.is_some() {
        "https"
    } else {
        "http"
    };
    format!(
        "{scheme}://{}/healthz",
        SocketAddr::new(ip, config.bind.port())
    )
}

/// What the log holds from byte `from` on.
fn read_from(log: &Path, from: u64) -> String {
    let mut bytes = Vec::new();
    let read = std::fs::File::open(log).and_then(|mut file| {
        file.seek(SeekFrom::Start(from))?;
        file.read_to_end(&mut bytes)
    });
    match read {
        Ok(_) => String::from_utf8_lossy(&bytes).into_owned(),
        Err(err) => format!("(cannot read {}: {err})", log.display()),
    }
}
