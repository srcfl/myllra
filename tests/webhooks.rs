//! Outgoing webhooks: what reaches the address, how it is signed, failures and the session's cursor.

mod common;

use std::collections::VecDeque;
use std::sync::{Arc, Mutex};
use std::time::{Duration, Instant};

use axum::Router;
use axum::body::Bytes;
use axum::extract::State;
use axum::http::{HeaderMap, StatusCode};
use axum::routing::post;
use common::{Api, TestServer};
use myllra::api::{
    WEBHOOK_HUB_SIGNATURE_HEADER, WEBHOOK_ID_HEADER, WEBHOOK_SIGNATURE_512_HEADER,
    WEBHOOK_SIGNATURE_HEADER, WEBHOOK_TIMESTAMP_HEADER, WebhookDelivery, WebhookResponse,
    WebhooksResponse, Why, webhook_hub_signature, webhook_signature, webhook_signature_512,
};
use serde_json::json;
use tokio::sync::{Notify, Semaphore};

/// One post the receiver got.
#[derive(Debug, Clone)]
struct Got {
    headers: HeaderMap,
    body: Vec<u8>,
}

impl Got {
    fn delivery(&self) -> WebhookDelivery {
        serde_json::from_slice(&self.body).expect("the body is a WebhookDelivery")
    }

    fn header(&self, name: &str) -> &str {
        self.headers
            .get(name)
            .unwrap_or_else(|| panic!("no {name} header"))
            .to_str()
            .unwrap()
    }

    /// Checks the signature as a receiver would.
    fn signed_with(&self, secret: &str) -> bool {
        let timestamp: i64 = self.header(WEBHOOK_TIMESTAMP_HEADER).parse().unwrap();
        self.header(WEBHOOK_SIGNATURE_HEADER) == webhook_signature(secret, timestamp, &self.body)
    }

    fn signed_with_512(&self, secret: &str) -> bool {
        let timestamp: i64 = self.header(WEBHOOK_TIMESTAMP_HEADER).parse().unwrap();
        self.header(WEBHOOK_SIGNATURE_512_HEADER)
            == webhook_signature_512(secret, timestamp, &self.body)
    }
}

#[derive(Default)]
struct Inbox {
    got: Mutex<Vec<Got>>,
    /// Statuses to answer with, in turn; 200 once they run out.
    answers: Mutex<VecDeque<u16>>,
    arrived: Notify,
    replies: Option<Semaphore>,
}

/// A small HTTP server on this machine that records each post.
struct Receiver {
    url: String,
    inbox: Arc<Inbox>,
}

impl Receiver {
    async fn start() -> Self {
        Self::start_with_replies(None).await
    }

    async fn start_with_replies(replies: Option<Semaphore>) -> Self {
        let inbox = Arc::new(Inbox {
            replies,
            ..Inbox::default()
        });
        let app = Router::new()
            .route("/in", post(receive))
            .with_state(inbox.clone());
        let socket = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
        let addr = socket.local_addr().unwrap();
        tokio::spawn(async move { axum::serve(socket, app).await.unwrap() });
        Self {
            url: format!("http://{addr}/in"),
            inbox,
        }
    }

    fn answer(&self, statuses: &[u16]) {
        self.inbox.answers.lock().unwrap().extend(statuses);
    }

    fn count(&self) -> usize {
        self.inbox.got.lock().unwrap().len()
    }

    /// Waits for post number `n` (from 1) to arrive.
    async fn nth(&self, n: usize, within: Duration) -> Got {
        let deadline = Instant::now() + within;
        loop {
            let notified = self.inbox.arrived.notified();
            if let Some(got) = self.inbox.got.lock().unwrap().get(n - 1) {
                return got.clone();
            }
            let left = deadline
                .checked_duration_since(Instant::now())
                .unwrap_or_else(|| panic!("post {n} did not come within {within:?}"));
            let _ = tokio::time::timeout(left, notified).await;
        }
    }
}

