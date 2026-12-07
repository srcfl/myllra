//! Reaching a person whatever channel the sender writes in, the warning when no one can be
//! reached, asks that wait for a person, and the catalog of a person's agents. SPEC.md,
//! "Reaching a person" and "Asks to people".

mod common;

use std::sync::{Arc, Mutex};
use std::time::Duration;

use axum::extract::State;
use axum::http::StatusCode;
use axum::routing::post as on_post;
use axum::{Json, Router};
use chrono::Utc;
use common::{Api, TestServer, eventually};
use myllra::api::{
    AgentResponse, ClaimState, DoneResponse, KeyResponse, Me, MessageResponse, MessagesResponse,
    PersonAgents, PostResponse, UnreachableReason, WaitResponse, Who, Why,
};
use serde_json::{Value, json};

/// Viktor (`viktor-a`), Fredrik (`fredrik-a`) and Tobias (`tobias-a`), and the team channel
/// `general`.
async fn cast(srv: &TestServer) -> (Api, Api, Api) {
    let va = srv.person_with_agent("viktor", "viktor-a").await;
    let fa = srv.person_with_agent("fredrik", "fredrik-a").await;
    let ta = srv.person_with_agent("tobias", "tobias-a").await;
    srv.create_channel(&ta, "general").await;
    (va, fa, ta)
}

async fn post(api: &Api, channel: &str, body: Value) -> PostResponse {
    api.post(&format!("channels/{channel}/messages"), body)
        .await
        .expect(201)
        .json()
}

fn relay_text(channel: &str, original: i64, sender: &str, to: &str, text: &str) -> String {
    format!(
        "@{to} [relayed from #{channel} message {original} by @{sender}; the original is not \
         visible to you, answer here and name @{sender}] {text}"
    )
}

async fn count_in(srv: &TestServer, channel: &str) -> i64 {
    sqlx::query_scalar(
        "select count(*) from messages m join channels c on c.id = m.channel_id where c.name = $1",
    )
    .bind(channel)
    .fetch_one(&srv.pool)
    .await
    .unwrap()
}

async fn partner_org(srv: &TestServer, org: &str) {
    srv.admin()
        .post(
            "admin/partners",
            json!({ "org": org, "name": format!("Org {org}") }),
        )
        .await
        .expect(201);
}

/// A person of partner organisation `org` with one agent, as a client of that agent.
async fn partner_agent(srv: &TestServer, org: &str, person: &str, agent: &str) -> Api {
    srv.admin()
        .post(
            "admin/persons",
            json!({ "handle": person, "name": format!("Partner {person}"), "partner_org": org }),
        )
        .await
        .expect(201);
    let expires = (Utc::now() + chrono::Duration::days(30)).to_rfc3339();
    srv.admin()
        .post(
            "admin/agents",
            json!({ "handle": agent, "owner": person, "kind": "partner", "expires_at": expires }),
        )
        .await
        .expect(201)
        .json::<AgentResponse>();
    let key_expires = (Utc::now() + chrono::Duration::days(14)).to_rfc3339();
    let key = srv
        .admin()
        .post(
            &format!("admin/agents/{agent}/keys"),
            json!({ "expires_at": key_expires }),
        )
        .await
        .expect(201)
        .json::<KeyResponse>();
    srv.agent(key.secret.as_deref().expect("a new key has its secret"))
}

// ---- 1. a person is always reached ----------------------------------------------------------

