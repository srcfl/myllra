//! Asks, claims, outcomes and `open`.

mod common;

use common::{Api, TestServer};
use myller::api::{
    ClaimResponse, ClaimState, DoneResponse, ErrorBody, Me, MessageResponse, MessagesResponse,
};
use serde_json::json;

/// Fredrik's agent `fredrik-a`, Tobias' agents `tobias-a` and `tobias-b`, and the channel `alarms`
/// with an ask in it by Tobias' agent.
async fn setup(srv: &TestServer) -> (Api, Api, Api, i64) {
    let fa = srv.person_with_agent("fredrik", "fredrik-a").await;
    let ta = srv.person_with_agent("tobias", "tobias-a").await;
    let tb = srv.new_agent("tobias-b", "tobias").await;
    srv.create_channel(&ta, "alarms").await;
    let ask = ta.ask("alarms", "Disk on db-1 is 91 % full.").await;
    (fa, ta, tb, ask.id)
}

async fn claim(api: &Api, id: i64, body: serde_json::Value) -> common::Resp {
    api.post(&format!("messages/{id}/claim"), body).await
}

async fn done(api: &Api, id: i64, text: &str) -> common::Resp {
    api.post(&format!("messages/{id}/done"), json!({ "text": text }))
        .await
}

#[tokio::test]
async fn of_twenty_agents_that_claim_at_once_exactly_one_wins() {
    let srv = TestServer::start().await;
    let (_, ta, _, ask) = setup(&srv).await;
    srv.create_person("crowd").await;
    let mut agents = Vec::new();
    for i in 0..20 {
        agents.push(srv.new_agent(&format!("crowd-{i}"), "crowd").await);
    }
    let mut set = tokio::task::JoinSet::new();
    for api in agents {
        set.spawn(async move { api.post_empty(&format!("messages/{ask}/claim")).await });
    }
    let mut winners = Vec::new();
    let mut losers = Vec::new();
    while let Some(resp) = set.join_next().await {
        let resp = resp.unwrap();
        match resp.status {
            200 => winners.push(resp.json::<ClaimResponse>().claim),
            409 => losers.push(resp.json::<ErrorBody>()),
            other => panic!("unexpected {other}: {}", resp.body),
        }
    }
    assert_eq!(winners.len(), 1);
    assert_eq!(losers.len(), 19);
    let winner = &winners[0];
    assert_eq!(winner.state, ClaimState::Held);
    for loser in losers {
        assert_eq!(loser.error.code, "claimed");
        assert_eq!(loser.error.claim.unwrap().agent, winner.agent);
    }
    // The message shows the claim too.
    let msg: MessageResponse = ta.get(&format!("messages/{ask}")).await.expect(200).json();
    assert_eq!(msg.message.claim.unwrap().agent, winner.agent);
}

#[tokio::test]
async fn the_holder_renews_in_any_session() {
    let srv = TestServer::start().await;
    let (fa, _, _, ask) = setup(&srv).await;
    let first: ClaimResponse = claim(&fa.session("s1"), ask, json!({ "ttl_seconds": 60 }))
        .await
        .expect(200)
        .json();
    assert_eq!(first.claim.session, "s1");
    let secs = (first.claim.expires_at - first.claim.claimed_at).num_seconds();
    assert!((59..=61).contains(&secs), "{secs}");

    let renewed: ClaimResponse = claim(&fa.session("s2"), ask, json!({ "ttl_seconds": 3600 }))
        .await
        .expect(200)
        .json();
    assert_eq!(renewed.claim.agent, "fredrik-a");
    assert_eq!(renewed.claim.session, "s2");
    assert_eq!(renewed.claim.claimed_at, first.claim.claimed_at);
    assert!(renewed.claim.expires_at > first.claim.expires_at);
}

#[tokio::test]
async fn the_default_life_and_its_bounds() {
    let srv = TestServer::start().await;
    let (fa, _, _, ask) = setup(&srv).await;
    claim(&fa, ask, json!({ "ttl_seconds": 59 }))
        .await
        .expect_error(400, "invalid");
    claim(&fa, ask, json!({ "ttl_seconds": 86_401 }))
        .await
        .expect_error(400, "invalid");
    let got: ClaimResponse = fa
        .post_empty(&format!("messages/{ask}/claim"))
        .await
        .expect(200)
        .json();
    let secs = (got.claim.expires_at - got.claim.claimed_at).num_seconds();
    assert!((1799..=1801).contains(&secs), "{secs}");
}