async fn receive(State(inbox): State<Arc<Inbox>>, headers: HeaderMap, body: Bytes) -> StatusCode {
    let status = inbox.answers.lock().unwrap().pop_front().unwrap_or(200);
    inbox.got.lock().unwrap().push(Got {
        headers,
        body: body.to_vec(),
    });
    inbox.arrived.notify_waiters();
    if let Some(replies) = &inbox.replies {
        replies.acquire().await.unwrap().forget();
    }
    StatusCode::from_u16(status).unwrap()
}

const SOON: Duration = Duration::from_secs(5);

/// Fredrik with agents `fredrik-a` and `fredrik-b`, Tobias with `tobias-a`, and the team
/// channel `quiet`.
async fn cast(srv: &TestServer) -> (Api, Api, Api) {
    let fa = srv.person_with_agent("fredrik", "fredrik-a").await;
    let fb = srv.new_agent("fredrik-b", "fredrik").await;
    let ta = srv.person_with_agent("tobias", "tobias-a").await;
    srv.create_channel(&ta, "quiet").await;
    (fa, fb, ta)
}

async fn make(api: &Api, url: &str) -> WebhookResponse {
    api.post("webhooks", json!({ "url": url }))
        .await
        .expect(201)
        .json()
}

async fn list(api: &Api) -> WebhooksResponse {
    api.get("webhooks").await.expect(200).json()
}

#[tokio::test]
async fn a_webhook_gets_what_wait_would_signed_with_its_secret() {
    let srv = TestServer::start().await;
    let (fa, fb, ta) = cast(&srv).await;
    let rx = Receiver::start().await;
    let bot = fa.session("bot");
    let made = make(&bot, &rx.url).await;
    let secret = made.secret.clone().expect("the secret, this once");
    assert!(secret.starts_with("myllra_wh_"), "{secret}");
    assert_eq!(made.webhook.agent, "fredrik-a");
    assert_eq!(made.webhook.session, "bot");
    assert_eq!(made.webhook.url, rx.url);

    let own = fb.say("own", "for my sessions").await;
    let got = rx.nth(1, SOON).await;
    assert!(got.signed_with(&secret));
    assert!(!got.signed_with("myllra_wh_another"));
    assert_eq!(got.header(WEBHOOK_ID_HEADER), made.webhook.id.to_string());
    assert!(got.header("content-type").starts_with("application/json"));
    let delivery = got.delivery();
    assert_eq!(delivery.webhook_id, made.webhook.id);
    assert_eq!(delivery.agent, "fredrik-a");
    assert_eq!(delivery.session, "bot");
    assert!(!delivery.more);
    let ids: Vec<(i64, Vec<Why>)> = delivery
        .messages
        .iter()
        .map(|m| (m.id, m.why.clone()))
        .collect();
    assert_eq!(ids, vec![(own.id, vec![Why::Own])]);

    // What the bot writes in its own session does not come back; a reply to it does.
    let mine = bot.say("quiet", "who knows?").await;
    let reply = ta
        .post(
            "channels/quiet/messages",
            json!({ "text": "I do", "reply_to": mine.id }),
        )
        .await
        .expect(201)
        .json::<myllra::api::PostResponse>()
        .message;
    let got = rx.nth(2, SOON).await.delivery();
    let ids: Vec<(i64, Vec<Why>)> = got.messages.iter().map(|m| (m.id, m.why.clone())).collect();
    assert_eq!(ids, vec![(reply.id, vec![Why::Reply])]);

    let listed = list(&fb).await.webhooks;
    assert_eq!(listed.len(), 1, "{listed:?}");
    assert!(listed[0].last_delivered_at.is_some());
    assert_eq!(listed[0].failures, 0);
    let raw = fb.get("webhooks").await.expect(200);
    assert!(!raw.body.to_string().contains("myllra_wh_"), "{}", raw.body);
    assert!(list(&ta).await.webhooks.is_empty());
}

