//! What every request shares: the pool, the settings, the wake-up signal and the limits.

use std::net::IpAddr;
use std::ops::Deref;
use std::sync::{Arc, OnceLock};

use sqlx::PgPool;
use tokio::sync::watch;

use crate::crypto::SecretCipher;

use super::diagnostics::{ClientSeen, default_seen};
use super::gate::{GateClassifier, StubClassifier};
use super::google_oauth::SharedGoogleOAuth;
use super::limits::{
    AGENT_MANAGEMENT_PER_MINUTE, AGENT_POSTS_PER_MINUTE, AgentChange, AuditSampler,
    CHANNEL_CREATES_PER_MINUTE, DEFAULT_AUTH_FAIL_PER_MINUTE, DENIAL_AUDIT_EVERY,
    HOOK_CREATES_PER_MINUTE, HOOK_POSTS_PER_MINUTE, LEASE_TAKES_PER_MINUTE,
    MAX_SSE_STREAMS_PER_AGENT, Metrics, RateLimiter, SEEN_EVERY, StreamTracker, Throttle,
};
use super::oauth::SharedOAuth;
use super::outgoing;

/// Signal published on every Postgres `LISTEN` notification (or reconnect).
#[derive(Debug, Clone, Copy, Default, PartialEq, Eq)]
pub struct WakeSignal {
    pub seq: u64,
    /// The newest message id from `NOTIFY`, or `i64::MAX` when a reconnect requires every waiter
    /// to re-check Postgres.
    pub latest_id: i64,
}

/// Cheap to clone; every handler and operation takes it.
#[derive(Clone)]
pub struct AppState(Arc<Inner>);

pub struct Inner {
    pub db: PgPool,
    /// `None` switches the admin API off.
    pub admin_token: Option<String>,
    /// Hook addresses start with this; no trailing slash.
    pub public_url: String,
    /// Webhooks may use `http` and reach this machine and private networks
    /// (`MYLLRA_WEBHOOKS_LOCAL`).
    pub webhooks_local: bool,
    /// Optional at-rest AEAD cipher (`MYLLRA_ENCRYPTION_KEY`) for webhook signing secrets.
    pub cipher: Option<SecretCipher>,
    /// Whether `X-Forwarded-For` is trusted for client IP rate limiting (`MYLLRA_TRUST_PROXY`).
    pub trust_proxy: bool,
    /// Additional allowed browser `Origin` headers for `/mcp` (`MYLLRA_ALLOWED_ORIGINS`).
    pub allowed_origins: Vec<String>,
    /// Optional OAuth 2.1 validator (`MYLLRA_OAUTH_ISSUER`).
    pub oauth: Option<SharedOAuth>,
    /// Optional Google Workspace OAuth 2.1 broker (`MYLLRA_GOOGLE_CLIENT_ID`).
    pub google_oauth: Option<SharedGoogleOAuth>,
    /// Bumped each time a message lands anywhere. A waiter subscribes before it looks, so a
    /// message that lands between the look and the sleep still wakes it.
    pub wake: watch::Sender<WakeSignal>,
    /// Turns true once, when the server begins to stop.
    pub shutdown: watch::Sender<bool>,
    pub agent_posts: RateLimiter<i64>,
    pub hook_posts: RateLimiter<i64>,
    pub channel_creates: RateLimiter<i64>,
    pub hook_creates: RateLimiter<i64>,
    pub lease_takes: RateLimiter<i64>,
    /// Keyed by the person's id, so every agent of that person shares one budget.
    pub agent_management: RateLimiter<i64>,
    pub auth_failures: RateLimiter<IpAddr>,
    /// Refused agent-management changes the audit log hears of: for a 403, one entry a minute per
    /// person and change. Every agent has one person, so that caps each agent too, and many
    /// agents of one person cannot flood the log either.
    pub forbidden_audit: AuditSampler<(i64, AgentChange)>,
    /// For a 429, one entry a minute per person, whatever the change, since the budget is theirs.
    pub rate_limited_audit: AuditSampler<i64>,
    pub streams: StreamTracker,
    pub metrics: Metrics,
    pub agent_seen: Throttle,
    pub key_seen: Throttle,
    /// What each session last said about its client, so a write waits a minute.
    pub client_seen: ClientSeen,
    /// Gate Layer 2 classifier (defaults to [`StubClassifier`]; no LLM calls in the server).
    pub gate_classifier: Arc<dyn GateClassifier>,
    /// The client that posts notes to people's notify addresses, made on first use.
    notify_client: OnceLock<Option<reqwest::Client>>,
}

