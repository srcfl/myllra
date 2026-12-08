//! OAuth 2.1 end-to-end: RFC 9728 protected resource metadata, JWKS ES256/EdDSA JWTs,
//! RFC 7662 opaque token introspection, scope intersection, and `WWW-Authenticate` on 401.

mod common;

use std::collections::HashMap;
use std::sync::{Arc, Mutex};

use aws_lc_rs::rand::SystemRandom;
use aws_lc_rs::signature::{
    ECDSA_P256_SHA256_FIXED_SIGNING, EcdsaKeyPair, Ed25519KeyPair, KeyPair,
};
use axum::extract::State;
use axum::http::StatusCode;
use axum::routing::{get, post};
use axum::{Form, Json, Router};
use base64::Engine;
use base64::engine::general_purpose::URL_SAFE_NO_PAD;
use common::{PUBLIC_URL, TestServer};
use myllra::api::{KeyResponse, Me, PostResponse};
use serde_json::{Value, json};

#[derive(Clone)]
struct MockIdp {
    issuer: String,
    ec_pkcs8: Vec<u8>,
    ed_pkcs8: Vec<u8>,
    opaque_tokens: Arc<Mutex<HashMap<String, Value>>>,
}

impl MockIdp {
    async fn start() -> Self {
        let rng = SystemRandom::new();
        let ec_pkcs8 = EcdsaKeyPair::generate_pkcs8(&ECDSA_P256_SHA256_FIXED_SIGNING, &rng)
            .unwrap()
            .as_ref()
            .to_vec();
        let ed_pkcs8 = Ed25519KeyPair::generate_pkcs8(&rng)
            .unwrap()
            .as_ref()
            .to_vec();

        let socket = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
        let addr = socket.local_addr().unwrap();
        let issuer = format!("http://{addr}");
        let state = Self {
            issuer: issuer.clone(),
            ec_pkcs8,
            ed_pkcs8,
            opaque_tokens: Arc::default(),
        };

        let app = Router::new()
            .route("/.well-known/openid-configuration", get(discovery))
            .route("/jwks.json", get(jwks))
            .route("/introspect", post(introspect))
            .with_state(state.clone());
        tokio::spawn(async move { axum::serve(socket, app).await.unwrap() });
        state
    }

    fn sign_es256(&self, payload: Value) -> String {
        let rng = SystemRandom::new();
        let kp =
            EcdsaKeyPair::from_pkcs8(&ECDSA_P256_SHA256_FIXED_SIGNING, &self.ec_pkcs8).unwrap();
        let h = URL_SAFE_NO_PAD.encode(
            serde_json::to_vec(&json!({ "alg": "ES256", "kid": "ec-1", "typ": "JWT" })).unwrap(),
        );
        let p = URL_SAFE_NO_PAD.encode(serde_json::to_vec(&payload).unwrap());
        let input = format!("{h}.{p}");
        let sig = URL_SAFE_NO_PAD.encode(kp.sign(&rng, input.as_bytes()).unwrap().as_ref());
        format!("{input}.{sig}")
    }

    fn sign_eddsa(&self, payload: Value) -> String {
        let kp = Ed25519KeyPair::from_pkcs8(&self.ed_pkcs8).unwrap();
        let h = URL_SAFE_NO_PAD.encode(
            serde_json::to_vec(&json!({ "alg": "EdDSA", "kid": "ed-1", "typ": "JWT" })).unwrap(),
        );
        let p = URL_SAFE_NO_PAD.encode(serde_json::to_vec(&payload).unwrap());
        let input = format!("{h}.{p}");
        let sig = URL_SAFE_NO_PAD.encode(kp.sign(input.as_bytes()).as_ref());
        format!("{input}.{sig}")
    }

    fn register_opaque(&self, token: &str, body: Value) {
        self.opaque_tokens
            .lock()
            .unwrap()
            .insert(token.to_owned(), body);
    }
}

async fn discovery(State(idp): State<MockIdp>) -> Json<Value> {
    Json(json!({
        "issuer": idp.issuer,
        "jwks_uri": format!("{}/jwks.json", idp.issuer),
        "introspection_endpoint": format!("{}/introspect", idp.issuer),
    }))
}