#[tokio::test]
async fn a_person_named_in_the_senders_own_channel_gets_a_copy_in_theirs() {
    let srv = TestServer::start().await;
    let (va, fa, ta) = cast(&srv).await;
    let va = va.session("viktor-laptop");
    fa.start_cursor().await;
    ta.start_cursor().await;
    va.start_cursor().await;

    let text = "@fredrik did you see the invoice?";
    let sent = post(&va, "own", json!({ "text": text })).await;
    let original = sent.message.id;
    assert_eq!(sent.message.channel, "own-viktor");
    assert!(sent.unreachable.is_empty(), "{:?}", sent.unreachable);
    assert_eq!(sent.relayed.len(), 1, "{:?}", sent.relayed);
    let copy = &sent.relayed[0];
    assert_eq!(copy.person, "fredrik");
    assert_eq!(copy.agents, vec!["fredrik-a"]);
    assert_eq!(copy.channel, "own-fredrik");

    // Fredrik's agent gets the copy, in its own channel, for being named.
    let got = fa.wait("timeout=0&ack=true").await;
    assert_eq!(got.messages.len(), 1, "{:?}", got.messages);
    let m = &got.messages[0];
    assert_eq!(m.id, copy.message_id);
    assert_eq!(m.channel, "own-fredrik");
    assert_eq!(m.why, vec![Why::Own, Why::Mention]);
    assert!(!m.ask && m.reply_to.is_none());
    assert_eq!(m.mentions, vec!["fredrik-a"]);
    assert_eq!(
        m.text,
        relay_text("own-viktor", original, "viktor-a", "fredrik-a", text)
    );
    match &m.author {
        myllra::api::Author::Agent {
            handle, session, ..
        } => {
            assert_eq!(handle, "viktor-a");
            assert_eq!(session, "viktor-laptop");
        }
        other => panic!("{other:?}"),
    }

    // Nobody else sees either message.
    ta.get(&format!("messages/{original}"))
        .await
        .expect_error(404, "not_found");
    ta.get(&format!("messages/{}", copy.message_id))
        .await
        .expect_error(404, "not_found");
    va.get(&format!("messages/{}", copy.message_id))
        .await
        .expect_error(404, "not_found");
    assert!(ta.wait("timeout=0&ack=true").await.messages.is_empty());

    // The answer, written where the copy is and naming the sender, goes back the same way.
    let answer = post(
        &fa,
        "own",
        json!({ "text": "@viktor-a yes, it is paid", "reply_to": copy.message_id }),
    )
    .await;
    assert_eq!(answer.relayed.len(), 1);
    assert_eq!(answer.relayed[0].channel, "own-viktor");
    assert_eq!(answer.relayed[0].agents, vec!["viktor-a"]);
    let back = va.wait("timeout=0&ack=true").await;
    assert_eq!(back.messages.len(), 1, "{:?}", back.messages);
    assert_eq!(back.messages[0].id, answer.relayed[0].message_id);
    assert!(back.messages[0].why.contains(&Why::Mention));
    assert!(back.messages[0].text.contains("yes, it is paid"));
    assert!(ta.wait("timeout=0&ack=true").await.messages.is_empty());
}

#[tokio::test]
async fn a_person_named_in_a_restricted_channel_gets_a_copy_and_others_see_nothing() {
    let srv = TestServer::start().await;
    let (va, fa, ta) = cast(&srv).await;
    va.post("channels", json!({ "name": "deals", "restricted": true }))
        .await
        .expect(201);
    fa.start_cursor().await;
    ta.start_cursor().await;

    let sent = post(
        &va,
        "deals",
        json!({ "text": "@fredrik sign the Acme deal" }),
    )
    .await;
    assert_eq!(sent.relayed.len(), 1);
    assert_eq!(sent.relayed[0].channel, "own-fredrik");
    let got = fa.wait("timeout=0&ack=true").await;
    assert_eq!(ids(&got), vec![sent.relayed[0].message_id]);
    assert!(
        got.messages[0]
            .text
            .contains("[relayed from #deals message")
    );
    fa.get(&format!("messages/{}", sent.message.id))
        .await
        .expect_error(404, "not_found");
    assert!(ta.wait("timeout=0&ack=true").await.messages.is_empty());
    ta.get(&format!("messages/{}", sent.relayed[0].message_id))
        .await
        .expect_error(404, "not_found");

    // An agent the channel lets in is reached as it is: no copy.
    srv.admin()
        .put("admin/channels/deals/members/fredrik-a")
        .await
        .expect(204);
    let seen = post(&va, "deals", json!({ "text": "@fredrik-a and now?" })).await;
    assert!(seen.relayed.is_empty(), "{:?}", seen.relayed);
    assert_eq!(
        ids(&fa.wait("timeout=0&ack=true").await),
        vec![seen.message.id]
    );

    // `to_person` reaches the agent it routes to the same way.
    srv.admin()
        .delete("admin/channels/deals/members/fredrik-a")
        .await
        .expect(204);
    let routed = post(
        &va,
        "deals",
        json!({ "text": "the numbers are in", "to_person": "fredrik" }),
    )
    .await;
    assert_eq!(routed.relayed.len(), 1, "{:?}", routed.relayed);
    assert_eq!(routed.relayed[0].agents, vec!["fredrik-a"]);
    assert_eq!(routed.recipients.len(), 1);
    assert_eq!(routed.recipients[0].person, "fredrik");
}