impl AppState {
    pub fn new(
        db: PgPool,
        admin_token: Option<String>,
        public_url: String,
        webhooks_local: bool,
        wake: watch::Sender<WakeSignal>,
        shutdown: watch::Sender<bool>,
    ) -> Self {
        Self::with_options(
            db,
            admin_token,
            public_url,
            webhooks_local,
            None,
            false,
            Vec::new(),
            DEFAULT_AUTH_FAIL_PER_MINUTE,
            None,
            None,
            wake,
            shutdown,
        )
    }

    #[allow(clippy::too_many_arguments)]
    pub fn with_options(
        db: PgPool,
        admin_token: Option<String>,
        public_url: String,
        webhooks_local: bool,
        cipher: Option<SecretCipher>,
        trust_proxy: bool,
        allowed_origins: Vec<String>,
        auth_fail_limit: usize,
        oauth: Option<SharedOAuth>,
        google_oauth: Option<SharedGoogleOAuth>,
        wake: watch::Sender<WakeSignal>,
        shutdown: watch::Sender<bool>,
    ) -> Self {
        Self(Arc::new(Inner {
            db,
            admin_token,
            public_url,
            webhooks_local,
            cipher,
            trust_proxy,
            allowed_origins,
            oauth,
            google_oauth,
            wake,
            shutdown,
            agent_posts: RateLimiter::per_minute(AGENT_POSTS_PER_MINUTE),
            hook_posts: RateLimiter::per_minute(HOOK_POSTS_PER_MINUTE),
            channel_creates: RateLimiter::per_minute(CHANNEL_CREATES_PER_MINUTE),
            hook_creates: RateLimiter::per_minute(HOOK_CREATES_PER_MINUTE),
            lease_takes: RateLimiter::per_minute(LEASE_TAKES_PER_MINUTE),
            agent_management: RateLimiter::per_minute(AGENT_MANAGEMENT_PER_MINUTE),
            auth_failures: RateLimiter::per_minute(auth_fail_limit),
            forbidden_audit: AuditSampler::new(DENIAL_AUDIT_EVERY),
            rate_limited_audit: AuditSampler::new(DENIAL_AUDIT_EVERY),
            streams: StreamTracker::new(MAX_SSE_STREAMS_PER_AGENT),
            metrics: Metrics::default(),
            agent_seen: Throttle::new(SEEN_EVERY),
            key_seen: Throttle::new(SEEN_EVERY),
            client_seen: default_seen(),
            gate_classifier: Arc::new(StubClassifier),
            notify_client: OnceLock::new(),
        }))
    }

    /// The client for notes to people's notify addresses (`ops::person_asks`), made once and
    /// shared, with the rules of `outgoing::client`. `None` when it could not be made.
    pub fn notify_client(&self) -> Option<reqwest::Client> {
        self.0
            .notify_client
            .get_or_init(|| match outgoing::client(self.webhooks_local) {
                Ok(client) => Some(client),
                Err(err) => {
                    tracing::warn!(error = %err, "could not make the notify client");
                    None
                }
            })
            .clone()
    }
}

impl Deref for AppState {
    type Target = Inner;

    fn deref(&self) -> &Inner {
        &self.0
    }
}

/// Resolves once `shutdown` turns true, or its sender is gone, which means the same. Gives back
/// nothing, so no borrow of the channel lives on across an `.await` in a `select!`.
pub async fn stopped(shutdown: &mut watch::Receiver<bool>) {
    let _ = shutdown.wait_for(|stop| *stop).await;
}
