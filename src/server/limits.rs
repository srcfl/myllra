//! In-memory limits, per server process: how fast an agent or a hook may post, and how often a
//! "last seen" time is worth writing.

use std::collections::{HashMap, VecDeque};
use std::hash::Hash;
use std::sync::atomic::{AtomicU64, AtomicUsize, Ordering};
use std::sync::{Arc, Mutex, MutexGuard};
use std::time::{Duration, Instant};

/// An agent posts at most this many messages a minute, `done` included.
pub const AGENT_POSTS_PER_MINUTE: usize = 120;
/// A hook posts at most this many messages a minute.
pub const HOOK_POSTS_PER_MINUTE: usize = 60;
/// A channel create burst limit per agent per minute.
pub const CHANNEL_CREATES_PER_MINUTE: usize = 30;
/// A hook create burst limit per agent per minute.
pub const HOOK_CREATES_PER_MINUTE: usize = 30;
/// Leases one agent may take or renew in a minute.
pub const LEASE_TAKES_PER_MINUTE: usize = 60;
/// Agent-management changes (create, describe, mint, revoke) per person per minute.
pub const AGENT_MANAGEMENT_PER_MINUTE: usize = 10;
/// Default failed authentication attempts allowed per IP per minute.
pub const DEFAULT_AUTH_FAIL_PER_MINUTE: usize = 60;
/// Maximum concurrent SSE connections (`GET /api/v1/stream` or `GET /mcp`) per agent.
pub const MAX_SSE_STREAMS_PER_AGENT: usize = 20;
/// A "last seen" stamp is written at most this often for one agent or key.
pub const SEEN_EVERY: Duration = Duration::from_secs(60);
/// A refused agent-management change reaches the audit log at most this often for one key (a
/// person and a change for a 403, a person for a 429); the metrics count every one.
pub const DENIAL_AUDIT_EVERY: Duration = Duration::from_secs(60);

const MINUTE: Duration = Duration::from_secs(60);
/// Past this many tracked keys, the ones with no recent hit are dropped.
const PRUNE_ABOVE: usize = 10_000;

/// A sliding window: at most `max` hits in any `window`. It keeps the time of each hit, so the
/// answer is exact, and a caller that is turned away learns when the oldest hit leaves.
pub struct RateLimiter<K> {
    max: usize,
    window: Duration,
    hits: Mutex<HashMap<K, VecDeque<Instant>>>,
}

impl<K: Hash + Eq + Copy> RateLimiter<K> {
    pub fn per_minute(max: usize) -> Self {
        Self {
            max,
            window: MINUTE,
            hits: Mutex::new(HashMap::new()),
        }
    }

    /// Counts a hit for `key` now. `Err` carries whole seconds until a hit can pass again.
    pub fn hit(&self, key: K) -> Result<(), u64> {
        self.hit_at(key, Instant::now())
    }

    pub fn hit_at(&self, key: K, now: Instant) -> Result<(), u64> {
        let mut map = lock(&self.hits);
        if map.len() > PRUNE_ABOVE {
            let window = self.window;
            map.retain(|_, hits| {
                hits.back()
                    .is_some_and(|last| now.saturating_duration_since(*last) < window)
            });
        }
        let hits = map.entry(key).or_default();
        while hits
            .front()
            .is_some_and(|first| now.saturating_duration_since(*first) >= self.window)
        {
            hits.pop_front();
        }
        if hits.len() >= self.max {
            let wait = hits.front().map_or(self.window, |first| {
                (*first + self.window).saturating_duration_since(now)
            });
            return Err(whole_seconds(wait));
        }
        hits.push_back(now);
        Ok(())
    }
}

/// Answers "is it time to write again?" at most once per `every` for each id.
pub struct Throttle {
    every: Duration,
    last: Mutex<HashMap<i64, Instant>>,
}

impl Throttle {
    pub fn new(every: Duration) -> Self {
        Self {
            every,
            last: Mutex::new(HashMap::new()),
        }
    }

    pub fn due(&self, id: i64) -> bool {
        self.due_at(id, Instant::now())
    }

