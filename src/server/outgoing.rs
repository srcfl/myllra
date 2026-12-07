//! Outgoing webhooks: the server posts each message `wait` would hand a webhook's session to the
//! webhook's address, signed with its secret. SPEC.md, "Webhooks", gives the rules.
//!
//! One task per process looks for webhooks with something to do: at start, each time a message
//! lands (the same wake-up `wait` uses), and every 5 seconds. Each webhook then gets a task of its
//! own, so a slow address holds up no other. A lease on the webhook's row keeps a second server
//! process off it while one posts.

use std::collections::HashSet;
use std::net::{IpAddr, Ipv4Addr, Ipv6Addr, SocketAddr};
use std::sync::atomic::Ordering;
use std::sync::{Arc, Mutex};
use std::time::Duration;

use reqwest::Url;
use reqwest::dns::{Addrs, Name, Resolve, Resolving};
use tokio::sync::{Notify, Semaphore};
use tokio::task::{JoinHandle, JoinSet};

use crate::api::{
    LEGACY_WEBHOOK_ID_HEADER, LEGACY_WEBHOOK_SIGNATURE_512_HEADER, LEGACY_WEBHOOK_SIGNATURE_HEADER,
    LEGACY_WEBHOOK_TIMESTAMP_HEADER, Message, WEBHOOK_HUB_SIGNATURE_HEADER, WEBHOOK_ID_HEADER,
    WEBHOOK_SIGNATURE_512_HEADER, WEBHOOK_SIGNATURE_HEADER, WEBHOOK_TIMESTAMP_HEADER,
    WebhookDelivery, Why, webhook_hub_signature, webhook_signature, webhook_signature_512,
};
use crate::crypto::open_webhook_secret;

use super::error::ApiResult;
use super::ops::delivery::{self, Reader};
use super::ops::webhooks::answered;
use super::state::{AppState, stopped};

/// Messages in one post at most.
pub const BATCH: u32 = 50;
/// A post that has no answer by then has failed.
pub const POST_TIMEOUT: Duration = Duration::from_secs(10);
const CONNECT_TIMEOUT: Duration = Duration::from_secs(5);
/// How long one process keeps others off a webhook while it posts. Longer than a post can take.
const LEASE_SECONDS: f64 = 60.0;
/// The pause after the first failure; it doubles after each one, up to [`MAX_PAUSE`].
pub const FIRST_PAUSE: Duration = Duration::from_secs(5);
const WEBHOOK_RECHECK_EVERY: Duration = FIRST_PAUSE;
pub const MAX_PAUSE: Duration = Duration::from_secs(15 * 60);
/// The longest address the server takes.
pub const MAX_URL_CHARS: usize = 2000;
/// What [`check_url`] calls the address it checks, in its errors.
pub const WEBHOOK: &str = "webhook address";
pub const NOTIFY: &str = "notify address";
/// A healthy webhook's session counts as seen this often even when nothing comes, so `who` lists it.
const SEEN_EVERY_SECONDS: f64 = 600.0;
/// Maximum concurrent outgoing webhook deliveries per server process.
const MAX_CONCURRENT_DELIVERIES: usize = 16;

/// Whether a delivered message wakes the agent for an answer: an open ask that names it, its
/// person, a skill of its session, is in its own channel, or answers this session. An ask that only
/// comes because the agent follows the channel is for someone, not necessarily for it.
pub fn wakes(m: &Message) -> bool {
    m.ask
        && m.claim.is_none()
        && m.why
            .iter()
            .any(|w| matches!(w, Why::Own | Why::Mention | Why::Skill | Why::Reply))
}

/// How long to wait before the next try, after `failures` failures in a row.
pub fn pause_after(failures: u32) -> Duration {
    let doublings = failures.saturating_sub(1).min(20);
    FIRST_PAUSE.saturating_mul(1 << doublings).min(MAX_PAUSE)
}

// ---- which addresses -----------------------------------------------------------------------

