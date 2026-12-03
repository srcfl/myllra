//! `myller serve`: REST, MCP and incoming hooks over one Postgres database.
//!
//! SPEC.md, "Code layout", fixes the signatures in this file. The parts:
//!
//! - `ops`: what the server does. REST and MCP are thin layers over it.
//! - `http`: routes, extractors that answer in JSON, the request log, limits on size and time.
//! - `mcp`: `POST /mcp`, the MCP tools over the same `ops`.
//! - `auth`: agent keys, the session label and the admin token.
//! - `notify`: the one `LISTEN` per process that wakes the waiters.
//! - `outgoing`: the task that posts to webhooks.
//! - `rules`, `mentions`, `secrets`, `incoming`, `tokens`, `limits`: plain logic, no database.

pub mod auth;
pub mod error;
pub mod http;
pub mod incoming;
pub mod limits;
pub mod mcp;
pub mod mentions;
pub mod notify;
pub mod ops;
pub mod outgoing;
pub mod rules;
pub mod secrets;
pub mod state;
pub mod tokens;

use std::net::{IpAddr, SocketAddr};
use std::time::Duration;

use anyhow::{Context, bail};
use sqlx::PgPool;
use sqlx::migrate::Migrator;
use sqlx::postgres::PgPoolOptions;
use tokio::sync::watch;
use tokio::task::JoinHandle;

pub use auth::Caller;
pub use error::{ApiError, ApiResult};
pub use state::AppState;

/// The migrations, built into the binary.
pub static MIGRATOR: Migrator = sqlx::migrate!("./migrations");

/// The fewest characters the admin token may have.
pub const MIN_ADMIN_TOKEN_CHARS: usize = 32;
const DEFAULT_PORT: u16 = 8787;
/// Connections for requests, unless `MYLLER_DB_POOL` says otherwise. A held `wait` takes none;
/// the `LISTEN` has one more of its own, outside this pool.
pub const DEFAULT_POOL_SIZE: u32 = 10;
const POOL_ACQUIRE_TIMEOUT: Duration = Duration::from_secs(10);
/// How long shutdown lets requests in flight finish, then how long it gives the pool to close.
/// Together they stay inside the 10 seconds SPEC.md allows.
const DRAIN_TIMEOUT: Duration = Duration::from_secs(8);
const CLOSE_TIMEOUT: Duration = Duration::from_secs(1);

/// What the server needs to run. `from_env` reads it from the environment (SPEC.md, "Config").
///
/// `Debug` is written by hand: it hides the admin token and the database password.
#[derive(Clone)]
pub struct Config {
    pub database_url: String,
    /// The address to listen on. Port 0 picks a free port; tests use that.
    pub bind: SocketAddr,
    /// The bearer token for `/api/v1/admin`. `None` switches the admin API off.
    pub admin_token: Option<String>,
    /// The address clients reach the server at, without a trailing slash. Hook URLs start with it.
    pub public_url: String,
    /// Database connections for requests; `None` means [`DEFAULT_POOL_SIZE`]. At least 1.
    pub pool_size: Option<u32>,
    /// Webhooks may use `http` and reach this machine and private networks. For tests and for a
    /// server that only its own machine uses.
    pub webhooks_local: bool,
}

impl std::fmt::Debug for Config {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.debug_struct("Config")
            .field("database_url", &hide_password(&self.database_url))
            .field("bind", &self.bind)
            .field(
                "admin_token",
                &self.admin_token.as_ref().map(|_| "[hidden]"),
            )
            .field("public_url", &self.public_url)
            .field("pool_size", &self.pool_size)
            .field("webhooks_local", &self.webhooks_local)
            .finish()
    }
}

impl Config {
    pub fn from_env() -> anyhow::Result<Self> {
        Self::from_lookup(|name| std::env::var(name).ok())
    }