#[tokio::test]
async fn a_failed_post_comes_again_after_a_pause() {
    let srv = TestServer::start().await;
    let (fa, fb, _ta) = cast(&srv).await;
    let rx = Receiver::start().await;
    rx.answer(&[500]);
    let bot = fa.session("bot");
    make(&bot, &rx.url).await;

    let m = fb.say("own", "try me twice").await;
    let first = rx.nth(1, SOON).await.delivery();
    assert_eq!(first.messages[0].id, m.id);
    let failing = common::eventually(SOON, || async {
        let hooks = list(&fa).await.webhooks;
        (hooks[0].failures == 1).then(|| hooks[0].clone())
    })
    .await
    .expect("the failure is recorded");
    assert_eq!(failing.last_error.as_deref(), Some("HTTP 500"));
    assert!(failing.failing_since.is_some());
    assert!(failing.next_try_at.is_some());

    // The first pause is 5 seconds; then the same message comes again.
    let second = rx.nth(2, Duration::from_secs(12)).await.delivery();
    assert_eq!(second.messages[0].id, m.id);
    let healthy = common::eventually(SOON, || async {
        let hooks = list(&fa).await.webhooks;
        (hooks[0].failures == 0).then(|| hooks[0].clone())
    })
    .await
    .expect("the success is recorded");
    assert_eq!(healthy.last_error, None);
    assert_eq!(healthy.failing_since, None);
    assert!(healthy.last_delivered_at.is_some());
}

#[tokio::test]
async fn many_messages_go_in_batches_of_fifty() {
    let srv = TestServer::start().await;
    let (fa, fb, _ta) = cast(&srv).await;
    let rx = Receiver::start().await;
    // Hold the first post back, so the messages pile up behind it.
    rx.answer(&[503]);
    let bot = fa.session("bot");
    make(&bot, &rx.url).await;
    let first = fb.say("own", "message 0").await;
    rx.nth(1, SOON).await;
    let mut ids = vec![first.id];
    for n in 1..55 {
        ids.push(fb.say("own", &format!("message {n}")).await.id);
    }
    let a = rx.nth(2, Duration::from_secs(12)).await.delivery();
    let b = rx.nth(3, SOON).await.delivery();
    assert_eq!(a.messages.len(), 50);
    assert!(a.more);
    let mut seen: Vec<i64> = a.messages.iter().map(|m| m.id).collect();
    seen.extend(b.messages.iter().map(|m| m.id));
    // The last few may land after the second post was made and come in a third.
    if seen.len() < ids.len() {
        let c = rx.nth(4, SOON).await.delivery();
        seen.extend(c.messages.iter().map(|m| m.id));
    }
    assert_eq!(seen, ids);
}

#[tokio::test]
async fn a_webhook_holds_its_session() {
    let srv = TestServer::start().await;
    let (fa, fb, ta) = cast(&srv).await;
    let rx = Receiver::start().await;
    let bot = fa.session("bot");
    let made = make(&bot, &rx.url).await;
    let id = made.webhook.id;

    bot.get("wait?timeout=0")
        .await
        .expect_error(409, "conflict");
    bot.post("ack", json!({ "up_to": 1 }))
        .await
        .expect_error(409, "conflict");
    // Another session of the same agent waits as before.
    fa.wait("timeout=0").await;
    bot.post("webhooks", json!({ "url": rx.url }))
        .await
        .expect_error(409, "conflict");

    // Only the same person's agents may remove it.
    ta.delete(&format!("webhooks/{id}"))
        .await
        .expect_error(404, "not_found");
    fb.delete(&format!("webhooks/{id}")).await.expect(204);
    fb.delete(&format!("webhooks/{id}"))
        .await
        .expect_error(404, "not_found");
    bot.wait("timeout=0").await;
    assert!(list(&fa).await.webhooks.is_empty());
}

#[tokio::test]
async fn addresses_and_the_limit_per_agent() {
    let srv = TestServer::start().await;
    let (fa, _fb, _ta) = cast(&srv).await;
    for bad in [
        "ftp://example.com/",
        "https://u:p@example.com/",
        "no url",
        "",
    ] {
        fa.post("webhooks", json!({ "url": bad }))
            .await
            .expect_error(400, "invalid");
    }
    fa.post("webhooks", json!({}))
        .await
        .expect_error(400, "invalid");
    for n in 0..10 {
        make(&fa.session(&format!("s{n}")), "https://example.com/in").await;
    }
    fa.session("s10")
        .post("webhooks", json!({ "url": "https://example.com/in" }))
        .await
        .expect_error(409, "conflict");
}

