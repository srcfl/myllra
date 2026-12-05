//! Posting, reading, paging, channels, mentions, the secret guard and `client_id`.

mod common;

use common::TestServer;
use myllra::api::{
    Author, ChannelKind, ChannelsResponse, ErrorBody, MessageResponse, MessagesResponse,
    PostResponse,
};
use serde_json::json;

fn ids(resp: &MessagesResponse) -> Vec<i64> {
    resp.messages.iter().map(|m| m.id).collect()
}

#[tokio::test]
async fn post_then_read_oldest_first() {
    let srv = TestServer::start().await;
    let fredrik = srv.person_with_agent("fredrik", "fredrik-claude").await;
    srv.create_channel(&fredrik, "general").await;

    let resp = fredrik
        .session("mac/myllra")
        .post("channels/general/messages", json!({ "text": "  hello  " }))
        .await
        .expect(201);
    let posted: PostResponse = resp.json();
    assert!(!posted.duplicate);
    assert!(posted.unknown_mentions.is_empty());
    let m = posted.message;
    assert_eq!(m.channel, "general");
    assert_eq!(m.text, "  hello  ", "whitespace stays");
    assert!(!m.ask && !m.redacted && m.claim.is_none() && m.reply_to.is_none());
    assert_eq!(
        m.author,
        Author::Agent {
            handle: "fredrik-claude".into(),
            name: "fredrik-claude".into(),
            owner: "fredrik".into(),
            session: "mac/myllra".into(),
            partner_org: None,
        }
    );

    fredrik.say("general", "two").await;
    fredrik.say("general", "three").await;
    let read: MessagesResponse = fredrik
        .get("channels/general/messages")
        .await
        .expect(200)
        .json();
    let texts: Vec<&str> = read.messages.iter().map(|m| m.text.as_str()).collect();
    assert_eq!(texts, vec!["  hello  ", "two", "three"]);
    let got = ids(&read);
    assert!(got.windows(2).all(|w| w[0] < w[1]));
}

#[tokio::test]
async fn paging_with_after_before_and_limit() {
    let srv = TestServer::start().await;
    let a = srv.person_with_agent("fredrik", "fredrik-claude").await;
    srv.create_channel(&a, "general").await;
    let mut all = Vec::new();
    for i in 0..10 {
        all.push(a.say("general", &format!("m{i}")).await.id);
    }
    let read = |q: String| {
        let a = a.clone();
        async move {
            a.get(&format!("channels/general/messages?{q}"))
                .await
                .expect(200)
                .json::<MessagesResponse>()
        }
    };

    // Newest three, oldest first.
    assert_eq!(ids(&read("limit=3".into()).await), all[7..10]);
    // Right after a message.
    assert_eq!(
        ids(&read(format!("after={}&limit=3", all[2])).await),
        all[3..6]
    );
    // The newest ones below a message.
    assert_eq!(
        ids(&read(format!("before={}&limit=2", all[5])).await),
        all[3..5]
    );
    // Both: starts right after `after`, stays below `before`.
    assert_eq!(
        ids(&read(format!("after={}&before={}&limit=50", all[1], all[5])).await),
        all[2..5]
    );
    assert_eq!(
        ids(&read(format!("after={}&before={}&limit=2", all[1], all[8])).await),
        all[2..4]
    );
    // Past the end.
    assert!(read(format!("after={}", all[9])).await.messages.is_empty());
    // Default limit covers all ten.
    assert_eq!(ids(&read(String::new()).await), all);

    for bad in ["limit=0", "limit=201", "limit=abc", "after=x"] {
        a.get(&format!("channels/general/messages?{bad}"))
            .await
            .expect_error(400, "invalid");
    }
}

#[tokio::test]
async fn another_persons_own_channel_does_not_exist_for_you() {
    let srv = TestServer::start().await;
    let fredrik = srv.person_with_agent("fredrik", "fredrik-claude").await;
    let fredrik2 = srv.new_agent("fredrik-codex", "fredrik").await;
    let tobias = srv.person_with_agent("tobias", "tobias-claude").await;

    let m = fredrik.say("own", "only for fredrik's agents").await;
    assert_eq!(m.channel, "own-fredrik");

    // Fredrik's other agent sees it, by alias and by name.
    let read: MessagesResponse = fredrik2
        .get("channels/own/messages")
        .await
        .expect(200)
        .json();
    assert_eq!(ids(&read), vec![m.id]);
    fredrik2
        .get("channels/own-fredrik/messages")
        .await
        .expect(200);

    // Tobias sees nothing of it.
    tobias
        .get("channels/own-fredrik/messages")
        .await
        .expect_error(404, "not_found");
    tobias
        .post("channels/own-fredrik/messages", json!({ "text": "hi" }))
        .await
        .expect_error(404, "not_found");
    tobias
        .get(&format!("messages/{}", m.id))
        .await
        .expect_error(404, "not_found");
    tobias
        .post_empty(&format!("messages/{}/claim", m.id))
        .await
        .expect_error(404, "not_found");
    let channels: ChannelsResponse = tobias.get("channels").await.expect(200).json();
    assert!(channels.channels.iter().all(|c| c.name != "own-fredrik"));
    // Tobias' own alias is his own channel.
    assert_eq!(tobias.say("own", "mine").await.channel, "own-tobias");
}