    /// `from_env` with the environment passed in, so it can be tested.
    pub fn from_lookup(get: impl Fn(&str) -> Option<String>) -> anyhow::Result<Self> {
        let database_url = get("DATABASE_URL")
            .filter(|v| !v.is_empty())
            .context("DATABASE_URL is not set; point it at the Postgres database")?;
        let port = match get("PORT").filter(|v| !v.is_empty()) {
            None => DEFAULT_PORT,
            Some(port) => port
                .parse()
                .with_context(|| format!("PORT is {port:?}; set it to a number from 0 to 65535"))?,
        };
        let ip: IpAddr = match get("MYLLER_BIND").filter(|v| !v.is_empty()) {
            None => IpAddr::from([0, 0, 0, 0]),
            Some(bind) => bind
                .parse()
                .with_context(|| format!("MYLLER_BIND is {bind:?}; set it to an IP address"))?,
        };
        let public_url = get("MYLLER_PUBLIC_URL")
            .filter(|v| !v.is_empty())
            .unwrap_or_else(|| format!("http://localhost:{port}"))
            .trim_end_matches('/')
            .to_owned();
        // Set but empty counts as not set, so a blank line in an env file switches it off.
        let admin_token = get("MYLLER_ADMIN_TOKEN").filter(|v| !v.is_empty());
        let pool_size = match get("MYLLER_DB_POOL").filter(|v| !v.is_empty()) {
            None => None,
            Some(size) => Some(size.parse().with_context(|| {
                format!("MYLLER_DB_POOL is {size:?}; set it to a whole number of connections")
            })?),
        };
        let webhooks_local = match get("MYLLER_WEBHOOKS_LOCAL").as_deref() {
            None | Some("" | "0" | "false") => false,
            Some("1" | "true") => true,
            Some(other) => bail!("MYLLER_WEBHOOKS_LOCAL is {other:?}; set it to 1 or leave it out"),
        };
        let config = Self {
            database_url,
            bind: SocketAddr::new(ip, port),
            admin_token,
            public_url,
            pool_size,
            webhooks_local,
        };
        config.check()?;
        Ok(config)
    }

    /// The rules a config must meet before the server starts.
    pub fn check(&self) -> anyhow::Result<()> {
        if self.pool_size == Some(0) {
            bail!("MYLLER_DB_POOL is 0; the server needs at least 1 database connection");
        }
        if let Some(token) = &self.admin_token
            && token.chars().count() < MIN_ADMIN_TOKEN_CHARS
        {
            bail!(
                "MYLLER_ADMIN_TOKEN has fewer than {MIN_ADMIN_TOKEN_CHARS} characters; \
                 use a longer one, such as from `openssl rand -base64 32`"
            );
        }
        Ok(())
    }
}

/// `postgres://user:secret@host/db` becomes `postgres://user:***@host/db`.
fn hide_password(url: &str) -> String {
    let Some(scheme_end) = url.find("://").map(|i| i + 3) else {
        return url.to_owned();
    };
    let rest = &url[scheme_end..];
    let Some(at) = rest.rfind('@') else {
        return url.to_owned();
    };
    let user_info = &rest[..at];
    match user_info.find(':') {
        Some(colon) => format!(
            "{}{}:***{}",
            &url[..scheme_end],
            &user_info[..colon],
            &rest[at..]
        ),
        None => url.to_owned(),
    }
}

/// A server that is listening.
pub struct Running {
    /// The address it really listens on.
    pub addr: SocketAddr,
    shutdown: watch::Sender<bool>,
    server: JoinHandle<()>,
    notify: JoinHandle<()>,
    outgoing: JoinHandle<()>,
    pool: PgPool,
}

impl Running {
    /// Stop taking requests, let the ones in flight finish, and close the database pool.
    /// Held waits answer at once with what they have. Done within 10 seconds.
    pub async fn shutdown(mut self) {
        self.shutdown.send_replace(true);
        if tokio::time::timeout(DRAIN_TIMEOUT, &mut self.server)
            .await
            .is_err()
        {
            tracing::warn!("requests still ran after 8 seconds; cutting them off");
            self.server.abort();
        }
        self.notify.abort();
        // A post cut off here goes again later: the cursor moves only after a 2xx.
        self.outgoing.abort();
        if tokio::time::timeout(CLOSE_TIMEOUT, self.pool.close())
            .await
            .is_err()
        {
            tracing::warn!("the database pool did not close within 1 second");
        }
    }
}

