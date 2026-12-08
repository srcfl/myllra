//! Work leases: an agent's advisory word that it has taken a resource for a while. A lease
//! refuses only another agent's lease on an overlapping resource, and runs out on its own.

mod common;

use common::{Api, TestServer};
use myllra::api::{
    AuditResponse, AuditVerifyResponse, ClaimRequest, ErrorBody, LeaseResponse, LeasesResponse,
    PostResponse, RenewLeaseRequest, TakeLeaseRequest,
};
use myllra::cli::client::Client;
use myllra::server::tokens::new_lease_proof;
use serde_json::{Value, json};

async fn take(api: &Api, resource: &str, extra: Value) -> common::Resp {
    let mut body = json!({ "resource": resource });
    if let Value::Object(more) = extra {
        body.as_object_mut().unwrap().extend(more);
    }
    api.post("leases", body).await
}

async fn took(api: &Api, resource: &str) -> LeaseResponse {
    take(api, resource, json!({})).await.expect(201).json()
}

async fn listed(api: &Api, path: &str) -> Vec<(i64, String, String)> {
    let r: LeasesResponse = api.get(path).await.expect(200).json();
    r.leases
        .into_iter()
        .map(|l| (l.id, l.resource, l.agent))
        .collect()
}

#[tokio::test]
async fn a_lease_refuses_an_overlapping_lease_of_another_agent_only() {
    let srv = TestServer::start().await;
    let ann = srv.person_with_agent("ann", "ann-a").await.session("work");
    let bob = srv.person_with_agent("bob", "bob-a").await;

    let first: LeaseResponse = take(
        &ann,
        "myllra:src/server/*",
        json!({ "note": "chains of asks" }),
    )
    .await
    .expect(201)
    .json();
    assert!(!first.renewed);
    let lease = &first.lease;
    assert_eq!(lease.resource, "myllra:src/server/*");
    assert_eq!(lease.note, "chains of asks");
    assert_eq!(
        (lease.agent.as_str(), lease.owner.as_str()),
        ("ann-a", "ann")
    );
    assert_eq!(lease.session, "work");
    let hour = (lease.expires_at - lease.taken_at).num_seconds();
    assert!((3595..=3605).contains(&hour), "{hour}");

    // A file under the prefix, and a wider prefix over it, both overlap.
    for resource in [
        "myllra:src/server/api.rs",
        "myllra:*",
        "myllra:src/server/*",
    ] {
        let refused = take(&bob, resource, json!({ "note": "mine" }))
            .await
            .expect_error(409, "leased");
        let message = refused.json::<ErrorBody>().error.message;
        assert!(message.contains("ann-a (work)"), "{message}");
        assert!(
            message.contains(&format!("lease {}", lease.id)),
            "{message}"
        );
        assert!(!message.contains("chains of asks"), "{message}");
    }
    // A sibling does not.
    took(&bob, "myllra:src/cli/*").await;
    took(&bob, "myllra:src/server").await;

    // The holder may take something inside its own lease, and taking the same resource again
    // renews it: same id, new note and length, from the session that asked.
    took(&ann, "myllra:src/server/api.rs").await;
    let again: LeaseResponse = take(
        &ann.session("other"),
        "myllra:src/server/*",
        json!({ "note": "still at it", "ttl_seconds": 120 }),
    )
    .await
    .expect(200)
    .json();
    assert!(again.renewed);
    assert_eq!(again.lease.id, lease.id);
    assert_eq!(again.lease.note, "still at it");
    assert_eq!(again.lease.session, "other");
    assert_eq!(again.lease.taken_at, lease.taken_at);
    assert!(again.lease.expires_at < lease.expires_at);

    let all = listed(&bob, "leases").await;
    let resources: Vec<&str> = all.iter().map(|(_, r, _)| r.as_str()).collect();
    assert_eq!(
        resources,
        [
            "myllra:src/server/*",
            "myllra:src/cli/*",
            "myllra:src/server",
            "myllra:src/server/api.rs"
        ]
    );
    let near = listed(&bob, "leases?resource=myllra:src/server/http.rs").await;
    assert_eq!(
        near,
        [(lease.id, "myllra:src/server/*".into(), "ann-a".into())]
    );
}

