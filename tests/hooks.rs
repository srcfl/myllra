//! Hooks: making them, posting to them, and the rules on what a post becomes.

mod common;

use common::{Api, TestServer};
use myllra::api::{
    Author, HookResponse, HooksResponse, IncomingResponse, Message, MessagesResponse, Why,
};
use serde_json::json;

/// Fredrik's agent, the channel `alarms`, and a hook `grafana` on it. Returns the hook's path.
async fn setup(srv: &TestServer) -> (Api, String) {
    let fa = srv.person_with_agent("fredrik", "fredrik-a").await;
    srv.create_channel(&fa, "alarms").await;
    let hook: HookResponse = fa
        .post("channels/alarms/hooks", json!({ "name": "grafana" }))
        .await
        .expect(201)
        .json();
    let path = TestServer::hook_path(hook.hook.url.as_deref().unwrap());
    (fa, path)
}

async fn last_message(api: &Api, channel: &str) -> Message {
    let read: MessagesResponse = api
        .get(&format!("channels/{channel}/messages?limit=1"))
        .await
        .expect(200)
        .json();
    read.messages.into_iter().next().expect("a message")
}

#[tokio::test]
async fn making_and_listing_hooks() {
    let srv = TestServer::start().await;
    let fa = srv.person_with_agent("fredrik", "fredrik-a").await;
    let ta = srv.person_with_agent("tobias", "tobias-a").await;
    srv.create_channel(&fa, "alarms").await;

    let made: HookResponse = fa
        .post("channels/alarms/hooks", json!({ "name": "grafana" }))
        .await
        .expect(201)
        .json();
    let url = made.hook.url.as_deref().unwrap();
    assert!(url.starts_with(&format!("{}/in/myllra_in_", common::PUBLIC_URL)));
    assert_eq!(
        url.len(),
        common::PUBLIC_URL.len() + "/in/myllra_in_".len() + 43
    );
    assert!(made.hook.ask);
    assert_eq!(made.hook.created_by, "fredrik-a");
    assert_eq!(made.hook.channel, "alarms");

    fa.post(
        "channels/alarms/hooks",
        json!({ "name": "deploys", "ask": false }),
    )
    .await
    .expect(201);
    fa.post("channels/alarms/hooks", json!({ "name": "grafana" }))
        .await
        .expect_error(409, "conflict");
    fa.post("channels/alarms/hooks", json!({ "name": "Bad Name" }))
        .await
        .expect_error(400, "invalid");
    ta.post("channels/own-fredrik/hooks", json!({ "name": "x" }))
        .await
        .expect_error(404, "not_found");

    let list: HooksResponse = ta.get("channels/alarms/hooks").await.expect(200).json();
    let names: Vec<&str> = list.hooks.iter().map(|h| h.name.as_str()).collect();
    assert_eq!(names, vec!["grafana", "deploys"]);
    assert!(list.hooks.iter().all(|h| h.url.is_none()));
    assert!(!list.hooks.is_empty());
    assert!(!serde_json::to_string(&list).unwrap().contains("myllra_in_"));
}