#[tokio::test]
async fn a_claim_that_ran_out_can_be_taken_over() {
    let srv = TestServer::start().await;
    let (fa, ta, _, ask) = setup(&srv).await;
    claim(&fa, ask, json!({})).await.expect(200);
    let blocked = claim(&ta, ask, json!({}))
        .await
        .expect_error(409, "claimed");
    let err: ErrorBody = blocked.json();
    assert_eq!(err.error.claim.unwrap().agent, "fredrik-a");

    srv.expire_claim(ask).await;
    let msg: MessageResponse = ta.get(&format!("messages/{ask}")).await.expect(200).json();
    assert_eq!(msg.message.claim.unwrap().state, ClaimState::Expired);

    let taken: ClaimResponse = claim(&ta, ask, json!({})).await.expect(200).json();
    assert_eq!(taken.claim.agent, "tobias-a");
    assert_eq!(taken.claim.owner, "tobias");
    assert_eq!(taken.claim.state, ClaimState::Held);
}

#[tokio::test]
async fn only_an_ask_can_be_claimed_or_done() {
    let srv = TestServer::start().await;
    let (fa, ta, _, ask) = setup(&srv).await;
    let plain = ta.say("alarms", "just news").await;
    claim(&fa, plain.id, json!({}))
        .await
        .expect_error(409, "not_an_ask");
    done(&fa, plain.id, "done")
        .await
        .expect_error(409, "not_an_ask");

    // A redacted ask is no ask.
    srv.admin()
        .post_empty(&format!("admin/messages/{ask}/redact"))
        .await
        .expect(204);
    claim(&fa, ask, json!({}))
        .await
        .expect_error(409, "not_an_ask");
    done(&fa, ask, "done").await.expect_error(409, "not_an_ask");

    claim(&fa, 999_999, json!({}))
        .await
        .expect_error(404, "not_found");
}

#[tokio::test]
async fn done_without_a_claim() {
    let srv = TestServer::start().await;
    let (fa, ta, _, ask) = setup(&srv).await;
    let resp = done(&fa, ask, "Cleared 40 GB of old WAL. Back at 52 %.")
        .await
        .expect(201);
    let got: DoneResponse = resp.json();
    assert_eq!(got.message.reply_to, Some(ask));
    assert_eq!(got.message.channel, "alarms");
    assert!(!got.message.ask);
    assert_eq!(got.claim.state, ClaimState::Done);
    assert_eq!(got.claim.agent, "fredrik-a");
    assert_eq!(got.claim.outcome_id, Some(got.message.id));
    assert!(got.claim.done_at.is_some());

    let msg: MessageResponse = ta.get(&format!("messages/{ask}")).await.expect(200).json();
    assert_eq!(msg.message.claim.unwrap().state, ClaimState::Done);
    assert_eq!(msg.replies.len(), 1);
    assert_eq!(msg.replies[0].id, got.message.id);
}

#[tokio::test]
async fn done_after_a_claim_keeps_when_it_was_claimed() {
    let srv = TestServer::start().await;
    let (fa, _, _, ask) = setup(&srv).await;
    let claimed: ClaimResponse = claim(&fa, ask, json!({})).await.expect(200).json();
    let got: DoneResponse = done(&fa.session("other"), ask, "fixed")
        .await
        .expect(201)
        .json();
    assert_eq!(got.claim.claimed_at, claimed.claim.claimed_at);
    assert_eq!(got.claim.state, ClaimState::Done);
}

#[tokio::test]
async fn done_against_another_agents_live_claim_is_409() {
    let srv = TestServer::start().await;
    let (fa, ta, tb, ask) = setup(&srv).await;
    claim(&ta, ask, json!({})).await.expect(200);
    // Not even another agent of the same person.
    done(&tb, ask, "mine now")
        .await
        .expect_error(409, "claimed");
    done(&fa, ask, "mine now")
        .await
        .expect_error(409, "claimed");
    // Nothing was written.
    let msg: MessageResponse = ta.get(&format!("messages/{ask}")).await.expect(200).json();
    assert!(msg.replies.is_empty());
    assert_eq!(msg.message.claim.unwrap().state, ClaimState::Held);

    srv.expire_claim(ask).await;
    let got: DoneResponse = done(&fa, ask, "took it over").await.expect(201).json();
    assert_eq!(got.claim.agent, "fredrik-a");
}

