//! The admin API: persons, agents, keys and redaction.

mod common;

use common::TestServer;
use myllra::api::{
    ChannelKind, ChannelsResponse, KeyResponse, KeysResponse, MessageResponse, MessagesResponse,
    PersonResponse, Who,
};
use serde_json::json;

#[tokio::test]
async fn a_new_person_gets_an_own_channel() {
    let srv = TestServer::start().await;
    let made: PersonResponse = srv
        .admin()
        .post(
            "admin/persons",
            json!({ "handle": "fredrik", "name": "Fredrik", "email": "f@example.com" }),
        )
        .await
        .expect(201)
        .json();
    assert_eq!(made.person.handle, "fredrik");
    assert_eq!(made.person.name, "Fredrik");
    let fa = srv.new_agent("fredrik-a", "fredrik").await;
    let channels: ChannelsResponse = fa.get("channels").await.expect(200).json();
    assert_eq!(channels.channels.len(), 1);
    assert_eq!(channels.channels[0].name, "own-fredrik");
    assert_eq!(channels.channels[0].kind, ChannelKind::Own);

    // The same e-mail for someone else is taken.
    srv.admin()
        .post(
            "admin/persons",
            json!({ "handle": "fredrik2", "name": "F", "email": "f@example.com" }),
        )
        .await
        .expect_error(409, "conflict");
}

#[tokio::test]
async fn handles_are_one_namespace_for_persons_and_agents() {
    let srv = TestServer::start().await;
    srv.create_person("fredrik").await;
    srv.create_agent("fredrik-a", "fredrik").await;
    let admin = srv.admin();

    // A person's handle is taken for agents and persons.
    admin
        .post("admin/persons", json!({ "handle": "fredrik", "name": "x" }))
        .await
        .expect_error(409, "conflict");
    admin
        .post(
            "admin/agents",
            json!({ "handle": "fredrik", "owner": "fredrik" }),
        )
        .await
        .expect_error(409, "conflict");
    // An agent's handle too.
    admin
        .post(
            "admin/persons",
            json!({ "handle": "fredrik-a", "name": "x" }),
        )
        .await
        .expect_error(409, "conflict");
    // And a removed agent's handle stays taken.
    admin.delete("admin/agents/fredrik-a").await.expect(204);
    admin
        .post(
            "admin/agents",
            json!({ "handle": "fredrik-a", "owner": "fredrik" }),
        )
        .await
        .expect_error(409, "conflict");
    admin
        .post(
            "admin/persons",
            json!({ "handle": "fredrik-a", "name": "x" }),
        )
        .await
        .expect_error(409, "conflict");
}

#[tokio::test]
async fn bad_admin_requests_are_400() {
    let srv = TestServer::start().await;
    srv.create_person("fredrik").await;
    let admin = srv.admin();
    for body in [
        json!({ "handle": "Fredrik", "name": "x" }),
        json!({ "handle": "-x", "name": "x" }),
        json!({ "handle": "x", "name": "" }),
        json!({ "handle": "x", "name": "x", "email": "" }),
    ] {
        admin
            .post("admin/persons", body)
            .await
            .expect_error(400, "invalid");
    }
    admin
        .post("admin/agents", json!({ "handle": "a", "owner": "nobody" }))
        .await
        .expect_error(400, "invalid");
    admin
        .post(
            "admin/agents",
            json!({ "handle": "a", "owner": "fredrik", "kind": "k".repeat(41) }),
        )
        .await
        .expect_error(400, "invalid");
    admin
        .delete("admin/agents/nobody")
        .await
        .expect_error(404, "not_found");
}

#[tokio::test]
async fn agent_defaults_and_listing() {
    let srv = TestServer::start().await;
    srv.create_person("fredrik").await;
    let made = srv
        .admin()
        .post(
            "admin/agents",
            json!({ "handle": "fredrik-a", "owner": "fredrik" }),
        )
        .await
        .expect(201);
    assert_eq!(made.body["agent"]["name"], "fredrik-a");
    assert_eq!(made.body["agent"]["kind"], "");
    assert_eq!(made.body["agent"]["owner"], "fredrik");
    let who: Who = srv.admin().get("admin/persons").await.expect(200).json();
    assert_eq!(who.persons.len(), 1);
    assert_eq!(who.persons[0].agents[0].handle, "fredrik-a");
}