async fn jwks(State(idp): State<MockIdp>) -> Json<Value> {
    let ec_kp = EcdsaKeyPair::from_pkcs8(&ECDSA_P256_SHA256_FIXED_SIGNING, &idp.ec_pkcs8).unwrap();
    let ec_pub = ec_kp.public_key().as_ref();
    let ed_kp = Ed25519KeyPair::from_pkcs8(&idp.ed_pkcs8).unwrap();
    Json(json!({
        "keys": [
            {
                "kid": "ec-1",
                "kty": "EC",
                "use": "sig",
                "alg": "ES256",
                "crv": "P-256",
                "x": URL_SAFE_NO_PAD.encode(&ec_pub[1..33]),
                "y": URL_SAFE_NO_PAD.encode(&ec_pub[33..65]),
            },
            {
                "kid": "ed-1",
                "kty": "OKP",
                "use": "sig",
                "alg": "EdDSA",
                "crv": "Ed25519",
                "x": URL_SAFE_NO_PAD.encode(ed_kp.public_key().as_ref()),
            }
        ]
    }))
}

async fn introspect(
    State(idp): State<MockIdp>,
    Form(form): Form<HashMap<String, String>>,
) -> (StatusCode, Json<Value>) {
    let token = form.get("token").map(String::as_str).unwrap_or("");
    let body = idp
        .opaque_tokens
        .lock()
        .unwrap()
        .get(token)
        .cloned()
        .unwrap_or_else(|| json!({ "active": false }));
    (StatusCode::OK, Json(body))
}

