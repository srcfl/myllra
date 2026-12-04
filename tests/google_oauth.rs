//! End-to-end tests for the Google Workspace OAuth 2.1 broker and human-owned agent portal.

mod common;

use std::collections::HashMap;
use std::sync::{Arc, Mutex};

use aws_lc_rs::rand::SystemRandom;
use aws_lc_rs::signature::{ECDSA_P256_SHA256_FIXED_SIGNING, EcdsaKeyPair, KeyPair};
use axum::extract::State;
use axum::http::{StatusCode, header};
use axum::routing::{get, post};
use axum::{Form, Json, Router};
use base64::Engine;
use base64::engine::general_purpose::URL_SAFE_NO_PAD;
use common::{PUBLIC_URL, TestServer};
use myller::api::{Me, PostResponse, code};
use reqwest::redirect::Policy;
use serde_json::{Value, json};
use sha2::{Digest, Sha256};

#[derive(Clone)]
struct MockGoogle {
    issuer: String,
    auth_url: String,
    token_url: String,
    jwks_url: String,
    ec_pkcs8: Vec<u8>,
    codes: Arc<Mutex<HashMap<String, Value>>>,
}

impl MockGoogle {
    async fn start() -> Self {
        let rng = SystemRandom::new();
        let ec_pkcs8 = EcdsaKeyPair::generate_pkcs8(&ECDSA_P256_SHA256_FIXED_SIGNING, &rng)
            .unwrap()
            .as_ref()
            .to_vec();

        let socket = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
        let addr = socket.local_addr().unwrap();
        let base = format!("http://{addr}");
        let state = Self {
            issuer: base.clone(),
            auth_url: format!("{base}/o/oauth2/v2/auth"),
            token_url: format!("{base}/token"),
            jwks_url: format!("{base}/jwks.json"),
            ec_pkcs8,
            codes: Arc::default(),
        };
        let app = Router::new()
            .route("/jwks.json", get(google_jwks))
            .route("/token", post(google_token))
            .with_state(state.clone());
        tokio::spawn(async move { axum::serve(socket, app).await.unwrap() });
        state
    }

    fn sign_id_token(&self, payload: Value) -> String {
        let rng = SystemRandom::new();
        let kp =
            EcdsaKeyPair::from_pkcs8(&ECDSA_P256_SHA256_FIXED_SIGNING, &self.ec_pkcs8).unwrap();
        let h = URL_SAFE_NO_PAD.encode(
            serde_json::to_vec(&json!({ "alg": "ES256", "kid": "google-k1", "typ": "JWT" }))
                .unwrap(),
        );
        let p = URL_SAFE_NO_PAD.encode(serde_json::to_vec(&payload).unwrap());
        let input = format!("{h}.{p}");
        let sig = URL_SAFE_NO_PAD.encode(kp.sign(&rng, input.as_bytes()).unwrap().as_ref());
        format!("{input}.{sig}")
    }

    fn register_code(&self, code: &str, id_token: String) {
        self.codes
            .lock()
            .unwrap()
            .insert(code.to_owned(), json!({ "id_token": id_token }));
    }
}

async fn google_jwks(State(g): State<MockGoogle>) -> Json<Value> {
    let kp = EcdsaKeyPair::from_pkcs8(&ECDSA_P256_SHA256_FIXED_SIGNING, &g.ec_pkcs8).unwrap();
    let pub_bytes = kp.public_key().as_ref();
    Json(json!({
        "keys": [{
            "kid": "google-k1",
            "kty": "EC",
            "use": "sig",
            "alg": "ES256",
            "crv": "P-256",
            "x": URL_SAFE_NO_PAD.encode(&pub_bytes[1..33]),
            "y": URL_SAFE_NO_PAD.encode(&pub_bytes[33..65]),
        }]
    }))
}

async fn google_token(
    State(g): State<MockGoogle>,
    Form(form): Form<HashMap<String, String>>,
) -> (StatusCode, Json<Value>) {
    let code = form.get("code").map(String::as_str).unwrap_or("");
    let maybe = g.codes.lock().unwrap().remove(code);
    match maybe {
        Some(body) => (StatusCode::OK, Json(body)),
        None => (
            StatusCode::BAD_REQUEST,
            Json(json!({ "error": "invalid_grant" })),
        ),
    }
}

fn no_redirect_client() -> reqwest::Client {
    myller::crypto::init_pqc_tls();
    reqwest::Client::builder()
        .redirect(Policy::none())
        .build()
        .unwrap()
}

fn pkce_challenge(verifier: &str) -> String {
    let digest = Sha256::digest(verifier.as_bytes());
    URL_SAFE_NO_PAD.encode(digest)
}

fn extract_query_param(url: &str, key: &str) -> Option<String> {
    let parsed = reqwest::Url::parse(url).ok()?;
    parsed
        .query_pairs()
        .find(|(k, _)| k == key)
        .map(|(_, v)| v.into_owned())
}

fn extract_csrf_token(html: &str) -> Option<String> {
    let marker = "name=\"csrf_token\" value=\"";
    let start = html.find(marker)? + marker.len();
    let rest = &html[start..];
    let end = rest.find('"')?;
    Some(rest[..end].to_owned())
}

fn extract_between<'a>(haystack: &'a str, start_marker: &str, end_marker: &str) -> Option<&'a str> {
    let start = haystack.find(start_marker)? + start_marker.len();
    let rest = &haystack[start..];
    let end = rest.find(end_marker)?;
    Some(&rest[..end])
}

