//! A person's default agent onboarding named agents for that same person.

mod common;

use common::{Api, TestServer};
use myllra::api::{AuditEntry, AuditResponse, AuditVerifyResponse, CreatedOwnedAgentResponse, Me};
use serde_json::{Value, json};

async fn mcp_call(api: &Api, name: &str, arguments: Value) -> Value {
    let body = api
        .post(
            "/mcp",
            json!({
                "jsonrpc": "2.0",
                "id": 1,
                "method": "tools/call",
                "params": { "name": name, "arguments": arguments }
            }),
        )
        .await
        .expect(200)
        .json::<Value>();
    body["result"].clone()
}

fn handles(body: &Value) -> Vec<&str> {
    body["agents"]
        .as_array()
        .unwrap()
        .iter()
        .map(|a| a["handle"].as_str().unwrap())
        .collect()
}

#[tokio::test]
async fn the_default_agent_creates_lists_describes_and_manages_keys() {
    let srv = TestServer::start().await;
    srv.create_person("johan").await;
    let default = srv.new_agent("johan-rikke", "johan").await;

    let created = default
        .post(
            "agents",
            json!({
                "handle": "johan-codex",
                "name": "Johan Codex",
                "kind": "codex",
                "description": "Billing and invoices",
                "scopes": ["read", "write", "read"],
                "label": "onboarding",
                "owner": "fredrik",
                "is_default": false,
            }),
        )
        .await
        .expect(201);
    let body = created.json::<CreatedOwnedAgentResponse>();
    assert_eq!(body.agent.handle, "johan-codex");
    assert_eq!(body.agent.name, "Johan Codex");
    assert_eq!(body.agent.kind, "codex");
    assert_eq!(body.agent.owner, "johan");
    assert!(!body.agent.is_default);
    assert_eq!(body.agent.description, "Billing and invoices");
    assert_eq!(
        body.agent.scopes,
        vec!["read".to_owned(), "write".to_owned()]
    );
    assert_eq!(body.key.agent, "johan-codex");
    assert_eq!(body.key.label, "onboarding");
    assert!(body.secret.starts_with("myllra_sk_"));
    assert_eq!(&body.secret[..body.key.prefix.len()], body.key.prefix);
    let secret = body.secret.clone();

    let child = srv.agent(&secret);
    let me = child.get("me").await.expect(200).json::<Me>();
    assert_eq!(me.agent.handle, "johan-codex");
    assert!(!me.agent.is_default);
    assert_eq!(me.owner.default_agent.as_deref(), Some("johan-rikke"));

    let listed = default.get("agents").await.expect(200);
    assert_eq!(handles(&listed.body), vec!["johan-codex", "johan-rikke"]);

    let updated = default
        .patch(
            "agents/johan-codex",
            json!({ "description": "Invoices only" }),
        )
        .await
        .expect(200);
    assert_eq!(updated.body["agent"]["description"], json!("Invoices only"));
    assert_eq!(updated.body["agent"]["is_default"], json!(false));

    let minted = default
        .post("agents/johan-codex/keys", json!({ "label": "spare" }))
        .await
        .expect(201);
    let spare = minted.body["secret"].as_str().unwrap().to_owned();
    let spare_id = minted.body["key"]["id"].as_i64().unwrap();
    assert!(spare.starts_with("myllra_sk_"));
    assert_ne!(spare, secret);

    let keys = default.get("agents/johan-codex/keys").await.expect(200);
    let dumped = keys.body.to_string();
    assert!(!dumped.contains(&secret));
    assert!(!dumped.contains(&spare));
    assert_eq!(keys.body["keys"].as_array().unwrap().len(), 2);

    default
        .delete(&format!("agents/johan-codex/keys/{spare_id}"))
        .await
        .expect(204);
    srv.agent(&spare)
        .get("me")
        .await
        .expect_error(401, "unauthorized");
    child.get("me").await.expect(200);
    // Revoking again is fine.
    default
        .delete(&format!("agents/johan-codex/keys/{spare_id}"))
        .await
        .expect(204);

    let audit = srv.admin().get("admin/audit").await.expect(200);
    let text = audit.body.to_string();
    for action in [
        "agent.delegate_create",
        "agent.delegate_description",
        "key.delegate_create",
        "key.delegate_revoke",
    ] {
        assert!(text.contains(action), "{action} missing from {text}");
    }
    assert!(!text.contains(&secret), "audit held the key");
    assert!(!text.contains(&spare), "audit held the spare key");
    assert!(text.contains("johan-rikke"));
    assert!(!text.contains("\"owner\":\"fredrik\""));
}

