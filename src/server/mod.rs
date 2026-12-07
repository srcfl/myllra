//! `myllra serve`: REST, MCP and incoming hooks over one Postgres database.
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

pub mod actor;
pub mod auth;
pub mod diagnostics;
pub mod error;
pub mod gate;
pub mod google_oauth;
pub mod http;
pub mod incoming;
pub mod landing;
pub mod limits;
pub mod mcp;
pub mod mentions;
pub mod notify;
pub mod oauth;
pub mod ops;
pub mod outgoing;
pub mod rules;
pub mod secrets;
pub mod state;
pub mod tokens;

use std::net::{IpAddr, SocketAddr};
use std::time::Duration;

use anyhow::{Context, bail};
use axum::extract::connect_info::Connected;
use axum::serve::{IncomingStream, Listener};
use sqlx::PgPool;
use sqlx::migrate::Migrator;
use sqlx::postgres::PgPoolOptions;
use tokio::net::{TcpListener, TcpStream};
use tokio::sync::watch;
use tokio::task::JoinHandle;
use tokio_rustls::TlsAcceptor;
use tokio_rustls::server::TlsStream;

pub use auth::Caller;
pub use error::{ApiError, ApiResult};
pub use state::{AppState, WakeSignal};

use crate::crypto::{self, MIN_ENCRYPTION_KEY_CHARS, SecretCipher};
use limits::DEFAULT_AUTH_FAIL_PER_MINUTE;

/// The migrations, built into the binary.
pub static MIGRATOR: Migrator = sqlx::migrate!("./migrations");

/// The fewest characters the admin token may have.
pub const MIN_ADMIN_TOKEN_CHARS: usize = 32;
const DEFAULT_PORT: u16 = 8787;
/// Connections for requests, unless `MYLLRA_DB_POOL` says otherwise. A held `wait` takes none;
/// the `LISTEN` has one more of its own, outside this pool.
pub const DEFAULT_POOL_SIZE: u32 = 10;
const POOL_ACQUIRE_TIMEOUT: Duration = Duration::from_secs(10);
/// How long shutdown lets requests in flight finish, then how long it gives the pool to close.
/// Together they stay inside the 10 seconds SPEC.md allows.
const DRAIN_TIMEOUT: Duration = Duration::from_secs(8);
const CLOSE_TIMEOUT: Duration = Duration::from_secs(1);

pub const DEFAULT_OAUTH_MAX_TOKEN_AGE_SECS: u64 = 3600;

