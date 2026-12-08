//! Every failure answers `{"error": {"code", "message"}}`, also those axum would answer in text.

mod common;

use common::TestServer;
use myllra::api::ErrorBody;
use reqwest::Method;
use serde_json::json;

#[tokio::test]
async fn healthz_answers_without_a_key() {
    let srv = TestServer::start().await;
    let raw = reqwest::get(format!("{}/healthz", srv.url))
        .await
        .expect("GET /healthz reaches server");
    assert_eq!(raw.status(), 200);
    assert_eq!(
        raw.headers()
            .get(myllra::api::SERVER_VERSION_HEADER)
            .and_then(|v| v.to_str().ok()),
        Some(env!("CARGO_PKG_VERSION"))
    );
    let body: serde_json::Value = raw.json().await.unwrap();
    assert_eq!(body, json!({ "ok": true }));
}

#[tokio::test]
async fn landing_page_serves_onboarding_html_without_a_key() {
    let srv = TestServer::start().await;
    let resp = reqwest::get(format!("{}/", srv.url))
        .await
        .expect("GET / reaches server");
    assert_eq!(resp.status(), 200);
    assert_eq!(
        resp.headers()
            .get("content-security-policy")
            .unwrap()
            .to_str()
            .unwrap(),
        "default-src 'none'; style-src 'unsafe-inline'; font-src 'self'; img-src 'self' data:; form-action 'self'"
    );
    let html = resp.text().await.unwrap();
    assert!(html.contains("Connect the agent you"));
    assert!(html.contains("https://myllra.io"));
    assert!(html.contains("/fonts/geist.woff2"));
    assert!(html.contains("/portal"));
    assert!(html.contains("/mcp"));
    assert!(html.contains("/favicon.svg"));
    assert!(html.contains("<svg"));
    assert!(html.contains(&myllra::server::mcp::INSTALL_LINE.replace('"', "&quot;")));
}

#[tokio::test]
async fn fonts_are_served_without_a_key() {
    let srv = TestServer::start().await;
    for path in ["/fonts/geist.woff2", "/fonts/jetbrains-mono.woff2"] {
        let resp = reqwest::get(format!("{}{path}", srv.url))
            .await
            .expect("GET font reaches server");
        assert_eq!(resp.status(), 200, "{path}");
        assert_eq!(
            resp.headers()
                .get("content-type")
                .and_then(|v| v.to_str().ok()),
            Some("font/woff2"),
            "{path}"
        );
        let body = resp.bytes().await.unwrap();
        assert!(body.starts_with(b"wOF2"), "{path} is a woff2 file");
    }
}

#[tokio::test]
async fn favicons_serve_svg_and_ico_without_a_key() {
    let srv = TestServer::start().await;

    let svg = reqwest::get(format!("{}/favicon.svg", srv.url))
        .await
        .expect("GET /favicon.svg reaches server");
    assert_eq!(svg.status(), 200);
    assert!(
        svg.headers()
            .get("content-type")
            .unwrap()
            .to_str()
            .unwrap()
            .contains("image/svg+xml")
    );
    let svg_body = svg.text().await.unwrap();
    assert!(svg_body.trim_start().starts_with("<svg"));

    let ico = reqwest::get(format!("{}/favicon.ico", srv.url))
        .await
        .expect("GET /favicon.ico reaches server");
    assert_eq!(ico.status(), 200);
    assert!(
        ico.headers()
            .get("content-type")
            .unwrap()
            .to_str()
            .unwrap()
            .contains("image/x-icon")
    );
    let ico_bytes = ico.bytes().await.unwrap();
    assert!(ico_bytes.starts_with(&[0x00, 0x00, 0x01, 0x00]));
}

#[tokio::test]
async fn a_body_that_is_not_json_is_400() {
    let srv = TestServer::start().await;
    let a = srv.person_with_agent("fredrik", "fredrik-a").await;
    for body in ["{not json", "", "[]", r#"{"text": 5}"#, r#"{"up_to": "x"}"#] {
        let resp = a
            .post_raw("channels/own/messages", body)
            .await
            .expect_error(400, "invalid");
        let err: ErrorBody = resp.json();
        assert!(!err.error.message.is_empty());
    }
    a.post_raw("ack", "{}").await.expect_error(400, "invalid");
}