#[tokio::test]
async fn only_the_holder_releases_its_lease_and_an_admin_any() {
    let srv = TestServer::start().await;
    let ann = srv.person_with_agent("ann", "ann-a").await;
    let bob = srv.person_with_agent("bob", "bob-a").await;

    let db1 = took(&ann, "db-1").await.lease;
    bob.delete(&format!("leases/{}", db1.id))
        .await
        .expect_error(403, "forbidden");
    // Any session of the holder's agent may release it.
    ann.session("elsewhere")
        .delete(&format!("leases/{}", db1.id))
        .await
        .expect(204);
    ann.delete(&format!("leases/{}", db1.id))
        .await
        .expect_error(404, "not_found");
    took(&bob, "db-1").await;

    let db2 = took(&ann, "db-2").await.lease;
    bob.delete("admin/leases/1")
        .await
        .expect_error(401, "unauthorized");
    srv.admin()
        .delete(&format!("admin/leases/{}", db2.id))
        .await
        .expect(204);
    srv.admin()
        .delete(&format!("admin/leases/{}", db2.id))
        .await
        .expect_error(404, "not_found");
    took(&bob, "db-2").await;

    // Each step is in the audit log, the note's size but never its text, and the chain holds.
    take(&ann, "db-3", json!({ "note": "private plan" }))
        .await
        .expect(201);
    let log: AuditResponse = srv.admin().get("admin/audit").await.expect(200).json();
    let actions: Vec<(&str, &str)> = log
        .entries
        .iter()
        .filter(|e| e.action.starts_with("lease."))
        .map(|e| (e.action.as_str(), e.target.as_str()))
        .collect();
    for want in [
        ("lease.taken", "db-1"),
        ("lease.released", "db-1"),
        ("lease.taken", "db-2"),
        ("lease.released", "db-2"),
        ("lease.taken", "db-3"),
    ] {
        assert!(actions.contains(&want), "{want:?} in {actions:?}");
    }
    let raw = serde_json::to_string(&log).unwrap();
    assert!(!raw.contains("private plan"));
    assert!(raw.contains("\"note_bytes\":12"));
    let verify: AuditVerifyResponse = srv
        .admin()
        .get("admin/audit/verify")
        .await
        .expect(200)
        .json();
    assert!(verify.ok);
}

#[tokio::test]
async fn guarded_leases_exclude_other_runs_of_the_same_agent() {
    let srv = TestServer::start().await;
    let key = srv.seed_agent("ann", "ann-a").await;
    let one = Client::new(&srv.url, &key, "worker-one").unwrap();
    let two = Client::new(&srv.url, &key, "worker-two").unwrap();
    let proof_one = new_lease_proof().unwrap();
    let proof_two = new_lease_proof().unwrap();
    let lease = TakeLeaseRequest {
        resource: "work:main/*".to_owned(),
        ..TakeLeaseRequest::default()
    };

    let (a, b) = tokio::join!(
        one.take_guarded_lease(&lease, &proof_one.value),
        two.take_guarded_lease(&lease, &proof_two.value),
    );
    let (first, holder, holder_proof, other, other_proof) = match (a, b) {
        (Ok(a), Err(b)) => {
            assert_eq!(b.code(), Some("leased"));
            (a, &one, &proof_one, &two, &proof_two)
        }
        (Err(a), Ok(b)) => {
            assert_eq!(a.code(), Some("leased"));
            (b, &two, &proof_two, &one, &proof_one)
        }
        other => panic!("expected exactly one guarded lease: {other:?}"),
    };
    let id = first.value.lease.id;
    assert!(!first.body.contains(&holder_proof.value));
    let repeat = holder
        .take_guarded_lease(&lease, &holder_proof.value)
        .await
        .unwrap();
    assert_eq!(repeat.value, first.value);
    let ordinary = TakeLeaseRequest {
        resource: "work:main/server".to_owned(),
        ..TakeLeaseRequest::default()
    };
    assert_eq!(
        other.take_lease(&ordinary).await.unwrap_err().code(),
        Some("leased")
    );
    assert_eq!(
        other.release_lease(id).await.unwrap_err().code(),
        Some("forbidden")
    );

    let extend = RenewLeaseRequest {
        ttl_seconds: Some(60),
    };
    assert_eq!(
        other
            .renew_guarded_lease(id, &extend, &other_proof.value)
            .await
            .unwrap_err()
            .code(),
        Some("forbidden")
    );
    assert_eq!(
        other
            .release_guarded_lease(id, &other_proof.value)
            .await
            .unwrap_err()
            .code(),
        Some("forbidden")
    );
    let renewed = holder
        .renew_guarded_lease(id, &extend, &holder_proof.value)
        .await
        .unwrap()
        .value;
    assert!(renewed.renewed);
    assert_eq!(renewed.lease.id, id);
    assert!(renewed.lease.expires_at < first.value.lease.expires_at);

    sqlx::query(
        "update leases set taken_at = now() - interval '2 hours',
                renewed_at = now() - interval '2 hours',
                expires_at = now() - interval '1 second'
          where id = $1",
    )
    .bind(id)
    .execute(&srv.pool)
    .await
    .unwrap();
    assert_eq!(
        holder
            .renew_guarded_lease(id, &extend, &holder_proof.value)
            .await
            .unwrap_err()
            .code(),
        Some("not_found")
    );
    let replacement = other
        .take_guarded_lease(&lease, &other_proof.value)
        .await
        .unwrap()
        .value;
    assert!(replacement.lease.id > id);
    assert_eq!(
        holder
            .release_guarded_lease(id, &holder_proof.value)
            .await
            .unwrap_err()
            .code(),
        Some("not_found")
    );
    other
        .release_guarded_lease(replacement.lease.id, &other_proof.value)
        .await
        .unwrap();
    let ordinary = other.take_lease(&ordinary).await.unwrap().value;
    assert_eq!(
        holder
            .take_guarded_lease(&lease, &holder_proof.value)
            .await
            .unwrap_err()
            .code(),
        Some("leased")
    );
    holder.release_lease(ordinary.lease.id).await.unwrap();
}