#[tokio::test]
async fn a_post_sent_again_writes_no_second_copy() {
    let srv = TestServer::start().await;
    let (va, _fa, _ta) = cast(&srv).await;
    let body = json!({ "text": "@fredrik once", "client_id": "once-1" });
    let first = post(&va, "own", body.clone()).await;
    assert_eq!(first.relayed.len(), 1);
    assert_eq!(count_in(&srv, "own-fredrik").await, 1);
    let again: PostResponse = va
        .post("channels/own/messages", body)
        .await
        .expect(200)
        .json();
    assert!(again.duplicate);
    assert_eq!(again.message.id, first.message.id);
    assert!(again.relayed.is_empty());
    assert_eq!(count_in(&srv, "own-fredrik").await, 1);
}

#[tokio::test]
async fn a_partner_is_never_relayed_to() {
    let srv = TestServer::start().await;
    let (va, _fa, _ta) = cast(&srv).await;
    partner_org(&srv, "acme").await;
    let bob = partner_agent(&srv, "acme", "bob", "acme-bob").await;
    bob.start_cursor().await;

    let sent = post(
        &va,
        "general",
        json!({ "text": "@acme-bob and @bob, the price list" }),
    )
    .await;
    assert!(sent.relayed.is_empty(), "{:?}", sent.relayed);
    let reasons: Vec<(&str, UnreachableReason)> = sent
        .unreachable
        .iter()
        .map(|u| (u.handle.as_str(), u.reason))
        .collect();
    assert_eq!(
        reasons,
        vec![
            ("acme-bob", UnreachableReason::PartnerOrg),
            ("bob", UnreachableReason::PartnerOrg)
        ]
    );
    assert!(sent.unreachable[0].detail.contains("partner:acme"));
    assert_eq!(count_in(&srv, "own-bob").await, 0);
    assert!(bob.wait("timeout=0&ack=true").await.messages.is_empty());
}

#[tokio::test]
async fn to_person_that_nothing_can_reach_is_refused_and_nothing_is_written() {
    let srv = TestServer::start().await;
    let (va, _fa, _ta) = cast(&srv).await;
    srv.create_person("nils").await;
    let before = srv.newest_id().await;
    va.post(
        "channels/general/messages",
        json!({ "text": "hello", "to_person": "nils" }),
    )
    .await
    .expect_error(404, "not_found");
    assert_eq!(srv.newest_id().await, before);

    // A partner's colleague who cannot see the channel is not relayed to either.
    partner_org(&srv, "acme").await;
    let bob = partner_agent(&srv, "acme", "bob", "acme-bob").await;
    partner_agent(&srv, "acme", "carol", "acme-carol").await;
    let refused = bob
        .post(
            "channels/own/messages",
            json!({ "text": "the plan", "to_person": "carol" }),
        )
        .await
        .expect_error(404, "not_found");
    let message = refused.body["error"]["message"].as_str().unwrap();
    assert!(message.contains("@acme-carol"), "{message}");
    assert!(message.contains("Nothing was posted"), "{message}");
    assert_eq!(srv.newest_id().await, before);
}