#[tokio::test]
async fn google_oauth_broker_full_pkce_flow_and_refresh_reuse_detection() {
    let google = MockGoogle::start().await;
    let srv = TestServer::start_with_config(|cfg| {
        cfg.google_client_id = Some("google-client-id-1".into());
        cfg.google_client_secret = Some("google-client-secret-1".into());
        cfg.google_allowed_domains = vec!["sourceful.energy".into()];
        cfg.google_auto_provision = true;
        cfg.google_issuer_url = google.issuer.clone();
        cfg.google_auth_url = google.auth_url.clone();
        cfg.google_token_url = google.token_url.clone();
        cfg.google_jwks_url = google.jwks_url.clone();
    })
    .await;

    // 1. Metadata endpoints advertise Myller itself as the authorization server.
    let auth_meta = srv
        .anon()
        .get("/.well-known/oauth-authorization-server")
        .await
        .expect(200)
        .body;
    assert_eq!(auth_meta["issuer"], json!(PUBLIC_URL));
    assert_eq!(
        auth_meta["authorization_endpoint"],
        json!(format!("{PUBLIC_URL}/oauth/authorize"))
    );
    assert_eq!(
        auth_meta["token_endpoint"],
        json!(format!("{PUBLIC_URL}/oauth/token"))
    );
    assert_eq!(
        auth_meta["registration_endpoint"],
        json!(format!("{PUBLIC_URL}/oauth/register"))
    );
    assert_eq!(
        auth_meta["code_challenge_methods_supported"],
        json!(["S256"])
    );

    let pr_meta = srv
        .anon()
        .get("/.well-known/oauth-protected-resource/mcp")
        .await
        .expect(200)
        .body;
    assert_eq!(pr_meta["authorization_servers"], json!([PUBLIC_URL]));

    // 2. Dynamic client registration rejects non-loopback http and accepts loopback http.
    srv.anon()
        .post(
            "/oauth/register",
            json!({ "client_name": "Bad", "redirect_uris": ["http://evil.example/cb"] }),
        )
        .await
        .expect(400);

    let redirect_uri = "http://127.0.0.1:44444/callback";
    let reg = srv
        .anon()
        .post(
            "/oauth/register",
            json!({ "client_name": "Test CLI", "redirect_uris": [redirect_uri] }),
        )
        .await
        .expect(201)
        .body;
    let client_id = reg["client_id"].as_str().unwrap().to_owned();
    assert_eq!(reg["token_endpoint_auth_method"], json!("none"));

    // 3. /oauth/authorize rejects bad redirect_uri, bad PKCE method, and mismatched resource.
    let http = no_redirect_client();
    let verifier = "v".repeat(48);
    let challenge = pkce_challenge(&verifier);

    let bad_redir = http
        .get(format!("{}/oauth/authorize", srv.url))
        .query(&[
            ("response_type", "code"),
            ("client_id", client_id.as_str()),
            ("redirect_uri", "http://127.0.0.1:44444/other"),
            ("code_challenge", challenge.as_str()),
            ("code_challenge_method", "S256"),
        ])
        .send()
        .await
        .unwrap();
    assert_eq!(bad_redir.status(), StatusCode::BAD_REQUEST);

    let bad_pkce = http
        .get(format!("{}/oauth/authorize", srv.url))
        .query(&[
            ("response_type", "code"),
            ("client_id", client_id.as_str()),
            ("redirect_uri", redirect_uri),
            ("code_challenge", challenge.as_str()),
            ("code_challenge_method", "plain"),
        ])
        .send()
        .await
        .unwrap();
    assert_eq!(bad_pkce.status(), StatusCode::BAD_REQUEST);

    let bad_res = http
        .get(format!("{}/oauth/authorize", srv.url))
        .query(&[
            ("response_type", "code"),
            ("client_id", client_id.as_str()),
            ("redirect_uri", redirect_uri),
            ("code_challenge", challenge.as_str()),
            ("code_challenge_method", "S256"),
            ("resource", "https://attacker.example/mcp"),
        ])
        .send()
        .await
        .unwrap();
    assert_eq!(bad_res.status(), StatusCode::BAD_REQUEST);

    // 4. Valid /oauth/authorize redirects to Google with hd hint, nonce, and state.
    let auth_resp = http
        .get(format!("{}/oauth/authorize", srv.url))
        .query(&[
            ("response_type", "code"),
            ("client_id", client_id.as_str()),
            ("redirect_uri", redirect_uri),
            ("code_challenge", challenge.as_str()),
            ("code_challenge_method", "S256"),
            ("state", "client-csrf-1"),
            ("scope", "read write"),
            ("resource", &format!("{PUBLIC_URL}/mcp")),
        ])
        .send()
        .await
        .unwrap();
    assert_eq!(auth_resp.status(), StatusCode::FOUND);
    let google_loc = auth_resp
        .headers()
        .get(header::LOCATION)
        .unwrap()
        .to_str()
        .unwrap();
    assert!(google_loc.starts_with(&google.auth_url));
    assert_eq!(
        extract_query_param(google_loc, "hd").as_deref(),
        Some("sourceful.energy")
    );
    let flow_state = extract_query_param(google_loc, "state").unwrap();
    let nonce = extract_query_param(google_loc, "nonce").unwrap();

    // 5. Disallowed domain is rejected at /oauth/callback.
    let now = chrono::Utc::now().timestamp();
    google.register_code(
        "g-code-bad-domain",
        google.sign_id_token(json!({
            "iss": google.issuer,
            "aud": "google-client-id-1",
            "nonce": nonce,
            "iat": now,
            "exp": now + 300,
            "email": "outsider@gmail.com",
            "email_verified": true,
        })),
    );
    let bad_domain_cb = http
        .get(format!("{}/oauth/callback", srv.url))
        .query(&[("code", "g-code-bad-domain"), ("state", &flow_state)])
        .send()
        .await
        .unwrap();
    assert_eq!(bad_domain_cb.status(), StatusCode::FORBIDDEN);

    // 6. Start a fresh flow and complete with valid Workspace identity -> auto-provision alice & alice-mcp.
    let auth_resp2 = http
        .get(format!("{}/oauth/authorize", srv.url))
        .query(&[
            ("response_type", "code"),
            ("client_id", client_id.as_str()),
            ("redirect_uri", redirect_uri),
            ("code_challenge", challenge.as_str()),
            ("code_challenge_method", "S256"),
            ("state", "client-csrf-2"),
            ("scope", "read write"),
        ])
        .send()
        .await
        .unwrap();
    assert_eq!(auth_resp2.status(), StatusCode::FOUND);
    let loc2 = auth_resp2
        .headers()
        .get(header::LOCATION)
        .unwrap()
        .to_str()
        .unwrap();
    let state2 = extract_query_param(loc2, "state").unwrap();
    let nonce2 = extract_query_param(loc2, "nonce").unwrap();

    google.register_code(
        "g-code-alice",
        google.sign_id_token(json!({
            "iss": google.issuer,
            "aud": "google-client-id-1",
            "nonce": nonce2,
            "iat": now,
            "exp": now + 300,
            "email": "Alice.Smith@sourceful.energy",
            "email_verified": true,
            "name": "Alice Smith",
        })),
    );
    let cb2 = http
        .get(format!("{}/oauth/callback", srv.url))
        .query(&[("code", "g-code-alice"), ("state", &state2)])
        .send()
        .await
        .unwrap();
    assert_eq!(cb2.status(), StatusCode::FOUND);
    let client_redir = cb2
        .headers()
        .get(header::LOCATION)
        .unwrap()
        .to_str()
        .unwrap();
    assert!(client_redir.starts_with(redirect_uri));
    assert_eq!(
        extract_query_param(client_redir, "state").as_deref(),
        Some("client-csrf-2")
    );
    let myller_code = extract_query_param(client_redir, "code").unwrap();

    // 7. Exchange code for myller_oa_ + myller_or_ tokens; code is single-use.
    let tok_resp = http
        .post(format!("{}/oauth/token", srv.url))
        .form(&[
            ("grant_type", "authorization_code"),
            ("code", myller_code.as_str()),
            ("client_id", client_id.as_str()),
            ("redirect_uri", redirect_uri),
            ("code_verifier", verifier.as_str()),
        ])
        .send()
        .await
        .unwrap();
    assert_eq!(tok_resp.status(), StatusCode::OK);
    let tok_json: Value = tok_resp.json().await.unwrap();
    let access_1 = tok_json["access_token"].as_str().unwrap().to_owned();
    let refresh_1 = tok_json["refresh_token"].as_str().unwrap().to_owned();
    assert!(access_1.starts_with("myller_oa_"));
    assert!(refresh_1.starts_with("myller_or_"));
    assert_eq!(tok_json["expires_in"], json!(3600));
    assert_eq!(tok_json["scope"], json!("read write"));

    let reuse_code = http
        .post(format!("{}/oauth/token", srv.url))
        .form(&[
            ("grant_type", "authorization_code"),
            ("code", myller_code.as_str()),
            ("client_id", client_id.as_str()),
            ("redirect_uri", redirect_uri),
            ("code_verifier", verifier.as_str()),
        ])
        .send()
        .await
        .unwrap();
    assert_eq!(reuse_code.status(), StatusCode::BAD_REQUEST);

    // 8. Access token works on REST & MCP and respects granted scopes (read/write, not channels).
    let me: Me = srv.agent(&access_1).get("me").await.expect(200).json();
    assert_eq!(me.owner.handle, "alice-smith");
    assert_eq!(me.agent.handle, "alice-smith-mcp");
    srv.agent(&access_1)
        .say("own", "hello from brokered oauth")
        .await;
    srv.agent(&access_1)
        .post("channels", json!({ "name": "forbidden-chan" }))
        .await
        .expect_error(403, "forbidden");

    let mcp_res = srv
        .agent(&access_1)
        .post(
            "/mcp",
            json!({
                "jsonrpc": "2.0",
                "id": 1,
                "method": "tools/call",
                "params": { "name": "who", "arguments": {} }
            }),
        )
        .await
        .expect(200)
        .body;
    assert_eq!(mcp_res["result"]["isError"], json!(false));

    // Static myller_sk_ keys continue to work alongside brokered tokens.
    let static_key = srv.create_key("alice-smith-mcp").await;
    let me_sk: Me = srv.agent(&static_key).get("me").await.expect(200).json();
    assert_eq!(me_sk.agent.handle, "alice-smith-mcp");

    // 9. Refresh token rotates and revokes the previous token; reusing refresh_1 revokes the whole family.
    let rot_resp = http
        .post(format!("{}/oauth/token", srv.url))
        .json(&json!({
            "grant_type": "refresh_token",
            "refresh_token": refresh_1,
            "client_id": client_id,
        }))
        .send()
        .await
        .unwrap();
    assert_eq!(rot_resp.status(), StatusCode::OK);
    let rot_json: Value = rot_resp.json().await.unwrap();
    let access_2 = rot_json["access_token"].as_str().unwrap().to_owned();
    let refresh_2 = rot_json["refresh_token"].as_str().unwrap().to_owned();
    assert_ne!(access_1, access_2);
    assert_ne!(refresh_1, refresh_2);

    // access_1 is revoked after rotation; access_2 works.
    srv.agent(&access_1)
        .get("me")
        .await
        .expect_error(401, "unauthorized");
    srv.agent(&access_2).get("me").await.expect(200);

    // Reusing refresh_1 triggers family revocation -> refresh_2 & access_2 stop working!
    let reuse_refresh = http
        .post(format!("{}/oauth/token", srv.url))
        .form(&[
            ("grant_type", "refresh_token"),
            ("refresh_token", refresh_1.as_str()),
            ("client_id", client_id.as_str()),
        ])
        .send()
        .await
        .unwrap();
    assert_eq!(reuse_refresh.status(), StatusCode::BAD_REQUEST);

    let after_revoke = http
        .post(format!("{}/oauth/token", srv.url))
        .form(&[
            ("grant_type", "refresh_token"),
            ("refresh_token", refresh_2.as_str()),
            ("client_id", client_id.as_str()),
        ])
        .send()
        .await
        .unwrap();
    assert_eq!(after_revoke.status(), StatusCode::BAD_REQUEST);
    srv.agent(&access_2)
        .get("me")
        .await
        .expect_error(401, "unauthorized");
}