/// What the server needs to run. `from_env` reads it from the environment (SPEC.md, "Config").
///
/// `Debug` is written by hand: it hides the admin token, encryption key, OAuth secret, and the
/// database password.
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
    /// Master key for AES-256-GCM at-rest encryption of webhook signing secrets (`MYLLRA_ENCRYPTION_KEY`).
    pub encryption_key: Option<String>,
    /// Optional PEM certificate path for direct PQC-TLS (`MYLLRA_TLS_CERT`).
    pub tls_cert: Option<String>,
    /// Optional PEM private key path for direct PQC-TLS (`MYLLRA_TLS_KEY`).
    pub tls_key: Option<String>,
    /// Require TLS 1.3 only when direct TLS is enabled (`MYLLRA_TLS_13_ONLY`).
    pub tls_13_only: bool,
    /// Honor `X-Forwarded-For` for IP auth-failure rate limiting (`MYLLRA_TRUST_PROXY`).
    pub trust_proxy: bool,
    /// Additional allowed browser `Origin` headers for `/mcp` (`MYLLRA_ALLOWED_ORIGINS`).
    pub allowed_origins: Vec<String>,
    /// Maximum failed auth attempts per IP per minute (`MYLLRA_AUTH_FAIL_LIMIT`).
    pub auth_fail_limit: usize,
    /// OAuth 2.1 issuer URL (`MYLLRA_OAUTH_ISSUER`). Enables OAuth when set.
    pub oauth_issuer: Option<String>,
    /// Explicit JWKS URL (`MYLLRA_OAUTH_JWKS_URL`), else discovered from issuer.
    pub oauth_jwks_url: Option<String>,
    /// Optional RFC 7662 opaque token introspection endpoint (`MYLLRA_OAUTH_INTROSPECTION_URL`).
    pub oauth_introspection_url: Option<String>,
    /// Optional introspection client ID (`MYLLRA_OAUTH_CLIENT_ID`).
    pub oauth_client_id: Option<String>,
    /// Optional introspection client secret (`MYLLRA_OAUTH_CLIENT_SECRET`).
    pub oauth_client_secret: Option<String>,
    /// Expected OAuth `aud` / RFC 8707 `resource` (`MYLLRA_OAUTH_AUDIENCE`).
    pub oauth_audience: Option<String>,
    /// Maximum `exp - iat` lifetime for OAuth JWTs (`MYLLRA_OAUTH_MAX_TOKEN_AGE_SECS`).
    pub oauth_max_token_age_secs: u64,
    /// Comma-separated lowercase domain allowlist for OAuth JWTs (`MYLLRA_OAUTH_ALLOWED_DOMAINS`).
    pub oauth_allowed_domains: Vec<String>,
    /// Google Workspace OAuth 2.1 broker client ID (`MYLLRA_GOOGLE_CLIENT_ID`).
    pub google_client_id: Option<String>,
    /// Google Workspace OAuth 2.1 broker client secret (`MYLLRA_GOOGLE_CLIENT_SECRET`).
    pub google_client_secret: Option<String>,
    /// Comma-separated lowercase domain allowlist (`MYLLRA_GOOGLE_ALLOWED_DOMAINS`).
    pub google_allowed_domains: Vec<String>,
    /// Auto-provision persons and `<handle>-mcp` agents on first Google login (`MYLLRA_GOOGLE_AUTO_PROVISION`, default `true`).
    pub google_auto_provision: bool,
    /// Google OIDC issuer URL override (`MYLLRA_GOOGLE_ISSUER_URL`).
    pub google_issuer_url: String,
    /// Google OAuth authorization endpoint override (`MYLLRA_GOOGLE_AUTH_URL`).
    pub google_auth_url: String,
    /// Google OAuth token endpoint override (`MYLLRA_GOOGLE_TOKEN_URL`).
    pub google_token_url: String,
    /// Google OAuth JWKS endpoint override (`MYLLRA_GOOGLE_JWKS_URL`).
    pub google_jwks_url: String,
}

impl Default for Config {
    fn default() -> Self {
        Self {
            database_url: String::new(),
            bind: SocketAddr::from(([0, 0, 0, 0], DEFAULT_PORT)),
            admin_token: None,
            public_url: format!("http://localhost:{DEFAULT_PORT}"),
            pool_size: None,
            webhooks_local: false,
            encryption_key: None,
            tls_cert: None,
            tls_key: None,
            tls_13_only: false,
            trust_proxy: false,
            allowed_origins: Vec::new(),
            auth_fail_limit: DEFAULT_AUTH_FAIL_PER_MINUTE,
            oauth_issuer: None,
            oauth_jwks_url: None,
            oauth_introspection_url: None,
            oauth_client_id: None,
            oauth_client_secret: None,
            oauth_audience: None,
            oauth_max_token_age_secs: DEFAULT_OAUTH_MAX_TOKEN_AGE_SECS,
            oauth_allowed_domains: Vec::new(),
            google_client_id: None,
            google_client_secret: None,
            google_allowed_domains: Vec::new(),
            google_auto_provision: true,
            google_issuer_url: google_oauth::DEFAULT_GOOGLE_ISSUER_URL.to_owned(),
            google_auth_url: google_oauth::DEFAULT_GOOGLE_AUTH_URL.to_owned(),
            google_token_url: google_oauth::DEFAULT_GOOGLE_TOKEN_URL.to_owned(),
            google_jwks_url: google_oauth::DEFAULT_GOOGLE_JWKS_URL.to_owned(),
        }
    }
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
            .field(
                "encryption_key",
                &self.encryption_key.as_ref().map(|_| "[hidden]"),
            )
            .field("tls_cert", &self.tls_cert)
            .field("tls_13_only", &self.tls_13_only)
            .field("trust_proxy", &self.trust_proxy)
            .field("allowed_origins", &self.allowed_origins)
            .field("auth_fail_limit", &self.auth_fail_limit)
            .field("oauth_issuer", &self.oauth_issuer)
            .field("oauth_audience", &self.oauth_audience)
            .field("oauth_allowed_domains", &self.oauth_allowed_domains)
            .field("google_client_id", &self.google_client_id)
            .field(
                "google_client_secret",
                &self.google_client_secret.as_ref().map(|_| "[hidden]"),
            )
            .field("google_allowed_domains", &self.google_allowed_domains)
            .field("google_auto_provision", &self.google_auto_provision)
            .field("google_issuer_url", &self.google_issuer_url)
            .finish()
    }
}