/// Run the migrations, then listen. Returns once the socket is bound.
pub async fn start(config: Config) -> anyhow::Result<Running> {
    config.check()?;
    let pool = PgPoolOptions::new()
        .max_connections(config.pool_size.unwrap_or(DEFAULT_POOL_SIZE))
        .acquire_timeout(POOL_ACQUIRE_TIMEOUT)
        .connect(&config.database_url)
        .await
        .context("could not connect to the database at DATABASE_URL")?;
    MIGRATOR
        .run(&pool)
        .await
        .context("could not run the database migrations")?;
    let listener = notify::listen(&config.database_url)
        .await
        .context("could not LISTEN for new messages")?;
    let socket = tokio::net::TcpListener::bind(config.bind)
        .await
        .with_context(|| format!("could not listen on {}", config.bind))?;
    let addr = socket.local_addr()?;

    let (shutdown, _) = watch::channel(false);
    let (wake, _) = watch::channel(0_u64);
    let notify = notify::spawn(listener, wake.clone(), shutdown.subscribe());
    let state = AppState::new(
        pool.clone(),
        config.admin_token,
        config.public_url,
        config.webhooks_local,
        wake,
        shutdown.clone(),
    );
    let outgoing = outgoing::spawn(state.clone(), config.webhooks_local);
    let app = http::router(state);
    let mut stop = shutdown.subscribe();
    let server = tokio::spawn(async move {
        if let Err(err) = axum::serve(socket, app)
            .with_graceful_shutdown(async move { state::stopped(&mut stop).await })
            .await
        {
            tracing::error!(error = %err, "the HTTP server failed");
        }
    });
    Ok(Running {
        addr,
        shutdown,
        server,
        notify,
        outgoing,
        pool,
    })
}

/// `myller serve`: `start` with the config from the environment, then run until SIGINT or SIGTERM.
pub async fn serve() -> anyhow::Result<()> {
    init_logging(std::env::var("LOG_LEVEL").ok().as_deref())?;
    let config = Config::from_env()?;
    let running = start(config).await?;
    tracing::info!(addr = %running.addr, "listening");
    stop_signal().await?;
    tracing::info!("stopping");
    running.shutdown().await;
    tracing::info!("stopped");
    Ok(())
}

/// `myller migrate`: run the migrations against `DATABASE_URL` and exit.
pub async fn migrate() -> anyhow::Result<()> {
    let url = std::env::var("DATABASE_URL")
        .ok()
        .filter(|v| !v.is_empty())
        .context("DATABASE_URL is not set; point it at the Postgres database")?;
    let pool = PgPoolOptions::new()
        .max_connections(1)
        .connect(&url)
        .await
        .context("could not connect to the database at DATABASE_URL")?;
    MIGRATOR
        .run(&pool)
        .await
        .context("could not run the database migrations")?;
    pool.close().await;
    Ok(())
}

/// Logs go to standard error. `LOG_LEVEL` sets the level for this crate; other crates log
/// warnings and worse only.
fn init_logging(level: Option<&str>) -> anyhow::Result<()> {
    let level = level.filter(|l| !l.is_empty()).unwrap_or("info");
    if !matches!(level, "error" | "warn" | "info" | "debug" | "trace") {
        bail!("LOG_LEVEL is {level:?}; set it to error, warn, info, debug or trace");
    }
    let filter = tracing_subscriber::EnvFilter::new(format!("warn,myller={level}"));
    // Colour only for a person at a terminal: a log file or `docker logs` gets plain lines.
    let colour = std::io::IsTerminal::is_terminal(&std::io::stderr());
    // A second call, as in tests, keeps the first subscriber; that is fine.
    let _ = tracing_subscriber::fmt()
        .with_writer(std::io::stderr)
        .with_ansi(colour)
        .with_env_filter(filter)
        .try_init();
    Ok(())
}

#[cfg(unix)]
async fn stop_signal() -> anyhow::Result<()> {
    use tokio::signal::unix::{SignalKind, signal};
    let mut term = signal(SignalKind::terminate()).context("could not watch for SIGTERM")?;
    tokio::select! {
        got = tokio::signal::ctrl_c() => got.context("could not watch for SIGINT")?,
        _ = term.recv() => {}
    }
    Ok(())
}