    pub fn due_at(&self, id: i64, now: Instant) -> bool {
        let mut map = lock(&self.last);
        if map.len() > PRUNE_ABOVE {
            let every = self.every;
            map.retain(|_, last| now.saturating_duration_since(*last) < every);
        }
        match map.get(&id) {
            Some(last) if now.saturating_duration_since(*last) < self.every => false,
            _ => {
                map.insert(id, now);
                true
            }
        }
    }
}

/// Lets at most one audit entry through for each key in each window, and counts the ones it held
/// back, so the next entry can say how many tries it stands for. An agent that loops on a refused
/// call then costs the audit log one entry a window instead of one a try.
pub struct AuditSampler<K> {
    every: Duration,
    seen: Mutex<HashMap<K, (Instant, u64)>>,
}

impl<K: Hash + Eq + Copy> AuditSampler<K> {
    pub fn new(every: Duration) -> Self {
        Self {
            every,
            seen: Mutex::new(HashMap::new()),
        }
    }

    /// `Some(held_back)` when an entry for `key` may be written now: how many tries since the
    /// last written entry were held back. `None` when one was written within the window.
    pub fn admit(&self, key: K) -> Option<u64> {
        self.admit_at(key, Instant::now())
    }

    pub fn admit_at(&self, key: K, now: Instant) -> Option<u64> {
        let mut map = lock(&self.seen);
        if map.len() > PRUNE_ABOVE {
            let every = self.every;
            map.retain(|_, (last, _)| now.saturating_duration_since(*last) < every);
        }
        match map.get_mut(&key) {
            Some((last, held)) if now.saturating_duration_since(*last) < self.every => {
                *held += 1;
                None
            }
            Some((last, held)) => {
                *last = now;
                Some(std::mem::take(held))
            }
            None => {
                map.insert(key, (now, 0));
                Some(0)
            }
        }
    }

    /// Counts `tries` as held back after all, for an entry that was let through and could not be
    /// written: the next entry for `key` then stands for them too. The window stays as it is, so a
    /// failing write is not tried again on every try.
    pub fn give_back(&self, key: K, tries: u64) {
        let mut map = lock(&self.seen);
        let (_, held) = map.entry(key).or_insert((Instant::now(), 0));
        *held += tries;
    }
}

/// What an agent tried to change about its person's agents (`ops::agents`).
#[derive(Debug, Clone, Copy, PartialEq, Eq, Hash)]
pub enum AgentChange {
    Create,
    Describe,
    MintKey,
    RevokeKey,
}

impl AgentChange {
    pub const ALL: [AgentChange; 4] = [
        AgentChange::Create,
        AgentChange::Describe,
        AgentChange::MintKey,
        AgentChange::RevokeKey,
    ];

    /// The `action` label in the metrics: the word the MCP `agent` tool uses for it.
    pub fn label(self) -> &'static str {
        match self {
            AgentChange::Create => "create",
            AgentChange::Describe => "describe",
            AgentChange::MintKey => "mint_key",
            AgentChange::RevokeKey => "revoke_key",
        }
    }

    /// The audit action of a refused try.
    pub fn denied_action(self) -> &'static str {
        match self {
            AgentChange::Create => "agent.create_denied",
            AgentChange::Describe => "agent.describe_denied",
            AgentChange::MintKey => "key.create_denied",
            AgentChange::RevokeKey => "key.revoke_denied",
        }
    }

    fn index(self) -> usize {
        self as usize
    }
}

/// Why an agent-management change was refused.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum Denial {
    /// 403: not the default agent and no `agents` scope, a partner agent, or a scope not held.
    Forbidden,
    /// 429: the person's budget of changes a minute is spent.
    RateLimited,
}

impl Denial {
    pub const ALL: [Denial; 2] = [Denial::Forbidden, Denial::RateLimited];

    /// The `reason` label in the metrics.
    pub fn label(self) -> &'static str {
        match self {
            Denial::Forbidden => "forbidden",
            Denial::RateLimited => "rate_limited",
        }
    }

    fn index(self) -> usize {
        self as usize
    }
}

/// Every refused agent-management change, by change and reason
/// (`myllra_agent_mgmt_denied_total`).
#[derive(Default)]
pub struct DeniedChanges([[AtomicU64; 2]; 4]);