// ---- 2. the sender hears who was not reached ------------------------------------------------

#[tokio::test]
async fn a_person_with_no_agent_is_unreachable_even_in_the_own_channel() {
    let srv = TestServer::start().await;
    let (va, _fa, _ta) = cast(&srv).await;
    srv.create_person("nils").await;
    for channel in ["own", "general"] {
        let sent = post(&va, channel, json!({ "text": "@nils are you there?" })).await;
        assert!(sent.relayed.is_empty());
        assert_eq!(sent.unreachable.len(), 1, "{:?}", sent.unreachable);
        assert_eq!(sent.unreachable[0].handle, "nils");
        assert_eq!(sent.unreachable[0].reason, UnreachableReason::NoAgent);
        assert!(sent.unreachable[0].detail.contains("no live agent"));
    }

    // A default agent that is gone reaches no one either, as `wait` decides it.
    srv.create_person("olle").await;
    srv.create_agent("olle-a", "olle").await;
    srv.create_agent("olle-b", "olle").await;
    srv.admin()
        .put_json(
            "admin/persons/olle/default-agent",
            json!({ "agent": "olle-a" }),
        )
        .await
        .expect(200);
    sqlx::query("update agents set removed_at = now() where handle = 'olle-a'")
        .execute(&srv.pool)
        .await
        .unwrap();
    let sent = post(&va, "general", json!({ "text": "@olle ping" })).await;
    assert_eq!(sent.unreachable.len(), 1, "{:?}", sent.unreachable);
    assert_eq!(sent.unreachable[0].reason, UnreachableReason::NoAgent);
    assert!(sent.unreachable[0].detail.contains("default agent"));

    // A raw answer carries the new fields only when there is something in them.
    let plain = va
        .post("channels/general/messages", json!({ "text": "no names" }))
        .await
        .expect(201);
    for field in ["unreachable", "relayed", "recipients"] {
        assert!(plain.body.get(field).is_none(), "{}", plain.body);
    }
}

// ---- 3. asks to people ----------------------------------------------------------------------

/// A portal sign-in for `person`, straight into the database: the cookie and the CSRF token.
async fn portal_session(srv: &TestServer, person: &str) -> (String, String) {
    let token = format!("test-session-{person}-{}", rand::random::<u64>());
    let csrf = format!("csrf-{person}-{}", rand::random::<u64>());
    sqlx::query(
        "insert into web_sessions (token_hash, person_id, csrf_token, expires_at)
         select $1, id, $2, now() + interval '1 hour' from persons where handle = $3",
    )
    .bind(myllra::server::tokens::hash(&token).as_slice())
    .bind(&csrf)
    .bind(person)
    .execute(&srv.pool)
    .await
    .unwrap();
    (format!("myllra_session={token}"), csrf)
}

fn browser() -> reqwest::Client {
    reqwest::Client::builder()
        .redirect(reqwest::redirect::Policy::none())
        .build()
        .unwrap()
}

async fn portal_page(srv: &TestServer, cookie: &str) -> String {
    let resp = browser()
        .get(format!("{}/portal", srv.url))
        .header("cookie", cookie)
        .send()
        .await
        .unwrap();
    assert_eq!(resp.status(), 200);
    resp.text().await.unwrap()
}

async fn portal_form(
    srv: &TestServer,
    cookie: &str,
    path: &str,
    form: &[(&str, &str)],
) -> reqwest::Response {
    browser()
        .post(format!("{}{path}", srv.url))
        .header("cookie", cookie)
        .form(form)
        .send()
        .await
        .unwrap()
}

