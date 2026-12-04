//! Who may call: agent keys, sessions, and the admin token.

mod common;

use common::TestServer;
use myller::api::{ErrorBody, KeysResponse, Me, MessagesResponse, Who};
use serde_json::json;

#[tokio::test]
async fn a_missing_key_is_401() {
    let srv = TestServer::start().await;
    srv.anon().get("me").await.expect_error(401, "unauthorized");
}

#[tokio::test]
async fn a_wrong_key_is_401() {
    let srv = TestServer::start().await;
    srv.person_with_agent("fredrik", "fredrik-claude").await;
    srv.agent("myller_sk_not-a-real-key-at-all-not-one-bit-of-it")
        .get("me")
        .await
        .expect_error(401, "unauthorized");
}

#[tokio::test]
async fn a_revoked_key_is_401() {
    let srv = TestServer::start().await;
    let agent = srv.person_with_agent("fredrik", "fredrik-claude").await;
    agent.get("me").await.expect(200);
    let keys: KeysResponse = srv
        .admin()
        .get("admin/agents/fredrik-claude/keys")
        .await
        .expect(200)
        .json();
    let id = keys.keys[0].id;
    srv.admin()
        .delete(&format!("admin/keys/{id}"))
        .await
        .expect(204);
    agent.get("me").await.expect_error(401, "unauthorized");
}

#[tokio::test]
async fn a_removed_agent_is_401() {
    let srv = TestServer::start().await;
    let agent = srv.person_with_agent("fredrik", "fredrik-claude").await;
    srv.admin()
        .delete("admin/agents/fredrik-claude")
        .await
        .expect(204);
    agent.get("me").await.expect_error(401, "unauthorized");
}

#[tokio::test]
async fn a_key_sent_under_another_agents_name_is_403_and_does_nothing() {
    let srv = TestServer::start().await;
    let claude = srv.person_with_agent("fredrik", "fredrik-claude").await;
    let agy = srv.new_agent("fredrik-agy", "fredrik").await;

    // Two tools on one machine: the one that means to be fredrik-agy holds fredrik-claude's key.
    let mixed_up = claude.naming("fredrik-agy");
    let refused = mixed_up
        .post("channels/own/messages", json!({"text": "hello"}))
        .await
        .expect_error(403, "forbidden");
    let said = refused.json::<ErrorBody>().error.message;
    assert!(said.contains("belongs to fredrik-claude"), "{said}");
    mixed_up.get("me").await.expect_error(403, "forbidden");
    mixed_up
        .get("wait?timeout=0")
        .await
        .expect_error(403, "forbidden");
    // Nothing was written in either name.
    let read: MessagesResponse = agy.get("channels/own/messages").await.expect(200).json();
    assert!(read.messages.is_empty(), "{read:#?}");

    // The right name passes, whatever its case, and so does a call that names no one.
    for name in ["fredrik-claude", "Fredrik-Claude", " fredrik-claude ", ""] {
        let me: Me = claude.naming(name).get("me").await.expect(200).json();
        assert_eq!(me.agent.handle, "fredrik-claude", "{name:?}");
    }
    let me: Me = agy.naming("fredrik-agy").get("me").await.expect(200).json();
    assert_eq!(me.agent.handle, "fredrik-agy");

    // A handle no agent has is still not this key's agent.
    claude
        .naming("nobody-at-all")
        .get("me")
        .await
        .expect_error(403, "forbidden");
    // A wrong key stays a 401 whatever name comes with it: the name is checked after the key.
    srv.agent("myller_sk_not-a-real-key-at-all-not-one-bit-of-it")
        .naming("fredrik-claude")
        .get("me")
        .await
        .expect_error(401, "unauthorized");
}

#[tokio::test]
async fn mcp_refuses_a_key_sent_under_another_agents_name() {
    let srv = TestServer::start().await;
    let claude = srv.person_with_agent("fredrik", "fredrik-claude").await;
    srv.new_agent("fredrik-agy", "fredrik").await;
    let ping = json!({"jsonrpc": "2.0", "id": 1, "method": "ping"});
    claude
        .naming("fredrik-agy")
        .post("/mcp", &ping)
        .await
        .expect_error(403, "forbidden");
    claude
        .naming("fredrik-claude")
        .post("/mcp", &ping)
        .await
        .expect(200);
}

