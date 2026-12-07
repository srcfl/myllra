//! The audit log names who did each thing: the admin token, an agent, or the server itself, with
//! the session and client when there are any, and no secret and no address. An entry from before
//! actors were recorded reads as unknown, and the hash chain covers the actor.

mod common;

use common::TestServer;
use myllra::api::{AuditBreakReason, AuditEntry, AuditResponse, AuditVerifyResponse};
use serde_json::json;

async fn log(srv: &TestServer, query: &str) -> Vec<AuditEntry> {
    srv.admin()
        .get(&format!("admin/audit{query}"))
        .await
        .expect(200)
        .json::<AuditResponse>()
        .entries
}

fn entry<'a>(entries: &'a [AuditEntry], action: &str, target: &str) -> &'a AuditEntry {
    entries
        .iter()
        .find(|e| e.action == action && e.target == target)
        .unwrap_or_else(|| panic!("no {action} for {target} in {entries:?}"))
}

async fn verify(srv: &TestServer) -> AuditVerifyResponse {
    srv.admin()
        .get("admin/audit/verify")
        .await
        .expect(200)
        .json()
}

/// A call with the admin token and a User-Agent, as the command line makes it.
async fn admin_post(srv: &TestServer, path: &str, user_agent: &str, body: serde_json::Value) {
    let res = srv
        .http
        .post(srv.admin().url(path))
        .bearer_auth(srv.admin_token.as_deref().unwrap())
        .header("user-agent", user_agent)
        .json(&body)
        .send()
        .await
        .unwrap();
    assert_eq!(res.status().as_u16(), 201);
}

#[tokio::test]
async fn the_admin_token_is_named_by_a_label_and_its_client_never_the_token() {
    let srv = TestServer::start().await;
    admin_post(
        &srv,
        "admin/persons",
        "myllra/0.7.1 (linux)",
        json!({ "handle": "fredrik", "name": "Fredrik" }),
    )
    .await;
    let entries = log(&srv, "").await;
    let e = entry(&entries, "person.create", "fredrik");
    assert_eq!(e.actor_type, "admin_token");
    assert_eq!(e.actor_id.as_deref(), Some("admin-token"));
    assert_eq!(e.actor_name, None);
    assert_eq!(e.actor_session, None);
    assert_eq!(e.actor_client.as_deref(), Some("myllra/0.7.1"));

    let raw = serde_json::to_string(&entries).unwrap();
    assert!(!raw.contains(srv.admin_token.as_deref().unwrap()));
    assert!(!raw.contains("127.0.0.1"), "an address in the log: {raw}");
    assert!(verify(&srv).await.ok);
}

#[tokio::test]
async fn an_agent_is_named_with_its_session_and_client() {
    let srv = TestServer::start().await;
    let fa = srv.person_with_agent("fredrik", "fredrik-a").await;
    srv.create_channel(&fa, "ops").await;

    let key = srv.create_key("fredrik-a").await;
    let res = srv
        .http
        .patch(fa.url("channels/ops"))
        .bearer_auth(&key)
        .header("myllra-session", "mac/work")
        .header("user-agent", "myllra/0.7.1")
        .json(&json!({ "topic": "Who did this" }))
        .send()
        .await
        .unwrap();
    assert_eq!(res.status().as_u16(), 200);

    let entries = log(&srv, "").await;
    let e = entry(&entries, "channel.topic_updated", "ops");
    assert_eq!(e.actor_type, "agent");
    assert_eq!(e.actor_id.as_deref(), Some("fredrik-a"));
    assert_eq!(e.actor_name.as_deref(), Some("fredrik-a"));
    assert_eq!(e.actor_session.as_deref(), Some("mac/work"));
    assert_eq!(e.actor_client.as_deref(), Some("myllra/0.7.1"));
    let raw = serde_json::to_string(&entries).unwrap();
    assert!(!raw.contains(&key), "a key in the log");
    assert!(!raw.contains("127.0.0.1"), "an address in the log: {raw}");
    assert!(verify(&srv).await.ok);
}