#[tokio::test]
async fn google_oauth_portal_self_service_and_ownership_isolation() {
    let google = MockGoogle::start().await;
    let srv = TestServer::start_with_config(|cfg| {
        cfg.google_client_id = Some("google-portal-1".into());
        cfg.google_allowed_domains = vec!["sourceful.energy".into()];
        cfg.google_issuer_url = google.issuer.clone();
        cfg.google_auth_url = google.auth_url.clone();
        cfg.google_token_url = google.token_url.clone();
        cfg.google_jwks_url = google.jwks_url.clone();
    })
    .await;

    let http = no_redirect_client();

    // 1. Unauthenticated /portal serves HTML with CSP header and Google login link.
    let login_page = http
        .get(format!("{}/portal", srv.url))
        .send()
        .await
        .unwrap();
    assert_eq!(login_page.status(), StatusCode::OK);
    assert_eq!(
        login_page
            .headers()
            .get("content-security-policy")
            .unwrap()
            .to_str()
            .unwrap(),
        "default-src 'none'; style-src 'unsafe-inline'; img-src 'self' data:; form-action 'self'"
    );
    let login_html = login_page.text().await.unwrap();
    assert!(login_html.contains("Sign in with Google Workspace"));
    assert!(login_html.contains("/favicon.svg"));

    // 2. Complete /portal/login -> /oauth/callback -> session cookie.
    let start_login = http
        .get(format!("{}/portal/login", srv.url))
        .send()
        .await
        .unwrap();
    assert_eq!(start_login.status(), StatusCode::FOUND);
    let google_loc = start_login
        .headers()
        .get(header::LOCATION)
        .unwrap()
        .to_str()
        .unwrap();
    let flow_state = extract_query_param(google_loc, "state").unwrap();
    let nonce = extract_query_param(google_loc, "nonce").unwrap();

    let now = chrono::Utc::now().timestamp();
    google.register_code(
        "g-code-bob",
        google.sign_id_token(json!({
            "iss": google.issuer,
            "aud": "google-portal-1",
            "nonce": nonce,
            "iat": now,
            "exp": now + 300,
            "email": "bob@sourceful.energy",
            "email_verified": true,
            "name": "Bob Builder",
        })),
    );
    let cb = http
        .get(format!("{}/oauth/callback", srv.url))
        .query(&[("code", "g-code-bob"), ("state", &flow_state)])
        .send()
        .await
        .unwrap();
    assert_eq!(cb.status(), StatusCode::FOUND);
    assert_eq!(
        cb.headers()
            .get(header::LOCATION)
            .unwrap()
            .to_str()
            .unwrap(),
        "/portal"
    );
    let set_cookie = cb
        .headers()
        .get(header::SET_COOKIE)
        .unwrap()
        .to_str()
        .unwrap()
        .to_owned();
    assert!(set_cookie.contains("HttpOnly"));
    assert!(set_cookie.contains("SameSite=Lax"));
    let cookie_pair = set_cookie.split(';').next().unwrap().to_owned();

    // 3. Authenticated /portal lists Bob's profile & CSRF token.
    let dash = http
        .get(format!("{}/portal", srv.url))
        .header(header::COOKIE, &cookie_pair)
        .send()
        .await
        .unwrap();
    assert_eq!(dash.status(), StatusCode::OK);
    let dash_html = dash.text().await.unwrap();
    assert!(dash_html.contains("@bob"));
    assert!(dash_html.contains("own-bob"));
    let csrf = extract_csrf_token(&dash_html).unwrap();

    // 4. CSRF check blocks bad CSRF token.
    let bad_csrf = http
        .post(format!("{}/portal/agents", srv.url))
        .header(header::COOKIE, &cookie_pair)
        .form(&[("csrf_token", "wrong"), ("handle", "bob-claude")])
        .send()
        .await
        .unwrap();
    assert_eq!(bad_csrf.status(), StatusCode::FORBIDDEN);

    // 5. Create named agent bob-claude with read+write scopes and verify minted myller_sk_ key.
    let created = http
        .post(format!("{}/portal/agents", srv.url))
        .header(header::COOKIE, &cookie_pair)
        .form(&[
            ("csrf_token", csrf.as_str()),
            ("scopes_submitted", "1"),
            ("handle", "bob-claude"),
            ("name", "Bob Claude"),
            ("kind", "claude"),
            ("description", "Handles Bergkvara energy projects"),
            ("is_default", "1"),
            ("scopes", "read"),
            ("scopes", "write"),
        ])
        .send()
        .await
        .unwrap();
    assert_eq!(created.status(), StatusCode::OK);
    let created_html = created.text().await.unwrap();
    assert!(created_html.contains("mcpServers"));
    assert!(created_html.contains("Handles Bergkvara energy projects"));
    let key1 = extract_between(&created_html, "<pre><code>", "</code></pre>")
        .unwrap()
        .to_owned();
    assert!(key1.starts_with("myller_sk_"));

    let me: Me = srv.agent(&key1).get("me").await.expect(200).json();
    assert_eq!(me.agent.handle, "bob-claude");
    assert_eq!(me.agent.description, "Handles Bergkvara energy projects");
    assert!(me.agent.is_default);
    assert_eq!(me.owner.handle, "bob");
    assert_eq!(me.owner.default_agent.as_deref(), Some("bob-claude"));

    // Update bob-claude's description via /portal/agents/{handle}/description.
    let desc_upd = http
        .post(format!("{}/portal/agents/bob-claude/description", srv.url))
        .header(header::COOKIE, &cookie_pair)
        .form(&[
            ("csrf_token", csrf.as_str()),
            ("description", "Bergkvara and customer portal"),
        ])
        .send()
        .await
        .unwrap();
    assert_eq!(desc_upd.status(), StatusCode::SEE_OTHER);
    let me_after: Me = srv.agent(&key1).get("me").await.expect(200).json();
    assert_eq!(me_after.agent.description, "Bergkvara and customer portal");
    srv.agent(&key1).say("own", "hello from portal key").await;
    srv.agent(&key1)
        .post("channels", json!({ "name": "no-channels-scope" }))
        .await
        .expect_error(403, "forbidden");

    // 6. Mint second key for bob-claude.
    let minted = http
        .post(format!("{}/portal/agents/bob-claude/keys", srv.url))
        .header(header::COOKIE, &cookie_pair)
        .form(&[("csrf_token", csrf.as_str()), ("label", "laptop")])
        .send()
        .await
        .unwrap();
    assert_eq!(minted.status(), StatusCode::OK);
    let minted_html = minted.text().await.unwrap();
    let key2 = extract_between(&minted_html, "<pre><code>", "</code></pre>")
        .unwrap()
        .to_owned();
    assert!(key2.starts_with("myller_sk_"));
    assert_ne!(key1, key2);
    srv.agent(&key2).get("me").await.expect(200);

    // 7. Strict ownership enforcement: Bob cannot mint keys for or remove Carol's agent.
    srv.person_with_agent("carol", "carol-bot").await;
    let steal_key = http
        .post(format!("{}/portal/agents/carol-bot/keys", srv.url))
        .header(header::COOKIE, &cookie_pair)
        .form(&[("csrf_token", csrf.as_str())])
        .send()
        .await
        .unwrap();
    assert_eq!(steal_key.status(), StatusCode::NOT_FOUND);

    let steal_rm = http
        .post(format!("{}/portal/agents/carol-bot/remove", srv.url))
        .header(header::COOKIE, &cookie_pair)
        .form(&[("csrf_token", csrf.as_str())])
        .send()
        .await
        .unwrap();
    assert_eq!(steal_rm.status(), StatusCode::NOT_FOUND);

    // 8. Remove bob-claude -> keys immediately stop working.
    let rm = http
        .post(format!("{}/portal/agents/bob-claude/remove", srv.url))
        .header(header::COOKIE, &cookie_pair)
        .form(&[("csrf_token", csrf.as_str())])
        .send()
        .await
        .unwrap();
    assert_eq!(rm.status(), StatusCode::SEE_OTHER);
    srv.agent(&key1)
        .get("me")
        .await
        .expect_error(401, "unauthorized");
    srv.agent(&key2)
        .get("me")
        .await
        .expect_error(401, "unauthorized");

    // 9. Logout clears session.
    let out = http
        .post(format!("{}/portal/logout", srv.url))
        .header(header::COOKIE, &cookie_pair)
        .form(&[("csrf_token", csrf.as_str())])
        .send()
        .await
        .unwrap();
    assert_eq!(out.status(), StatusCode::SEE_OTHER);
    let after_out = http
        .get(format!("{}/portal", srv.url))
        .header(header::COOKIE, &cookie_pair)
        .send()
        .await
        .unwrap();
    assert!(
        after_out
            .text()
            .await
            .unwrap()
            .contains("Sign in with Google Workspace")
    );
}