#[tokio::test]
async fn the_webhook_of_a_removed_agent_stops() {
    let srv = TestServer::start().await;
    let (fa, fb, _ta) = cast(&srv).await;
    let rx = Receiver::start().await;
    make(&fa.session("bot"), &rx.url).await;
    fb.say("own", "before").await;
    rx.nth(1, SOON).await;
    srv.admin()
        .delete("admin/agents/fredrik-a")
        .await
        .expect(204);
    fb.say("own", "after").await;
    tokio::time::sleep(Duration::from_millis(1500)).await;
    assert_eq!(rx.count(), 1);
}

#[tokio::test]
async fn a_webhook_secret_in_text_is_refused() {
    let srv = TestServer::start().await;
    let (fa, _fb, _ta) = cast(&srv).await;
    let made = make(&fa.session("bot"), "https://example.com/in").await;
    let secret = made.secret.unwrap();
    fa.post(
        "channels/own/messages",
        json!({ "text": format!("the secret is {secret}") }),
    )
    .await
    .expect_error(422, "secret_in_text");
}

#[tokio::test]
async fn sha512_signature_encrypted_secret_and_idle_no_spin() {
    let srv = TestServer::start_with_config(|cfg| {
        cfg.encryption_key = Some("test-encryption-key-with-plenty-of-entropy-1234".to_owned());
    })
    .await;
    let (fa, fb, _ta) = cast(&srv).await;
    let rx = Receiver::start().await;
    let made = make(&fa.session("bot"), &rx.url).await;
    let webhook_id = made.webhook.id;
    let secret = made.secret.expect("secret shown once");

    let stored: String = sqlx::query_scalar("select secret from webhooks where id = $1")
        .bind(webhook_id)
        .fetch_one(&srv.pool)
        .await
        .unwrap();
    assert!(
        stored.starts_with("enc:v1:"),
        "expected encrypted secret at rest, got {stored}"
    );
    assert_ne!(stored, secret);

    fb.say("own", "hello encrypted webhook").await;
    let got = rx.nth(1, SOON).await;
    assert!(got.signed_with(&secret));
    assert!(got.signed_with_512(&secret));

    // Once delivered, an idle webhook with no new messages must not keep re-leasing.
    tokio::time::sleep(Duration::from_millis(600)).await;
    let leased: Option<i64> = sqlx::query_scalar(
        "select 1::bigint from webhooks where id = $1 and leased_until is not null",
    )
    .bind(webhook_id)
    .fetch_optional(&srv.pool)
    .await
    .unwrap();
    assert!(leased.is_none(), "idle webhook still holds a lease");
}

