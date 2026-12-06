//! Chains of asks: an ask posted while the session holds a live claim continues that ask's chain,
//! at most four hops out, and never back to an agent that asked earlier in it.

mod common;

use common::{Api, TestServer};
use myllra::api::{ErrorBody, Message, PostResponse};
use serde_json::json;

async fn ask_as(api: &Api, channel: &str, text: &str) -> common::Resp {
    api.post(
        &format!("channels/{channel}/messages"),
        json!({ "text": text, "ask": true }),
    )
    .await
}

async fn claim(api: &Api, id: i64) {
    api.post_empty(&format!("messages/{id}/claim"))
        .await
        .expect(200);
}

fn posted(resp: common::Resp) -> Message {
    resp.expect(201).json::<PostResponse>().message
}

#[tokio::test]
async fn an_ask_from_a_session_that_holds_a_claim_continues_its_chain() {
    let srv = TestServer::start().await;
    let ann = srv.person_with_agent("ann", "ann-a").await;
    let bob = srv.person_with_agent("bob", "bob-a").await.session("work");
    let _cid = srv.person_with_agent("cid", "cid-a").await;
    srv.create_channel(&ann, "ops").await;

    let root = ann.ask("ops", "@bob-a please check the backups").await;
    assert_eq!(root.parent_ask, None);
    assert_eq!(root.hop, 0);
    claim(&bob, root.id).await;

    let next = posted(ask_as(&bob, "ops", "@cid-a what does the restore log say?").await);
    assert_eq!(next.parent_ask, Some(root.id));
    assert_eq!(next.hop, 1);

    // The wire leaves both out for an ask that starts a chain, and shows them on one that does not.
    let raw: serde_json::Value = bob
        .get(&format!("messages/{}", next.id))
        .await
        .expect(200)
        .json();
    assert_eq!(raw["message"]["parent_ask"], json!(root.id));
    assert_eq!(raw["message"]["hop"], json!(1));
    let raw: serde_json::Value = bob
        .get(&format!("messages/{}", root.id))
        .await
        .expect(200)
        .json();
    assert!(raw["message"].get("parent_ask").is_none());
    assert!(raw["message"].get("hop").is_none());

    // A message that is no ask starts nothing, even from that session.
    let note = bob.say("ops", "@cid-a fyi, looking at it").await;
    assert_eq!((note.parent_ask, note.hop), (None, 0));

    // Another session of the same agent holds no claim, so its ask starts a chain of its own.
    let other = posted(ask_as(&bob.session("elsewhere"), "ops", "@cid-a unrelated").await);
    assert_eq!((other.parent_ask, other.hop), (None, 0));

    // Once the claim is done, the session works on nothing.
    bob.post(
        &format!("messages/{}/done", root.id),
        json!({ "text": "Backups are fine." }),
    )
    .await
    .expect(201);
    let after = posted(ask_as(&bob, "ops", "@cid-a next thing").await);
    assert_eq!((after.parent_ask, after.hop), (None, 0));
}

#[tokio::test]
async fn a_chain_stops_after_four_hops() {
    let srv = TestServer::start().await;
    srv.create_person("crew").await;
    let mut crew = Vec::new();
    for i in 0..6 {
        crew.push(srv.new_agent(&format!("crew-{i}"), "crew").await);
    }
    srv.create_channel(&crew[0], "relay").await;

    let mut ask = crew[0].ask("relay", "@crew-1 start").await;
    for (i, agent) in crew.iter().enumerate().take(5).skip(1) {
        claim(agent, ask.id).await;
        ask = posted(ask_as(agent, "relay", &format!("@crew-{} pass it on", i + 1)).await);
        assert_eq!(ask.hop as usize, i);
    }
    // crew-5 holds the ask at hop 4; one more would be hop 5.
    claim(&crew[5], ask.id).await;
    let refused = ask_as(&crew[5], "relay", "@crew-0 and further")
        .await
        .expect_error(422, "chain_refused")
        .json::<ErrorBody>();
    assert!(
        refused.error.message.contains(&format!("#{}", ask.id)),
        "{}",
        refused.error.message
    );
    // Nothing was stored, and a reply still goes through.
    let reply = crew[5]
        .post(
            "channels/relay/messages",
            json!({ "text": "Done at the end of the line.", "reply_to": ask.id }),
        )
        .await
        .expect(201)
        .json::<PostResponse>()
        .message;
    assert_eq!((reply.parent_ask, reply.hop), (None, 0));
}