#[tokio::test]
async fn oauth_metadata_jwts_scopes_and_opaque_introspection() {
    let idp = MockIdp::start().await;
    let srv = TestServer::start_with_config(|cfg| {
        cfg.oauth_issuer = Some(idp.issuer.clone());
    })
    .await;

    // 1. RFC 9728 metadata is published and 401 advertises resource_metadata.
    let meta = srv
        .anon()
        .get("/.well-known/oauth-protected-resource")
        .await
        .expect(200)
        .body;
    assert_eq!(meta["resource"], json!(format!("{PUBLIC_URL}/mcp")));
    assert_eq!(meta["authorization_servers"], json!([idp.issuer]));

    let unauth = srv
        .anon()
        .post_raw("/mcp", r#"{"jsonrpc":"2.0","id":1,"method":"ping"}"#)
        .await
        .expect(401);
    let www = unauth.header("www-authenticate").unwrap();
    assert!(
        www.contains(&format!(
            "resource_metadata=\"{PUBLIC_URL}/.well-known/oauth-protected-resource\""
        )),
        "{www}"
    );

    // 2. Create a person with an e-mail address.
    srv.admin()
        .post(
            "admin/persons",
            json!({ "handle": "fredrik", "name": "Fredrik", "email": "fredrik@sourceful.energy" }),
        )
        .await
        .expect(201);

    let now = chrono::Utc::now().timestamp();
    let es256_jwt = idp.sign_es256(json!({
        "iss": idp.issuer,
        "aud": format!("{PUBLIC_URL}/mcp"),
        "iat": now,
        "exp": now + 600,
        "email": "fredrik@sourceful.energy",
        "email_verified": true,
        "scope": "openid email myllra:read myllra:write"
    }));

    // 3. JWT authenticates over REST and auto-provisions `fredrik-oauth`, and works on /mcp.
    let me: Me = srv.agent(&es256_jwt).get("me").await.expect(200).json();
    assert_eq!(me.agent.handle, "fredrik-oauth");
    assert_eq!(me.owner.handle, "fredrik");

    let mcp_res = srv
        .agent(&es256_jwt)
        .post(
            "/mcp",
            json!({
                "jsonrpc": "2.0",
                "id": 1,
                "method": "tools/call",
                "params": {
                    "name": "post",
                    "arguments": { "channel": "own", "text": "hello via oauth es256" }
                }
            }),
        )
        .await
        .expect(200)
        .body;
    assert_eq!(mcp_res["result"]["isError"], json!(false), "{mcp_res}");
    let posted: PostResponse =
        serde_json::from_value(mcp_res["result"]["structuredContent"].clone()).unwrap();
    assert_eq!(posted.message.text, "hello via oauth es256");

    // 4. Read-only EdDSA JWT cannot post (403 forbidden), can read.
    let readonly_jwt = idp.sign_eddsa(json!({
        "iss": idp.issuer,
        "aud": format!("{PUBLIC_URL}/mcp"),
        "iat": now,
        "exp": now + 600,
        "email": "fredrik@sourceful.energy",
        "email_verified": true,
        "scope": "openid myllra:read"
    }));
    srv.agent(&readonly_jwt)
        .get("channels/own/messages")
        .await
        .expect(200);
    srv.agent(&readonly_jwt)
        .post("channels/own/messages", json!({ "text": "nope" }))
        .await
        .expect_error(403, "forbidden");

    // 5. Wrong audience is rejected (401).
    let bad_aud = idp.sign_es256(json!({
        "iss": idp.issuer,
        "aud": "https://other.example/mcp",
        "iat": now,
        "exp": now + 600,
        "email": "fredrik@sourceful.energy",
        "email_verified": true,
    }));
    srv.agent(&bad_aud)
        .get("me")
        .await
        .expect_error(401, "unauthorized");

    // 6. RFC 7662 opaque token introspection works too.
    idp.register_opaque(
        "opaque-pq-token-123",
        json!({
            "active": true,
            "iss": idp.issuer,
            "aud": format!("{PUBLIC_URL}/mcp"),
            "iat": now,
            "exp": now + 600,
            "email": "fredrik@sourceful.energy",
            "email_verified": true,
            "scope": "myllra:read"
        }),
    );
    let me_opaque: Me = srv
        .agent("opaque-pq-token-123")
        .get("me")
        .await
        .expect(200)
        .json();
    assert_eq!(me_opaque.agent.handle, "fredrik-oauth");
    srv.agent("opaque-pq-token-123")
        .post("channels/own/messages", json!({ "text": "blocked" }))
        .await
        .expect_error(403, "forbidden");

    // When the usual OAuth agent's lifetime ends, selection falls back to a live agent.
    srv.create_agent("fredrik-live", "fredrik").await;
    sqlx::query("update agents set expires_at = now() where handle = 'fredrik-oauth'")
        .execute(&srv.pool)
        .await
        .unwrap();
    let me: Me = srv.agent(&es256_jwt).get("me").await.expect(200).json();
    assert_eq!(me.agent.handle, "fredrik-live");

    srv.admin()
        .put_json(
            "admin/agents/fredrik-live/scopes",
            json!({ "scopes": ["read", "agents"] }),
        )
        .await
        .expect(204);
    let manager = idp.sign_es256(json!({
        "iss": idp.issuer,
        "aud": format!("{PUBLIC_URL}/mcp"),
        "iat": now,
        "exp": now + 600,
        "email": "fredrik@sourceful.energy",
        "email_verified": true,
        "scope": "myllra:read myllra:agents",
    }));
    let manager = srv.agent(&manager);
    manager
        .post(
            "agents",
            json!({ "handle": "fredrik-reader", "scopes": ["read"] }),
        )
        .await
        .expect(201);
    let key = manager
        .post("agents/fredrik-reader/keys", json!({}))
        .await
        .expect(201)
        .json::<KeyResponse>()
        .secret
        .unwrap();
    let reader: Me = srv.agent(&key).get("me").await.expect(200).json();
    assert_eq!(reader.agent.scopes, vec!["read"]);
}

#[tokio::test]
async fn external_oauth_selects_an_existing_partner_agent() {
    let idp = MockIdp::start().await;
    let srv = TestServer::start_with_config(|cfg| {
        cfg.oauth_issuer = Some(idp.issuer.clone());
    })
    .await;
    srv.admin()
        .post(
            "admin/partners",
            json!({ "org": "partner-co", "name": "Partner Co" }),
        )
        .await
        .expect(201);
    srv.admin()
        .post(
            "admin/persons",
            json!({
                "handle": "partner-user",
                "name": "Partner User",
                "email": "person@example.com",
                "partner_org": "partner-co",
            }),
        )
        .await
        .expect(201);
    srv.admin()
        .post(
            "admin/agents",
            json!({
                "handle": "partner-agent",
                "owner": "partner-user",
                "kind": "test",
                "expires_at": chrono::Utc::now() + chrono::Duration::days(1),
            }),
        )
        .await
        .expect(201);

    let now = chrono::Utc::now().timestamp();
    let jwt = idp.sign_es256(json!({
        "iss": idp.issuer,
        "aud": format!("{PUBLIC_URL}/mcp"),
        "iat": now,
        "exp": now + 600,
        "email": "person@example.com",
        "email_verified": true,
        "scope": "myllra:read",
    }));
    let me: Me = srv.agent(&jwt).get("me").await.expect(200).json();
    assert_eq!(me.agent.handle, "partner-agent");
    assert_eq!(me.owner.partner_org.as_deref(), Some("partner-co"));
}