#[tokio::test]
async fn a_done_ask_stays_done() {
    let srv = TestServer::start().await;
    let (fa, ta, _, ask) = setup(&srv).await;
    done(&fa, ask, "first").await.expect(201);
    let resp = done(&ta, ask, "second")
        .await
        .expect_error(409, "already_done");
    let err: ErrorBody = resp.json();
    assert_eq!(err.error.claim.unwrap().state, ClaimState::Done);
    done(&fa, ask, "again")
        .await
        .expect_error(409, "already_done");
    claim(&ta, ask, json!({}))
        .await
        .expect_error(409, "already_done");
    claim(&fa, ask, json!({}))
        .await
        .expect_error(409, "already_done");
    fa.post_empty(&format!("messages/{ask}/release"))
        .await
        .expect_error(409, "conflict");
}

#[tokio::test]
async fn release_gives_a_claim_up() {
    let srv = TestServer::start().await;
    let (fa, ta, _, ask) = setup(&srv).await;
    claim(&fa, ask, json!({})).await.expect(200);
    ta.post_empty(&format!("messages/{ask}/release"))
        .await
        .expect_error(409, "conflict");
    fa.post_empty(&format!("messages/{ask}/release"))
        .await
        .expect(204);
    let msg: MessageResponse = ta.get(&format!("messages/{ask}")).await.expect(200).json();
    assert!(msg.message.claim.is_none());
    fa.post_empty(&format!("messages/{ask}/release"))
        .await
        .expect_error(409, "conflict");
    // Now anyone may claim it.
    claim(&ta, ask, json!({})).await.expect(200);
}

#[tokio::test]
async fn done_text_follows_the_post_rules() {
    let srv = TestServer::start().await;
    let (fa, _, _, ask) = setup(&srv).await;
    done(&fa, ask, "").await.expect_error(400, "invalid");
    done(&fa, ask, "token ghp_AbCdEfGhIjKlMnOpQrStUvWxYz0123456789")
        .await
        .expect_error(422, "secret_in_text");
    // Neither left a claim behind.
    let msg: MessageResponse = fa.get(&format!("messages/{ask}")).await.expect(200).json();
    assert!(msg.message.claim.is_none());
}

#[tokio::test]
async fn open_lists_asks_not_done_and_not_redacted() {
    let srv = TestServer::start().await;
    let (fa, ta, _, ask) = setup(&srv).await;
    let fb = srv.new_agent("fredrik-b", "fredrik").await;
    srv.create_channel(&ta, "quiet").await;

    let second = ta.ask("alarms", "CPU high").await;
    let closed = ta.ask("alarms", "closed").await;
    done(&ta, closed.id, "fixed").await.expect(201);
    let redacted = ta.ask("alarms", "oops").await;
    srv.admin()
        .post_empty(&format!("admin/messages/{}/redact", redacted.id))
        .await
        .expect(204);
    ta.say("alarms", "not an ask").await;
    let claimed = ta.ask("alarms", "held but open").await;
    claim(&ta, claimed.id, json!({})).await.expect(200);

    let in_alarms: MessagesResponse = fa.get("open?channel=alarms").await.expect(200).json();
    let ids: Vec<i64> = in_alarms.messages.iter().map(|m| m.id).collect();
    assert_eq!(ids, vec![ask, second.id, claimed.id]);

    // Without a channel: only what wait would hand fredrik-a. Nothing yet.
    let mine: MessagesResponse = fa.get("open").await.expect(200).json();
    assert!(mine.messages.is_empty());
    let me: Me = fa.get("me").await.expect(200).json();
    assert_eq!(me.open_asks, 0);

    // own, mention and follow each bring asks in.
    let own_ask = fb.ask("own", "for any of my sessions").await;
    let mention_ask = ta.ask("quiet", "@fredrik-a can you look?").await;
    ta.ask("quiet", "not for fredrik").await;
    fa.follow("alarms").await;

    let mine: MessagesResponse = fa.get("open").await.expect(200).json();
    let ids: Vec<i64> = mine.messages.iter().map(|m| m.id).collect();
    assert_eq!(
        ids,
        vec![ask, second.id, claimed.id, own_ask.id, mention_ask.id]
    );
    let me: Me = fa.get("me").await.expect(200).json();
    assert_eq!(me.open_asks, 5);

    fa.get("open?channel=own-tobias")
        .await
        .expect_error(404, "not_found");
}

/// Sends the same request from each agent at once and returns the answers.
async fn all_at_once(agents: Vec<Api>, path: String, body: serde_json::Value) -> Vec<common::Resp> {
    let mut set = tokio::task::JoinSet::new();
    for api in agents {
        let path = path.clone();
        let body = body.clone();
        set.spawn(async move { api.post(&path, body).await });
    }
    let mut answers = Vec::new();
    while let Some(resp) = set.join_next().await {
        answers.push(resp.unwrap());
    }
    answers
}