#[tokio::test]
async fn custom_secret_hub_signature_and_encrypted_authorization_header() {
    let srv = TestServer::start_with_config(|cfg| {
        cfg.encryption_key = Some("test-encryption-key-with-plenty-of-entropy-1234".to_owned());
    })
    .await;
    let (fa, fb, _ta) = cast(&srv).await;
    let rx = Receiver::start().await;

    // Control characters in Authorization are refused cleanly.
    fa.session("bad")
        .post(
            "webhooks",
            json!({ "url": &rx.url, "authorization": "Bearer bad\r\nX-Injected: 1" }),
        )
        .await
        .expect_error(400, "invalid");

    let custom_secret = "my-custom-grok-secret-42";
    let custom_auth = "Bearer grok-routine-test-token";
    let made: WebhookResponse = fa
        .session("grok")
        .post(
            "webhooks",
            json!({
                "url": &rx.url,
                "secret": custom_secret,
                "authorization": custom_auth,
            }),
        )
        .await
        .expect(201)
        .json();
    let webhook_id = made.webhook.id;
    assert_eq!(made.secret.as_deref(), Some(custom_secret));

    // Both secret and authorization must be encrypted at rest in Postgres.
    let (stored_secret, stored_auth): (String, Option<String>) =
        sqlx::query_as("select secret, auth_header from webhooks where id = $1")
            .bind(webhook_id)
            .fetch_one(&srv.pool)
            .await
            .unwrap();
    assert!(stored_secret.starts_with("enc:v1:"));
    assert_ne!(stored_secret, custom_secret);
    let stored_auth = stored_auth.expect("encrypted authorization column set");
    assert!(stored_auth.starts_with("enc:v1:"));
    assert_ne!(stored_auth, custom_auth);

    // Listing webhooks never leaks secret or authorization.
    let listing_raw = fa.get("webhooks").await.expect(200).body;
    let listing_str = listing_raw.to_string();
    assert!(!listing_str.contains(custom_secret));
    assert!(!listing_str.contains(custom_auth));

    fb.say("own", "wake up grok routine").await;
    let got = rx.nth(1, SOON).await;
    assert_eq!(got.header("authorization"), custom_auth);
    assert_eq!(
        got.header(WEBHOOK_HUB_SIGNATURE_HEADER),
        webhook_hub_signature(custom_secret, &got.body)
    );
    assert!(got.signed_with(custom_secret));
    assert!(got.signed_with_512(custom_secret));
}

#[tokio::test]
async fn webhook_skips_directed_messages_for_other_agents_in_followed_channel() {
    let srv = TestServer::start().await;
    let (_fa, fb, ta) = cast(&srv).await;
    srv.create_channel(&ta, "general").await;
    let rx = Receiver::start().await;
    let bot = fb.session("bot");
    bot.follow("general").await;
    make(&bot, &rx.url).await;

    // Directed to fredrik-a and @fredrik (default is fredrik-a): must NOT wake fredrik-b's webhook.
    ta.say("general", "@fredrik-a private ping").await;
    ta.say("general", "@fredrik default-only ping").await;

    // Undirected broadcast in general: MUST reach fredrik-b's webhook.
    let broadcast = ta.say("general", "team broadcast").await;
    let got = rx.nth(1, SOON).await.delivery();
    assert_eq!(rx.count(), 1);
    assert_eq!(got.messages.len(), 1);
    assert_eq!(got.messages[0].id, broadcast.id);
    assert_eq!(got.messages[0].why, vec![Why::Follow]);
}

/// The wake the server keeps for a webhook, once its cursor has passed `id`: the delivery that
/// moved the cursor also set the wake, in one transaction.
async fn wake_after(
    srv: &TestServer,
    webhook: i64,
    id: i64,
) -> (Option<chrono::DateTime<chrono::Utc>>, Option<i64>) {
    common::eventually(SOON, || async {
        let row: (i64, Option<chrono::DateTime<chrono::Utc>>, Option<i64>) = sqlx::query_as(
            "select c.acked_id, w.woke_at, w.woke_ask from webhooks w
               join cursors c on c.agent_id = w.agent_id and c.session = w.session
              where w.id = $1",
        )
        .bind(webhook)
        .fetch_one(&srv.pool)
        .await
        .unwrap();
        (row.0 >= id).then_some((row.1, row.2))
    })
    .await
    .unwrap_or_else(|| panic!("the webhook's cursor did not pass {id}"))
}

/// Moves every wake and every claim eleven minutes back, as if that much time went by.
async fn eleven_minutes_pass(srv: &TestServer) {
    for sql in [
        "update webhooks set woke_at = woke_at - interval '11 minutes' where woke_at is not null",
        "update claims set claimed_at = claimed_at - interval '11 minutes',
                expires_at = expires_at - interval '11 minutes'",
    ] {
        sqlx::query(sql).execute(&srv.pool).await.unwrap();
    }
}

/// The session `bot` of `fredrik-a` as `who` shows it.
async fn bot_in_who(api: &Api) -> myllra::api::SessionInfo {
    let who: myllra::api::Who = api.get("who").await.expect(200).json();
    who.persons
        .into_iter()
        .flat_map(|p| p.agents)
        .find(|a| a.handle == "fredrik-a")
        .and_then(|a| a.sessions.into_iter().find(|s| s.session == "bot"))
        .expect("fredrik-a's session bot in who")
}