fn bool_var_default(
    get: &impl Fn(&str) -> Option<String>,
    name: &str,
    default: bool,
) -> anyhow::Result<bool> {
    match get(name).as_deref() {
        None | Some("") => Ok(default),
        Some("0" | "false") => Ok(false),
        Some("1" | "true") => Ok(true),
        Some(other) => bail!("{name} is {other:?}; set it to 1 or leave it out"),
    }
}

fn bool_var(get: &impl Fn(&str) -> Option<String>, name: &str) -> anyhow::Result<bool> {
    bool_var_default(get, name, false)
}

fn parse_domains(raw: Option<String>) -> Vec<String> {
    raw.map(|raw| {
        raw.split(',')
            .map(|s| s.trim().to_ascii_lowercase())
            .filter(|s| !s.is_empty())
            .collect()
    })
    .unwrap_or_default()
}

impl Config {
    pub fn from_env() -> anyhow::Result<Self> {
        Self::from_lookup(|name| std::env::var(name).ok())
    }

    /// `from_env` with the environment passed in, so it can be tested.
    pub fn from_lookup(get: impl Fn(&str) -> Option<String>) -> anyhow::Result<Self> {
        // Every MYLLRA_ setting is still read under its name from before the rename (MYLLER_).
        let get = |name: &str| crate::api::env_with_legacy(&get, name);
        let non_empty = |name: &str| get(name).filter(|v| !v.is_empty());
        let database_url = non_empty("DATABASE_URL")
            .context("DATABASE_URL is not set; point it at the Postgres database")?;
        let port = match non_empty("PORT") {
            None => DEFAULT_PORT,
            Some(port) => port
                .parse()
                .with_context(|| format!("PORT is {port:?}; set it to a number from 0 to 65535"))?,
        };
        let ip: IpAddr = match non_empty("MYLLRA_BIND") {
            None => IpAddr::from([0, 0, 0, 0]),
            Some(bind) => bind
                .parse()
                .with_context(|| format!("MYLLRA_BIND is {bind:?}; set it to an IP address"))?,
        };
        let public_url = non_empty("MYLLRA_PUBLIC_URL")
            .unwrap_or_else(|| format!("http://localhost:{port}"))
            .trim_end_matches('/')
            .to_owned();
        // Set but empty counts as not set, so a blank line in an env file switches it off.
        let admin_token = non_empty("MYLLRA_ADMIN_TOKEN");
        let pool_size = match non_empty("MYLLRA_DB_POOL") {
            None => None,
            Some(size) => Some(size.parse().with_context(|| {
                format!("MYLLRA_DB_POOL is {size:?}; set it to a whole number of connections")
            })?),
        };
        let webhooks_local = bool_var(&get, "MYLLRA_WEBHOOKS_LOCAL")?;
        let encryption_key = non_empty("MYLLRA_ENCRYPTION_KEY");
        let tls_cert = non_empty("MYLLRA_TLS_CERT");
        let tls_key = non_empty("MYLLRA_TLS_KEY");
        let tls_13_only = bool_var(&get, "MYLLRA_TLS_13_ONLY")?;
        let trust_proxy = bool_var(&get, "MYLLRA_TRUST_PROXY")?;
        let allowed_origins = non_empty("MYLLRA_ALLOWED_ORIGINS")
            .map(|raw| {
                raw.split(',')
                    .map(|s| s.trim().trim_end_matches('/').to_owned())
                    .filter(|s| !s.is_empty())
                    .collect()
            })
            .unwrap_or_default();
        let auth_fail_limit = match non_empty("MYLLRA_AUTH_FAIL_LIMIT") {
            None => DEFAULT_AUTH_FAIL_PER_MINUTE,
            Some(v) => v.parse().with_context(|| {
                format!("MYLLRA_AUTH_FAIL_LIMIT is {v:?}; set it to a whole number")
            })?,
        };
        let oauth_issuer =
            non_empty("MYLLRA_OAUTH_ISSUER").map(|s| s.trim_end_matches('/').to_owned());
        let oauth_jwks_url = non_empty("MYLLRA_OAUTH_JWKS_URL");
        let oauth_introspection_url = non_empty("MYLLRA_OAUTH_INTROSPECTION_URL");
        let oauth_client_id = non_empty("MYLLRA_OAUTH_CLIENT_ID");
        let oauth_client_secret = non_empty("MYLLRA_OAUTH_CLIENT_SECRET");
        let oauth_audience = non_empty("MYLLRA_OAUTH_AUDIENCE");
        let oauth_max_token_age_secs = match non_empty("MYLLRA_OAUTH_MAX_TOKEN_AGE_SECS") {
            None => DEFAULT_OAUTH_MAX_TOKEN_AGE_SECS,
            Some(v) => v.parse().with_context(|| {
                format!("MYLLRA_OAUTH_MAX_TOKEN_AGE_SECS is {v:?}; set it to a whole number")
            })?,
        };
        let oauth_allowed_domains = parse_domains(non_empty("MYLLRA_OAUTH_ALLOWED_DOMAINS"));
        let google_client_id = non_empty("MYLLRA_GOOGLE_CLIENT_ID");
        let google_client_secret = non_empty("MYLLRA_GOOGLE_CLIENT_SECRET");
        let google_allowed_domains = parse_domains(non_empty("MYLLRA_GOOGLE_ALLOWED_DOMAINS"));
        let google_auto_provision = bool_var_default(&get, "MYLLRA_GOOGLE_AUTO_PROVISION", true)?;
        let google_issuer_url = non_empty("MYLLRA_GOOGLE_ISSUER_URL")
            .unwrap_or_else(|| google_oauth::DEFAULT_GOOGLE_ISSUER_URL.to_owned())
            .trim_end_matches('/')
            .to_owned();
        let google_auth_url = non_empty("MYLLRA_GOOGLE_AUTH_URL")
            .unwrap_or_else(|| google_oauth::DEFAULT_GOOGLE_AUTH_URL.to_owned());
        let google_token_url = non_empty("MYLLRA_GOOGLE_TOKEN_URL")
            .unwrap_or_else(|| google_oauth::DEFAULT_GOOGLE_TOKEN_URL.to_owned());
        let google_jwks_url = non_empty("MYLLRA_GOOGLE_JWKS_URL")
            .unwrap_or_else(|| google_oauth::DEFAULT_GOOGLE_JWKS_URL.to_owned());
        let config = Self {
            database_url,
            bind: SocketAddr::new(ip, port),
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
        };
        config.check()?;
        Ok(config)
    }