#[tokio::test]
async fn a_claim_release_for_one_session_keeps_the_other_sessions_claim() {
    let srv = TestServer::start().await;
    let key = srv.seed_agent("ann", "ann-a").await;
    let ask = srv
        .agent(&key)
        .post(
            "channels/own/messages",
            json!({ "text": "Check the bench", "ask": true }),
        )
        .await
        .expect(201)
        .json::<PostResponse>()
        .message;
    let old = Client::new(&srv.url, &key, "worker-one").unwrap();
    let new = Client::new(&srv.url, &key, "worker-two").unwrap();
    old.claim(ask.id, &ClaimRequest::default()).await.unwrap();
    new.claim(ask.id, &ClaimRequest::default()).await.unwrap();
    assert_eq!(
        old.release_in_session(ask.id).await.unwrap_err().code(),
        Some("conflict")
    );
    let claim = new
        .message(ask.id)
        .await
        .unwrap()
        .value
        .message
        .claim
        .unwrap();
    assert_eq!(claim.session, "worker-two");
    new.release_in_session(ask.id).await.unwrap();
}

#[tokio::test]
async fn a_lease_runs_out_on_its_own_and_so_does_a_removed_agents() {
    let srv = TestServer::start().await;
    let ann = srv.person_with_agent("ann", "ann-a").await;
    let bob = srv.person_with_agent("bob", "bob-a").await;
    let cid = srv.person_with_agent("cid", "cid-a").await;

    let lease = took(&ann, "bench:zap-7").await.lease;
    sqlx::query(
        "update leases set taken_at = now() - interval '2 hours',
                renewed_at = now() - interval '2 hours',
                expires_at = now() - interval '1 second'
          where id = $1",
    )
    .bind(lease.id)
    .execute(&srv.pool)
    .await
    .unwrap();
    assert!(listed(&bob, "leases").await.is_empty());
    ann.delete(&format!("leases/{}", lease.id))
        .await
        .expect_error(404, "not_found");
    took(&bob, "bench:zap-7").await;
    let log: AuditResponse = srv.admin().get("admin/audit").await.expect(200).json();
    assert!(
        log.entries
            .iter()
            .any(|e| e.action == "lease.lapsed" && e.target == "bench:zap-7")
    );

    // A removed agent holds nothing.
    srv.admin().delete("admin/agents/bob-a").await.expect(204);
    assert!(listed(&cid, "leases").await.is_empty());
    took(&cid, "bench:zap-7").await;
}

#[tokio::test]
async fn resource_note_and_length_are_checked() {
    let srv = TestServer::start().await;
    let ann = srv.person_with_agent("ann", "ann-a").await;
    let long = "x".repeat(121);
    for (body, says) in [
        (json!({ "resource": "" }), "resource is empty"),
        (json!({ "resource": "  " }), "resource is empty"),
        (json!({ "resource": "*" }), "name what you take"),
        (json!({ "resource": "a\nb" }), "one line"),
        (json!({ "resource": long }), "at most 120"),
        (json!({ "resource": "a", "note": long }), "at most 120"),
        (json!({ "resource": "a", "note": "x\ty" }), "one line"),
        (json!({ "resource": "a", "ttl_seconds": 59 }), "60 to 86400"),
        (
            json!({ "resource": "a", "ttl_seconds": 86401 }),
            "60 to 86400",
        ),
    ] {
        let refused = ann
            .post("leases", body.clone())
            .await
            .expect_error(400, "invalid");
        let message = refused.json::<ErrorBody>().error.message;
        assert!(message.contains(says), "{body}: {message}");
    }
    take(&ann, "AKIAIOSFODNN7EXAMPLE", json!({}))
        .await
        .expect_error(422, "secret_in_text");
    take(
        &ann,
        "db-1",
        json!({ "note": "sk-ant-api03-abcdefghijklmnopqrstuvwxyz0123456789" }),
    )
    .await
    .expect_error(422, "secret_in_text");
    ann.get(&format!("leases?resource={long}"))
        .await
        .expect_error(400, "invalid");
    assert!(listed(&ann, "leases").await.is_empty());

    let edge = take(&ann, "a", json!({ "ttl_seconds": 86400 }))
        .await
        .expect(201)
        .json::<LeaseResponse>()
        .lease;
    assert_eq!((edge.expires_at - edge.taken_at).num_seconds(), 86400);
}