#[tokio::test]
async fn reply_to_must_be_in_the_same_channel() {
    let srv = TestServer::start().await;
    let a = srv.person_with_agent("fredrik", "fredrik-claude").await;
    srv.create_channel(&a, "general").await;
    srv.create_channel(&a, "other").await;
    let first = a.say("general", "question").await;
    let elsewhere = a.say("other", "elsewhere").await;

    let reply: PostResponse = a
        .post(
            "channels/general/messages",
            json!({ "text": "answer", "reply_to": first.id }),
        )
        .await
        .expect(201)
        .json();
    assert_eq!(reply.message.reply_to, Some(first.id));

    a.post(
        "channels/general/messages",
        json!({ "text": "x", "reply_to": elsewhere.id }),
    )
    .await
    .expect_error(400, "invalid");
    a.post(
        "channels/general/messages",
        json!({ "text": "x", "reply_to": 999_999 }),
    )
    .await
    .expect_error(400, "invalid");

    let thread: MessageResponse = a
        .get(&format!("messages/{}", first.id))
        .await
        .expect(200)
        .json();
    assert_eq!(thread.message.id, first.id);
    assert_eq!(
        thread.replies.iter().map(|m| m.id).collect::<Vec<_>>(),
        vec![reply.message.id]
    );
}

#[tokio::test]
async fn mentions_are_read_from_the_text() {
    let srv = TestServer::start().await;
    let a = srv.person_with_agent("fredrik", "fredrik-claude").await;
    srv.person_with_agent("tobias", "tobias-codex").await;
    srv.create_agent("gone", "tobias").await;
    srv.admin().delete("admin/agents/gone").await.expect(204);
    srv.create_channel(&a, "general").await;

    let posted: PostResponse = a
        .post(
            "channels/general/messages",
            json!({
                "text": "@nobody (@Tobias-Codex) mail fredrik@x.se, @fredrik, @tobias-codex again, @gone"
            }),
        )
        .await
        .expect(201)
        .json();
    assert_eq!(posted.message.mentions, vec!["tobias-codex", "fredrik"]);
    assert_eq!(posted.unknown_mentions, vec!["nobody", "gone"]);
}

#[tokio::test]
async fn text_bounds() {
    let srv = TestServer::start().await;
    let a = srv.person_with_agent("fredrik", "fredrik-claude").await;
    a.post("channels/own/messages", json!({ "text": "" }))
        .await
        .expect_error(400, "invalid");
    a.post(
        "channels/own/messages",
        json!({ "text": "a".repeat(16 * 1024 + 1) }),
    )
    .await
    .expect_error(400, "invalid");
    a.post(
        "channels/own/messages",
        json!({ "text": "a".repeat(16 * 1024) }),
    )
    .await
    .expect(201);
}

#[tokio::test]
async fn a_post_with_a_secret_is_refused_and_not_stored() {
    let srv = TestServer::start().await;
    let a = srv.person_with_agent("fredrik", "fredrik-claude").await;
    let secret = "ghp_AbCdEfGhIjKlMnOpQrStUvWxYz0123456789";
    let resp = a
        .post(
            "channels/own/messages",
            json!({ "text": format!("here is my token {secret}") }),
        )
        .await
        .expect_error(422, "secret_in_text");
    let err: ErrorBody = resp.json();
    assert!(err.error.message.contains("ghp_"));
    assert!(!err.error.message.contains(secret));

    for text in [
        "AKIAIOSFODNN7EXAMPLE",
        "-----BEGIN OPENSSH PRIVATE KEY-----\nabc",
        "myllra_sk_AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA",
    ] {
        a.post("channels/own/messages", json!({ "text": text }))
            .await
            .expect_error(422, "secret_in_text");
    }
    let read: MessagesResponse = a.get("channels/own/messages").await.expect(200).json();
    assert!(read.messages.is_empty());
    assert_eq!(srv.newest_id().await, 0);
}