#[cfg(not(unix))]
async fn stop_signal() -> anyhow::Result<()> {
    tokio::signal::ctrl_c()
        .await
        .context("could not watch for Ctrl-C")
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::collections::HashMap;

    fn config(vars: &[(&str, &str)]) -> anyhow::Result<Config> {
        let map: HashMap<String, String> = vars
            .iter()
            .map(|(k, v)| ((*k).to_owned(), (*v).to_owned()))
            .collect();
        Config::from_lookup(|name| map.get(name).cloned())
    }

    #[test]
    fn defaults() {
        let c = config(&[("DATABASE_URL", "postgres://localhost/k")]).unwrap();
        assert_eq!(c.bind, "0.0.0.0:8787".parse().unwrap());
        assert_eq!(c.public_url, "http://localhost:8787");
        assert_eq!(c.admin_token, None);
        assert_eq!(c.pool_size, None);
        assert!(!c.webhooks_local);
    }

    #[test]
    fn webhooks_local() {
        let on = |v: &str| config(&[("DATABASE_URL", "x"), ("MYLLER_WEBHOOKS_LOCAL", v)]);
        assert!(on("1").unwrap().webhooks_local);
        assert!(on("true").unwrap().webhooks_local);
        assert!(!on("").unwrap().webhooks_local);
        assert!(!on("0").unwrap().webhooks_local);
        assert!(on("yes please").is_err());
    }

    #[test]
    fn pool_size() {
        let c = config(&[("DATABASE_URL", "x"), ("MYLLER_DB_POOL", "4")]).unwrap();
        assert_eq!(c.pool_size, Some(4));
        assert!(config(&[("DATABASE_URL", "x"), ("MYLLER_DB_POOL", "0")]).is_err());
        assert!(config(&[("DATABASE_URL", "x"), ("MYLLER_DB_POOL", "many")]).is_err());
    }

    #[test]
    fn database_url_is_required() {
        assert!(config(&[]).is_err());
        assert!(config(&[("DATABASE_URL", "")]).is_err());
    }

    #[test]
    fn port_bind_and_public_url() {
        let c = config(&[
            ("DATABASE_URL", "postgres://x/y"),
            ("PORT", "9000"),
            ("MYLLER_BIND", "127.0.0.1"),
            ("MYLLER_PUBLIC_URL", "https://myller.example/"),
        ])
        .unwrap();
        assert_eq!(c.bind, "127.0.0.1:9000".parse().unwrap());
        assert_eq!(c.public_url, "https://myller.example");
        assert!(config(&[("DATABASE_URL", "x"), ("PORT", "huge")]).is_err());
        assert!(config(&[("DATABASE_URL", "x"), ("MYLLER_BIND", "here")]).is_err());
    }

    #[test]
    fn admin_token_must_be_long_enough() {
        let short = "a".repeat(31);
        let long = "a".repeat(32);
        assert!(config(&[("DATABASE_URL", "x"), ("MYLLER_ADMIN_TOKEN", &short)]).is_err());
        let c = config(&[("DATABASE_URL", "x"), ("MYLLER_ADMIN_TOKEN", &long)]).unwrap();
        assert_eq!(c.admin_token.as_deref(), Some(long.as_str()));
        let c = config(&[("DATABASE_URL", "x"), ("MYLLER_ADMIN_TOKEN", "")]).unwrap();
        assert_eq!(c.admin_token, None);
    }

    #[test]
    fn debug_hides_secrets() {
        let c = Config {
            database_url: "postgres://myller:topsecret@db:5432/myller".to_owned(),
            bind: "127.0.0.1:0".parse().unwrap(),
            admin_token: Some("x".repeat(40)),
            public_url: "http://localhost".to_owned(),
            pool_size: None,
            webhooks_local: false,
        };
        let shown = format!("{c:?}");
        assert!(!shown.contains("topsecret"));
        assert!(!shown.contains(&"x".repeat(40)));
        assert!(shown.contains("postgres://myller:***@db:5432/myller"));
    }

    #[test]
    fn hide_password_leaves_urls_without_one() {
        assert_eq!(hide_password("postgres://db/k"), "postgres://db/k");
        assert_eq!(hide_password("postgres://u@db/k"), "postgres://u@db/k");
        assert_eq!(hide_password("not a url"), "not a url");
    }

    #[test]
    fn log_levels() {
        assert!(init_logging(Some("loud")).is_err());
    }
}
