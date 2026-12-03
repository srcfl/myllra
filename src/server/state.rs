//! What every request shares: the pool, the settings, the wake-up signal and the limits.

use std::ops::Deref;
use std::sync::Arc;

use sqlx::PgPool;
use tokio::sync::watch;

use super::limits::{
    AGENT_POSTS_PER_MINUTE, HOOK_POSTS_PER_MINUTE, RateLimiter, SEEN_EVERY, Throttle,
};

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
    /// (`MYLLER_WEBHOOKS_LOCAL`).
    pub webhooks_local: bool,
    /// Bumped each time a message lands anywhere. A waiter subscribes before it looks, so a
    /// message that lands between the look and the sleep still wakes it.
    pub wake: watch::Sender<u64>,
    /// Turns true once, when the server begins to stop.
    pub shutdown: watch::Sender<bool>,
    pub agent_posts: RateLimiter<i64>,
    pub hook_posts: RateLimiter<i64>,
    pub agent_seen: Throttle,
    pub key_seen: Throttle,
}

impl AppState {
    pub fn new(
        db: PgPool,
        admin_token: Option<String>,
        public_url: String,
        webhooks_local: bool,
        wake: watch::Sender<u64>,
        shutdown: watch::Sender<bool>,
    ) -> Self {
        Self(Arc::new(Inner {
            db,
            admin_token,
            public_url,
            webhooks_local,
            wake,
            shutdown,
            agent_posts: RateLimiter::per_minute(AGENT_POSTS_PER_MINUTE),
            hook_posts: RateLimiter::per_minute(HOOK_POSTS_PER_MINUTE),
            agent_seen: Throttle::new(SEEN_EVERY),
            key_seen: Throttle::new(SEEN_EVERY),
        }))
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