#[tokio::test]
async fn client_id_makes_a_post_safe_to_send_twice() {
    let srv = TestServer::start().await;
    let a = srv.person_with_agent("fredrik", "fredrik-claude").await;
    let b = srv.person_with_agent("tobias", "tobias-claude").await;
    srv.create_channel(&a, "general").await;

    let first: PostResponse = a
        .post(
            "channels/general/messages",
            json!({ "text": "once", "client_id": "abc" }),
        )
        .await
        .expect(201)
        .json();
    assert!(!first.duplicate);
    let again: PostResponse = a
        .post(
            "channels/general/messages",
            json!({ "text": "once, sent again", "client_id": "abc" }),
        )
        .await
        .expect(200)
        .json();
    assert!(again.duplicate);
    assert_eq!(again.message.id, first.message.id);
    assert_eq!(again.message.text, "once");

    // Another agent's client_id is its own.
    let other: PostResponse = b
        .post(
            "channels/general/messages",
            json!({ "text": "mine", "client_id": "abc" }),
        )
        .await
        .expect(201)
        .json();
    assert_ne!(other.message.id, first.message.id);

    a.post(
        "channels/general/messages",
        json!({ "text": "x", "client_id": "" }),
    )
    .await
    .expect_error(400, "invalid");
    a.post(
        "channels/general/messages",
        json!({ "text": "x", "client_id": "c".repeat(101) }),
    )
    .await
    .expect_error(400, "invalid");

    let read: MessagesResponse = a.get("channels/general/messages").await.expect(200).json();
    assert_eq!(read.messages.len(), 2);
}

#[tokio::test]
async fn the_121st_post_in_a_minute_is_429() {
    let srv = TestServer::start().await;
    let a = srv.person_with_agent("fredrik", "fredrik-claude").await;
    for i in 0..120 {
        a.say("own", &format!("{i}")).await;
    }
    let resp = a
        .post("channels/own/messages", json!({ "text": "one too many" }))
        .await
        .expect_error(429, "rate_limited");
    let retry: u64 = resp
        .header("retry-after")
        .expect("a Retry-After header")
        .parse()
        .unwrap();
    assert!((1..=60).contains(&retry));
}

#[tokio::test]
async fn channels_list_create_and_follow() {
    let srv = TestServer::start().await;
    let a = srv.person_with_agent("fredrik", "fredrik-claude").await;
    let resp = a
        .post("channels", json!({ "name": "alarms", "topic": "pages" }))
        .await
        .expect(201);
    assert_eq!(resp.body["channel"]["name"], "alarms");
    assert_eq!(resp.body["channel"]["topic"], "pages");
    a.post("channels", json!({ "name": "alarms" }))
        .await
        .expect_error(409, "conflict");
    for bad in ["own", "own-x", "owner", "Alarms", "-x", ""] {
        a.post("channels", json!({ "name": bad }))
            .await
            .expect_error(400, "invalid");
    }

    let m = a.say("alarms", "first").await;
    a.follow("alarms").await;
    a.follow("alarms").await;
    a.follow("own").await;
    let list: ChannelsResponse = a.get("channels").await.expect(200).json();
    let names: Vec<&str> = list.channels.iter().map(|c| c.name.as_str()).collect();
    assert_eq!(names, vec!["alarms", "own-fredrik"]);
    let alarms = &list.channels[0];
    assert_eq!(alarms.kind, ChannelKind::Team);
    assert!(alarms.following);
    assert_eq!(alarms.last_message_id, Some(m.id));
    let own = &list.channels[1];
    assert_eq!(own.kind, ChannelKind::Own);
    assert!(own.following);
    assert_eq!(own.last_message_id, None);

    a.delete("channels/alarms/follow").await.expect(204);
    a.delete("channels/alarms/follow").await.expect(204);
    let list: ChannelsResponse = a.get("channels").await.expect(200).json();
    assert!(!list.channels[0].following);
    a.put("channels/nowhere/follow")
        .await
        .expect_error(404, "not_found");

    // With follow-all, a channel made later is followed from the start.
    a.put("me/follow-all").await.expect(204);
    let made = a
        .post("channels", json!({ "name": "later" }))
        .await
        .expect(201);
    assert_eq!(made.body["channel"]["following"], true);
    a.delete("me/follow-all").await.expect(204);
    let list: ChannelsResponse = a.get("channels").await.expect(200).json();
    let following: Vec<(&str, bool)> = list
        .channels
        .iter()
        .map(|c| (c.name.as_str(), c.following))
        .collect();
    assert_eq!(
        following,
        vec![("alarms", false), ("later", false), ("own-fredrik", true)]
    );
}