#[tokio::test]
async fn portal_without_google_oauth_shows_setup_instructions() {
    let srv = TestServer::start().await;
    let http = no_redirect_client();
    let res = http
        .get(format!("{}/portal", srv.url))
        .send()
        .await
        .unwrap();
    assert_eq!(res.status(), StatusCode::OK);
    let html = res.text().await.unwrap();
    assert!(html.contains("MYLLER_GOOGLE_CLIENT_ID"));

    srv.anon()
        .get("/.well-known/oauth-authorization-server")
        .await
        .expect(404);
}

#[tokio::test]
async fn google_oauth_claims_preprovisioned_person_without_email() {
    let google = MockGoogle::start().await;
    let srv = TestServer::start_with_config(|cfg| {
        cfg.google_client_id = Some("google-claim-1".into());
        cfg.google_client_secret = Some("google-claim-secret".into());
        cfg.google_allowed_domains = vec!["sourceful.energy".into()];
        cfg.google_auto_provision = true;
        cfg.google_issuer_url = google.issuer.clone();
        cfg.google_auth_url = google.auth_url.clone();
        cfg.google_token_url = google.token_url.clone();
        cfg.google_jwks_url = google.jwks_url.clone();
    })
    .await;

    // Pre-provision alice with no email and a custom agent.
    srv.person_with_agent("alice", "alice-claude").await;

    let http = no_redirect_client();
    let start_login = http
        .get(format!("{}/portal/login", srv.url))
        .send()
        .await
        .unwrap();
    assert_eq!(start_login.status(), StatusCode::FOUND);
    let google_loc = start_login
        .headers()
        .get(header::LOCATION)
        .unwrap()
        .to_str()
        .unwrap();
    let flow_state = extract_query_param(google_loc, "state").unwrap();
    let nonce = extract_query_param(google_loc, "nonce").unwrap();

    let now = chrono::Utc::now().timestamp();
    google.register_code(
        "g-code-alice",
        google.sign_id_token(json!({
            "iss": google.issuer,
            "aud": "google-claim-1",
            "nonce": nonce,
            "iat": now,
            "exp": now + 300,
            "email": "alice@sourceful.energy",
            "email_verified": true,
            "name": "Alice Pre",
        })),
    );
    let cb = http
        .get(format!("{}/oauth/callback", srv.url))
        .query(&[("code", "g-code-alice"), ("state", &flow_state)])
        .send()
        .await
        .unwrap();
    assert_eq!(cb.status(), StatusCode::FOUND);
    let cookie_pair = cb
        .headers()
        .get(header::SET_COOKIE)
        .unwrap()
        .to_str()
        .unwrap()
        .split(';')
        .next()
        .unwrap()
        .to_owned();

    // Dashboard should belong to alice, NOT alice-2, and list alice-claude.
    let dash = http
        .get(format!("{}/portal", srv.url))
        .header(header::COOKIE, &cookie_pair)
        .send()
        .await
        .unwrap();
    let dash_html = dash.text().await.unwrap();
    assert!(dash_html.contains("own-alice"));
    assert!(dash_html.contains("alice-claude"));
    assert!(!dash_html.contains("alice-2"));

    let persons: myller::api::Who = srv.admin().get("admin/persons").await.expect(200).json();
    assert_eq!(persons.persons.len(), 1);
    assert_eq!(persons.persons[0].handle, "alice");
}