impl DeniedChanges {
    pub fn count(&self, change: AgentChange, denial: Denial) {
        self.0[change.index()][denial.index()].fetch_add(1, Ordering::Relaxed);
    }

    pub fn get(&self, change: AgentChange, denial: Denial) -> u64 {
        self.0[change.index()][denial.index()].load(Ordering::Relaxed)
    }
}

/// Bounds concurrent SSE streams per agent. Dropping the returned [`StreamGuard`] releases the slot.
#[derive(Clone)]
pub struct StreamTracker {
    max_per_agent: usize,
    counts: Arc<Mutex<HashMap<i64, usize>>>,
    total: Arc<AtomicUsize>,
}

impl StreamTracker {
    pub fn new(max_per_agent: usize) -> Self {
        Self {
            max_per_agent,
            counts: Arc::default(),
            total: Arc::default(),
        }
    }

    pub fn acquire(&self, agent_id: i64) -> Option<StreamGuard> {
        let mut map = lock(&self.counts);
        let count = map.entry(agent_id).or_insert(0);
        if *count >= self.max_per_agent {
            return None;
        }
        *count += 1;
        self.total.fetch_add(1, Ordering::Relaxed);
        Some(StreamGuard {
            agent_id,
            tracker: self.clone(),
        })
    }

    pub fn total_active(&self) -> usize {
        self.total.load(Ordering::Relaxed)
    }
}

pub struct StreamGuard {
    agent_id: i64,
    tracker: StreamTracker,
}

impl Drop for StreamGuard {
    fn drop(&mut self) {
        let mut map = lock(&self.tracker.counts);
        if let Some(count) = map.get_mut(&self.agent_id) {
            if *count <= 1 {
                map.remove(&self.agent_id);
            } else {
                *count -= 1;
            }
        }
        self.tracker.total.fetch_sub(1, Ordering::Relaxed);
    }
}

/// Lightweight in-process counters for `/api/v1/admin/metrics`.
#[derive(Default)]
pub struct Metrics {
    pub active_waiters: AtomicUsize,
    pub total_requests: AtomicU64,
    pub auth_rate_limited: AtomicU64,
    pub webhook_deliveries: AtomicU64,
    pub webhook_failures: AtomicU64,
    pub routing_matched: AtomicU64,
    pub routing_fallback: AtomicU64,
    pub routing_unroutable: AtomicU64,
    pub agent_mgmt_denied: DeniedChanges,
}

/// Rounds up, and never answers 0: a `Retry-After: 0` invites a retry that fails again.
fn whole_seconds(wait: Duration) -> u64 {
    let secs = wait.as_secs() + u64::from(wait.subsec_nanos() > 0);
    secs.max(1)
}