#[tokio::test]
async fn each_body_shape_becomes_text() {
    let srv = TestServer::start().await;
    let (fa, path) = setup(&srv).await;
    let hook = srv.anon();
    let cases: Vec<(&str, String)> = vec![
        (r#"{"text": "from text"}"#, "from text".into()),
        (
            r#"{"content": "from content", "username": "x"}"#,
            "from content".into(),
        ),
        (r#"{"message": "from message"}"#, "from message".into()),
        (
            r#"{"alert": "cpu", "value": 97}"#,
            "{\n  \"alert\": \"cpu\",\n  \"value\": 97\n}".into(),
        ),
        ("[1, 2]", "[\n  1,\n  2\n]".into()),
        (
            "Disk on db-1 is 91 % full.",
            "Disk on db-1 is 91 % full.".into(),
        ),
    ];
    for (body, want) in cases {
        let resp = hook.post_raw(&path, body).await.expect(201);
        let got: IncomingResponse = resp.json();
        assert!(!got.duplicate);
        let m = last_message(&fa, "alarms").await;
        assert_eq!(m.id, got.id);
        assert_eq!(m.text, want, "body {body}");
        assert!(m.ask);
        assert_eq!(
            m.author,
            Author::Hook {
                name: "grafana".into(),
                owner: "fredrik".into(),
            }
        );
    }
    hook.post_raw(&path, vec![0xff, 0xfe, 0x41])
        .await
        .expect_error(400, "invalid");
    hook.post_raw(&path, "").await.expect_error(400, "invalid");
    hook.post_raw(&path, r#"{"text": ""}"#)
        .await
        .expect_error(400, "invalid");
}

#[tokio::test]
async fn a_hook_that_is_no_ask_posts_plain_messages() {
    let srv = TestServer::start().await;
    let fa = srv.person_with_agent("fredrik", "fredrik-a").await;
    srv.create_channel(&fa, "deploys").await;
    let hook: HookResponse = fa
        .post(
            "channels/deploys/hooks",
            json!({ "name": "ci", "ask": false }),
        )
        .await
        .expect(201)
        .json();
    let path = TestServer::hook_path(hook.hook.url.as_deref().unwrap());
    // The body cannot make it an ask.
    srv.anon()
        .post_raw(&path, r#"{"text": "deployed", "ask": true}"#)
        .await
        .expect(201);
    assert!(!last_message(&fa, "deploys").await.ask);
}

#[tokio::test]
async fn long_text_is_cut_on_a_character_boundary() {
    let srv = TestServer::start().await;
    let (fa, path) = setup(&srv).await;
    let body = "é".repeat(20_000); // 40 000 bytes: inside 64 KiB, over 16 KiB.
    srv.anon().post_raw(&path, body).await.expect(201);
    let m = last_message(&fa, "alarms").await;
    assert!(m.text.len() <= 16 * 1024);
    assert!(m.text.ends_with("… [cut]"));
    assert!(m.text.trim_end_matches("… [cut]").chars().all(|c| c == 'é'));

    srv.anon()
        .post_raw(&path, "x".repeat(64 * 1024 + 1))
        .await
        .expect_error(413, "too_large");
}

#[tokio::test]
async fn secrets_in_a_hook_post_are_masked_and_the_post_is_kept() {
    let srv = TestServer::start().await;
    let (fa, path) = setup(&srv).await;
    let secret = "xoxb-1234567890-1234567890123-AbCdEfGhIjKl";
    srv.anon()
        .post_raw(&path, format!("bot token {secret} leaked"))
        .await
        .expect(201);
    let m = last_message(&fa, "alarms").await;
    assert_eq!(m.text, "bot token [secret removed] leaked");
}

#[tokio::test]
async fn a_key_dedups_while_the_ask_is_open() {
    let srv = TestServer::start().await;
    let (fa, path) = setup(&srv).await;
    let hook = srv.anon();
    let first: IncomingResponse = hook
        .post_raw(&path, r#"{"text": "disk full", "key": "disk-db-1"}"#)
        .await
        .expect(201)
        .json();
    let again: IncomingResponse = hook
        .post_raw(&path, r#"{"text": "disk still full", "key": "disk-db-1"}"#)
        .await
        .expect(200)
        .json();
    assert!(again.duplicate);
    assert_eq!(again.id, first.id);
    // The key may come in the query too.
    let by_query: IncomingResponse = hook
        .post_raw(&format!("{path}?key=disk-db-1"), "disk full")
        .await
        .expect(200)
        .json();
    assert_eq!(by_query.id, first.id);
    // Another key is another alarm.
    let other: IncomingResponse = hook
        .post_raw(&format!("{path}?key=cpu"), "cpu high")
        .await
        .expect(201)
        .json();
    assert_ne!(other.id, first.id);

    // Once the ask is done, the same key makes a fresh message.
    fa.post(
        &format!("messages/{}/done", first.id),
        json!({ "text": "cleared" }),
    )
    .await
    .expect(201);
    let fresh: IncomingResponse = hook
        .post_raw(&path, r#"{"text": "disk full again", "key": "disk-db-1"}"#)
        .await
        .expect(201)
        .json();
    assert!(!fresh.duplicate);
    assert!(fresh.id > first.id);

    hook.post_raw(&format!("{path}?key="), "x")
        .await
        .expect_error(400, "invalid");
}

#[tokio::test]
async fn unknown_and_revoked_tokens_are_404() {
    let srv = TestServer::start().await;
    let (fa, path) = setup(&srv).await;
    let fb = srv.new_agent("fredrik-b", "fredrik").await;
    let ta = srv.person_with_agent("tobias", "tobias-a").await;
    srv.anon()
        .post_raw("/in/myllra_in_nothing-here", "x")
        .await
        .expect_error(404, "not_found");

    let list: HooksResponse = fa.get("channels/alarms/hooks").await.expect(200).json();
    let id = list.hooks[0].id;
    // Another person's agent may not revoke it.
    ta.delete(&format!("hooks/{id}"))
        .await
        .expect_error(403, "forbidden");
    // Another agent of the same person may.
    fb.delete(&format!("hooks/{id}")).await.expect(204);
    fa.delete(&format!("hooks/{id}"))
        .await
        .expect_error(404, "not_found");
    srv.anon()
        .post_raw(&path, "x")
        .await
        .expect_error(404, "not_found");
    let list: HooksResponse = fa.get("channels/alarms/hooks").await.expect(200).json();
    assert!(list.hooks.is_empty());
    // The name is free again.
    fa.post("channels/alarms/hooks", json!({ "name": "grafana" }))
        .await
        .expect(201);
}

#[tokio::test]
async fn a_hook_in_an_own_channel_is_hidden_from_others() {
    let srv = TestServer::start().await;
    let fa = srv.person_with_agent("fredrik", "fredrik-a").await;
    let ta = srv.person_with_agent("tobias", "tobias-a").await;
    let hook: HookResponse = fa
        .post("channels/own/hooks", json!({ "name": "mine" }))
        .await
        .expect(201)
        .json();
    ta.delete(&format!("hooks/{}", hook.hook.id))
        .await
        .expect_error(404, "not_found");
}

#[tokio::test]
async fn the_61st_post_in_a_minute_is_429() {
    let srv = TestServer::start().await;
    let (_, path) = setup(&srv).await;
    let hook = srv.anon();
    for i in 0..60 {
        hook.post_raw(&path, format!("alarm {i}")).await.expect(201);
    }
    let resp = hook
        .post_raw(&path, "one too many")
        .await
        .expect_error(429, "rate_limited");
    let retry: u64 = resp.header("retry-after").unwrap().parse().unwrap();
    assert!((1..=60).contains(&retry));
}

#[tokio::test]
async fn mentions_in_a_hook_post_work() {
    let srv = TestServer::start().await;
    let (_, path) = setup(&srv).await;
    let ta = srv.person_with_agent("tobias", "tobias-a").await;
    ta.start_cursor().await;
    let posted: IncomingResponse = srv
        .anon()
        .post_raw(&path, "@tobias please look")
        .await
        .expect(201)
        .json();
    let got = ta.wait("timeout=0").await;
    assert_eq!(got.messages.len(), 1);
    assert_eq!(got.messages[0].id, posted.id);
    assert_eq!(got.messages[0].mentions, vec!["tobias"]);
    assert_eq!(got.messages[0].why, vec![Why::Mention]);
}

#[tokio::test]
async fn a_hook_works_after_the_agent_that_made_it_is_removed() {
    let srv = TestServer::start().await;
    let (_, path) = setup(&srv).await;
    let fb = srv.new_agent("fredrik-b", "fredrik").await;
    srv.admin()
        .delete("admin/agents/fredrik-a")
        .await
        .expect(204);
    let posted: IncomingResponse = srv
        .anon()
        .post_raw(&path, "still here")
        .await
        .expect(201)
        .json();
    let m = last_message(&fb, "alarms").await;
    assert_eq!(m.id, posted.id);
    assert_eq!(
        m.author,
        Author::Hook {
            name: "grafana".into(),
            owner: "fredrik".into(),
        }
    );
}

#[tokio::test(flavor = "multi_thread", worker_threads = 4)]
async fn two_posts_with_the_same_key_at_once_make_one_message() {
    let srv = TestServer::start().await;
    let (fa, path) = setup(&srv).await;
    let mut set = tokio::task::JoinSet::new();
    for i in 0..2 {
        let hook = srv.anon();
        let path = path.clone();
        set.spawn(async move {
            hook.post_raw(&path, format!(r#"{{"text": "disk {i}", "key": "disk"}}"#))
                .await
        });
    }
    let mut answers = Vec::new();
    while let Some(resp) = set.join_next().await {
        answers.push(resp.unwrap());
    }
    let mut statuses: Vec<u16> = answers.iter().map(|r| r.status).collect();
    statuses.sort_unstable();
    assert_eq!(statuses, vec![200, 201]);
    let a: IncomingResponse = answers[0].json();
    let b: IncomingResponse = answers[1].json();
    assert_eq!(a.id, b.id);
    let read: MessagesResponse = fa.get("channels/alarms/messages").await.expect(200).json();
    assert_eq!(read.messages.len(), 1);
}

#[tokio::test]
async fn a_nul_in_a_hook_post_is_replaced_and_a_nul_in_the_key_is_refused() {
    let srv = TestServer::start().await;
    let (fa, path) = setup(&srv).await;
    srv.anon()
        .post_raw(&path, r#"{"text": "a\u0000b"}"#)
        .await
        .expect(201);
    assert_eq!(last_message(&fa, "alarms").await.text, "a\u{FFFD}b");
    srv.anon()
        .post_raw(&path, r#"{"text": "x", "key": "a\u0000"}"#)
        .await
        .expect_error(400, "invalid");
}