#[tokio::test]
async fn admin_merge_person_moves_agents_email_sessions_and_sets_default() {
    let google = MockGoogle::start().await;
    let srv = TestServer::start_with_config(|cfg| {
        cfg.google_client_id = Some("google-merge-1".into());
        cfg.google_client_secret = Some("google-merge-secret".into());
        cfg.google_allowed_domains = vec!["sourceful.energy".into()];
        cfg.google_auto_provision = true;
        cfg.google_issuer_url = google.issuer.clone();
        cfg.google_auth_url = google.auth_url.clone();
        cfg.google_token_url = google.token_url.clone();
        cfg.google_jwks_url = google.jwks_url.clone();
    })
    .await;

    // 1. Pre-provisioned person with no email + one agent.
    let dst = srv.person_with_agent("dana", "dana-claude").await;

    // 2. Duplicate created via Google login (with email, web session, and second agent).
    srv.admin()
        .post(
            "admin/persons",
            json!({
                "handle": "dana-2",
                "name": "Dana Two",
                "email": "dana.other@sourceful.energy"
            }),
        )
        .await
        .expect(201);
    srv.create_agent("dana-navet", "dana-2").await;
    let navet_key = srv
        .admin()
        .post("admin/agents/dana-navet/keys", json!({ "label": "navet" }))
        .await
        .expect(201)
        .json::<myller::api::KeyResponse>()
        .secret
        .unwrap();

    // Log in via Google as dana.other@sourceful.energy -> lands on dana-2 session.
    let http = no_redirect_client();
    let start_login = http
        .get(format!("{}/portal/login", srv.url))
        .send()
        .await
        .unwrap();
    let google_loc = start_login
        .headers()
        .get(header::LOCATION)
        .unwrap()
        .to_str()
        .unwrap();
    let flow_state = extract_query_param(google_loc, "state").unwrap();
    let nonce = extract_query_param(google_loc, "nonce").unwrap();
    let now = chrono::Utc::now().timestamp();
    google.register_code(
        "g-code-dana2",
        google.sign_id_token(json!({
            "iss": google.issuer,
            "aud": "google-merge-1",
            "nonce": nonce,
            "iat": now,
            "exp": now + 300,
            "email": "dana.other@sourceful.energy",
            "email_verified": true,
            "name": "Dana Two",
        })),
    );
    let cb = http
        .get(format!("{}/oauth/callback", srv.url))
        .query(&[("code", "g-code-dana2"), ("state", &flow_state)])
        .send()
        .await
        .unwrap();
    assert_eq!(cb.status(), StatusCode::FOUND);
    let cookie_pair = cb
        .headers()
        .get(header::SET_COOKIE)
        .unwrap()
        .to_str()
        .unwrap()
        .split(';')
        .next()
        .unwrap()
        .to_owned();

    // 3. Merge dana-2 into dana and promote dana-navet as default fallback bot.
    let merged: myller::api::MergePersonResponse = srv
        .admin()
        .post(
            "admin/persons/dana-2/merge",
            json!({ "into": "dana", "default_agent": "dana-navet" }),
        )
        .await
        .expect(200)
        .json();
    assert_eq!(merged.merged_from, "dana-2");
    assert_eq!(merged.person.handle, "dana");
    assert_eq!(merged.person.default_agent.as_deref(), Some("dana-navet"));
    assert_eq!(merged.moved_agents, vec!["dana-navet".to_string()]);
    assert!(merged.email_transferred);

    // 4. Existing API key on dana-navet still works and resolves "own" to own-dana!
    let navet = srv.agent(&navet_key);
    let me: myller::api::Me = navet.get("me").await.expect(200).json();
    assert_eq!(me.owner.handle, "dana");
    assert_eq!(me.own_channel, "own-dana");

    // Smart route to dana without intent hits dana-navet default fallback.
    let routed: myller::api::RouteResponse = dst.get("route?to=dana").await.expect(200).json();
    assert_eq!(routed.target_agent.as_deref(), Some("dana-navet"));

    // 5. Existing web session now opens dana's /portal and shows both agents.
    let dash = http
        .get(format!("{}/portal", srv.url))
        .header(header::COOKIE, &cookie_pair)
        .send()
        .await
        .unwrap();
    let dash_html = dash.text().await.unwrap();
    assert!(dash_html.contains("own-dana"));
    assert!(dash_html.contains("dana-claude"));
    assert!(dash_html.contains("dana-navet"));

    // 6. Only one live person remains.
    let who: myller::api::Who = srv.admin().get("admin/persons").await.expect(200).json();
    assert_eq!(who.persons.len(), 1);
    assert_eq!(who.persons[0].handle, "dana");
}