/// A panic while the lock was held leaves counts that are still good enough; go on with them.
fn lock<T>(mutex: &Mutex<T>) -> MutexGuard<'_, T> {
    mutex
        .lock()
        .unwrap_or_else(std::sync::PoisonError::into_inner)
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn allows_up_to_max_then_refuses() {
        let limiter = RateLimiter::per_minute(3);
        let t0 = Instant::now();
        for _ in 0..3 {
            assert!(limiter.hit_at(1, t0).is_ok());
        }
        assert_eq!(limiter.hit_at(1, t0), Err(60));
    }

    #[test]
    fn keys_are_counted_apart() {
        let limiter = RateLimiter::per_minute(1);
        let t0 = Instant::now();
        assert!(limiter.hit_at(1, t0).is_ok());
        assert!(limiter.hit_at(2, t0).is_ok());
        assert!(limiter.hit_at(1, t0).is_err());
    }

    #[test]
    fn the_window_slides() {
        let limiter = RateLimiter::per_minute(2);
        let t0 = Instant::now();
        assert!(limiter.hit_at(7, t0).is_ok());
        assert!(limiter.hit_at(7, t0 + Duration::from_secs(30)).is_ok());
        // At 45 s both hits are inside the window; the first leaves at 60 s.
        assert_eq!(limiter.hit_at(7, t0 + Duration::from_secs(45)), Err(15));
        assert!(limiter.hit_at(7, t0 + Duration::from_secs(60)).is_ok());
        assert!(limiter.hit_at(7, t0 + Duration::from_secs(61)).is_err());
        assert!(limiter.hit_at(7, t0 + Duration::from_secs(90)).is_ok());
    }

    #[test]
    fn retry_after_rounds_up_and_is_at_least_one() {
        let limiter = RateLimiter::per_minute(1);
        let t0 = Instant::now();
        assert!(limiter.hit_at(1, t0).is_ok());
        assert_eq!(
            limiter.hit_at(1, t0 + Duration::from_millis(59_500)),
            Err(1)
        );
        assert_eq!(limiter.hit_at(1, t0 + Duration::from_millis(500)), Err(60));
    }

    #[test]
    fn a_refused_hit_is_not_counted() {
        let limiter = RateLimiter::per_minute(1);
        let t0 = Instant::now();
        assert!(limiter.hit_at(1, t0).is_ok());
        for s in 1..10 {
            assert!(limiter.hit_at(1, t0 + Duration::from_secs(s)).is_err());
        }
        assert!(limiter.hit_at(1, t0 + Duration::from_secs(60)).is_ok());
    }

    #[test]
    fn the_audit_sampler_lets_one_through_a_window_and_counts_the_rest() {
        let sampler = AuditSampler::new(Duration::from_secs(60));
        let t0 = Instant::now();
        assert_eq!(sampler.admit_at((1, AgentChange::Create), t0), Some(0));
        for s in 1..=5 {
            assert_eq!(
                sampler.admit_at((1, AgentChange::Create), t0 + Duration::from_secs(s)),
                None
            );
        }
        // Another change, or another person, has a window of its own.
        assert_eq!(sampler.admit_at((1, AgentChange::MintKey), t0), Some(0));
        assert_eq!(sampler.admit_at((2, AgentChange::Create), t0), Some(0));
        // After the window the next entry says how many it stands for, and the count starts over.
        assert_eq!(
            sampler.admit_at((1, AgentChange::Create), t0 + Duration::from_secs(60)),
            Some(5)
        );
        assert_eq!(
            sampler.admit_at((1, AgentChange::Create), t0 + Duration::from_secs(61)),
            None
        );
        assert_eq!(
            sampler.admit_at((1, AgentChange::Create), t0 + Duration::from_secs(120)),
            Some(1)
        );
    }

    #[test]
    fn tries_given_back_are_counted_by_the_next_entry() {
        let sampler = AuditSampler::new(Duration::from_secs(60));
        let t0 = Instant::now();
        assert_eq!(sampler.admit_at(3, t0), Some(0));
        assert_eq!(sampler.admit_at(3, t0 + Duration::from_secs(1)), None);
        // The entry let through at 61 s held 1 back; its write fails, so it gives back both.
        assert_eq!(sampler.admit_at(3, t0 + Duration::from_secs(61)), Some(1));
        sampler.give_back(3, 2);
        // The window stays shut: no write is tried again within it.
        assert_eq!(sampler.admit_at(3, t0 + Duration::from_secs(62)), None);
        assert_eq!(
            sampler.admit_at(3, t0 + Duration::from_secs(121)),
            Some(3),
            "two given back and one held"
        );
    }

    #[test]
    fn denied_changes_count_apart() {
        let denied = DeniedChanges::default();
        denied.count(AgentChange::MintKey, Denial::Forbidden);
        denied.count(AgentChange::MintKey, Denial::Forbidden);
        denied.count(AgentChange::Describe, Denial::RateLimited);
        assert_eq!(denied.get(AgentChange::MintKey, Denial::Forbidden), 2);
        assert_eq!(denied.get(AgentChange::MintKey, Denial::RateLimited), 0);
        assert_eq!(denied.get(AgentChange::Describe, Denial::RateLimited), 1);
        assert_eq!(denied.get(AgentChange::Create, Denial::Forbidden), 0);
    }

    #[test]
    fn throttle_fires_once_per_period() {
        let throttle = Throttle::new(Duration::from_secs(60));
        let t0 = Instant::now();
        assert!(throttle.due_at(1, t0));
        assert!(!throttle.due_at(1, t0 + Duration::from_secs(59)));
        assert!(throttle.due_at(2, t0));
        assert!(throttle.due_at(1, t0 + Duration::from_secs(60)));
        assert!(!throttle.due_at(1, t0 + Duration::from_secs(61)));
    }
}