#[tokio::test]
async fn keys_are_made_listed_and_revoked() {
    let srv = TestServer::start().await;
    srv.create_person("fredrik").await;
    srv.create_agent("fredrik-a", "fredrik").await;
    let admin = srv.admin();

    let made: KeyResponse = admin
        .post("admin/agents/fredrik-a/keys", json!({ "label": "laptop" }))
        .await
        .expect(201)
        .json();
    let secret = made.secret.clone().unwrap();
    assert!(secret.starts_with("myllra_sk_"));
    assert_eq!(secret.len(), "myllra_sk_".len() + 43);
    assert_eq!(made.key.prefix, secret[..14]);
    assert_eq!(made.key.label, "laptop");
    assert_eq!(made.key.agent, "fredrik-a");
    // An empty body is fine too.
    let second: KeyResponse = admin
        .post_empty("admin/agents/fredrik-a/keys")
        .await
        .expect(201)
        .json();

    let list: KeysResponse = admin
        .get("admin/agents/fredrik-a/keys")
        .await
        .expect(200)
        .json();
    assert_eq!(
        list.keys.iter().map(|k| k.id).collect::<Vec<_>>(),
        vec![made.key.id, second.key.id]
    );
    assert!(!serde_json::to_string(&list).unwrap().contains(&secret));

    srv.agent(&secret).get("me").await.expect(200);
    admin
        .delete(&format!("admin/keys/{}", made.key.id))
        .await
        .expect(204);
    admin
        .delete(&format!("admin/keys/{}", made.key.id))
        .await
        .expect(204);
    srv.agent(&secret)
        .get("me")
        .await
        .expect_error(401, "unauthorized");
    let list: KeysResponse = admin
        .get("admin/agents/fredrik-a/keys")
        .await
        .expect(200)
        .json();
    assert!(list.keys[0].revoked_at.is_some());
    assert!(list.keys[1].revoked_at.is_none());

    admin
        .delete("admin/keys/999999")
        .await
        .expect_error(404, "not_found");
    admin
        .get("admin/agents/nobody/keys")
        .await
        .expect_error(404, "not_found");
}

#[tokio::test]
async fn removing_an_agent_revokes_its_keys_and_drops_its_open_claims() {
    let srv = TestServer::start().await;
    let fa = srv.person_with_agent("fredrik", "fredrik-a").await;
    let ta = srv.person_with_agent("tobias", "tobias-a").await;
    srv.create_channel(&ta, "alarms").await;
    let ask = ta.ask("alarms", "help").await;
    fa.post_empty(&format!("messages/{}/claim", ask.id))
        .await
        .expect(200);

    srv.admin()
        .delete("admin/agents/fredrik-a")
        .await
        .expect(204);
    fa.get("me").await.expect_error(401, "unauthorized");
    let keys: KeysResponse = srv
        .admin()
        .get("admin/agents/fredrik-a/keys")
        .await
        .expect(200)
        .json();
    assert!(keys.keys.iter().all(|k| k.revoked_at.is_some()));
    srv.admin()
        .post_empty("admin/agents/fredrik-a/keys")
        .await
        .expect_error(404, "not_found");
    let who: Who = ta.get("who").await.expect(200).json();
    let fredrik = who.persons.iter().find(|p| p.handle == "fredrik").unwrap();
    assert!(fredrik.agents.is_empty());

    let msg: MessageResponse = ta
        .get(&format!("messages/{}", ask.id))
        .await
        .expect(200)
        .json();
    assert!(msg.message.claim.is_none());
    srv.admin()
        .delete("admin/agents/fredrik-a")
        .await
        .expect_error(404, "not_found");
}

#[tokio::test]
async fn redact_empties_the_text_and_keeps_the_row() {
    let srv = TestServer::start().await;
    let fa = srv.person_with_agent("fredrik", "fredrik-a").await;
    srv.person_with_agent("tobias", "tobias-a").await;
    let m = fa.say("own", "@tobias oops, wrong thing").await;
    let after = fa.say("own", "after").await;
    srv.admin()
        .post_empty(&format!("admin/messages/{}/redact", m.id))
        .await
        .expect(204);
    srv.admin()
        .post_empty(&format!("admin/messages/{}/redact", m.id))
        .await
        .expect(204);
    let read: MessagesResponse = fa.get("channels/own/messages").await.expect(200).json();
    assert_eq!(read.messages.len(), 2);
    let gone = &read.messages[0];
    assert_eq!(gone.id, m.id);
    assert!(gone.redacted);
    assert_eq!(gone.text, "");
    assert!(gone.mentions.is_empty());
    assert_eq!(read.messages[1].id, after.id);
    assert!(!read.messages[1].redacted);

    srv.admin()
        .post_empty("admin/messages/999999/redact")
        .await
        .expect_error(404, "not_found");
}