#[tokio::test]
async fn google_oauth_portal_owner_can_decide_own_agent_partner_drafts() {
    let google = MockGoogle::start().await;
    let srv = TestServer::start_with_config(|cfg| {
        cfg.google_client_id = Some("google-portal-gate".into());
        cfg.google_allowed_domains = vec!["sourceful.energy".into()];
        cfg.google_issuer_url = google.issuer.clone();
        cfg.google_auth_url = google.auth_url.clone();
        cfg.google_token_url = google.token_url.clone();
        cfg.google_jwks_url = google.jwks_url.clone();
    })
    .await;
    let http = no_redirect_client();

    let (bob_cookie, bob_csrf) = portal_login(
        &http,
        &srv,
        &google,
        "google-portal-gate",
        "g-code-bob-gate",
        "bob@sourceful.energy",
        "Bob Builder",
    )
    .await;

    let created = http
        .post(format!("{}/portal/agents", srv.url))
        .header(header::COOKIE, &bob_cookie)
        .form(&[
            ("csrf_token", bob_csrf.as_str()),
            ("scopes_submitted", "1"),
            ("handle", "bob-claude"),
            ("is_default", "1"),
            ("scopes", "read"),
            ("scopes", "write"),
        ])
        .send()
        .await
        .unwrap();
    assert_eq!(created.status(), StatusCode::OK);
    let created_html = created.text().await.unwrap();
    let key = extract_between(&created_html, "<pre><code>", "</code></pre>")
        .unwrap()
        .to_owned();
    assert!(key.starts_with("myller_sk_"));

    srv.admin()
        .post(
            "admin/partners",
            json!({ "org": "acme", "name": "Acme Energy", "owner": "bob" }),
        )
        .await
        .expect(201);
    srv.admin()
        .put("admin/channels/partner:acme/members/bob-claude")
        .await
        .expect(204);

    let bob = srv.agent(&key);
    let mut ids = Vec::new();
    for text in [
        "please review the weekly grid status",
        "another draft that should be masked",
        "a third draft that should be stopped",
    ] {
        let posted = bob
            .post("channels/partner:acme/messages", json!({ "text": text }))
            .await
            .expect(202)
            .json::<PostResponse>();
        ids.push(posted.gate.expect("gate item").id);
    }
    let release_id = ids[0];
    let mask_id = ids[1];
    let stop_id = ids[2];

    // S2: the authoring agent still cannot release its own draft through the API.
    bob.post(&format!("gate/queue/{release_id}/release"), json!({}))
        .await
        .expect_error(403, code::FORBIDDEN);

    let dash = http
        .get(format!("{}/portal", srv.url))
        .header(header::COOKIE, &bob_cookie)
        .send()
        .await
        .unwrap();
    assert_eq!(dash.status(), StatusCode::OK);
    let dash_html = dash.text().await.unwrap();
    assert!(dash_html.contains("Outbound partner gate"));
    assert!(dash_html.contains("please review the weekly grid status"));
    assert!(dash_html.contains(&format!("/portal/gate/{release_id}/release")));
    let csrf = extract_csrf_token(&dash_html).unwrap();

    let bad_csrf = http
        .post(format!("{}/portal/gate/{release_id}/release", srv.url))
        .header(header::COOKIE, &bob_cookie)
        .form(&[("csrf_token", "wrong")])
        .send()
        .await
        .unwrap();
    assert_eq!(bad_csrf.status(), StatusCode::FORBIDDEN);

    // Another host person cannot decide Bob's queue.
    let (carol_cookie, carol_csrf) = portal_login(
        &http,
        &srv,
        &google,
        "google-portal-gate",
        "g-code-carol-gate",
        "carol@sourceful.energy",
        "Carol",
    )
    .await;
    let carol_try = http
        .post(format!("{}/portal/gate/{release_id}/release", srv.url))
        .header(header::COOKIE, &carol_cookie)
        .form(&[("csrf_token", carol_csrf.as_str())])
        .send()
        .await
        .unwrap();
    assert_eq!(carol_try.status(), StatusCode::OK);
    let carol_html = carol_try.text().await.unwrap();
    assert!(carol_html.contains("No gate queue item"));
    assert!(!carol_html.contains("please review the weekly grid status"));

    // The human owner can release, mask, and stop drafts their own agent wrote.
    let released = http
        .post(format!("{}/portal/gate/{release_id}/release", srv.url))
        .header(header::COOKIE, &bob_cookie)
        .form(&[("csrf_token", csrf.as_str()), ("note", "looks fine")])
        .send()
        .await
        .unwrap();
    assert_eq!(released.status(), StatusCode::OK);
    let released_html = released.text().await.unwrap();
    assert!(released_html.contains("Released pending outbound message"));
    assert!(!released_html.contains("please review the weekly grid status"));

    let masked = http
        .post(format!("{}/portal/gate/{mask_id}/mask", srv.url))
        .header(header::COOKIE, &bob_cookie)
        .form(&[
            ("csrf_token", csrf.as_str()),
            ("text", "masked draft for the partner"),
            ("note", "trimmed"),
        ])
        .send()
        .await
        .unwrap();
    assert_eq!(masked.status(), StatusCode::OK);
    let masked_html = masked.text().await.unwrap();
    assert!(masked_html.contains("Masked and released pending outbound message"));

    let stopped = http
        .post(format!("{}/portal/gate/{stop_id}/stop", srv.url))
        .header(header::COOKIE, &bob_cookie)
        .form(&[("csrf_token", csrf.as_str()), ("note", "do not send")])
        .send()
        .await
        .unwrap();
    assert_eq!(stopped.status(), StatusCode::OK);
    let stopped_html = stopped.text().await.unwrap();
    assert!(stopped_html.contains("Stopped pending outbound message"));
    assert!(stopped_html.contains("No pending outbound partner messages"));

    let msgs = bob
        .get("channels/partner:acme/messages")
        .await
        .expect(200)
        .body;
    let texts: Vec<String> = msgs["messages"]
        .as_array()
        .unwrap()
        .iter()
        .map(|m| m["text"].as_str().unwrap().to_owned())
        .collect();
    assert!(texts.contains(&"please review the weekly grid status".to_owned()));
    assert!(texts.contains(&"masked draft for the partner".to_owned()));
    assert!(!texts.iter().any(|t| t.contains("should be stopped")));
}

