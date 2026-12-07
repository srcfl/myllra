//! The audit log's hash chain: every entry names the hash of the one before it, and
//! `GET /api/v1/admin/audit/verify` finds the first entry that was changed or taken out.

mod common;

use common::{Api, TestServer};
use myllra::api::{AuditBreakReason, AuditResponse, AuditVerifyResponse};
use serde_json::json;

/// Writes one audit entry per call: a topic change on `#ops`.
async fn touch(api: &Api, n: usize) {
    api.patch("channels/ops", json!({ "topic": format!("Topic {n}") }))
        .await
        .expect(200);
}

async fn verify(srv: &TestServer) -> AuditVerifyResponse {
    srv.admin()
        .get("admin/audit/verify")
        .await
        .expect(200)
        .json()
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
async fn an_empty_log_holds_and_has_no_head() {
    let srv = TestServer::start().await;
    let v = verify(&srv).await;
    assert!(v.ok);
    assert_eq!(v.entries, 0);
    assert_eq!(v.head, None);
    assert_eq!(v.broken, None);
}

#[tokio::test]
async fn each_entry_names_the_one_before_and_verify_reports_the_head() {
    let srv = TestServer::start().await;
    let fa = srv.person_with_agent("fredrik", "fredrik-a").await;
    srv.create_channel(&fa, "ops").await;
    for n in 0..5 {
        touch(&fa, n).await;
    }
    let log: AuditResponse = srv.admin().get("admin/audit").await.expect(200).json();
    let newest = &log.entries[0];
    let v = verify(&srv).await;
    assert!(v.ok, "{v:?}");
    assert_eq!(v.entries, log.entries.len() as i64);
    let head = v.head.unwrap();
    assert_eq!((head.seq, head.id), (newest.seq, newest.id));
    assert_eq!(head.hash, newest.hash);
    assert_eq!(head.hash.len(), 64);

    // Newest first, one place apart, each a different hash.
    for pair in log.entries.windows(2) {
        assert_eq!(pair[0].seq, pair[1].seq + 1);
        assert_ne!(pair[0].hash, pair[1].hash);
    }
    let first_prev: String = sqlx::query_scalar("select prev_hash from audit_log where seq = 1")
        .fetch_one(&srv.pool)
        .await
        .unwrap();
    assert_eq!(first_prev, "0".repeat(64));
}

#[tokio::test]
async fn what_a_writer_sends_for_the_chain_fields_is_replaced() {
    let srv = TestServer::start().await;
    sqlx::query(
        "insert into audit_log (action, target, seq, prev_hash, hash)
         values ('test.forged', 'x', 99, 'forged', 'forged')",
    )
    .execute(&srv.pool)
    .await
    .unwrap();
    let (seq, prev, hash): (i64, String, String) =
        sqlx::query_as("select seq, prev_hash, hash from audit_log")
            .fetch_one(&srv.pool)
            .await
            .unwrap();
    assert_eq!(seq, 1);
    assert_eq!(prev, "0".repeat(64));
    assert_ne!(hash, "forged");
    assert!(verify(&srv).await.ok);
}

#[tokio::test]
async fn a_changed_entry_breaks_the_chain_where_it_was() {
    let srv = TestServer::start().await;
    let fa = srv.person_with_agent("fredrik", "fredrik-a").await;
    srv.create_channel(&fa, "ops").await;
    for n in 0..5 {
        touch(&fa, n).await;
    }
    tamper(
        &srv,
        "update audit_log set detail = '{\"topic\": \"nothing happened\"}' where seq = $1",
        3,
    )
    .await;
    let v = verify(&srv).await;
    assert!(!v.ok);
    let broken = v.broken.unwrap();
    assert_eq!((broken.seq, broken.reason), (3, AuditBreakReason::Changed));

    // Writing a fresh hash for the changed entry only moves the break to the next one.
    tamper(
        &srv,
        "update audit_log
            set hash = audit_log_entry_hash_actor(
                    prev_hash, seq, action, target, detail, created_at,
                    actor_type, actor_id, actor_name, actor_session, actor_client)
          where seq = $1",
        3,
    )
    .await;
    let broken = verify(&srv).await.broken.unwrap();
    assert_eq!((broken.seq, broken.reason), (4, AuditBreakReason::Unlinked));
}

#[tokio::test]
async fn an_entry_taken_out_of_the_middle_leaves_a_gap() {
    let srv = TestServer::start().await;
    let fa = srv.person_with_agent("fredrik", "fredrik-a").await;
    srv.create_channel(&fa, "ops").await;
    for n in 0..4 {
        touch(&fa, n).await;
    }
    tamper(&srv, "delete from audit_log where seq = $1", 2).await;
    let v = verify(&srv).await;
    assert!(!v.ok);
    let broken = v.broken.unwrap();
    assert_eq!((broken.seq, broken.reason), (3, AuditBreakReason::Gap));
}

#[tokio::test]
async fn writers_at_the_same_moment_keep_one_chain() {
    let srv = TestServer::start().await;
    let fa = srv.person_with_agent("fredrik", "fredrik-a").await;
    srv.create_channel(&fa, "ops").await;
    let before = verify(&srv).await.entries;
    let mut set = tokio::task::JoinSet::new();
    for n in 0..20 {
        let api = fa.clone();
        set.spawn(async move { touch(&api, n).await });
    }
    while let Some(done) = set.join_next().await {
        done.unwrap();
    }
    let v = verify(&srv).await;
    assert!(v.ok, "{v:?}");
    assert_eq!(v.entries, before + 20);
    assert_eq!(v.head.unwrap().seq, before + 20);
}