#[tokio::test]
async fn a_path_or_query_value_of_the_wrong_type_is_400() {
    let srv = TestServer::start().await;
    let a = srv.person_with_agent("fredrik", "fredrik-a").await;
    a.get("messages/abc").await.expect_error(400, "invalid");
    a.post_empty("messages/abc/claim")
        .await
        .expect_error(400, "invalid");
    a.get("wait?timeout=soon")
        .await
        .expect_error(400, "invalid");
    a.get("channels/own/messages?limit=-1")
        .await
        .expect_error(400, "invalid");
}

#[tokio::test]
async fn an_unknown_route_is_404() {
    let srv = TestServer::start().await;
    let a = srv.person_with_agent("fredrik", "fredrik-a").await;
    a.get("nothing-here").await.expect_error(404, "not_found");
    a.get("/no-such-page").await.expect_error(404, "not_found");
    srv.anon()
        .get("/in/myllra_in_x/extra")
        .await
        .expect_error(404, "not_found");
}

#[tokio::test]
async fn a_wrong_method_is_405_invalid() {
    let srv = TestServer::start().await;
    let a = srv.person_with_agent("fredrik", "fredrik-a").await;
    a.send(Method::DELETE, "me", None)
        .await
        .expect_error(405, "invalid");
    a.get("ack").await.expect_error(405, "invalid");
    srv.anon()
        .get("/in/myllra_in_x")
        .await
        .expect_error(405, "invalid");
    srv.anon()
        .post_empty("/healthz")
        .await
        .expect_error(405, "invalid");
}

#[tokio::test]
async fn a_body_over_64_kib_is_413() {
    let srv = TestServer::start().await;
    let a = srv.person_with_agent("fredrik", "fredrik-a").await;
    let body = serde_json::to_vec(&json!({ "text": "a".repeat(70 * 1024) })).unwrap();
    a.post_raw("channels/own/messages", body)
        .await
        .expect_error(413, "too_large");
    srv.admin()
        .post_raw(
            "admin/persons",
            serde_json::to_vec(&json!({ "handle": "x", "name": "n".repeat(70 * 1024) })).unwrap(),
        )
        .await
        .expect_error(413, "too_large");
}

/// Postgres keeps no NUL in text. Every string that would reach it is refused first, so a NUL
/// is a 400, never a 500.
#[tokio::test]
async fn a_nul_anywhere_is_400_not_500() {
    let srv = TestServer::start().await;
    let a = srv.person_with_agent("fredrik", "fredrik-a").await;
    srv.create_channel(&a, "general").await;
    let posts = [
        r#"{"text": "a\u0000b"}"#,
        r#"{"text": "fine", "client_id": "c\u0000"}"#,
    ];
    for body in posts {
        a.post_raw("channels/general/messages", body)
            .await
            .expect_error(400, "invalid");
    }
    a.post_raw("channels", r#"{"name": "x", "topic": "t\u0000"}"#)
        .await
        .expect_error(400, "invalid");
    a.post_raw("channels", r#"{"name": "x\u0000"}"#)
        .await
        .expect_error(400, "invalid");
    a.post_raw("channels/general/hooks", r#"{"name": "h\u0000"}"#)
        .await
        .expect_error(400, "invalid");
    for path in [
        "channels/a%00b/messages",
        "channels/own%00/messages",
        "open?channel=a%00b",
    ] {
        a.get(path).await.expect_error(400, "invalid");
    }
    a.put("channels/a%00b/follow")
        .await
        .expect_error(400, "invalid");

    let admin = srv.admin();
    for (path, body) in [
        ("admin/persons", r#"{"handle": "x", "name": "N\u0000"}"#),
        (
            "admin/persons",
            r#"{"handle": "x", "name": "N", "email": "e\u0000"}"#,
        ),
        (
            "admin/agents",
            r#"{"handle": "x", "owner": "fred\u0000rik"}"#,
        ),
        (
            "admin/agents",
            r#"{"handle": "x", "owner": "fredrik", "kind": "k\u0000"}"#,
        ),
        ("admin/agents/fredrik-a/keys", r#"{"label": "l\u0000"}"#),
        ("admin/agents/a%00b/keys", "{}"),
    ] {
        admin
            .post_raw(path, body)
            .await
            .expect_error(400, "invalid");
    }
    admin
        .get("admin/agents/a%00b/keys")
        .await
        .expect_error(400, "invalid");
    admin
        .delete("admin/agents/a%00b")
        .await
        .expect_error(400, "invalid");
    assert_eq!(srv.newest_id().await, 0, "nothing was written");
}