    /// The rules a config must meet before the server starts.
    pub fn check(&self) -> anyhow::Result<()> {
        if self.pool_size == Some(0) {
            bail!("MYLLRA_DB_POOL is 0; the server needs at least 1 database connection");
        }
        if self.auth_fail_limit == 0 {
            bail!("MYLLRA_AUTH_FAIL_LIMIT is 0; set it to at least 1");
        }
        if let Some(token) = &self.admin_token
            && token.chars().count() < MIN_ADMIN_TOKEN_CHARS
        {
            bail!(
                "MYLLRA_ADMIN_TOKEN has fewer than {MIN_ADMIN_TOKEN_CHARS} characters; \
                 use a longer one, such as from `openssl rand -base64 32`"
            );
        }
        if let Some(key) = &self.encryption_key
            && key.chars().count() < MIN_ENCRYPTION_KEY_CHARS
        {
            bail!(
                "MYLLRA_ENCRYPTION_KEY has fewer than {MIN_ENCRYPTION_KEY_CHARS} characters; \
                 use a longer one, such as from `openssl rand -base64 32`"
            );
        }
        if self.tls_cert.is_some() != self.tls_key.is_some() {
            bail!("set both MYLLRA_TLS_CERT and MYLLRA_TLS_KEY, or leave both out");
        }
        if self.google_client_secret.is_some() && self.google_client_id.is_none() {
            bail!("set MYLLRA_GOOGLE_CLIENT_ID alongside MYLLRA_GOOGLE_CLIENT_SECRET");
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
    crypto::init_pqc_tls();
    config.check()?;
    let cipher = config
        .encryption_key
        .as_deref()
        .map(SecretCipher::from_secret)
        .transpose()?;
    let tls = match (&config.tls_cert, &config.tls_key) {
        (Some(cert), Some(key)) => Some(crypto::load_tls_acceptor(cert, key, config.tls_13_only)?),
        _ => None,
    };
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
    let socket = TcpListener::bind(config.bind)
        .await
        .with_context(|| format!("could not listen on {}", config.bind))?;
    let addr = socket.local_addr()?;

    let oauth = match &config.oauth_issuer {
        Some(issuer) => {
            let audience = config
                .oauth_audience
                .clone()
                .unwrap_or_else(|| format!("{}/mcp", config.public_url));
            let validator = oauth::OAuthValidator::new(oauth::OAuthConfig {
                issuer: issuer.clone(),
                jwks_url: config.oauth_jwks_url,
                introspection_url: config.oauth_introspection_url,
                client_id: config.oauth_client_id,
                client_secret: config.oauth_client_secret,
                audience,
                max_token_age_secs: config.oauth_max_token_age_secs,
                public_url: config.public_url.clone(),
                allowed_domains: config.oauth_allowed_domains,
            })?;
            Some(std::sync::Arc::new(validator))
        }
        None => None,
    };

    let google_oauth = match config.google_client_id {
        Some(client_id) => {
            let broker = google_oauth::GoogleOAuthBroker::new(google_oauth::GoogleOAuthConfig {
                client_id,
                client_secret: config.google_client_secret,
                allowed_domains: config.google_allowed_domains,
                auto_provision: config.google_auto_provision,
                issuer_url: config.google_issuer_url,
                auth_url: config.google_auth_url,
                token_url: config.google_token_url,
                jwks_url: config.google_jwks_url,
                public_url: config.public_url.clone(),
            })?;
            Some(std::sync::Arc::new(broker))
        }
        None => None,
    };

    let (shutdown, _) = watch::channel(false);
    let (wake, _) = watch::channel(WakeSignal::default());
    let notify = notify::spawn(listener, wake.clone(), shutdown.subscribe());
    let state = AppState::with_options(
        pool.clone(),
        config.admin_token,
        config.public_url,
        config.webhooks_local,
        cipher,
        config.trust_proxy,
        config.allowed_origins,
        config.auth_fail_limit,
        oauth,
        google_oauth,
        wake,
        shutdown.clone(),
    );
    let outgoing = outgoing::spawn(state.clone(), config.webhooks_local);
    let app = http::router(state);
    let mut stop = shutdown.subscribe();
    let server = tokio::spawn(async move {
        let res = match tls {
            Some(acceptor) => {
                axum::serve(
                    TlsListener {
                        tcp: socket,
                        acceptor,
                    },
                    app.into_make_service_with_connect_info::<PeerAddr>(),
                )
                .with_graceful_shutdown(async move { state::stopped(&mut stop).await })
                .await
            }
            None => {
                axum::serve(
                    socket,
                    app.into_make_service_with_connect_info::<PeerAddr>(),
                )
                .with_graceful_shutdown(async move { state::stopped(&mut stop).await })
                .await
            }
        };
        if let Err(err) = res {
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

#[derive(Debug, Clone, Copy)]
pub struct PeerAddr(pub SocketAddr);

impl Connected<IncomingStream<'_, TcpListener>> for PeerAddr {
    fn connect_info(target: IncomingStream<'_, TcpListener>) -> Self {
        Self(*target.remote_addr())
    }
}

impl Connected<IncomingStream<'_, TlsListener>> for PeerAddr {
    fn connect_info(target: IncomingStream<'_, TlsListener>) -> Self {
        Self(*target.remote_addr())
    }
}

struct TlsListener {
    tcp: TcpListener,
    acceptor: TlsAcceptor,
}

impl Listener for TlsListener {
    type Io = TlsStream<TcpStream>;
    type Addr = SocketAddr;

    async fn accept(&mut self) -> (Self::Io, Self::Addr) {
        loop {
            match self.tcp.accept().await {
                Ok((stream, addr)) => {
                    match tokio::time::timeout(Duration::from_secs(5), self.acceptor.accept(stream))
                        .await
                    {
                        Ok(Ok(tls)) => return (tls, addr),
                        Ok(Err(err)) => {
                            tracing::debug!(error = %err, "TLS handshake failed");
                        }
                        Err(_) => {
                            tracing::debug!("TLS handshake timed out");
                        }
                    }
                }
                Err(err) => {
                    tracing::warn!(error = %err, "accept failed");
                    tokio::time::sleep(Duration::from_millis(50)).await;
                }
            }
        }
    }

    fn local_addr(&self) -> std::io::Result<Self::Addr> {
        self.tcp.local_addr()
    }
}

/// `myllra serve`: `start` with the config from the environment, then run until SIGINT or SIGTERM.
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

/// `myllra migrate`: run the migrations against `DATABASE_URL` and exit.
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
    let filter = tracing_subscriber::EnvFilter::new(format!("warn,myllra={level}"));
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
        let on = |v: &str| config(&[("DATABASE_URL", "x"), ("MYLLRA_WEBHOOKS_LOCAL", v)]);
        assert!(on("1").unwrap().webhooks_local);
        assert!(on("true").unwrap().webhooks_local);
        assert!(!on("").unwrap().webhooks_local);
        assert!(!on("0").unwrap().webhooks_local);
        assert!(on("yes please").is_err());
    }

    #[test]
    fn pool_size() {
        let c = config(&[("DATABASE_URL", "x"), ("MYLLRA_DB_POOL", "4")]).unwrap();
        assert_eq!(c.pool_size, Some(4));
        assert!(config(&[("DATABASE_URL", "x"), ("MYLLRA_DB_POOL", "0")]).is_err());
        assert!(config(&[("DATABASE_URL", "x"), ("MYLLRA_DB_POOL", "many")]).is_err());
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
            ("MYLLRA_BIND", "127.0.0.1"),
            ("MYLLRA_PUBLIC_URL", "https://myllra.example/"),
        ])
        .unwrap();
        assert_eq!(c.bind, "127.0.0.1:9000".parse().unwrap());
        assert_eq!(c.public_url, "https://myllra.example");
        assert!(config(&[("DATABASE_URL", "x"), ("PORT", "huge")]).is_err());
        assert!(config(&[("DATABASE_URL", "x"), ("MYLLRA_BIND", "here")]).is_err());
    }