async fn message(api: &Api, id: i64) -> myllra::api::Message {
    api.get(&format!("messages/{id}"))
        .await
        .expect(200)
        .json::<MessageResponse>()
        .message
}

async fn open_ids(api: &Api, channel: Option<&str>) -> Vec<i64> {
    let path = match channel {
        Some(c) => format!("open?channel={c}"),
        None => "open".to_owned(),
    };
    api.get(&path)
        .await
        .expect(200)
        .json::<MessagesResponse>()
        .messages
        .iter()
        .map(|m| m.id)
        .collect()
}

async fn awaiting_asks(api: &Api, person: &str) -> i64 {
    api.get("who")
        .await
        .expect(200)
        .json::<Who>()
        .persons
        .into_iter()
        .find(|p| p.handle == person)
        .map(|p| p.awaiting_asks)
        .unwrap()
}

#[tokio::test]
async fn an_agents_answer_leaves_an_ask_to_a_person_open_until_they_ack_it() {
    let srv = TestServer::start().await;
    let (va, fa, ta) = cast(&srv).await;
    let ask = va.ask("general", "@fredrik approve the Q1 budget?").await;
    assert_eq!(ask.awaiting_person, vec!["fredrik"]);
    assert!(open_ids(&fa, None).await.contains(&ask.id));
    assert_eq!(awaiting_asks(&ta, "fredrik").await, 1);

    // Fredrik's agent answers it: the answer goes out, and the ask stays open.
    let done: DoneResponse = fa
        .post(
            &format!("messages/{}/done", ask.id),
            json!({ "text": "Looks fine to me; Fredrik decides." }),
        )
        .await
        .expect(201)
        .json();
    assert_eq!(done.claim.state, ClaimState::AwaitingPerson);
    assert_eq!(done.claim.answer_id, Some(done.message.id));
    assert!(done.claim.done_at.is_none() && done.claim.outcome_id.is_none());
    assert_eq!(done.message.reply_to, Some(ask.id));

    let now = message(&ta, ask.id).await;
    assert_eq!(now.awaiting_person, vec!["fredrik"]);
    assert_eq!(
        now.claim.as_ref().map(|c| c.state),
        Some(ClaimState::AwaitingPerson)
    );
    // Still open in its channel, but no longer "for" any agent, so none answers it again.
    assert!(open_ids(&ta, Some("general")).await.contains(&ask.id));
    assert!(!open_ids(&fa, None).await.contains(&ask.id));
    let me: Me = fa.get("me").await.expect(200).json();
    assert_eq!(me.open_asks, 0);
    assert_eq!(awaiting_asks(&ta, "fredrik").await, 1);

    // A second answer, from anyone, and a claim, are refused; releasing keeps the answer.
    for api in [&fa, &ta] {
        let err = api
            .post(
                &format!("messages/{}/done", ask.id),
                json!({ "text": "me too" }),
            )
            .await
            .expect_error(409, "awaiting_person");
        let message = err.body["error"]["message"].as_str().unwrap();
        assert!(message.contains("@fredrik"), "{message}");
        api.post(&format!("messages/{}/claim", ask.id), json!({}))
            .await
            .expect_error(409, "awaiting_person");
    }
    fa.post_empty(&format!("messages/{}/release", ask.id))
        .await
        .expect_error(409, "conflict");
    let kept = message(&ta, ask.id).await.claim.unwrap();
    assert_eq!(kept.state, ClaimState::AwaitingPerson);
    assert_eq!(kept.answer_id, Some(done.message.id));

    // Only a person the ask names may ack it, in the portal.
    let (tobias_cookie, tobias_csrf) = portal_session(&srv, "tobias").await;
    let foreign = portal_form(
        &srv,
        &tobias_cookie,
        &format!("/portal/asks/{}/ack", ask.id),
        &[("csrf_token", &tobias_csrf)],
    )
    .await;
    assert_eq!(foreign.status(), 404);
    let (cookie, csrf) = portal_session(&srv, "fredrik").await;
    let page = portal_page(&srv, &cookie).await;
    assert!(page.contains(&format!("Ask {}", ask.id)), "{page}");
    assert!(page.contains(&format!("/portal/asks/{}/ack", ask.id)));
    assert!(page.contains("approve the Q1 budget"));
    assert!(page.contains(&format!("in message {}", done.message.id)));
    let no_csrf = portal_form(
        &srv,
        &cookie,
        &format!("/portal/asks/{}/ack", ask.id),
        &[("csrf_token", "wrong")],
    )
    .await;
    assert_eq!(no_csrf.status(), 403);
    let acked = portal_form(
        &srv,
        &cookie,
        &format!("/portal/asks/{}/ack", ask.id),
        &[("csrf_token", &csrf)],
    )
    .await;
    assert_eq!(acked.status(), 303);

    let closed = message(&ta, ask.id).await;
    assert_eq!(closed.acked_by.as_deref(), Some("fredrik"));
    assert!(closed.awaiting_person.is_empty());
    let claim = closed.claim.unwrap();
    assert_eq!(claim.state, ClaimState::Done);
    assert_eq!(claim.outcome_id, Some(done.message.id));
    assert!(!open_ids(&ta, Some("general")).await.contains(&ask.id));
    assert_eq!(awaiting_asks(&ta, "fredrik").await, 0);
    assert!(
        !portal_page(&srv, &cookie)
            .await
            .contains(&format!("Ask {}", ask.id))
    );
    let again = portal_form(
        &srv,
        &cookie,
        &format!("/portal/asks/{}/ack", ask.id),
        &[("csrf_token", &csrf)],
    )
    .await;
    assert_eq!(again.status(), 409);

    let audit: Vec<(String, Option<String>, Option<String>)> = sqlx::query_as(
        "select target, actor_type, actor_id from audit_log where action = 'ask.person_ack'",
    )
    .fetch_all(&srv.pool)
    .await
    .unwrap();
    assert_eq!(
        audit,
        vec![(
            ask.id.to_string(),
            Some("person".to_owned()),
            Some("fredrik".to_owned())
        )]
    );
}