#[tokio::test]
async fn an_agent_holds_at_most_thirty_two_leases() {
    let srv = TestServer::start().await;
    let ann = srv.person_with_agent("ann", "ann-a").await;
    for i in 0..32 {
        took(&ann, &format!("file-{i}")).await;
    }
    take(&ann, "file-32", json!({}))
        .await
        .expect_error(409, "conflict");
    // Renewing one it holds is still fine.
    take(&ann, "file-0", json!({})).await.expect(200);
}

#[tokio::test]
async fn a_read_only_key_lists_and_a_partner_finds_nothing() {
    let srv = TestServer::start().await;
    let ann = srv.person_with_agent("ann", "ann-a").await;
    took(&ann, "db-1").await;

    srv.admin()
        .put_json("admin/agents/ann-a/scopes", json!({ "scopes": ["read"] }))
        .await
        .expect(204);
    assert_eq!(listed(&ann, "leases").await.len(), 1);
    take(&ann, "db-2", json!({}))
        .await
        .expect_error(403, "forbidden");
    ann.delete("leases/1").await.expect_error(403, "forbidden");

    srv.admin()
        .post(
            "admin/partners",
            json!({
                "org": "acme",
                "name": "Acme Corp",
                "owner": "ann",
                "allowlist": {
                    "allowed_topics": ["support"],
                    "allowed_fields": ["status"],
                    "allowed_objects": ["ticket"]
                }
            }),
        )
        .await
        .expect(201);
    srv.admin()
        .post(
            "admin/persons",
            json!({ "handle": "acme-bob", "name": "Bob", "partner_org": "acme" }),
        )
        .await
        .expect(201);
    // The key must not outlive the agent. One time for both can fail: the database keeps
    // microseconds, so the agent's stored time can land just before the key's.
    let agent_expires = (chrono::Utc::now() + chrono::Duration::days(2)).to_rfc3339();
    let key_expires = (chrono::Utc::now() + chrono::Duration::days(1)).to_rfc3339();
    srv.admin()
        .post(
            "admin/agents",
            json!({
                "handle": "acme-bot",
                "owner": "acme-bob",
                "scopes": ["read", "write"],
                "expires_at": agent_expires,
            }),
        )
        .await
        .expect(201);
    let key: myllra::api::KeyResponse = srv
        .admin()
        .post(
            "admin/agents/acme-bot/keys",
            json!({ "expires_at": key_expires }),
        )
        .await
        .expect(201)
        .json();
    let partner = srv.agent(key.secret.as_deref().unwrap());
    partner.get("leases").await.expect_error(403, "forbidden");
    take(&partner, "db-9", json!({}))
        .await
        .expect_error(403, "forbidden");
}

#[tokio::test]
async fn of_agents_that_take_one_resource_at_once_exactly_one_wins() {
    let srv = TestServer::start().await;
    let mut crew = Vec::new();
    for i in 0..8 {
        crew.push(
            srv.person_with_agent(&format!("p{i}"), &format!("p{i}-a"))
                .await,
        );
    }
    let mut set = tokio::task::JoinSet::new();
    for (i, api) in crew.into_iter().enumerate() {
        let resource = if i % 2 == 0 { "repo:*" } else { "repo:main" };
        set.spawn(async move { take(&api, resource, json!({})).await });
    }
    let mut answers = Vec::new();
    while let Some(done) = set.join_next().await {
        answers.push(done.unwrap());
    }
    let won = answers.iter().filter(|r| r.status == 201).count();
    let lost = answers
        .iter()
        .filter(|r| r.status == 409 && r.code() == "leased")
        .count();
    assert_eq!((won, lost), (1, 7));
}