    #[test]
    fn admin_token_must_be_long_enough() {
        let short = "a".repeat(31);
        let long = "a".repeat(32);
        assert!(config(&[("DATABASE_URL", "x"), ("MYLLRA_ADMIN_TOKEN", &short)]).is_err());
        let c = config(&[("DATABASE_URL", "x"), ("MYLLRA_ADMIN_TOKEN", &long)]).unwrap();
        assert_eq!(c.admin_token.as_deref(), Some(long.as_str()));
        let c = config(&[("DATABASE_URL", "x"), ("MYLLRA_ADMIN_TOKEN", "")]).unwrap();
        assert_eq!(c.admin_token, None);
    }

    #[test]
    fn debug_hides_secrets() {
        let c = Config {
            database_url: "postgres://myllra:topsecret@db:5432/myllra".to_owned(),
            bind: "127.0.0.1:0".parse().unwrap(),
            admin_token: Some("x".repeat(40)),
            public_url: "http://localhost".to_owned(),
            encryption_key: Some("k".repeat(40)),
            ..Config::default()
        };
        let shown = format!("{c:?}");
        assert!(!shown.contains("topsecret"));
        assert!(!shown.contains(&"x".repeat(40)));
        assert!(!shown.contains(&"k".repeat(40)));
        assert!(shown.contains("postgres://myllra:***@db:5432/myllra"));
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

    #[test]
    fn google_oauth_env_parsing_and_secret_hiding() {
        let c = config(&[
            ("DATABASE_URL", "postgres://x/y"),
            ("MYLLRA_GOOGLE_CLIENT_ID", "gid-123"),
            ("MYLLRA_GOOGLE_CLIENT_SECRET", "super-secret-value"),
            (
                "MYLLRA_GOOGLE_ALLOWED_DOMAINS",
                "Sourceful.Energy, example.com ",
            ),
            ("MYLLRA_OAUTH_ALLOWED_DOMAINS", "Sourceful.Energy"),
        ])
        .unwrap();
        assert_eq!(c.google_client_id.as_deref(), Some("gid-123"));
        assert_eq!(
            c.google_allowed_domains,
            vec!["sourceful.energy", "example.com"]
        );
        assert_eq!(c.oauth_allowed_domains, vec!["sourceful.energy"]);
        assert!(c.google_auto_provision);
        assert_eq!(c.google_issuer_url, google_oauth::DEFAULT_GOOGLE_ISSUER_URL);
        let shown = format!("{c:?}");
        assert!(!shown.contains("super-secret-value"));

        let off = config(&[
            ("DATABASE_URL", "postgres://x/y"),
            ("MYLLRA_GOOGLE_AUTO_PROVISION", "false"),
        ])
        .unwrap();
        assert!(!off.google_auto_provision);
        assert!(
            config(&[
                ("DATABASE_URL", "postgres://x/y"),
                ("MYLLRA_GOOGLE_CLIENT_SECRET", "only-secret"),
            ])
            .is_err()
        );
    }
}