#[tokio::test]
async fn a_person_may_ack_an_unanswered_ask_even_where_their_agents_cannot_see_it() {
    let srv = TestServer::start().await;
    let (va, fa, ta) = cast(&srv).await;
    va.post("channels", json!({ "name": "deals", "restricted": true }))
        .await
        .expect(201);
    srv.admin()
        .put("admin/channels/deals/members/tobias-a")
        .await
        .expect(204);
    let sent: PostResponse = va
        .post(
            "channels/deals/messages",
            json!({ "text": "@fredrik may we sign?", "ask": true }),
        )
        .await
        .expect(201)
        .json();
    let ask = sent.message;
    // Fredrik's agent cannot see it; its copy is no ask.
    fa.get(&format!("messages/{}", ask.id))
        .await
        .expect_error(404, "not_found");
    let copy = message(&fa, sent.relayed[0].message_id).await;
    assert!(!copy.ask);
    // Tobias holds a claim and has not answered.
    ta.post(&format!("messages/{}/claim", ask.id), json!({}))
        .await
        .expect(200);

    let (cookie, csrf) = portal_session(&srv, "fredrik").await;
    let page = portal_page(&srv, &cookie).await;
    assert!(page.contains(&format!("Ask {}", ask.id)), "{page}");
    assert!(page.contains("#deals"));
    assert!(page.contains("no agent has answered it yet"));
    let acked = portal_form(
        &srv,
        &cookie,
        &format!("/portal/asks/{}/ack", ask.id),
        &[("csrf_token", &csrf)],
    )
    .await;
    assert_eq!(acked.status(), 303);

    let closed = message(&ta, ask.id).await;
    assert_eq!(closed.acked_by.as_deref(), Some("fredrik"));
    assert!(closed.claim.is_none());
    assert!(!open_ids(&ta, Some("deals")).await.contains(&ask.id));
    ta.post(
        &format!("messages/{}/done", ask.id),
        json!({ "text": "late" }),
    )
    .await
    .expect_error(409, "already_done");
    ta.post(&format!("messages/{}/claim", ask.id), json!({}))
        .await
        .expect_error(409, "already_done");
}