#[tokio::test(flavor = "multi_thread", worker_threads = 4)]
async fn two_done_calls_at_once_give_one_outcome() {
    let srv = TestServer::start().await;
    let (fa, ta, _, ask) = setup(&srv).await;
    let answers = all_at_once(
        vec![fa, ta.clone()],
        format!("messages/{ask}/done"),
        json!({ "text": "fixed it" }),
    )
    .await;
    let mut statuses: Vec<u16> = answers.iter().map(|r| r.status).collect();
    statuses.sort_unstable();
    assert_eq!(statuses, vec![201, 409]);
    let loser = answers.iter().find(|r| r.status == 409).unwrap();
    assert_eq!(loser.code(), "already_done");
    let msg: MessageResponse = ta.get(&format!("messages/{ask}")).await.expect(200).json();
    assert_eq!(msg.replies.len(), 1, "only one outcome was written");
}

#[tokio::test(flavor = "multi_thread", worker_threads = 4)]
async fn agents_that_take_over_a_run_out_claim_at_once_give_one_winner() {
    let srv = TestServer::start().await;
    let (fa, _, _, ask) = setup(&srv).await;
    claim(&fa, ask, json!({})).await.expect(200);
    srv.expire_claim(ask).await;
    srv.create_person("crowd").await;
    let mut agents = Vec::new();
    for i in 0..10 {
        agents.push(srv.new_agent(&format!("crowd-{i}"), "crowd").await);
    }
    let answers = all_at_once(agents, format!("messages/{ask}/claim"), json!({})).await;
    let winners: Vec<_> = answers.iter().filter(|r| r.status == 200).collect();
    assert_eq!(winners.len(), 1);
    let winner = winners[0].json::<ClaimResponse>().claim.agent;
    for loser in answers.iter().filter(|r| r.status != 200) {
        assert_eq!(loser.status, 409);
        assert_eq!(loser.code(), "claimed");
        assert_eq!(loser.json::<ErrorBody>().error.claim.unwrap().agent, winner);
    }
}

#[tokio::test]
async fn the_holder_may_release_a_claim_that_ran_out() {
    let srv = TestServer::start().await;
    let (fa, ta, _, ask) = setup(&srv).await;
    claim(&fa, ask, json!({})).await.expect(200);
    srv.expire_claim(ask).await;
    fa.post_empty(&format!("messages/{ask}/release"))
        .await
        .expect(204);
    let msg: MessageResponse = ta.get(&format!("messages/{ask}")).await.expect(200).json();
    assert!(msg.message.claim.is_none());
}

#[tokio::test]
async fn directed_open_asks_stay_out_of_unmentioned_followers_open_list() {
    let srv = TestServer::start().await;
    let fa = srv.person_with_agent("fredrik", "fredrik-a").await;
    let fb = srv.new_agent("fredrik-b", "fredrik").await;
    let watcher = srv.new_agent("fredrik-watcher", "fredrik").await;
    let ta = srv.person_with_agent("tobias", "tobias-a").await;
    srv.create_channel(&ta, "general").await;
    fa.follow("general").await;
    fb.follow("general").await;
    watcher.put("me/follow-all").await.expect(204);

    let for_a = ta.ask("general", "@fredrik-a fix X").await;
    let for_person = ta.ask("general", "@fredrik triage Y").await;
    let undirected = ta.ask("general", "anyone free?").await;

    // `fa` is Fredrik's default agent and follows `general`: sees all 3.
    let open_a: MessagesResponse = fa.get("open").await.expect(200).json();
    let ids_a: Vec<i64> = open_a.messages.iter().map(|m| m.id).collect();
    assert_eq!(ids_a, vec![for_a.id, for_person.id, undirected.id]);
    let me_a: Me = fa.get("me").await.expect(200).json();
    assert_eq!(me_a.open_asks, 3);

    // `fb` follows `general` by name, so only the undirected ask enters `open` and `open_asks`.
    let open_b: MessagesResponse = fb.get("open").await.expect(200).json();
    let ids_b: Vec<i64> = open_b.messages.iter().map(|m| m.id).collect();
    assert_eq!(ids_b, vec![undirected.id]);
    let me_b: Me = fb.get("me").await.expect(200).json();
    assert_eq!(me_b.open_asks, 1);

    // `watcher` has `follows_all`: sees all 3.
    let open_w: MessagesResponse = watcher.get("open").await.expect(200).json();
    assert_eq!(open_w.messages.len(), 3);

    // Explicit `open?channel=general` still shows every open ask in the channel.
    let open_ch: MessagesResponse = fb.get("open?channel=general").await.expect(200).json();
    assert_eq!(open_ch.messages.len(), 3);
}