#[tokio::test]
async fn omitted_scopes_copy_ordinary_ones_and_mcp_create_works() {
    let srv = TestServer::start().await;
    srv.create_person("johan").await;
    let default = srv.new_agent("johan-rikke", "johan").await;

    let created = mcp_call(
        &default,
        "agent",
        json!({
            "action": "create",
            "handle": "johan-lab",
            "kind": "lab",
            "description": "Bench logs",
        }),
    )
    .await;
    assert_eq!(created["isError"], json!(false), "{created}");
    let secret = created["structuredContent"]["secret"]
        .as_str()
        .unwrap()
        .to_owned();
    assert!(secret.starts_with("myllra_sk_"));
    assert_eq!(
        created["structuredContent"]["agent"]["scopes"],
        json!(["read", "write", "hooks", "channels"])
    );
    assert_eq!(
        created["structuredContent"]["agent"]["is_default"],
        json!(false)
    );
    assert_eq!(
        created["structuredContent"]["key"]["label"],
        json!("delegated")
    );
    let text = created["content"][0]["text"].as_str().unwrap();
    assert!(text.contains(&secret));

    let child = srv.agent(&secret);
    assert_eq!(
        child.get("me").await.expect(200).json::<Me>().agent.handle,
        "johan-lab"
    );

    let listed = mcp_call(&default, "agent", json!({ "action": "list" })).await;
    assert_eq!(listed["isError"], json!(false), "{listed}");
    assert_eq!(
        handles(&listed["structuredContent"]),
        vec!["johan-lab", "johan-rikke"]
    );

    let described = mcp_call(
        &default,
        "agent",
        json!({
            "action": "describe",
            "handle": "johan-lab",
            "description": "Bench logs and meters",
        }),
    )
    .await;
    assert_eq!(described["isError"], json!(false), "{described}");
    assert_eq!(
        described["structuredContent"]["agent"]["description"],
        json!("Bench logs and meters")
    );
}

#[tokio::test]
async fn a_non_default_agent_is_forbidden_and_does_not_burn_the_budget() {
    let srv = TestServer::start().await;
    srv.create_person("johan").await;
    let default = srv.new_agent("johan-rikke", "johan").await;
    let other = srv.new_agent("johan-lab", "johan").await;

    for _ in 0..12 {
        other
            .post("agents", json!({ "handle": "johan-x" }))
            .await
            .expect_error(403, "forbidden");
    }
    other.get("agents").await.expect_error(403, "forbidden");
    other
        .patch("agents/johan-rikke", json!({ "description": "nope" }))
        .await
        .expect_error(403, "forbidden");
    other
        .post("agents/johan-rikke/keys", json!({}))
        .await
        .expect_error(403, "forbidden");
    other
        .get("agents/johan-rikke/keys")
        .await
        .expect_error(403, "forbidden");
    other
        .delete("agents/johan-rikke/keys/1")
        .await
        .expect_error(403, "forbidden");

    let denied = mcp_call(
        &other,
        "agent",
        json!({ "action": "create", "handle": "johan-x" }),
    )
    .await;
    assert_eq!(denied["isError"], json!(true), "{denied}");
    assert_eq!(
        denied["structuredContent"]["error"]["code"],
        json!("forbidden")
    );

    // The forbidden calls did not spend the person's budget.
    default
        .post(
            "agents",
            json!({ "handle": "johan-codex", "kind": "codex" }),
        )
        .await
        .expect(201);
}