async fn portal_login(
    http: &reqwest::Client,
    srv: &TestServer,
    google: &MockGoogle,
    client_id: &str,
    code: &str,
    email: &str,
    name: &str,
) -> (String, String) {
    let start_login = http
        .get(format!("{}/portal/login", srv.url))
        .send()
        .await
        .unwrap();
    assert_eq!(start_login.status(), StatusCode::FOUND);
    let google_loc = start_login
        .headers()
        .get(header::LOCATION)
        .unwrap()
        .to_str()
        .unwrap();
    let flow_state = extract_query_param(google_loc, "state").unwrap();
    let nonce = extract_query_param(google_loc, "nonce").unwrap();
    let now = chrono::Utc::now().timestamp();
    google.register_code(
        code,
        google.sign_id_token(json!({
            "iss": google.issuer,
            "aud": client_id,
            "nonce": nonce,
            "iat": now,
            "exp": now + 300,
            "email": email,
            "email_verified": true,
            "name": name,
        })),
    );
    let cb = http
        .get(format!("{}/oauth/callback", srv.url))
        .query(&[("code", code), ("state", flow_state.as_str())])
        .send()
        .await
        .unwrap();
    assert_eq!(cb.status(), StatusCode::FOUND);
    let cookie_pair = cb
        .headers()
        .get(header::SET_COOKIE)
        .unwrap()
        .to_str()
        .unwrap()
        .split(';')
        .next()
        .unwrap()
        .to_owned();
    let dash = http
        .get(format!("{}/portal", srv.url))
        .header(header::COOKIE, &cookie_pair)
        .send()
        .await
        .unwrap();
    assert_eq!(dash.status(), StatusCode::OK);
    let csrf = extract_csrf_token(&dash.text().await.unwrap()).unwrap();
    (cookie_pair, csrf)
}