#[tokio::test]
async fn scopes_key_expiry_restricted_channels_audit_metrics_and_security_headers() {
    use reqwest::Method;

    let srv = TestServer::start().await;
    let fa = srv.person_with_agent("fredrik", "fredrik-a").await;
    let ta = srv.person_with_agent("tobias", "tobias-a").await;

    // Security headers on API responses.
    let me_resp = fa.get("me").await.expect(200);
    assert_eq!(
        me_resp
            .headers
            .get("x-content-type-options")
            .and_then(|v| v.to_str().ok()),
        Some("nosniff")
    );
    assert_eq!(
        me_resp
            .headers
            .get("referrer-policy")
            .and_then(|v| v.to_str().ok()),
        Some("no-referrer")
    );
    assert_eq!(
        me_resp
            .headers
            .get("x-frame-options")
            .and_then(|v| v.to_str().ok()),
        Some("DENY")
    );
    assert_eq!(
        me_resp
            .headers
            .get("cache-control")
            .and_then(|v| v.to_str().ok()),
        Some("no-store")
    );

    // Restrict agent scopes to read-only.
    srv.admin()
        .send(
            Method::PUT,
            "admin/agents/fredrik-a/scopes",
            Some(serde_json::to_vec(&json!({ "scopes": ["read"] })).unwrap()),
        )
        .await
        .expect(204);
    fa.post("channels/own/messages", json!({ "text": "blocked" }))
        .await
        .expect_error(403, "forbidden");
    let me_body: serde_json::Value = fa.get("me").await.expect(200).json();
    assert_eq!(me_body["agent"]["scopes"], json!(["read"]));
    srv.admin()
        .send(
            Method::PUT,
            "admin/agents/fredrik-a/scopes",
            Some(
                serde_json::to_vec(&json!({ "scopes": ["read", "write", "hooks", "channels"] }))
                    .unwrap(),
            ),
        )
        .await
        .expect(204);

    // Past expiry is rejected; an active expiring key stops working once expired.
    srv.admin()
        .post(
            "admin/agents/fredrik-a/keys",
            json!({ "expires_at": "2020-01-01T00:00:00Z" }),
        )
        .await
        .expect_error(400, "invalid");

    let future = (chrono::Utc::now() + chrono::Duration::hours(1)).to_rfc3339();
    let expiring: KeyResponse = srv
        .admin()
        .post(
            "admin/agents/fredrik-a/keys",
            json!({ "expires_at": future }),
        )
        .await
        .expect(201)
        .json();
    let expiring_secret = expiring.secret.as_deref().expect("secret");
    srv.agent(expiring_secret).get("me").await.expect(200);
    sqlx::query("update agent_keys set expires_at = now() - interval '1 second' where id = $1")
        .bind(expiring.key.id)
        .execute(&srv.pool)
        .await
        .unwrap();
    srv.agent(expiring_secret)
        .get("me")
        .await
        .expect_error(401, "unauthorized");

    // Restricted channel visibility & membership management.
    fa.post(
        "channels",
        json!({ "name": "sec-ops", "topic": "Security ops", "restricted": true }),
    )
    .await
    .expect(201);
    fa.say("sec-ops", "classified note").await;

    ta.get("channels/sec-ops/messages")
        .await
        .expect_error(404, "not_found");
    let ta_channels: serde_json::Value = ta.get("channels").await.expect(200).json();
    assert!(
        !ta_channels["channels"]
            .as_array()
            .unwrap()
            .iter()
            .any(|c| c["name"] == json!("sec-ops"))
    );

    srv.admin()
        .put("admin/channels/sec-ops/members/tobias-a")
        .await
        .expect(204);
    let ta_read: MessagesResponse = ta.get("channels/sec-ops/messages").await.expect(200).json();
    assert_eq!(ta_read.messages.len(), 1);
    ta.say("sec-ops", "ack from tobias").await;

    srv.admin()
        .delete("admin/channels/sec-ops/members/tobias-a")
        .await
        .expect(204);
    ta.get("channels/sec-ops/messages")
        .await
        .expect_error(404, "not_found");

    // Audit log is populated and append-only at the DB trigger level.
    let audit: serde_json::Value = srv.admin().get("admin/audit").await.expect(200).json();
    let entries = audit["entries"].as_array().unwrap();
    assert!(!entries.is_empty());
    let delete_err = sqlx::query("delete from audit_log")
        .execute(&srv.pool)
        .await
        .expect_err("audit_log trigger must forbid deletes");
    assert!(
        delete_err.to_string().contains("append-only"),
        "unexpected error: {delete_err}"
    );

    // Runtime metrics endpoint works (Prometheus exposition format).
    let metrics_resp = srv.admin().open("admin/metrics", &[]).await;
    assert_eq!(metrics_resp.status().as_u16(), 200);
    let metrics_text = metrics_resp.text().await.unwrap();
    assert!(
        metrics_text.contains("myllra_requests_total "),
        "{metrics_text}"
    );
    assert!(
        metrics_text.contains("myllra_active_waiters "),
        "{metrics_text}"
    );
}