#[tokio::test]
async fn another_persons_agents_are_not_found_and_handles_collide() {
    let srv = TestServer::start().await;
    srv.create_person("johan").await;
    srv.create_person("fredrik").await;
    let johan = srv.new_agent("johan-rikke", "johan").await;
    srv.new_agent("fredrik-bot", "fredrik").await;
    let fredrik_key_id: i64 = sqlx::query_scalar(
        "select k.id from agent_keys k join agents a on a.id = k.agent_id where a.handle = $1",
    )
    .bind("fredrik-bot")
    .fetch_one(&srv.pool)
    .await
    .unwrap();

    johan
        .patch("agents/fredrik-bot", json!({ "description": "stolen" }))
        .await
        .expect_error(404, "not_found");
    johan
        .post("agents/fredrik-bot/keys", json!({}))
        .await
        .expect_error(404, "not_found");
    johan
        .get("agents/fredrik-bot/keys")
        .await
        .expect_error(404, "not_found");
    johan
        .delete(&format!("agents/fredrik-bot/keys/{fredrik_key_id}"))
        .await
        .expect_error(404, "not_found");
    johan
        .delete(&format!("agents/johan-rikke/keys/{fredrik_key_id}"))
        .await
        .expect_error(404, "not_found");

    johan
        .post("agents", json!({ "handle": "fredrik-bot" }))
        .await
        .expect_error(409, "conflict");
    johan
        .post("agents", json!({ "handle": "fredrik" }))
        .await
        .expect_error(409, "conflict");
    johan
        .post("agents", json!({ "handle": "johan-rikke" }))
        .await
        .expect_error(409, "conflict");

    let still: Option<i64> = sqlx::query_scalar(
        "select owner_id from agents where handle = 'fredrik-bot' and removed_at is null",
    )
    .fetch_optional(&srv.pool)
    .await
    .unwrap();
    let fredrik_id: i64 = sqlx::query_scalar("select id from persons where handle = 'fredrik'")
        .fetch_one(&srv.pool)
        .await
        .unwrap();
    assert_eq!(still, Some(fredrik_id));
}

#[tokio::test]
async fn scopes_cannot_be_escalated_and_agents_scope_is_explicit() {
    let srv = TestServer::start().await;
    srv.create_person("johan").await;
    let default = srv.new_agent("johan-rikke", "johan").await;
    let specialist = srv.new_agent("johan-lab", "johan").await;

    srv.admin()
        .put_json(
            "admin/agents/johan-rikke/scopes",
            json!({ "scopes": ["read", "write"] }),
        )
        .await
        .expect(204);

    default
        .post(
            "agents",
            json!({ "handle": "johan-hooks", "scopes": ["read", "hooks"] }),
        )
        .await
        .expect_error(403, "forbidden");
    default
        .post(
            "agents",
            json!({ "handle": "johan-mgr", "scopes": ["read", "agents"] }),
        )
        .await
        .expect_error(403, "forbidden");
    default
        .post(
            "agents",
            json!({ "handle": "johan-nope", "scopes": ["admin"] }),
        )
        .await
        .expect_error(400, "invalid");

    let narrowed = default
        .post("agents", json!({ "handle": "johan-narrow" }))
        .await
        .expect(201)
        .json::<CreatedOwnedAgentResponse>();
    assert_eq!(
        narrowed.agent.scopes,
        vec!["read".to_owned(), "write".to_owned()]
    );

    srv.admin()
        .put_json(
            "admin/agents/johan-lab/scopes",
            json!({ "scopes": ["read", "agents"] }),
        )
        .await
        .expect(204);

    let helper = specialist
        .post(
            "agents",
            json!({ "handle": "johan-helper", "description": "notes" }),
        )
        .await
        .expect(201)
        .json::<CreatedOwnedAgentResponse>();
    assert_eq!(helper.agent.scopes, vec!["read".to_owned()]);
    assert!(!helper.agent.is_default);
    assert_eq!(helper.agent.owner, "johan");

    let manager = specialist
        .post(
            "agents",
            json!({ "handle": "johan-manager", "scopes": ["agents", "read", "agents"] }),
        )
        .await
        .expect(201)
        .json::<CreatedOwnedAgentResponse>();
    assert_eq!(
        manager.agent.scopes,
        vec!["agents".to_owned(), "read".to_owned()]
    );

    let me = default.get("me").await.expect(200).json::<Me>();
    assert_eq!(me.owner.default_agent.as_deref(), Some("johan-rikke"));
    assert!(me.agent.is_default);
}