#[tokio::test]
async fn me_names_the_agent_its_person_and_session() {
    let srv = TestServer::start().await;
    let agent = srv.person_with_agent("fredrik", "fredrik-claude").await;
    let me: Me = agent.get("me").await.expect(200).json();
    assert_eq!(me.agent.handle, "fredrik-claude");
    assert_eq!(me.agent.owner, "fredrik");
    assert_eq!(me.owner.handle, "fredrik");
    assert_eq!(me.own_channel, "own-fredrik");
    assert_eq!(me.session, "default");
    assert!(me.follows.is_empty());
    assert_eq!(me.open_asks, 0);

    let me: Me = agent.session("mac/kupé").get("me").await.expect(200).json();
    assert_eq!(me.session, "mac/kupé");
}

#[tokio::test]
async fn a_bad_session_label_is_400() {
    let srv = TestServer::start().await;
    let agent = srv.person_with_agent("fredrik", "fredrik-claude").await;
    agent
        .session("tab\there")
        .get("me")
        .await
        .expect_error(400, "invalid");
    agent
        .session(&"s".repeat(101))
        .get("me")
        .await
        .expect_error(400, "invalid");
    agent.session(&"s".repeat(100)).get("me").await.expect(200);
}

#[tokio::test]
async fn a_request_stamps_the_agent_as_seen() {
    let srv = TestServer::start().await;
    let agent = srv.person_with_agent("fredrik", "fredrik-claude").await;
    agent.get("me").await.expect(200);
    let who: Who = agent.get("who").await.expect(200).json();
    assert!(who.persons[0].agents[0].last_seen_at.is_some());
    let keys: KeysResponse = srv
        .admin()
        .get("admin/agents/fredrik-claude/keys")
        .await
        .expect(200)
        .json();
    assert!(keys.keys[0].last_used_at.is_some());
}

#[tokio::test]
async fn who_lists_live_people_agents_and_recent_sessions() {
    let srv = TestServer::start().await;
    let fredrik = srv.person_with_agent("fredrik", "fredrik-claude").await;
    srv.person_with_agent("tobias", "tobias-codex").await;
    srv.create_agent("fredrik-old", "fredrik").await;
    srv.admin()
        .delete("admin/agents/fredrik-old")
        .await
        .expect(204);
    fredrik.session("mac/myller").start_cursor().await;

    let who: Who = fredrik.get("who").await.expect(200).json();
    let handles: Vec<&str> = who.persons.iter().map(|p| p.handle.as_str()).collect();
    assert_eq!(handles, vec!["fredrik", "tobias"]);
    let agents: Vec<&str> = who.persons[0]
        .agents
        .iter()
        .map(|a| a.handle.as_str())
        .collect();
    assert_eq!(agents, vec!["fredrik-claude"]);
    let sessions: Vec<&str> = who.persons[0].agents[0]
        .sessions
        .iter()
        .map(|s| s.session.as_str())
        .collect();
    assert_eq!(sessions, vec!["mac/myller"]);
}

#[tokio::test]
async fn the_admin_api_wants_the_admin_token() {
    let srv = TestServer::start().await;
    let agent = srv.person_with_agent("fredrik", "fredrik-claude").await;
    srv.anon()
        .get("admin/persons")
        .await
        .expect_error(401, "unauthorized");
    srv.agent("a-token-that-is-wrong-but-long-enough-to-pass")
        .get("admin/persons")
        .await
        .expect_error(401, "unauthorized");
    // An agent key is no admin token.
    agent
        .get("admin/persons")
        .await
        .expect_error(401, "unauthorized");
    srv.admin().get("admin/persons").await.expect(200);
}

#[tokio::test]
async fn with_the_admin_api_off_every_admin_route_is_503() {
    let srv = TestServer::start_without_admin().await;
    let key = srv.seed_agent("fredrik", "fredrik-claude").await;
    let api = srv.agent(&key);
    api.get("me").await.expect(200);
    for (method, path) in [
        ("GET", "admin/persons"),
        ("POST", "admin/persons"),
        ("POST", "admin/agents"),
        ("DELETE", "admin/agents/fredrik-claude"),
        ("GET", "admin/agents/fredrik-claude/keys"),
        ("POST", "admin/agents/fredrik-claude/keys"),
        ("DELETE", "admin/keys/1"),
        ("POST", "admin/messages/1/redact"),
    ] {
        let method = method.parse().unwrap();
        api.send(method, path, Some(b"{}".to_vec()))
            .await
            .expect_error(503, "unavailable");
    }
}