#[tokio::test]
async fn an_agent_that_manages_agents_is_named_not_the_admin() {
    let srv = TestServer::start().await;
    let default = srv.person_with_agent("johan", "johan-a").await;
    default
        .post("agents", json!({ "handle": "johan-codex", "kind": "test" }))
        .await
        .expect(201);
    let entries = log(&srv, "").await;
    let e = entry(&entries, "agent.delegate_create", "johan-codex");
    assert_eq!(e.actor_type, "agent");
    assert_eq!(e.actor_id.as_deref(), Some("johan-a"));
    assert!(e.actor_session.is_some());
}

#[tokio::test]
async fn a_lease_that_runs_out_is_the_servers_doing() {
    let srv = TestServer::start().await;
    let ann = srv.person_with_agent("ann", "ann-a").await;
    let took: myllra::api::LeaseResponse = ann
        .post("leases", json!({ "resource": "bench:zap-7" }))
        .await
        .expect(201)
        .json();
    sqlx::query(
        "update leases set taken_at = now() - interval '2 hours',
                renewed_at = now() - interval '2 hours',
                expires_at = now() - interval '1 second'
          where id = $1",
    )
    .bind(took.lease.id)
    .execute(&srv.pool)
    .await
    .unwrap();
    // Taking the same resource again sweeps the lease that ran out.
    let bob = srv.person_with_agent("bob", "bob-a").await;
    bob.post("leases", json!({ "resource": "bench:zap-7" }))
        .await
        .expect(201);
    let entries = log(&srv, "").await;
    let e = entry(&entries, "lease.lapsed", "bench:zap-7");
    assert_eq!(e.actor_type, "system");
    assert_eq!(e.actor_id, None);
    assert!(entries.iter().any(|e| e.action == "lease.taken"
        && e.target == "bench:zap-7"
        && e.actor_id.as_deref() == Some("ann-a")));
    assert!(verify(&srv).await.ok);
}

#[tokio::test]
async fn an_entry_without_an_actor_reads_as_unknown_and_the_chain_still_holds() {
    let srv = TestServer::start().await;
    // As a row written before the actor columns: no actor at all.
    sqlx::query("insert into audit_log (action, target, detail) values ('old.thing', 'x', '{}')")
        .execute(&srv.pool)
        .await
        .unwrap();
    srv.create_person("fredrik").await;
    let entries = log(&srv, "").await;
    let old = entry(&entries, "old.thing", "x");
    assert_eq!(old.actor_type, "unknown");
    assert_eq!(old.actor_id, None);
    assert_eq!(old.actor_client, None);
    assert_eq!(
        entry(&entries, "person.create", "fredrik").actor_type,
        "admin_token"
    );
    assert!(verify(&srv).await.ok);
}

#[tokio::test]
async fn the_log_is_filtered_by_actor_id_name_or_type() {
    let srv = TestServer::start().await;
    let fa = srv.person_with_agent("fredrik", "fredrik-a").await;
    srv.create_channel(&fa, "ops").await;
    fa.patch("channels/ops", json!({ "topic": "Filter me" }))
        .await
        .expect(200);
    sqlx::query("insert into audit_log (action, target, detail) values ('old.thing', 'x', '{}')")
        .execute(&srv.pool)
        .await
        .unwrap();

    let by_agent = log(&srv, "?actor=Fredrik-A").await;
    assert!(!by_agent.is_empty());
    assert!(
        by_agent
            .iter()
            .all(|e| e.actor_id.as_deref() == Some("fredrik-a"))
    );

    let by_admin = log(&srv, "?actor=admin-token").await;
    assert!(by_admin.iter().any(|e| e.action == "person.create"));
    assert!(by_admin.iter().all(|e| e.actor_type == "admin_token"));

    let by_type = log(&srv, "?actor=agent").await;
    assert!(by_type.iter().all(|e| e.actor_type == "agent"));
    assert_eq!(by_type.len(), by_agent.len());

    let unknown = log(&srv, "?actor=unknown").await;
    assert_eq!(unknown.len(), 1);
    assert_eq!(unknown[0].action, "old.thing");

    assert!(log(&srv, "?actor=nobody").await.is_empty());
    assert!(log(&srv, "?actor=").await.len() > by_agent.len());
}