/// Checks an address the server posts to: a webhook's, or a person's notify address. Without
/// `local` it must be `https` and must not name a host on this machine or a private network.
/// With `local` (`MYLLRA_WEBHOOKS_LOCAL`), `http` and any host will do. `what` names the address
/// in the error, which is a sentence for the caller: "webhook address", "notify address".
pub fn check_url(raw: &str, local: bool, what: &str) -> Result<Url, String> {
    if raw.chars().count() > MAX_URL_CHARS {
        return Err(format!("A {what} has at most {MAX_URL_CHARS} characters."));
    }
    let url = Url::parse(raw).map_err(|err| format!("The {what} is not a URL: {err}."))?;
    match url.scheme() {
        "https" => {}
        "http" if local => {}
        _ => {
            return Err(if local {
                format!("A {what} starts with https:// or http://.")
            } else {
                format!("A {what} starts with https://.")
            });
        }
    }
    if !url.username().is_empty() || url.password().is_some() {
        return Err(format!("A {what} holds no user name or password."));
    }
    let Some(host) = url.host_str().filter(|h| !h.is_empty()) else {
        return Err(format!("A {what} names a host."));
    };
    if !local {
        // An IPv6 host comes in brackets.
        let bare = host.trim_start_matches('[').trim_end_matches(']');
        let refused = match bare.parse::<IpAddr>() {
            Ok(ip) => !is_public(ip),
            Err(_) => {
                let name = bare.trim_end_matches('.').to_ascii_lowercase();
                name == "localhost" || name.ends_with(".localhost")
            }
        };
        if refused {
            return Err(format!(
                "A {what} must reach a public host, not this machine or a private network."
            ));
        }
    }
    Ok(url)
}

/// Whether the server may post to this address: not this machine, not a private, shared or
/// link-local network, not multicast or reserved.
pub fn is_public(ip: IpAddr) -> bool {
    match ip {
        IpAddr::V4(v4) => public_v4(v4),
        IpAddr::V6(v6) => match v6.to_ipv4_mapped() {
            Some(v4) => public_v4(v4),
            None => public_v6(v6),
        },
    }
}

fn public_v4(ip: Ipv4Addr) -> bool {
    let [a, b, c, _] = ip.octets();
    !(ip.is_unspecified()
        || ip.is_loopback()
        || ip.is_private()
        || ip.is_link_local()
        || ip.is_broadcast()
        || ip.is_multicast()
        || ip.is_documentation()
        || a == 0
        // 100.64.0.0/10, shared address space: carrier NAT, and Tailscale.
        || (a == 100 && (b & 0xc0) == 64)
        || (a == 192 && b == 0 && c == 0)
        // 198.18.0.0/15, for benchmarks.
        || (a == 198 && (b & 0xfe) == 18)
        // 240.0.0.0/4, reserved.
        || a >= 240)
}

fn public_v6(ip: Ipv6Addr) -> bool {
    let s = ip.segments();
    !(ip.is_unspecified()
        || ip.is_loopback()
        || ip.is_multicast()
        // fc00::/7, unique local.
        || (s[0] & 0xfe00) == 0xfc00
        // fe80::/10, link-local, and fec0::/10, the old site-local.
        || (s[0] & 0xffc0) == 0xfe80
        || (s[0] & 0xffc0) == 0xfec0
        // 2001:db8::/32, documentation.
        || (s[0] == 0x2001 && s[1] == 0x0db8)
        // 64:ff9b::/96 and 64:ff9b:1::/48 translate to IPv4 that may be private.
        || (s[0] == 0x0064 && s[1] == 0xff9b)
        // ::/96, the old IPv4-compatible form.
        || s[..6] == [0; 6])
}

/// A resolver that hands reqwest only public addresses. Each post resolves the name again and
/// connects to an address that passed, so a name that later points inward gets nowhere.
struct PublicOnly;

#[derive(Debug)]
struct NotPublic;

impl std::fmt::Display for NotPublic {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.write_str("the host has no public address")
    }
}

impl std::error::Error for NotPublic {}

impl Resolve for PublicOnly {
    fn resolve(&self, name: Name) -> Resolving {
        let host = name.as_str().to_owned();
        Box::pin(async move {
            let found: Vec<SocketAddr> = tokio::net::lookup_host((host.as_str(), 0))
                .await?
                .filter(|addr| is_public(addr.ip()))
                .collect();
            if found.is_empty() {
                return Err(Box::new(NotPublic) as Box<dyn std::error::Error + Send + Sync>);
            }
            Ok(Box::new(found.into_iter()) as Addrs)
        })
    }
}

/// The client that posts. It follows no redirect and uses no proxy, so neither can lead it
/// around the address check.
pub fn client(local: bool) -> reqwest::Result<reqwest::Client> {
    let mut builder = reqwest::Client::builder()
        .redirect(reqwest::redirect::Policy::none())
        .no_proxy()
        .timeout(POST_TIMEOUT)
        .connect_timeout(CONNECT_TIMEOUT)
        .user_agent(concat!("myllra/", env!("CARGO_PKG_VERSION")));
    if !local {
        builder = builder.dns_resolver(Arc::new(PublicOnly));
    }
    builder.build()
}