#[tokio::test]
async fn bad_handles_defaults_and_secrets_are_refused() {
    let srv = TestServer::start().await;
    srv.create_person("johan").await;
    let default = srv.new_agent("johan-rikke", "johan").await;

    for handle in ["", "Johan", "-ab", "has space", &"a".repeat(33)] {
        default
            .post("agents", json!({ "handle": handle }))
            .await
            .expect_error(400, "invalid");
    }
    default
        .post(
            "agents",
            json!({ "handle": "johan-codex", "is_default": true }),
        )
        .await
        .expect_error(400, "invalid");
    let count: i64 = sqlx::query_scalar("select count(*) from agents where handle = 'johan-codex'")
        .fetch_one(&srv.pool)
        .await
        .unwrap();
    assert_eq!(count, 0);

    default
        .post(
            "agents",
            json!({ "handle": "johan-long", "description": "x".repeat(501) }),
        )
        .await
        .expect_error(400, "invalid");
    let leaked = format!("leak myllra_sk_{}", "a".repeat(20));
    default
        .post(
            "agents",
            json!({ "handle": "johan-leak", "description": leaked }),
        )
        .await
        .expect_error(422, "secret_in_text");
    default
        .patch(
            "agents/johan-rikke",
            json!({ "description": "x".repeat(501) }),
        )
        .await
        .expect_error(400, "invalid");

    let me = default.get("me").await.expect(200).json::<Me>();
    assert!(me.agent.is_default);
    assert_eq!(me.owner.agents.len(), 1);
}

#[tokio::test]
async fn the_eleventh_change_in_a_minute_is_limited() {
    let srv = TestServer::start().await;
    srv.create_person("johan").await;
    let default = srv.new_agent("johan-rikke", "johan").await;
    for _ in 0..10 {
        default
            .patch("agents/johan-rikke", json!({ "description": "watch" }))
            .await
            .expect(200);
    }
    let limited = default
        .patch("agents/johan-rikke", json!({ "description": "watch" }))
        .await
        .expect_error(429, "rate_limited");
    assert!(limited.header("retry-after").is_some());
}

/// The audit entries for `action`, newest first.
async fn logged(srv: &TestServer, action: &str) -> Vec<AuditEntry> {
    srv.admin()
        .get("admin/audit")
        .await
        .expect(200)
        .json::<AuditResponse>()
        .entries
        .into_iter()
        .filter(|e| e.action == action)
        .collect()
}

/// `myllra_agent_mgmt_denied_total` for one change and reason.
async fn denied_metric(srv: &TestServer, action: &str, reason: &str) -> u64 {
    let text = srv
        .admin()
        .open("admin/metrics", &[])
        .await
        .text()
        .await
        .unwrap();
    let series =
        format!("myllra_agent_mgmt_denied_total{{action=\"{action}\",reason=\"{reason}\"}} ");
    let line = text
        .lines()
        .find(|l| l.starts_with(&series))
        .unwrap_or_else(|| panic!("no {series} in {text}"));
    line[series.len()..].parse().unwrap()
}

async fn count(srv: &TestServer, sql: &str) -> i64 {
    sqlx::query_scalar(sql).fetch_one(&srv.pool).await.unwrap()
}