/// Runs SQL with the append-only trigger out of the way, as someone with the database's
/// credentials could.
async fn tamper(srv: &TestServer, sql: &str, seq: i64) {
    let mut tx = srv.pool.begin().await.unwrap();
    sqlx::query("alter table audit_log disable trigger audit_log_append_only")
        .execute(&mut *tx)
        .await
        .unwrap();
    sqlx::query(sql).bind(seq).execute(&mut *tx).await.unwrap();
    sqlx::query("alter table audit_log enable trigger audit_log_append_only")
        .execute(&mut *tx)
        .await
        .unwrap();
    tx.commit().await.unwrap();
}

#[tokio::test]
async fn changing_or_removing_the_actor_breaks_the_chain() {
    let srv = TestServer::start().await;
    let fa = srv.person_with_agent("fredrik", "fredrik-a").await;
    srv.create_channel(&fa, "ops").await;
    assert!(verify(&srv).await.ok);

    tamper(
        &srv,
        "update audit_log set actor_id = 'someone-else' where seq = $1",
        2,
    )
    .await;
    let broken = verify(&srv).await.broken.unwrap();
    assert_eq!((broken.seq, broken.reason), (2, AuditBreakReason::Changed));

    tamper(
        &srv,
        "update audit_log set actor_id = 'admin-token' where seq = $1",
        2,
    )
    .await;
    assert!(verify(&srv).await.ok);

    // Taking the actor off an entry is a change as well, not a way back to an unknown actor.
    tamper(
        &srv,
        "update audit_log
            set actor_type = null, actor_id = null, actor_name = null,
                actor_session = null, actor_client = null
          where seq = $1",
        2,
    )
    .await;
    let broken = verify(&srv).await.broken.unwrap();
    assert_eq!((broken.seq, broken.reason), (2, AuditBreakReason::Changed));
}

#[tokio::test]
async fn an_actor_cannot_be_put_on_an_entry_that_had_none() {
    let srv = TestServer::start().await;
    sqlx::query("insert into audit_log (action, target, detail) values ('old.thing', 'x', '{}')")
        .execute(&srv.pool)
        .await
        .unwrap();
    srv.create_person("fredrik").await;
    assert!(verify(&srv).await.ok);

    // The fields without a type are refused outright.
    let mut tx = srv.pool.begin().await.unwrap();
    sqlx::query("alter table audit_log disable trigger audit_log_append_only")
        .execute(&mut *tx)
        .await
        .unwrap();
    let refused = sqlx::query("update audit_log set actor_id = 'someone' where seq = 1")
        .execute(&mut *tx)
        .await;
    assert!(refused.is_err(), "an actor id without a type was taken");
    tx.rollback().await.unwrap();

    // Without the check in the way, the hash still sees them.
    let mut tx = srv.pool.begin().await.unwrap();
    for sql in [
        "alter table audit_log disable trigger audit_log_append_only",
        "alter table audit_log drop constraint audit_log_actor_whole",
        "update audit_log set actor_id = 'someone', actor_client = 'x' where seq = 1",
        "alter table audit_log enable trigger audit_log_append_only",
    ] {
        sqlx::query(sql).execute(&mut *tx).await.unwrap();
    }
    tx.commit().await.unwrap();
    let broken = verify(&srv).await.broken.unwrap();
    assert_eq!((broken.seq, broken.reason), (1, AuditBreakReason::Changed));
}