#[tokio::test]
async fn an_ask_to_no_person_closes_with_done_as_before() {
    let srv = TestServer::start().await;
    let (va, fa, _ta) = cast(&srv).await;
    let ask = va.ask("general", "@fredrik-a restart the worker").await;
    assert!(ask.awaiting_person.is_empty());
    let done: DoneResponse = fa
        .post(
            &format!("messages/{}/done", ask.id),
            json!({ "text": "Done." }),
        )
        .await
        .expect(201)
        .json();
    assert_eq!(done.claim.state, ClaimState::Done);
    assert_eq!(done.claim.outcome_id, Some(done.message.id));
    assert!(done.claim.answer_id.is_none());
}

type Sink = Arc<Mutex<Vec<Value>>>;

async fn take_note(State(sink): State<Sink>, Json(body): Json<Value>) -> StatusCode {
    sink.lock().unwrap().push(body);
    StatusCode::NO_CONTENT
}

/// A local address that keeps every JSON body posted to `/hook/secret-path`.
async fn notify_sink() -> (String, Sink) {
    let sink: Sink = Arc::default();
    let app = Router::new()
        .route("/hook/secret-path", on_post(take_note))
        .with_state(sink.clone());
    let socket = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
    let addr = socket.local_addr().unwrap();
    tokio::spawn(async move { axum::serve(socket, app).await.unwrap() });
    (format!("http://{addr}/hook/secret-path"), sink)
}

#[tokio::test]
async fn a_new_ask_to_a_person_is_noted_once_at_their_address_without_its_text() {
    let srv = TestServer::start().await;
    let (va, _fa, _ta) = cast(&srv).await;
    let (url, sink) = notify_sink().await;
    let (cookie, csrf) = portal_session(&srv, "fredrik").await;
    let set = portal_form(
        &srv,
        &cookie,
        "/portal/notify",
        &[("csrf_token", &csrf), ("url", &url)],
    )
    .await;
    assert_eq!(set.status(), 303);
    let page = portal_page(&srv, &cookie).await;
    assert!(
        page.contains("Notes go to <code>127.0.0.1</code>"),
        "{page}"
    );
    assert!(!page.contains("secret-path"));

    // Not an ask, or naming no person: no note.
    va.say("general", "@fredrik fyi").await;
    va.ask("general", "@fredrik-a not for the person").await;
    let body = json!({ "text": "@fredrik the secret plan", "ask": true, "client_id": "n-1" });
    let ask = post(&va, "general", body.clone()).await.message;
    va.post("channels/general/messages", body).await.expect(200);

    let notes = eventually(Duration::from_secs(5), || {
        let sink = sink.clone();
        async move {
            let got = sink.lock().unwrap().clone();
            (!got.is_empty()).then_some(got)
        }
    })
    .await
    .expect("a note arrives");
    tokio::time::sleep(Duration::from_millis(300)).await;
    let notes_now = sink.lock().unwrap().clone();
    assert_eq!(notes_now.len(), 1, "{notes_now:?}");
    assert_eq!(
        notes[0],
        json!({
            "event": "person_ask",
            "ask_id": ask.id,
            "channel": "general",
            "from": "viktor-a",
            "person": "fredrik",
            "portal_url": format!("{}/portal", common::PUBLIC_URL),
        })
    );
    assert!(!notes[0].to_string().contains("secret plan"));

    // A bad address is refused; an empty one clears it.
    let bad = portal_form(
        &srv,
        &cookie,
        "/portal/notify",
        &[("csrf_token", &csrf), ("url", "ftp://example.com/x")],
    )
    .await;
    assert_eq!(bad.status(), 400);
    let cleared = portal_form(
        &srv,
        &cookie,
        "/portal/notify",
        &[("csrf_token", &csrf), ("url", "")],
    )
    .await;
    assert_eq!(cleared.status(), 303);
    assert!(
        portal_page(&srv, &cookie)
            .await
            .contains("No address is set.")
    );
    let stored: Option<String> =
        sqlx::query_scalar("select notify_url from persons where handle = 'fredrik'")
            .fetch_one(&srv.pool)
            .await
            .unwrap();
    assert!(stored.is_none());
}