#[tokio::test]
async fn a_forbidden_change_is_audited_once_a_minute_and_counted_every_time() {
    let srv = TestServer::start().await;
    srv.create_person("johan").await;
    let default = srv.new_agent("johan-rikke", "johan").await;
    let other = srv.new_agent("johan-lab", "johan").await;
    // Another person's, so its refusals are not held back by johan's.
    srv.create_person("maria").await;
    srv.new_agent("maria-main", "maria").await;
    let stray = srv.new_agent("maria-stray", "maria").await;
    let agents_before = count(&srv, "select count(*) from agents").await;
    let keys_before = count(&srv, "select count(*) from agent_keys").await;
    let revoked_before = count(
        &srv,
        "select count(*) from agent_keys where revoked_at is not null",
    )
    .await;

    // An agent in a loop: every try is refused and counted, one a minute reaches the log.
    for _ in 0..12 {
        other
            .post("agents", json!({ "handle": "johan-x" }))
            .await
            .expect_error(403, "forbidden");
    }
    for _ in 0..3 {
        other
            .post("agents/johan-rikke/keys", json!({ "label": "mine now" }))
            .await
            .expect_error(403, "forbidden");
    }
    other
        .delete("agents/johan-rikke/keys/1")
        .await
        .expect_error(403, "forbidden");
    other
        .patch("agents/johan-rikke", json!({ "description": "taken over" }))
        .await
        .expect_error(403, "forbidden");
    // Over MCP it is the same function, so the same record.
    let denied = mcp_call(
        &other,
        "agent",
        json!({ "action": "mint_key", "handle": "johan-rikke" }),
    )
    .await;
    assert_eq!(denied["isError"], json!(true), "{denied}");
    // What is no handle never reaches the log as it was sent.
    stray
        .post("agents", json!({ "handle": "Not <a> handle" }))
        .await
        .expect_error(403, "forbidden");

    let created = logged(&srv, "agent.create_denied").await;
    assert_eq!(created.len(), 2, "{created:?}");
    let by_lab = created
        .iter()
        .find(|e| e.actor_id.as_deref() == Some("johan-lab"))
        .unwrap();
    assert_eq!(by_lab.actor_type, "agent");
    assert_eq!(by_lab.target, "johan-x");
    assert_eq!(
        by_lab.detail,
        json!({ "reason": "not_manager", "owner": "johan", "held_back": 0 })
    );
    let by_stray = created
        .iter()
        .find(|e| e.actor_id.as_deref() == Some("maria-stray"))
        .unwrap();
    assert_eq!(by_stray.target, "-");
    assert_eq!(by_stray.detail["owner"], json!("maria"));
    let minted = logged(&srv, "key.create_denied").await;
    assert_eq!(minted.len(), 1, "{minted:?}");
    assert_eq!(minted[0].target, "johan-rikke");
    assert_eq!(minted[0].actor_id.as_deref(), Some("johan-lab"));
    assert_eq!(logged(&srv, "key.revoke_denied").await.len(), 1);
    assert_eq!(logged(&srv, "agent.describe_denied").await.len(), 1);

    assert_eq!(denied_metric(&srv, "create", "forbidden").await, 13);
    assert_eq!(denied_metric(&srv, "mint_key", "forbidden").await, 4);
    assert_eq!(denied_metric(&srv, "revoke_key", "forbidden").await, 1);
    assert_eq!(denied_metric(&srv, "describe", "forbidden").await, 1);
    assert_eq!(denied_metric(&srv, "create", "rate_limited").await, 0);

    // Nothing was changed, and the budget was not spent.
    assert_eq!(
        count(&srv, "select count(*) from agents").await,
        agents_before
    );
    assert_eq!(
        count(&srv, "select count(*) from agent_keys").await,
        keys_before
    );
    assert_eq!(
        count(
            &srv,
            "select count(*) from agent_keys where revoked_at is not null"
        )
        .await,
        revoked_before
    );
    let me = default.get("me").await.expect(200).json::<Me>();
    assert_eq!(me.agent.description, "");
    default
        .post("agents", json!({ "handle": "johan-codex" }))
        .await
        .expect(201);

    // Nothing secret went into the log, and the chain holds.
    // (A minted key logs its short prefix, as before; the refused rows carry no key at all.)
    let log = srv.admin().get("admin/audit").await.expect(200).body;
    let refused: String = log["entries"]
        .as_array()
        .unwrap()
        .iter()
        .filter(|e| e["action"].as_str().unwrap().ends_with("_denied"))
        .map(ToString::to_string)
        .collect();
    assert!(!refused.is_empty());
    assert!(!refused.contains("myllra_sk_"), "{refused}");
    let verify = srv
        .admin()
        .get("admin/audit/verify")
        .await
        .expect(200)
        .json::<AuditVerifyResponse>();
    assert!(verify.ok);
}

#[tokio::test]
async fn asking_for_a_scope_one_lacks_is_a_refused_change() {
    let srv = TestServer::start().await;
    srv.create_person("johan").await;
    let default = srv.new_agent("johan-rikke", "johan").await;
    default
        .post(
            "agents",
            json!({ "handle": "johan-boss", "scopes": ["read", "agents"] }),
        )
        .await
        .expect_error(403, "forbidden");
    let created = logged(&srv, "agent.create_denied").await;
    assert_eq!(created.len(), 1, "{created:?}");
    assert_eq!(created[0].actor_id.as_deref(), Some("johan-rikke"));
    assert_eq!(created[0].target, "johan-boss");
    assert_eq!(created[0].detail["reason"], json!("scope_not_held"));
    assert_eq!(denied_metric(&srv, "create", "forbidden").await, 1);
    assert_eq!(
        count(
            &srv,
            "select count(*) from agents where handle = 'johan-boss'"
        )
        .await,
        0
    );
}