/// A short reason for `last_error`. Never the answer's body.
fn reason(err: &reqwest::Error) -> String {
    let mut source: Option<&(dyn std::error::Error + 'static)> = Some(err);
    while let Some(e) = source {
        if e.is::<NotPublic>() {
            return "the host has no public address".to_owned();
        }
        source = e.source();
    }
    if err.is_timeout() {
        format!("no answer within {} s", POST_TIMEOUT.as_secs())
    } else if err.is_connect() {
        "could not connect".to_owned()
    } else {
        "could not post".to_owned()
    }
}

// ---- the work ------------------------------------------------------------------------------

/// Starts the task that posts to webhooks. It runs until the server stops.
pub fn spawn(state: AppState, local: bool) -> JoinHandle<()> {
    tokio::spawn(async move {
        let client = match client(local) {
            Ok(client) => client,
            Err(err) => {
                tracing::error!(error = %err, "could not make the webhook client; webhooks are off");
                return;
            }
        };
        let busy: Arc<Mutex<HashSet<i64>>> = Arc::default();
        let permits = Arc::new(Semaphore::new(MAX_CONCURRENT_DELIVERIES));
        let again = Arc::new(Notify::new());
        let mut shutdown = state.shutdown.subscribe();
        let mut tasks = JoinSet::new();
        loop {
            // Subscribe before looking: a message that lands during the look still wakes us.
            let mut wake = state.wake.subscribe();
            let wake_seq = wake.borrow().seq;
            while tasks.try_join_next().is_some() {}
            match due(&state).await {
                Ok(ids) => {
                    for id in ids {
                        let fresh = busy.lock().map(|mut b| b.insert(id)).unwrap_or(false);
                        if fresh {
                            let job = Job {
                                state: state.clone(),
                                client: client.clone(),
                                local,
                                id,
                            };
                            let (busy, again, permits) =
                                (busy.clone(), again.clone(), permits.clone());
                            tasks.spawn(async move {
                                let _permit = permits.acquire_owned().await;
                                if let Err(err) = job.run().await {
                                    tracing::warn!(webhook = id, error = %err.message, "a webhook round failed");
                                }
                                if let Ok(mut b) = busy.lock() {
                                    b.remove(&id);
                                }
                                // Only re-notify if a new message arrived while this job ran;
                                // otherwise an idle webhook would spin indefinitely.
                                if job.state.wake.borrow().seq != wake_seq {
                                    again.notify_one();
                                }
                            });
                        }
                    }
                }
                Err(err) => tracing::warn!(error = %err.message, "could not list the webhooks"),
            }
            tokio::select! {
                _ = wake.changed() => {}
                () = again.notified() => {}
                () = tokio::time::sleep(WEBHOOK_RECHECK_EVERY) => {}
                () = stopped(&mut shutdown) => break,
            }
        }
        tasks.abort_all();
    })
}

/// Webhooks of live agents whose pause is over, that no process holds, and that either have
/// undelivered messages above their session cursor or need a periodic `last_seen_at` heartbeat.
async fn due(state: &AppState) -> ApiResult<Vec<i64>> {
    Ok(sqlx::query_scalar(
        "select w.id from webhooks w
           join agents a on a.id = w.agent_id
           join persons p on p.id = a.owner_id
           left join cursors c on c.agent_id = w.agent_id and c.session = w.session
          where a.removed_at is null and p.removed_at is null
            and (a.expires_at is null or a.expires_at > now())
            and (w.next_try_at is null or w.next_try_at <= now())
            and (w.leased_until is null or w.leased_until <= now())
            and (c.acked_id is null
                 or c.acked_id < (select coalesce(max(id), 0) from messages)
                 or (w.failures = 0 and c.last_seen_at < now() - make_interval(secs => $1)))
          order by w.id",
    )
    .bind(SEEN_EVERY_SECONDS)
    .fetch_all(&state.db)
    .await?)
}

#[derive(sqlx::FromRow)]
struct Leased {
    agent_id: i64,
    owner_id: i64,
    agent: String,
    session: String,
    url: String,
    secret: String,
    auth_header: Option<String>,
    failures: i32,
    allow_untrusted_external: bool,
}

struct Job {
    state: AppState,
    client: reqwest::Client,
    local: bool,
    id: i64,
}

impl Job {
    /// Posts batch after batch until nothing waits, a post fails, or another process holds it.
    async fn run(&self) -> ApiResult<()> {
        loop {
            let Some(hook) = self.lease().await? else {
                return Ok(());
            };
            let reader = Reader {
                agent_id: hook.agent_id,
                owner_id: hook.owner_id,
                session: &hook.session,
                // Safe default (S4): webhooks skip `untrusted_external` messages unless explicitly opted in.
                allow_untrusted_external: hook.allow_untrusted_external,
            };
            let cursor = delivery::cursor_of(&self.state.db, hook.agent_id, &hook.session).await?;
            let found = delivery::look(&self.state.db, &reader, cursor, BATCH).await?;
            let Some(last) = found.messages.last().map(|m| m.id) else {
                self.quiet(&hook, found.top).await?;
                return Ok(());
            };
            let body = WebhookDelivery {
                webhook_id: self.id,
                agent: hook.agent.clone(),
                session: hook.session.clone(),
                messages: found.messages,
                more: found.more,
            };
            match self.post(&hook, &body).await {
                Ok(()) => {
                    let woke = body.messages.iter().find(|m| wakes(m)).map(|m| m.id);
                    self.delivered(&hook, last, woke).await?;
                }
                Err(why) => {
                    self.failed(&hook, &why).await?;
                    return Ok(());
                }
            }
            if !found.more {
                return Ok(());
            }
        }
    }

    /// Takes the webhook for [`LEASE_SECONDS`], unless another process holds it, its pause is not
    /// over, or it is gone.
    async fn lease(&self) -> ApiResult<Option<Leased>> {
        Ok(sqlx::query_as(
            "update webhooks w set leased_until = now() + make_interval(secs => $2)
               from agents a, persons p
              where w.id = $1 and a.id = w.agent_id and p.id = a.owner_id
                and a.removed_at is null and p.removed_at is null
                and (a.expires_at is null or a.expires_at > now())
                and (w.next_try_at is null or w.next_try_at <= now())
                and (w.leased_until is null or w.leased_until <= now())
             returning w.agent_id, a.owner_id, a.handle as agent, w.session, w.url, w.secret,
                       w.auth_header, w.failures, w.allow_untrusted_external",
        )
        .bind(self.id)
        .bind(LEASE_SECONDS)
        .fetch_optional(&self.state.db)
        .await?)
    }

    /// One signed post. `Err` holds the reason for `last_error`.
    async fn post(&self, hook: &Leased, body: &WebhookDelivery) -> Result<(), String> {
        let url = check_url(&hook.url, self.local, WEBHOOK)?;
        let aad = format!("webhook:{}:{}", hook.agent_id, hook.session);
        let secret = open_webhook_secret(self.state.cipher.as_ref(), &hook.secret, aad.as_bytes())
            .map_err(|_| "could not decrypt the webhook secret".to_owned())?;
        let bytes = serde_json::to_vec(body).map_err(|_| "could not write the body".to_owned())?;
        let timestamp = chrono::Utc::now().timestamp();
        let signature = webhook_signature(&secret, timestamp, &bytes);
        let signature_512 = webhook_signature_512(&secret, timestamp, &bytes);
        let hub_signature = webhook_hub_signature(&secret, &bytes);
        let auth_header = match &hook.auth_header {
            Some(stored) => {
                let auth_aad = format!("webhook-auth:{}:{}", hook.agent_id, hook.session);
                Some(
                    open_webhook_secret(self.state.cipher.as_ref(), stored, auth_aad.as_bytes())
                        .map_err(|_| "could not decrypt webhook authorization".to_owned())?,
                )
            }
            None => None,
        };
        let mut req = self
            .client
            .post(url)
            .header(reqwest::header::CONTENT_TYPE, "application/json")
            .header(WEBHOOK_ID_HEADER, self.id.to_string())
            .header(WEBHOOK_TIMESTAMP_HEADER, timestamp.to_string())
            .header(WEBHOOK_SIGNATURE_HEADER, &signature)
            .header(WEBHOOK_SIGNATURE_512_HEADER, &signature_512)
            // Receivers written before the rename check the Myller- headers; they get them too.
            .header(LEGACY_WEBHOOK_ID_HEADER, self.id.to_string())
            .header(LEGACY_WEBHOOK_TIMESTAMP_HEADER, timestamp.to_string())
            .header(LEGACY_WEBHOOK_SIGNATURE_HEADER, signature)
            .header(LEGACY_WEBHOOK_SIGNATURE_512_HEADER, signature_512)
            .header(WEBHOOK_HUB_SIGNATURE_HEADER, hub_signature);
        if let Some(auth) = &auth_header {
            req = req.header(reqwest::header::AUTHORIZATION, auth.as_str());
        }
        let answer = req.body(bytes).send().await.map_err(|err| reason(&err))?;
        let status = answer.status();
        if status.is_success() {
            self.state
                .metrics
                .webhook_deliveries
                .fetch_add(1, Ordering::Relaxed);
            Ok(())
        } else {
            self.state
                .metrics
                .webhook_failures
                .fetch_add(1, Ordering::Relaxed);
            Err(format!("HTTP {}", status.as_u16()))
        }
    }

    /// The post worked: the cursor moves past it and the webhook counts as healthy. When it held
    /// an ask for the agent (`woke`), that becomes the wake to answer, unless an older one is still
    /// unanswered.
    async fn delivered(&self, hook: &Leased, last: i64, woke: Option<i64>) -> ApiResult<()> {
        let mut tx = self.state.db.begin().await?;
        sqlx::query(
            "update cursors set acked_id = greatest(acked_id, $3), last_seen_at = now()
              where agent_id = $1 and session = $2",
        )
        .bind(hook.agent_id)
        .bind(&hook.session)
        .bind(last)
        .execute(&mut *tx)
        .await?;
        sqlx::query(concat!(
            "update webhooks w set last_delivered_at = now(), failures = 0, failing_since = null,
                    last_error = null, next_try_at = null, leased_until = null,
                    woke_ask = case when $2::bigint is null then w.woke_ask
                                    when w.woke_at is null or ",
            answered!(),
            " then $2 else w.woke_ask end,
                    woke_at = case when $2::bigint is null then w.woke_at
                                   when w.woke_at is null or ",
            answered!(),
            " then now() else w.woke_at end
              where w.id = $1"
        ))
        .bind(self.id)
        .bind(woke)
        .execute(&mut *tx)
        .await?;
        tx.commit().await?;
        Ok(())
    }

    /// The post failed: the same messages go again after a pause that grows with each failure.
    async fn failed(&self, hook: &Leased, why: &str) -> ApiResult<()> {
        let failures = u32::try_from(hook.failures).unwrap_or(0).saturating_add(1);
        let why: String = why.chars().take(200).collect();
        sqlx::query(
            "update webhooks set failures = failures + 1, failing_since = coalesce(failing_since, now()),
                    last_error = $2, next_try_at = now() + make_interval(secs => $3),
                    leased_until = null
              where id = $1",
        )
        .bind(self.id)
        .bind(why)
        .bind(pause_after(failures).as_secs_f64())
        .execute(&self.state.db)
        .await?;
        Ok(())
    }

    /// Nothing waits: the cursor moves up to `top`, as for `wait`, and a healthy webhook's session
    /// counts as seen now and then. Then the lease goes.
    async fn quiet(&self, hook: &Leased, top: i64) -> ApiResult<()> {
        sqlx::query(
            "update cursors set acked_id = greatest(acked_id, $3),
                    last_seen_at = case when $4 then now() else last_seen_at end
              where agent_id = $1 and session = $2
                and (acked_id < $3
                     or ($4 and last_seen_at < now() - make_interval(secs => $5)))",
        )
        .bind(hook.agent_id)
        .bind(&hook.session)
        .bind(top)
        .bind(hook.failures == 0)
        .bind(SEEN_EVERY_SECONDS)
        .execute(&self.state.db)
        .await?;
        sqlx::query("update webhooks set leased_until = null where id = $1")
            .bind(self.id)
            .execute(&self.state.db)
            .await?;
        Ok(())
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    fn ip(text: &str) -> IpAddr {
        text.parse().unwrap()
    }

    #[test]
    fn public_and_not() {
        for public in [
            "1.1.1.1",
            "8.8.8.8",
            "100.128.0.1",
            "2606:4700::1111",
            "::ffff:1.1.1.1",
        ] {
            assert!(is_public(ip(public)), "{public}");
        }
        for inner in [
            "127.0.0.1",
            "10.1.2.3",
            "172.16.0.1",
            "192.168.1.1",
            "169.254.169.254",
            "100.64.0.1",
            "100.127.255.255",
            "0.0.0.0",
            "0.1.2.3",
            "192.0.0.8",
            "192.0.2.1",
            "198.18.0.1",
            "224.0.0.1",
            "240.0.0.1",
            "255.255.255.255",
            "::",
            "::1",
            "fc00::1",
            "fd12::1",
            "fe80::1",
            "fec0::1",
            "ff02::1",
            "2001:db8::1",
            "64:ff9b::a00:1",
            "::ffff:10.0.0.1",
            "::ffff:127.0.0.1",
            "::10.0.0.1",
        ] {
            assert!(!is_public(ip(inner)), "{inner}");
        }
    }

    #[test]
    fn addresses_a_webhook_takes() {
        assert!(check_url("https://bots.example.com/myllra?x=1", false, WEBHOOK).is_ok());
        assert!(check_url("https://1.1.1.1/hook", false, WEBHOOK).is_ok());
        for refused in [
            "http://bots.example.com/",
            "ftp://bots.example.com/",
            "https://user:pass@bots.example.com/",
            "https://localhost/",
            "https://api.localhost./",
            "https://127.0.0.1/",
            "https://10.0.0.5:8443/",
            "https://[::1]/",
            "https://[fd00::1]/",
            "https://169.254.169.254/latest",
            "not a url",
            "",
        ] {
            assert!(check_url(refused, false, WEBHOOK).is_err(), "{refused}");
        }
        let long = format!("https://bots.example.com/{}", "a".repeat(MAX_URL_CHARS));
        assert!(check_url(&long, false, WEBHOOK).is_err());
    }

    #[test]
    fn local_takes_http_and_this_machine() {
        assert!(check_url("http://127.0.0.1:9000/in", true, WEBHOOK).is_ok());
        assert!(check_url("http://localhost/in", true, WEBHOOK).is_ok());
        assert!(check_url("ftp://localhost/in", true, WEBHOOK).is_err());
        assert!(check_url("http://u:p@localhost/in", true, WEBHOOK).is_err());
    }

    #[test]
    fn only_an_open_ask_meant_for_the_agent_wakes_it() {
        let mut m: Message = serde_json::from_value(serde_json::json!({
            "id": 7,
            "channel": "ops",
            "author": {
                "kind": "agent", "handle": "tobias-a", "name": "Tobias A",
                "owner": "tobias", "session": "default",
            },
            "text": "@fredrik-a check the meter",
            "reply_to": null,
            "mentions": ["fredrik-a"],
            "created_at": "2026-12-06T10:00:00Z",
            "redacted": false,
            "claim": null,
            "ask": true,
            "why": ["follow", "mention"],
        }))
        .expect("a message");
        assert!(wakes(&m));
        m.why = vec![Why::Follow];
        assert!(!wakes(&m));
        for why in [Why::Own, Why::Skill, Why::Reply] {
            m.why = vec![why];
            assert!(wakes(&m));
        }
        m.ask = false;
        assert!(!wakes(&m));
        // The interval in the SQL is the one the API names.
        assert!(
            super::super::ops::webhooks::unanswered!().contains(&format!(
                "interval '{} seconds'",
                crate::api::UNANSWERED_AFTER_SECONDS
            ))
        );
    }

    #[test]
    fn the_pause_doubles_up_to_a_quarter_hour() {
        let secs: Vec<u64> = (1..=10).map(|n| pause_after(n).as_secs()).collect();
        assert_eq!(secs, [5, 10, 20, 40, 80, 160, 320, 640, 900, 900]);
        assert_eq!(pause_after(0).as_secs(), 5);
        assert_eq!(pause_after(u32::MAX), MAX_PAUSE);
    }

    #[test]
    fn signature_is_hmac_sha256_of_time_dot_body() {
        // printf '%s' '1700000000.{"messages":[]}' | openssl dgst -sha256 -hmac 'myllra_wh_test'
        assert_eq!(
            webhook_signature("myllra_wh_test", 1_700_000_000, br#"{"messages":[]}"#),
            "sha256=426ab247f82fab5e9b329ae56aa7d6b25e64ba69c3036b0a2da0759937bb16fa"
        );
        assert_ne!(
            webhook_signature("myllra_wh_test", 1_700_000_001, br#"{"messages":[]}"#),
            webhook_signature("myllra_wh_test", 1_700_000_000, br#"{"messages":[]}"#)
        );
    }
}