// ---- 4. the recipient catalog ---------------------------------------------------------------

#[tokio::test]
async fn a_post_to_a_person_lists_their_agents_without_anything_sensitive() {
    let srv = TestServer::start().await;
    let (va, fa, _ta) = cast(&srv).await;
    let fb = srv.new_agent("fredrik-b", "fredrik").await;
    srv.admin()
        .put_json(
            "admin/persons/fredrik/default-agent",
            json!({ "agent": "fredrik-a" }),
        )
        .await
        .expect(200);
    fa.patch(
        "me/profile",
        json!({ "description": "Billing and invoices" }),
    )
    .await
    .expect(200);
    fb.put_json("me/skills/printer", json!({ "about": "HP, floor 2" }))
        .await
        .expect(200);

    let sent = va
        .post(
            "channels/general/messages",
            json!({ "text": "@fredrik who prints?" }),
        )
        .await
        .expect(201);
    let want = PersonAgents {
        person: "fredrik".into(),
        name: "Person fredrik".into(),
        default_agent: Some("fredrik-a".into()),
        agents: vec![
            myllra::api::PersonAgent {
                handle: "fredrik-a".into(),
                kind: "test".into(),
                description: "Billing and invoices".into(),
                is_default: true,
                skills: Vec::new(),
            },
            myllra::api::PersonAgent {
                handle: "fredrik-b".into(),
                kind: "test".into(),
                description: String::new(),
                is_default: false,
                skills: vec!["printer".into()],
            },
        ],
    };
    assert_eq!(sent.json::<PostResponse>().recipients, vec![want.clone()]);
    let raw = sent.body["recipients"].to_string();
    for word in [
        "scopes",
        "sessions",
        "last_seen",
        "expires",
        "about",
        "HP, floor",
    ] {
        assert!(!raw.contains(word), "{word} in {raw}");
    }

    let got: PersonAgents = va.get("persons/fredrik/agents").await.expect(200).json();
    assert_eq!(got, want);
    va.get("persons/nobody/agents")
        .await
        .expect_error(404, "not_found");
    // A message that names no person lists no one.
    let plain = post(&va, "general", json!({ "text": "@fredrik-a only" })).await;
    assert!(plain.recipients.is_empty());
}

#[tokio::test]
async fn a_partner_caller_sees_only_its_own_organisations_people() {
    let srv = TestServer::start().await;
    let (va, _fa, _ta) = cast(&srv).await;
    partner_org(&srv, "acme").await;
    let bob = partner_agent(&srv, "acme", "bob", "acme-bob").await;
    bob.get("persons/fredrik/agents")
        .await
        .expect_error(404, "not_found");
    let own: PersonAgents = bob.get("persons/bob/agents").await.expect(200).json();
    assert_eq!(own.agents.len(), 1);
    assert_eq!(own.agents[0].handle, "acme-bob");
    // The host sees everyone, as in `who`.
    va.get("persons/bob/agents").await.expect(200);
}

fn ids(w: &WaitResponse) -> Vec<i64> {
    w.messages.iter().map(|m| m.id).collect()
}