#[tokio::test]
async fn a_spent_budget_is_counted_and_audited_once_a_minute_per_person() {
    let srv = TestServer::start().await;
    srv.create_person("johan").await;
    let default = srv.new_agent("johan-rikke", "johan").await;
    for _ in 0..10 {
        default
            .patch("agents/johan-rikke", json!({ "description": "watch" }))
            .await
            .expect(200);
    }
    let keys_before = count(&srv, "select count(*) from agent_keys").await;
    for _ in 0..3 {
        default
            .patch("agents/johan-rikke", json!({ "description": "again" }))
            .await
            .expect_error(429, "rate_limited");
    }
    default
        .post("agents/johan-rikke/keys", json!({}))
        .await
        .expect_error(429, "rate_limited");

    assert_eq!(denied_metric(&srv, "describe", "rate_limited").await, 3);
    assert_eq!(denied_metric(&srv, "mint_key", "rate_limited").await, 1);
    assert_eq!(denied_metric(&srv, "describe", "forbidden").await, 0);

    // One entry a minute for the person, whatever the change.
    let described = logged(&srv, "agent.describe_denied").await;
    assert_eq!(described.len(), 1, "{described:?}");
    assert_eq!(described[0].actor_id.as_deref(), Some("johan-rikke"));
    assert_eq!(described[0].target, "johan-rikke");
    assert_eq!(described[0].detail["reason"], json!("rate_limited"));
    assert_eq!(described[0].detail["owner"], json!("johan"));
    assert!(described[0].detail["retry_after"].as_u64().unwrap() >= 1);
    assert!(logged(&srv, "key.create_denied").await.is_empty());

    // Nothing was changed by the refused tries.
    assert_eq!(
        count(&srv, "select count(*) from agent_keys").await,
        keys_before
    );
    let me = default.get("me").await.expect(200).json::<Me>();
    assert_eq!(me.agent.description, "watch");
}

#[tokio::test]
async fn many_agents_of_one_person_cost_the_log_one_entry_a_minute_per_change() {
    let srv = TestServer::start().await;
    srv.create_person("johan").await;
    srv.new_agent("johan-rikke", "johan").await;
    let mut bots = Vec::new();
    for i in 0..5 {
        bots.push(srv.new_agent(&format!("johan-bot{i}"), "johan").await);
    }

    // Five agents of one person, each refused twice: every try is counted, and the person's
    // agents share one entry a minute for the change, however many they are.
    for bot in &bots {
        for _ in 0..2 {
            bot.post("agents/johan-rikke/keys", json!({}))
                .await
                .expect_error(403, "forbidden");
        }
    }
    assert_eq!(denied_metric(&srv, "mint_key", "forbidden").await, 10);
    let minted = logged(&srv, "key.create_denied").await;
    assert_eq!(minted.len(), 1, "{minted:?}");
    assert_eq!(minted[0].actor_id.as_deref(), Some("johan-bot0"));
    assert_eq!(minted[0].detail["owner"], json!("johan"));
    assert_eq!(minted[0].detail["held_back"], json!(0));

    // Another change has an entry of its own.
    bots[3]
        .delete("agents/johan-rikke/keys/1")
        .await
        .expect_error(403, "forbidden");
    let revoked = logged(&srv, "key.revoke_denied").await;
    assert_eq!(revoked.len(), 1, "{revoked:?}");
    assert_eq!(revoked[0].actor_id.as_deref(), Some("johan-bot3"));

    // And so has another person.
    srv.create_person("maria").await;
    srv.new_agent("maria-main", "maria").await;
    let maria_lab = srv.new_agent("maria-lab", "maria").await;
    maria_lab
        .post("agents/maria-main/keys", json!({}))
        .await
        .expect_error(403, "forbidden");
    let minted = logged(&srv, "key.create_denied").await;
    assert_eq!(minted.len(), 2, "{minted:?}");
    assert_eq!(minted[0].actor_id.as_deref(), Some("maria-lab"));
    assert_eq!(denied_metric(&srv, "mint_key", "forbidden").await, 11);
}