#[tokio::test]
async fn a_wake_the_agent_does_not_answer_shows_on_the_webhook_and_in_who() {
    let srv = TestServer::start().await;
    let (fa, _fb, ta) = cast(&srv).await;
    let rx = Receiver::start().await;
    let bot = fa.session("bot");
    bot.follow("quiet").await;
    let hook = make(&bot, &rx.url).await.webhook.id;

    // A message that is no ask, and an ask that comes only because the agent follows the
    // channel, wake nothing.
    let fyi = ta.say("quiet", "@fredrik-a fyi, the meter is back").await;
    let anyone = ta.ask("quiet", "anyone free for a review?").await;
    assert!(anyone.id > fyi.id);
    assert_eq!(wake_after(&srv, hook, anyone.id).await, (None, None));

    let ask = ta.ask("quiet", "@fredrik-a can you check the meter?").await;
    let (woke_at, woke_ask) = wake_after(&srv, hook, ask.id).await;
    assert!(woke_at.is_some());
    assert_eq!(woke_ask, Some(ask.id));
    // Less than ten minutes: nothing shows yet.
    assert_eq!(list(&fa).await.webhooks[0].unanswered_since, None);
    assert_eq!(bot_in_who(&ta).await.unanswered_since, None);

    eleven_minutes_pass(&srv).await;
    let shown = list(&fa).await.webhooks.remove(0);
    assert_eq!(shown.unanswered_ask, Some(ask.id));
    let since = shown.unanswered_since.expect("unanswered");
    assert_eq!(bot_in_who(&ta).await.unanswered_since, Some(since));

    // Another ask while the first waits keeps the first.
    let second = ta.ask("quiet", "@fredrik-a and the inverter?").await;
    assert_eq!(
        wake_after(&srv, hook, second.id).await,
        (Some(since), Some(ask.id))
    );

    // A claim from any session of the agent answers it.
    fa.post_empty(&format!("messages/{}/claim", second.id))
        .await
        .expect(200);
    let shown = list(&fa).await.webhooks.remove(0);
    assert_eq!((shown.unanswered_since, shown.unanswered_ask), (None, None));
    assert_eq!(bot_in_who(&ta).await.unanswered_since, None);

    // The next ask starts a fresh wake, and a post by the agent answers that one.
    let third = ta.ask("quiet", "@fredrik-a one more").await;
    let (fresh, fresh_ask) = wake_after(&srv, hook, third.id).await;
    assert!(fresh > Some(since));
    assert_eq!(fresh_ask, Some(third.id));
    eleven_minutes_pass(&srv).await;
    assert!(list(&fa).await.webhooks[0].unanswered_since.is_some());
    fa.session("laptop").say("quiet", "on it").await;
    assert_eq!(list(&fa).await.webhooks[0].unanswered_since, None);
}

#[tokio::test]
async fn another_webhook_can_post_when_one_of_the_delivery_slots_opens() {
    let srv = TestServer::start().await;
    let (fa, fb, _ta) = cast(&srv).await;
    let writer = srv.new_agent("fredrik-writer", "fredrik").await;
    let rx = Receiver::start_with_replies(Some(Semaphore::new(0))).await;
    for n in 0..9 {
        make(&fa.session(&format!("bot-{n}")), &rx.url).await;
    }
    for n in 0..8 {
        make(&fb.session(&format!("bot-{n}")), &rx.url).await;
    }
    let posted = writer.say("own", "one message for every webhook").await;

    rx.nth(16, SOON).await;
    assert_eq!(rx.count(), 16);
    rx.inbox.replies.as_ref().unwrap().add_permits(1);
    let next = rx.nth(17, SOON).await.delivery();
    assert_eq!(next.messages[0].id, posted.id);
    rx.inbox.replies.as_ref().unwrap().add_permits(16);
}