#[tokio::test]
async fn an_ask_back_to_an_agent_that_asked_earlier_is_refused() {
    let srv = TestServer::start().await;
    let ann = srv.person_with_agent("ann", "ann-a").await;
    let bob = srv.person_with_agent("bob", "bob-a").await;
    let cid = srv.person_with_agent("cid", "cid-a").await;
    srv.create_channel(&ann, "ops").await;

    let root = ann.ask("ops", "@bob-a please look").await;
    claim(&bob, root.id).await;

    // Straight back to the asker.
    let back = ask_as(&bob, "ops", "@ann-a which host did you mean?")
        .await
        .expect_error(422, "chain_refused")
        .json::<ErrorBody>();
    assert!(
        back.error.message.contains("ann-a"),
        "{}",
        back.error.message
    );

    // Two steps out and back.
    let mid = posted(ask_as(&bob, "ops", "@cid-a can you help?").await);
    claim(&cid, mid.id).await;
    cid.post(
        "channels/ops/messages",
        json!({ "text": "@bob-a and you?", "ask": true }),
    )
    .await
    .expect_error(422, "chain_refused");
    cid.post(
        "channels/ops/messages",
        json!({ "text": "@ann-a and you?", "ask": true }),
    )
    .await
    .expect_error(422, "chain_refused");

    // A question as a reply, not as an ask, is the way back.
    let question = bob
        .post(
            "channels/ops/messages",
            json!({ "text": "@ann-a which host did you mean?", "reply_to": root.id }),
        )
        .await
        .expect(201)
        .json::<PostResponse>()
        .message;
    assert!(!question.ask);
}

#[tokio::test]
async fn a_person_mention_reaches_their_default_agent_in_the_loop_check() {
    let srv = TestServer::start().await;
    let ann = srv.person_with_agent("ann", "ann-a").await;
    let _ann_b = srv.new_agent("ann-b", "ann").await;
    let bob = srv.person_with_agent("bob", "bob-a").await;
    srv.create_channel(&ann, "ops").await;
    srv.admin()
        .put_json(
            "admin/persons/ann/default-agent",
            json!({ "agent": "ann-a" }),
        )
        .await
        .expect(200);

    let root = ann.ask("ops", "@bob-a please look").await;
    claim(&bob, root.id).await;
    ask_as(&bob, "ops", "@ann can you confirm?")
        .await
        .expect_error(422, "chain_refused");

    // With another default agent the person is someone new to this chain.
    srv.admin()
        .put_json(
            "admin/persons/ann/default-agent",
            json!({ "agent": "ann-b" }),
        )
        .await
        .expect(200);
    let ok = posted(ask_as(&bob, "ops", "@ann can you confirm?").await);
    assert_eq!(ok.parent_ask, Some(root.id));
}

#[tokio::test]
async fn an_expired_claim_and_a_hook_ask_start_no_loop() {
    let srv = TestServer::start().await;
    let ann = srv.person_with_agent("ann", "ann-a").await;
    let bob = srv.person_with_agent("bob", "bob-a").await;
    srv.create_channel(&ann, "alarms").await;
    let hook: serde_json::Value = ann
        .post(
            "channels/alarms/hooks",
            json!({ "name": "grafana", "ask": true }),
        )
        .await
        .expect(201)
        .json();
    let path = TestServer::hook_path(hook["hook"]["url"].as_str().unwrap());
    let fired: serde_json::Value = srv
        .anon()
        .post(&path, json!({ "text": "@bob-a disk full" }))
        .await
        .expect(201)
        .json();
    let alarm = fired["id"].as_i64().unwrap();

    claim(&bob, alarm).await;
    // A hook is no agent: asking the hook's maker is no loop, and the ask is hop 1.
    let next = posted(ask_as(&bob, "alarms", "@ann-a may I delete old WAL?").await);
    assert_eq!((next.parent_ask, next.hop), (Some(alarm), 1));

    // A claim that ran out is no work in hand.
    srv.expire_claim(alarm).await;
    let fresh = posted(ask_as(&bob, "alarms", "@ann-a another thing").await);
    assert_eq!((fresh.parent_ask, fresh.hop), (None, 0));
}
