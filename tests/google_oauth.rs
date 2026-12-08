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
use myllra::api::{AuditEntry, AuditResponse, Me};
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

    fn sign_id_token(&self, mut payload: Value) -> String {
        let email = payload["email"].as_str().unwrap().to_owned();
        if payload["sub"].is_null() {
            payload["sub"] = json!(subject_for(&email));
        }
        if payload["hd"].is_null() && email.ends_with("@sourceful.energy") {
            payload["hd"] = json!("sourceful.energy");
        }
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

fn subject_for(email: &str) -> String {
    format!("fixture-{}", email.to_ascii_lowercase())
}

async fn seed_google_binding(srv: &TestServer, issuer: &str, handle: &str, email: &str) {
    sqlx::query(
        "insert into google_identities (issuer, subject, person_id)
         select $1, $2, id from persons where handle = $3",
    )
    .bind(issuer)
    .bind(subject_for(email))
    .bind(handle)
    .execute(&srv.pool)
    .await
    .unwrap();
}

async fn portal_login_response(
    srv: &TestServer,
    http: &reqwest::Client,
    google: &MockGoogle,
    audience: &str,
    email: &str,
    subject: Option<&str>,
) -> reqwest::Response {
    let started = http
        .get(format!("{}/portal/login", srv.url))
        .send()
        .await
        .unwrap();
    assert_eq!(started.status(), StatusCode::FOUND);
    let to_google = location(&started);
    let state = extract_query_param(&to_google, "state").unwrap();
    let nonce = extract_query_param(&to_google, "nonce").unwrap();
    let code = format!("g-code-{state}");
    let subject = subject
        .map(str::to_owned)
        .unwrap_or_else(|| subject_for(email));
    google.register_code(
        &code,
        google.sign_id_token(json!({
            "iss": google.issuer,
            "sub": subject,
            "hd": "sourceful.energy",
            "aud": audience,
            "nonce": nonce,
            "exp": chrono::Utc::now().timestamp() + 300,
            "email": email,
            "email_verified": true,
        })),
    );
    http.get(format!("{}/oauth/callback", srv.url))
        .header(header::COOKIE, portal_binding_cookie(&started, false))
        .query(&[("code", code.as_str()), ("state", state.as_str())])
        .send()
        .await
        .unwrap()
}

async fn google_link_code(response: reqwest::Response) -> String {
    assert_eq!(response.status(), StatusCode::FORBIDDEN);
    assert!(response.headers().get(header::SET_COOKIE).is_none());
    let html = response.text().await.unwrap();
    let start = html.find("myllra_link_").expect("link code");
    html[start..]
        .chars()
        .take("myllra_link_".len() + 43)
        .collect()
}

fn no_redirect_client() -> reqwest::Client {
    myllra::crypto::init_pqc_tls();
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

fn portal_binding_cookie(login: &reqwest::Response, secure: bool) -> &str {
    let cookie = login.headers()[header::SET_COOKIE].to_str().unwrap();
    let prefix = if secure {
        "__Host-myllra_portal_login="
    } else {
        "myllra_portal_login="
    };
    assert!(cookie.starts_with(prefix));
    assert!(cookie.contains("; HttpOnly; SameSite=Lax; Path=/"));
    assert_eq!(cookie.ends_with("; Secure"), secure);
    cookie.split(';').next().unwrap()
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

    // 1. Metadata endpoints advertise Myllra itself as the authorization server.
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
            "hd": "sourceful.energy",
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
    let myllra_code = extract_query_param(client_redir, "code").unwrap();

    // 7. Exchange code for myllra_oa_ + myllra_or_ tokens; code is single-use.
    let tok_resp = http
        .post(format!("{}/oauth/token", srv.url))
        .form(&[
            ("grant_type", "authorization_code"),
            ("code", myllra_code.as_str()),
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
    assert!(access_1.starts_with("myllra_oa_"));
    assert!(refresh_1.starts_with("myllra_or_"));
    assert_eq!(tok_json["expires_in"], json!(3600));
    assert_eq!(tok_json["scope"], json!("read write"));

    let reuse_code = http
        .post(format!("{}/oauth/token", srv.url))
        .form(&[
            ("grant_type", "authorization_code"),
            ("code", myllra_code.as_str()),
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

    // Static myllra_sk_ keys continue to work alongside brokered tokens.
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
        cfg.public_url = "https://myllra.test".to_owned();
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
            "hd": "sourceful.energy",
            "name": "Bob Builder",
        })),
    );
    let cb = http
        .get(format!("{}/oauth/callback", srv.url))
        .header(header::COOKIE, portal_binding_cookie(&start_login, true))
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
    assert!(
        cb.headers()
            .get_all(header::SET_COOKIE)
            .iter()
            .any(|cookie| {
                let cookie = cookie.to_str().unwrap();
                cookie.starts_with("__Host-myllra_portal_login=;")
                    && cookie.contains("; Max-Age=0;")
            })
    );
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

    // 5. Create named agent bob-claude with read+write scopes and verify minted myllra_sk_ key.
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
    assert!(key1.starts_with("myllra_sk_"));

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
    assert!(key2.starts_with("myllra_sk_"));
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
    assert!(html.contains("MYLLRA_GOOGLE_CLIENT_ID"));

    srv.anon()
        .get("/.well-known/oauth-authorization-server")
        .await
        .expect(404);
}

#[tokio::test]
async fn google_oauth_links_preprovisioned_person_after_admin_approval() {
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
    let login = || {
        portal_login_response(
            &srv,
            &http,
            &google,
            "google-claim-1",
            "alice@sourceful.energy",
            None,
        )
    };
    let code = google_link_code(login().await).await;
    let stored_email: Option<String> =
        sqlx::query_scalar("select email from persons where handle = 'alice'")
            .fetch_one(&srv.pool)
            .await
            .unwrap();
    assert_eq!(stored_email, None);
    srv.admin()
        .post("admin/persons/alice/google-link", json!({"code": &code}))
        .await
        .expect(204);
    srv.admin()
        .post("admin/persons/alice/google-link", json!({"code": &code}))
        .await
        .expect_error(404, "not_found");
    let cb = login().await;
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

    let persons: myllra::api::Who = srv.admin().get("admin/persons").await.expect(200).json();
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
        .json::<myllra::api::KeyResponse>()
        .secret
        .unwrap();

    seed_google_binding(
        &srv,
        &google.issuer,
        "dana-2",
        "dana.other@sourceful.energy",
    )
    .await;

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
            "hd": "sourceful.energy",
            "name": "Dana Two",
        })),
    );
    let cb = http
        .get(format!("{}/oauth/callback", srv.url))
        .header(header::COOKIE, portal_binding_cookie(&start_login, false))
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
    let merged: myllra::api::MergePersonResponse = srv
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
    let me: myllra::api::Me = navet.get("me").await.expect(200).json();
    assert_eq!(me.owner.handle, "dana");
    assert_eq!(me.own_channel, "own-dana");

    // Smart route to dana without intent hits dana-navet default fallback.
    let routed: myllra::api::RouteResponse = dst.get("route?to=dana").await.expect(200).json();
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
    let who: myllra::api::Who = srv.admin().get("admin/persons").await.expect(200).json();
    assert_eq!(who.persons.len(), 1);
    assert_eq!(who.persons[0].handle, "dana");
}

#[tokio::test]
async fn google_oauth_cli_callback_supports_headless_remote_pkce_and_escapes_html() {
    let google = MockGoogle::start().await;
    let srv = TestServer::start_with_config(|cfg| {
        cfg.google_client_id = Some("google-cli-cb-1".into());
        cfg.google_client_secret = Some("google-cli-cb-secret".into());
        cfg.google_allowed_domains = vec!["sourceful.energy".into()];
        cfg.google_auto_provision = true;
        cfg.google_issuer_url = google.issuer.clone();
        cfg.google_auth_url = google.auth_url.clone();
        cfg.google_token_url = google.token_url.clone();
        cfg.google_jwks_url = google.jwks_url.clone();
    })
    .await;

    let auth_meta = srv
        .anon()
        .get("/.well-known/oauth-authorization-server")
        .await
        .expect(200)
        .body;
    let expected_cli_cb = format!("{PUBLIC_URL}/oauth/cli-callback");
    assert_eq!(auth_meta["cli_callback_endpoint"], json!(expected_cli_cb));

    // Direct /oauth/cli-callback validation and HTML escaping.
    let http = no_redirect_client();
    let missing = http
        .get(format!("{}/oauth/cli-callback", srv.url))
        .send()
        .await
        .unwrap();
    assert_eq!(missing.status(), StatusCode::BAD_REQUEST);

    let err_cb = http
        .get(format!("{}/oauth/cli-callback", srv.url))
        .query(&[
            ("error", "access_denied"),
            ("error_description", "<script>alert(1)</script>"),
        ])
        .send()
        .await
        .unwrap();
    assert_eq!(err_cb.status(), StatusCode::BAD_REQUEST);
    let err_csp = err_cb
        .headers()
        .get("content-security-policy")
        .unwrap()
        .to_str()
        .unwrap();
    assert!(!err_csp.contains("script-src"), "{err_csp}");
    let err_html = err_cb.text().await.unwrap();
    assert!(!err_html.contains("<script>alert(1)</script>"));
    assert!(err_html.contains("&lt;script&gt;alert(1)&lt;/script&gt;"));

    let bad_chars = http
        .get(format!("{}/oauth/cli-callback", srv.url))
        .query(&[("code", "abc\ndef"), ("state", "s1")])
        .send()
        .await
        .unwrap();
    assert_eq!(bad_chars.status(), StatusCode::BAD_REQUEST);

    let xss_code = http
        .get(format!("{}/oauth/cli-callback", srv.url))
        .query(&[("code", "c<script>"), ("state", "s>\"'")])
        .send()
        .await
        .unwrap();
    assert_eq!(xss_code.status(), StatusCode::OK);
    assert_eq!(
        xss_code
            .headers()
            .get(header::CACHE_CONTROL)
            .and_then(|v| v.to_str().ok()),
        Some("no-store")
    );
    let xss_html = xss_code.text().await.unwrap();
    assert!(!xss_html.contains("c<script>"));
    assert!(xss_html.contains("c&lt;script&gt;#s&gt;&quot;&#39;"));

    // End-to-end headless PKCE using cli_callback_endpoint as redirect_uri.
    let reg = srv
        .anon()
        .post(
            "/oauth/register",
            json!({ "client_name": "myllra-cli", "redirect_uris": [&expected_cli_cb] }),
        )
        .await
        .expect(201)
        .body;
    let client_id = reg["client_id"].as_str().unwrap().to_owned();

    let verifier = "remote-verifier-".to_string() + &"r".repeat(32);
    let challenge = pkce_challenge(&verifier);
    let client_state = "remote-state-123";
    let auth_resp = http
        .get(format!("{}/oauth/authorize", srv.url))
        .query(&[
            ("response_type", "code"),
            ("client_id", client_id.as_str()),
            ("redirect_uri", expected_cli_cb.as_str()),
            ("code_challenge", challenge.as_str()),
            ("code_challenge_method", "S256"),
            ("state", client_state),
            ("scope", "read write"),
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
    let flow_state = extract_query_param(google_loc, "state").unwrap();
    let nonce = extract_query_param(google_loc, "nonce").unwrap();

    let now = chrono::Utc::now().timestamp();
    google.register_code(
        "g-code-remote-cli",
        google.sign_id_token(json!({
            "iss": google.issuer,
            "aud": "google-cli-cb-1",
            "nonce": nonce,
            "iat": now,
            "exp": now + 300,
            "email": "eve@sourceful.energy",
            "email_verified": true,
            "hd": "sourceful.energy",
            "name": "Eve Remote",
        })),
    );

    let cb = http
        .get(format!("{}/oauth/callback", srv.url))
        .query(&[("code", "g-code-remote-cli"), ("state", &flow_state)])
        .send()
        .await
        .unwrap();
    assert_eq!(cb.status(), StatusCode::FOUND);
    let client_redir = cb
        .headers()
        .get(header::LOCATION)
        .unwrap()
        .to_str()
        .unwrap();
    assert!(client_redir.starts_with(&expected_cli_cb));
    assert_eq!(
        extract_query_param(client_redir, "state").as_deref(),
        Some(client_state)
    );
    let myllra_code = extract_query_param(client_redir, "code").unwrap();

    let copy_page = http
        .get(format!("{}/oauth/cli-callback", srv.url))
        .query(&[("code", myllra_code.as_str()), ("state", client_state)])
        .send()
        .await
        .unwrap();
    assert_eq!(copy_page.status(), StatusCode::OK);
    let copy_csp = copy_page
        .headers()
        .get("content-security-policy")
        .unwrap()
        .to_str()
        .unwrap()
        .to_owned();
    assert!(copy_csp.contains("script-src 'sha256-"), "{copy_csp}");
    assert!(
        !copy_csp.contains("script-src 'unsafe-inline'"),
        "{copy_csp}"
    );
    let copy_html = copy_page.text().await.unwrap();
    assert!(copy_html.contains(&format!("{myllra_code}#{client_state}")));
    assert!(copy_html.contains("id=\"copy-btn\""));
    assert!(copy_html.contains("Copy code"));
    assert!(copy_html.contains("id=\"cli-code\""));

    let tok_resp = http
        .post(format!("{}/oauth/token", srv.url))
        .form(&[
            ("grant_type", "authorization_code"),
            ("code", myllra_code.as_str()),
            ("client_id", client_id.as_str()),
            ("redirect_uri", expected_cli_cb.as_str()),
            ("code_verifier", verifier.as_str()),
        ])
        .send()
        .await
        .unwrap();
    assert_eq!(tok_resp.status(), StatusCode::OK);
    let tok_json: Value = tok_resp.json().await.unwrap();
    assert!(
        tok_json["access_token"]
            .as_str()
            .unwrap()
            .starts_with("myllra_oa_")
    );
}

// ---- Which agent a sign-in acts as ------------------------------------------------------------

/// Where claude.ai's custom connector comes back to.
const CHOICE_REDIRECT: &str = "https://claude.ai/api/mcp/auth_callback";
/// Where `myllra login --oauth` waits for its code on the person's own machine.
const LOOPBACK_REDIRECT: &str = "http://127.0.0.1:47123/callback";

/// The server's copy-code page, which `myllra login --oauth --no-browser` comes back to.
fn cli_callback() -> String {
    format!("{PUBLIC_URL}/oauth/cli-callback")
}

/// A server with the Google broker on against the mock, and one client registered as a
/// connector that cannot send parameters of its own would be. The client may also come back to
/// a loopback address or the copy-code page, as the CLI does; `redirect` says where this sign-in
/// goes back to.
struct Broker {
    google: MockGoogle,
    srv: TestServer,
    http: reqwest::Client,
    client_id: String,
    verifier: String,
    redirect: String,
}

impl Broker {
    async fn start() -> Self {
        let google = MockGoogle::start().await;
        let srv = TestServer::start_with_config(|cfg| {
            cfg.google_client_id = Some("google-choice-1".into());
            cfg.google_client_secret = Some("google-choice-secret".into());
            cfg.google_allowed_domains = vec!["sourceful.energy".into()];
            cfg.google_auto_provision = true;
            cfg.google_issuer_url = google.issuer.clone();
            cfg.google_auth_url = google.auth_url.clone();
            cfg.google_token_url = google.token_url.clone();
            cfg.google_jwks_url = google.jwks_url.clone();
        })
        .await;
        let reg = srv
            .anon()
            .post(
                "/oauth/register",
                json!({
                    "client_name": "Claude",
                    "redirect_uris": [CHOICE_REDIRECT, LOOPBACK_REDIRECT, cli_callback()],
                }),
            )
            .await
            .expect(201)
            .body;
        Self {
            client_id: reg["client_id"].as_str().unwrap().to_owned(),
            google,
            srv,
            http: no_redirect_client(),
            verifier: "w".repeat(48),
            redirect: CHOICE_REDIRECT.to_owned(),
        }
    }

    async fn create_linked_person(&self, handle: &str) {
        self.srv.create_person(handle).await;
        seed_google_binding(
            &self.srv,
            &self.google.issuer,
            handle,
            &format!("{handle}@sourceful.energy"),
        )
        .await;
    }

    /// `/oauth/authorize`, with these query pairs besides the usual ones.
    async fn authorize(&self, extra: &[(&str, &str)]) -> reqwest::Response {
        let challenge = pkce_challenge(&self.verifier);
        let mut query: Vec<(&str, &str)> = vec![
            ("response_type", "code"),
            ("client_id", &self.client_id),
            ("redirect_uri", &self.redirect),
            ("code_challenge", &challenge),
            ("code_challenge_method", "S256"),
            ("state", "claude-state"),
        ];
        query.extend_from_slice(extra);
        self.http
            .get(format!("{}/oauth/authorize", self.srv.url))
            .query(&query)
            .send()
            .await
            .unwrap()
    }

    /// Google signs `email` in through a fresh flow; the callback's answer.
    async fn sign_in(&self, email: &str, extra: &[(&str, &str)]) -> reqwest::Response {
        self.sign_in_as(email, None, extra).await
    }

    async fn sign_in_as(
        &self,
        email: &str,
        subject: Option<&str>,
        extra: &[(&str, &str)],
    ) -> reqwest::Response {
        let started = self.authorize(extra).await;
        assert_eq!(started.status(), StatusCode::FOUND);
        let to_google = location(&started);
        let state = extract_query_param(&to_google, "state").unwrap();
        let nonce = extract_query_param(&to_google, "nonce").unwrap();
        let now = chrono::Utc::now().timestamp();
        let code = format!("g-code-{state}");
        self.google.register_code(
            &code,
            self.google.sign_id_token(json!({
                "iss": self.google.issuer,
                "aud": "google-choice-1",
                "nonce": nonce,
                "iat": now,
                "exp": now + 300,
                "email": email,
                "sub": subject,
                "email_verified": true,
            })),
        );
        self.http
            .get(format!("{}/oauth/callback", self.srv.url))
            .query(&[("code", code.as_str()), ("state", state.as_str())])
            .send()
            .await
            .unwrap()
    }

    /// The page a sign-in that has more than one agent to pick from shows: its HTML.
    async fn choice_page(&self, email: &str) -> String {
        let page = self.sign_in(email, &[]).await;
        assert_eq!(page.status(), StatusCode::OK);
        page.text().await.unwrap()
    }

    async fn choose(&self, form: &[(&str, &str)]) -> reqwest::Response {
        self.http
            .post(format!("{}/oauth/choose", self.srv.url))
            .form(form)
            .send()
            .await
            .unwrap()
    }

    /// Posts a page's form (its id and CSRF token, from [`choice_form`]) with `agent` picked.
    async fn pick(&self, (choice, csrf): &(String, String), agent: &str) -> reqwest::Response {
        self.choose(&[
            ("choice", choice.as_str()),
            ("csrf_token", csrf.as_str()),
            ("agent", agent),
        ])
        .await
    }

    /// The code in a redirect back to the client.
    fn code_in(&self, back: &reqwest::Response) -> String {
        let to_client = location(back);
        assert!(to_client.starts_with(&self.redirect), "{to_client}");
        assert_eq!(
            extract_query_param(&to_client, "state").as_deref(),
            Some("claude-state")
        );
        extract_query_param(&to_client, "code").unwrap()
    }

    /// `/oauth/token` for the code in a redirect back to the client: the answer as it is.
    async fn try_exchange(&self, back: &reqwest::Response) -> reqwest::Response {
        let code = self.code_in(back);
        self.http
            .post(format!("{}/oauth/token", self.srv.url))
            .form(&[
                ("grant_type", "authorization_code"),
                ("code", code.as_str()),
                ("client_id", self.client_id.as_str()),
                ("redirect_uri", self.redirect.as_str()),
                ("code_verifier", self.verifier.as_str()),
            ])
            .send()
            .await
            .unwrap()
    }

    /// Trades the code in a redirect back to the client for tokens.
    async fn exchange(&self, back: &reqwest::Response) -> Value {
        let resp = self.try_exchange(back).await;
        assert_eq!(resp.status(), StatusCode::OK);
        resp.json().await.unwrap()
    }

    /// `/oauth/token` with the refresh token of these tokens: the answer as it is.
    async fn try_refresh(&self, tokens: &Value) -> reqwest::Response {
        self.http
            .post(format!("{}/oauth/token", self.srv.url))
            .form(&[
                ("grant_type", "refresh_token"),
                ("refresh_token", tokens["refresh_token"].as_str().unwrap()),
                ("client_id", self.client_id.as_str()),
            ])
            .send()
            .await
            .unwrap()
    }

    async fn refresh(&self, tokens: &Value) -> Value {
        let resp = self.try_refresh(tokens).await;
        assert_eq!(resp.status(), StatusCode::OK);
        resp.json().await.unwrap()
    }

    /// The agent these tokens act as.
    async fn agent_of(&self, tokens: &Value) -> String {
        let me: Me = self
            .srv
            .agent(tokens["access_token"].as_str().unwrap())
            .get("me")
            .await
            .expect(200)
            .json();
        me.agent.handle
    }

    async fn codes_issued(&self) -> i64 {
        sqlx::query_scalar("select count(*) from oauth_codes")
            .fetch_one(&self.srv.pool)
            .await
            .unwrap()
    }

    /// The `oauth.agent_choice` entries of the audit log, newest first.
    async fn choices_logged(&self) -> Vec<AuditEntry> {
        let log: AuditResponse = self.srv.admin().get("admin/audit").await.expect(200).json();
        log.entries
            .into_iter()
            .filter(|e| e.action == "oauth.agent_choice")
            .collect()
    }
}

fn location(resp: &reqwest::Response) -> String {
    resp.headers()
        .get(header::LOCATION)
        .unwrap()
        .to_str()
        .unwrap()
        .to_owned()
}

/// The page's one-time `choice` id and its CSRF token.
fn choice_form(html: &str) -> (String, String) {
    let choice = extract_between(html, "name=\"choice\" value=\"", "\"")
        .unwrap()
        .to_owned();
    (choice, extract_csrf_token(html).unwrap())
}

/// An OAuth error sent back to the client's address (RFC 6749 §4.1.2.1): its `error` and
/// `error_description`, after checking it went where the sign-in came from, with its state, and
/// with no code.
fn error_to_client(resp: &reqwest::Response, redirect: &str) -> (String, String) {
    assert_eq!(resp.status(), StatusCode::FOUND);
    let to_client = location(resp);
    assert!(to_client.starts_with(redirect), "{to_client}");
    assert_eq!(
        extract_query_param(&to_client, "state").as_deref(),
        Some("claude-state")
    );
    assert_eq!(extract_query_param(&to_client, "code"), None, "{to_client}");
    (
        extract_query_param(&to_client, "error").unwrap_or_default(),
        extract_query_param(&to_client, "error_description").unwrap_or_default(),
    )
}

/// An OAuth error answer: its status, `error` and `error_description`.
async fn oauth_error(resp: reqwest::Response) -> (StatusCode, String, String) {
    let status = resp.status();
    let body: Value = resp.json().await.unwrap();
    (
        status,
        body["error"].as_str().unwrap_or_default().to_owned(),
        body["error_description"]
            .as_str()
            .unwrap_or_default()
            .to_owned(),
    )
}

#[tokio::test]
async fn a_requested_agent_must_be_ones_own_and_stays_through_refresh() {
    // The CLI's way back: a named agent's code comes without a page.
    let mut b = Broker::start().await;
    b.redirect = LOOPBACK_REDIRECT.to_owned();
    b.create_linked_person("viktor").await;
    b.srv.create_agent("viktor-mcp", "viktor").await;
    b.srv.create_agent("viktor-claude-ai", "viktor").await;
    b.srv.create_agent("viktor-old", "viktor").await;
    b.srv
        .admin()
        .delete("admin/agents/viktor-old")
        .await
        .expect(204);
    b.srv.create_agent("viktor-temp", "viktor").await;
    sqlx::query(
        "update agents set expires_at = now() - interval '1 minute' where handle = 'viktor-temp'",
    )
    .execute(&b.srv.pool)
    .await
    .unwrap();
    b.srv.person_with_agent("carol", "carol-bot").await;

    // What is no handle is refused before Google.
    let bad = b.authorize(&[("requested_agent", "not a handle")]).await;
    assert_eq!(bad.status(), StatusCode::BAD_REQUEST);

    // Another person's agent, one no one has, one removed, one that ran out: refused alike, with
    // no code and no other agent in its place. The refusal goes back to the client at once, with
    // its state, so the CLI stops waiting; and so it does for any other client, before any page.
    let mut refusals = Vec::new();
    for redirect in [LOOPBACK_REDIRECT, CHOICE_REDIRECT] {
        b.redirect = redirect.to_owned();
        for handle in ["carol-bot", "nobody-here", "viktor-old", "viktor-temp"] {
            let resp = b
                .sign_in("viktor@sourceful.energy", &[("requested_agent", handle)])
                .await;
            let (error, description) = error_to_client(&resp, redirect);
            assert_eq!(error, "access_denied", "{handle}: {description}");
            assert!(description.contains(handle), "{description}");
            refusals.push(description.replace(handle, "<handle>"));
        }
    }
    assert!(refusals.windows(2).all(|w| w[0] == w[1]), "{refusals:?}");
    assert_eq!(b.codes_issued().await, 0);
    let pages: i64 = sqlx::query_scalar("select count(*) from oauth_agent_choices")
        .fetch_one(&b.srv.pool)
        .await
        .unwrap();
    assert_eq!(pages, 0);
    b.redirect = LOOPBACK_REDIRECT.to_owned();
    // A refused sign-in leaves nothing behind: the e-mail is not even claimed yet.
    let email: Option<String> = sqlx::query_scalar("select email from persons where handle = $1")
        .bind("viktor")
        .fetch_one(&b.srv.pool)
        .await
        .unwrap();
    assert_eq!(email, None);

    // One's own, in any case: the token acts as it, and so does every token a refresh gives.
    let back = b
        .sign_in(
            "viktor@sourceful.energy",
            &[("requested_agent", "Viktor-Claude-AI")],
        )
        .await;
    assert_eq!(back.status(), StatusCode::FOUND);
    let tokens = b.exchange(&back).await;
    assert_eq!(b.agent_of(&tokens).await, "viktor-claude-ai");
    let renewed = b.refresh(&tokens).await;
    assert_eq!(b.agent_of(&renewed).await, "viktor-claude-ai");
    let renewed_again = b.refresh(&renewed).await;
    assert_eq!(b.agent_of(&renewed_again).await, "viktor-claude-ai");
    let granted: Vec<String> = sqlx::query_scalar(
        "select distinct a.handle from oauth_tokens t join agents a on a.id = t.agent_id",
    )
    .fetch_all(&b.srv.pool)
    .await
    .unwrap();
    assert_eq!(granted, ["viktor-claude-ai"]);

    // The choice is in the audit log: by the person, with the client and how it was made.
    let logged = b.choices_logged().await;
    assert_eq!(logged.len(), 1, "{logged:?}");
    assert_eq!(logged[0].target, "viktor-claude-ai");
    assert_eq!(logged[0].actor_type, "person");
    assert_eq!(logged[0].actor_id.as_deref(), Some("viktor"));
    assert_eq!(
        logged[0].detail,
        json!({ "client_id": b.client_id, "via": "requested_agent" })
    );
}

#[tokio::test]
async fn replacing_a_google_link_revokes_google_grants_and_keeps_static_keys() {
    let mut b = Broker::start().await;
    b.redirect = LOOPBACK_REDIRECT.to_owned();
    let email = "lena@sourceful.energy";
    let named = [("requested_agent", "lena-mcp")];
    let pending_code = b.sign_in_as(email, Some("original-subject"), &named).await;
    let grant = b.sign_in_as(email, Some("original-subject"), &named).await;
    let tokens = b.exchange(&grant).await;
    b.redirect = CHOICE_REDIRECT.to_owned();
    let choice = b.sign_in_as(email, Some("original-subject"), &named).await;
    assert_eq!(choice.status(), StatusCode::OK);
    let pending_choice = choice_form(&choice.text().await.unwrap());
    b.redirect = LOOPBACK_REDIRECT.to_owned();
    let static_key = b.srv.create_key("lena-mcp").await;
    let login = portal_login_response(
        &b.srv,
        &b.http,
        &b.google,
        "google-choice-1",
        email,
        Some("original-subject"),
    )
    .await;
    assert_eq!(login.status(), StatusCode::FOUND);
    let cookie_pair = login.headers()[header::SET_COOKIE]
        .to_str()
        .unwrap()
        .split(';')
        .next()
        .unwrap();

    let code = google_link_code(
        b.sign_in_as(email, Some("replacement-subject"), &named)
            .await,
    )
    .await;
    b.srv
        .admin()
        .post("admin/persons/lena/google-link", json!({"code": &code}))
        .await
        .expect_error(409, "conflict");
    b.srv
        .admin()
        .post(
            "admin/persons/lena/google-link",
            json!({"code": &code, "replace": true}),
        )
        .await
        .expect(204);

    assert_eq!(
        b.try_exchange(&pending_code).await.status(),
        StatusCode::BAD_REQUEST
    );
    assert_eq!(
        b.pick(&pending_choice, "lena-mcp").await.status(),
        StatusCode::BAD_REQUEST
    );
    assert_eq!(
        b.try_refresh(&tokens).await.status(),
        StatusCode::BAD_REQUEST
    );
    b.srv
        .agent(tokens["access_token"].as_str().unwrap())
        .get("me")
        .await
        .expect(401);
    b.srv.agent(&static_key).get("me").await.expect(200);
    let old_portal = b
        .http
        .get(format!("{}/portal", b.srv.url))
        .header(header::COOKIE, cookie_pair)
        .send()
        .await
        .unwrap()
        .text()
        .await
        .unwrap();
    assert!(old_portal.contains("Sign in with Google Workspace"));

    // The verified subject keeps its account when Google reports a different email.
    b.srv.create_person("other-person").await;
    sqlx::query(
        "update persons set email = 'renamed@sourceful.energy' where handle = 'other-person'",
    )
    .execute(&b.srv.pool)
    .await
    .unwrap();
    let back = b
        .sign_in_as(
            "renamed@sourceful.energy",
            Some("replacement-subject"),
            &named,
        )
        .await;
    let new_tokens = b.exchange(&back).await;
    assert_eq!(b.agent_of(&new_tokens).await, "lena-mcp");
}

#[tokio::test]
async fn a_new_person_may_name_their_mcp_agent_before_it_exists() {
    let mut b = Broker::start().await;
    b.redirect = LOOPBACK_REDIRECT.to_owned();
    let back = b
        .sign_in(
            "frida@sourceful.energy",
            &[("requested_agent", "frida-mcp")],
        )
        .await;
    assert_eq!(back.status(), StatusCode::FOUND);
    let tokens = b.exchange(&back).await;
    assert_eq!(b.agent_of(&tokens).await, "frida-mcp");
    let logged = b.choices_logged().await;
    assert_eq!(logged.len(), 1, "{logged:?}");
    assert_eq!(logged[0].detail["via"], json!("requested_agent"));
}

#[tokio::test]
async fn a_named_agent_goes_to_any_other_client_only_once_the_person_confirms_it() {
    let mut b = Broker::start().await;
    b.create_linked_person("viktor").await;
    b.srv.create_agent("viktor-admin", "viktor").await;
    let email = "viktor@sourceful.energy";

    // A client anyone could have registered names viktor's only agent: no code yet, but the
    // page, with that agent picked, and the app and where it goes back to.
    let page = b
        .sign_in(email, &[("requested_agent", "Viktor-Admin")])
        .await;
    assert_eq!(page.status(), StatusCode::OK);
    let html = page.text().await.unwrap();
    assert!(html.contains("value=\"viktor-admin\" checked"), "{html}");
    assert!(
        html.contains("It asked for <strong>@viktor-admin</strong>"),
        "{html}"
    );
    assert!(html.contains("<code>claude.ai</code>"), "{html}");
    assert!(html.contains("Claude"), "{html}");
    assert_eq!(b.codes_issued().await, 0);
    assert!(b.choices_logged().await.is_empty());

    // So too when the person has several, and the one named is not `-mcp`.
    b.srv.create_agent("viktor-mcp", "viktor").await;
    let html = b
        .sign_in(email, &[("requested_agent", "viktor-admin")])
        .await
        .text()
        .await
        .unwrap();
    assert!(html.contains("value=\"viktor-admin\" checked"), "{html}");
    assert!(!html.contains("value=\"viktor-mcp\" checked"), "{html}");
    assert!(html.contains("value=\"viktor-mcp\""), "{html}");
    assert_eq!(b.codes_issued().await, 0);

    // Continue: only now is there a code, for that agent, written down as picked on the page.
    let (choice, csrf) = choice_form(&html);
    let picked = b
        .choose(&[
            ("choice", &choice),
            ("csrf_token", &csrf),
            ("agent", "viktor-admin"),
        ])
        .await;
    assert_eq!(picked.status(), StatusCode::SEE_OTHER);
    assert_eq!(b.codes_issued().await, 1);
    let tokens = b.exchange(&picked).await;
    assert_eq!(b.agent_of(&tokens).await, "viktor-admin");
    let logged = b.choices_logged().await;
    assert_eq!(logged.len(), 1, "{logged:?}");
    assert_eq!(logged[0].target, "viktor-admin");
    assert_eq!(
        logged[0].detail,
        json!({ "client_id": b.client_id, "via": "picker" })
    );

    // The CLI's loopback address gets the same agent without a page, as before.
    b.redirect = LOOPBACK_REDIRECT.to_owned();
    let back = b
        .sign_in(email, &[("requested_agent", "viktor-admin")])
        .await;
    assert_eq!(back.status(), StatusCode::FOUND);
    let tokens = b.exchange(&back).await;
    assert_eq!(b.agent_of(&tokens).await, "viktor-admin");

    // The copy-code page is not the CLI's own machine: anyone may register it, and its code
    // can be pasted into another terminal. It shows the page too.
    let issued = b.codes_issued().await;
    b.redirect = cli_callback();
    let page = b
        .sign_in(email, &[("requested_agent", "viktor-admin")])
        .await;
    assert_eq!(page.status(), StatusCode::OK);
    assert_eq!(b.codes_issued().await, issued);
    let vias: Vec<String> = b
        .choices_logged()
        .await
        .iter()
        .map(|e| e.detail["via"].as_str().unwrap().to_owned())
        .collect();
    assert_eq!(vias, ["requested_agent", "picker"]);
}

#[tokio::test]
async fn the_actor_of_a_sign_in_is_named_alike_however_the_agent_was_had() {
    let mut b = Broker::start().await;
    b.create_linked_person("viktor").await;
    sqlx::query("update persons set name = 'Viktor in Myllra' where handle = 'viktor'")
        .execute(&b.srv.pool)
        .await
        .unwrap();
    b.srv.create_agent("viktor-mcp", "viktor").await;
    let email = "viktor@sourceful.energy";

    // Given (nothing to pick), named (the CLI), picked (the page).
    let given = b.sign_in(email, &[]).await;
    b.exchange(&given).await;
    b.redirect = LOOPBACK_REDIRECT.to_owned();
    let named = b.sign_in(email, &[("requested_agent", "viktor-mcp")]).await;
    b.exchange(&named).await;
    b.redirect = CHOICE_REDIRECT.to_owned();
    b.srv.create_agent("viktor-lab", "viktor").await;
    let (choice, csrf) = choice_form(&b.choice_page(email).await);
    let picked = b
        .choose(&[
            ("choice", &choice),
            ("csrf_token", &csrf),
            ("agent", "viktor-lab"),
        ])
        .await;
    b.exchange(&picked).await;

    let logged = b.choices_logged().await;
    assert_eq!(logged.len(), 3, "{logged:?}");
    for entry in &logged {
        assert_eq!(entry.actor_type, "person");
        assert_eq!(entry.actor_id.as_deref(), Some("viktor"));
        assert_eq!(
            entry.actor_name.as_deref(),
            Some("Viktor in Myllra"),
            "{entry:?}"
        );
    }
}

#[tokio::test]
async fn without_a_choice_a_sign_in_gets_the_mcp_agent_as_before() {
    let b = Broker::start().await;

    // A new person is made with `<handle>-mcp`, and no page is shown; nor the next time.
    for _ in 0..2 {
        let back = b.sign_in("erik@sourceful.energy", &[]).await;
        assert_eq!(back.status(), StatusCode::FOUND);
        let tokens = b.exchange(&back).await;
        assert_eq!(b.agent_of(&tokens).await, "erik-mcp");
    }

    // One agent of their own and no `-mcp` yet: nothing to pick, so no page; `-mcp` is made and
    // used, as it was before there were picks.
    b.create_linked_person("dana").await;
    b.srv.create_agent("dana-claude", "dana").await;
    let back = b.sign_in("dana@sourceful.energy", &[]).await;
    assert_eq!(back.status(), StatusCode::FOUND);
    let tokens = b.exchange(&back).await;
    assert_eq!(b.agent_of(&tokens).await, "dana-mcp");

    // Now dana has two, so the next sign-in asks.
    let html = b.choice_page("dana@sourceful.energy").await;
    assert!(html.contains("value=\"dana-claude\""), "{html}");
    assert!(html.contains("value=\"dana-mcp\" checked"), "{html}");

    let logged = b.choices_logged().await;
    let defaults: Vec<&str> = logged
        .iter()
        .filter(|e| e.detail["via"] == json!("default"))
        .map(|e| e.target.as_str())
        .collect();
    assert_eq!(defaults, ["dana-mcp", "erik-mcp", "erik-mcp"]);
}

#[tokio::test]
async fn a_person_with_several_agents_picks_one_and_the_pick_is_checked() {
    let b = Broker::start().await;
    b.create_linked_person("viktor").await;
    b.srv.create_agent("viktor-claude-ai", "viktor").await;
    b.srv.create_agent("viktor-mcp", "viktor").await;
    b.srv.person_with_agent("carol", "carol-bot").await;
    let email = "viktor@sourceful.energy";

    // The page lists the person's own agents with `-mcp` picked to begin with, and its form may
    // go on to the client and nowhere else.
    let page = b.sign_in(email, &[]).await;
    assert_eq!(page.status(), StatusCode::OK);
    let csp = page
        .headers()
        .get("content-security-policy")
        .unwrap()
        .to_str()
        .unwrap()
        .to_owned();
    assert!(
        csp.ends_with("form-action 'self' https://claude.ai; frame-ancestors 'none'"),
        "{csp}"
    );
    let html = page.text().await.unwrap();
    assert!(html.contains("value=\"viktor-mcp\" checked"), "{html}");
    assert!(html.contains("value=\"viktor-claude-ai\""), "{html}");
    assert!(!html.contains("carol-bot"), "{html}");
    assert!(html.contains("Claude"), "{html}");
    assert_eq!(b.codes_issued().await, 0);
    let (choice, csrf) = choice_form(&html);

    // A wrong CSRF token is refused, and spends the page.
    let wrong = b
        .choose(&[
            ("choice", &choice),
            ("csrf_token", "wrong"),
            ("agent", "viktor-claude-ai"),
        ])
        .await;
    let (status, error, _) = oauth_error(wrong).await;
    assert_eq!(
        (status, error.as_str()),
        (StatusCode::FORBIDDEN, "access_denied")
    );
    let replay = b
        .choose(&[
            ("choice", &choice),
            ("csrf_token", &csrf),
            ("agent", "viktor-claude-ai"),
        ])
        .await;
    let (status, error, _) = oauth_error(replay).await;
    assert_eq!(
        (status, error.as_str()),
        (StatusCode::BAD_REQUEST, "invalid_request")
    );

    // Another person's agent, or one no one has: refused in the same words, never swapped.
    let mut refusals = Vec::new();
    for handle in ["carol-bot", "nobody-here"] {
        let (choice, csrf) = choice_form(&b.choice_page(email).await);
        let resp = b
            .choose(&[
                ("choice", &choice),
                ("csrf_token", &csrf),
                ("agent", handle),
            ])
            .await;
        let (status, error, description) = oauth_error(resp).await;
        assert_eq!(
            (status, error.as_str()),
            (StatusCode::FORBIDDEN, "access_denied")
        );
        refusals.push(description.replace(handle, "<handle>"));
    }
    assert_eq!(refusals[0], refusals[1]);
    assert_eq!(b.codes_issued().await, 0);

    // A page that ran out is refused.
    let (choice, csrf) = choice_form(&b.choice_page(email).await);
    sqlx::query("update oauth_agent_choices set expires_at = now() - interval '1 second'")
        .execute(&b.srv.pool)
        .await
        .unwrap();
    let late = b
        .choose(&[
            ("choice", &choice),
            ("csrf_token", &csrf),
            ("agent", "viktor-claude-ai"),
        ])
        .await;
    let (status, _, description) = oauth_error(late).await;
    assert_eq!(status, StatusCode::BAD_REQUEST);
    assert!(description.contains("expired"), "{description}");

    // A page left to run out is cleared by the next one.
    b.choice_page(email).await;
    sqlx::query("update oauth_agent_choices set expires_at = now() - interval '1 second'")
        .execute(&b.srv.pool)
        .await
        .unwrap();
    let (choice, csrf) = choice_form(&b.choice_page(email).await);
    let left: i64 = sqlx::query_scalar("select count(*) from oauth_agent_choices")
        .fetch_one(&b.srv.pool)
        .await
        .unwrap();
    assert_eq!(left, 1);

    // The pick: a code for that agent goes back to the client, and the agent stays through
    // refresh.
    let picked = b
        .choose(&[
            ("choice", &choice),
            ("csrf_token", &csrf),
            ("agent", "viktor-claude-ai"),
        ])
        .await;
    assert_eq!(picked.status(), StatusCode::SEE_OTHER);
    let tokens = b.exchange(&picked).await;
    assert_eq!(b.agent_of(&tokens).await, "viktor-claude-ai");
    let renewed = b.refresh(&tokens).await;
    assert_eq!(b.agent_of(&renewed).await, "viktor-claude-ai");
    let used = b
        .choose(&[
            ("choice", &choice),
            ("csrf_token", &csrf),
            ("agent", "viktor-mcp"),
        ])
        .await;
    assert_eq!(used.status(), StatusCode::BAD_REQUEST);

    let logged = b.choices_logged().await;
    assert_eq!(logged.len(), 1, "{logged:?}");
    assert_eq!(logged[0].target, "viktor-claude-ai");
    assert_eq!(logged[0].actor_type, "person");
    assert_eq!(logged[0].actor_id.as_deref(), Some("viktor"));
    assert_eq!(
        logged[0].detail,
        json!({ "client_id": b.client_id, "via": "picker" })
    );
    let raw = serde_json::to_string(&logged).unwrap();
    assert!(!raw.contains(&csrf) && !raw.contains(&choice), "{raw}");
}

/// Makes `handle` run out a minute ago.
async fn run_out(srv: &TestServer, handle: &str) {
    sqlx::query("update agents set expires_at = now() - interval '1 minute' where handle = $1")
        .bind(handle)
        .execute(&srv.pool)
        .await
        .unwrap();
}

#[tokio::test]
async fn an_agent_that_ran_out_gets_no_more_tokens() {
    let mut b = Broker::start().await;
    b.redirect = LOOPBACK_REDIRECT.to_owned();
    b.create_linked_person("viktor").await;
    b.srv.create_agent("viktor-claude-ai", "viktor").await;
    let email = "viktor@sourceful.energy";
    let named = [("requested_agent", "viktor-claude-ai")];

    // A code not yet traded, and tokens already had, both for the agent.
    let pending = b.sign_in(email, &named).await;
    assert_eq!(pending.status(), StatusCode::FOUND);
    let tokens = b.exchange(&b.sign_in(email, &named).await).await;
    assert_eq!(b.agent_of(&tokens).await, "viktor-claude-ai");

    run_out(&b.srv, "viktor-claude-ai").await;
    for resp in [b.try_exchange(&pending).await, b.try_refresh(&tokens).await] {
        let (status, error, description) = oauth_error(resp).await;
        assert_eq!(
            (status, error.as_str()),
            (StatusCode::FORBIDDEN, "access_denied"),
            "{description}"
        );
        assert!(description.contains("run out"), "{description}");
    }
}

#[tokio::test]
async fn an_agent_that_ran_out_is_neither_offered_nor_counted() {
    let b = Broker::start().await;
    b.create_linked_person("dana").await;
    b.srv.create_agent("dana-mcp", "dana").await;
    b.srv.create_agent("dana-old", "dana").await;
    run_out(&b.srv, "dana-old").await;
    let email = "dana@sourceful.energy";

    // One live agent left: nothing to pick, so no page.
    let back = b.sign_in(email, &[]).await;
    assert_eq!(back.status(), StatusCode::FOUND);
    let tokens = b.exchange(&back).await;
    assert_eq!(b.agent_of(&tokens).await, "dana-mcp");

    // With a second live one there is a page, and the one that ran out is not on it, nor can it
    // be picked by hand.
    b.srv.create_agent("dana-lab", "dana").await;
    let html = b.choice_page(email).await;
    assert!(html.contains("value=\"dana-mcp\" checked"), "{html}");
    assert!(html.contains("value=\"dana-lab\""), "{html}");
    assert!(!html.contains("dana-old"), "{html}");
    let (choice, csrf) = choice_form(&html);
    let resp = b
        .choose(&[
            ("choice", &choice),
            ("csrf_token", &csrf),
            ("agent", "dana-old"),
        ])
        .await;
    let (status, error, _) = oauth_error(resp).await;
    assert_eq!(
        (status, error.as_str()),
        (StatusCode::FORBIDDEN, "access_denied")
    );
    assert_eq!(b.codes_issued().await, 1);
}

#[tokio::test]
async fn a_mcp_agent_that_ran_out_gives_way_to_the_oldest_live_agent() {
    // `<handle>-mcp` that ran out keeps its handle, so it is not made again; a sign-in that names
    // no agent and has nothing to pick gets the oldest live agent instead, as it does when `-mcp`
    // was removed.
    let b = Broker::start().await;
    b.create_linked_person("erik").await;
    b.srv.create_agent("erik-mcp", "erik").await;
    b.srv.create_agent("erik-lab", "erik").await;
    run_out(&b.srv, "erik-mcp").await;
    let back = b.sign_in("erik@sourceful.energy", &[]).await;
    assert_eq!(back.status(), StatusCode::FOUND);
    let tokens = b.exchange(&back).await;
    assert_eq!(b.agent_of(&tokens).await, "erik-lab");
    let logged = b.choices_logged().await;
    assert_eq!(logged[0].target, "erik-lab");
    assert_eq!(logged[0].detail["via"], json!("default"));
}

#[tokio::test]
async fn what_changed_while_the_page_was_open_is_checked_again() {
    let b = Broker::start().await;
    b.create_linked_person("viktor").await;
    for handle in ["viktor-mcp", "viktor-lab", "viktor-temp", "viktor-codex"] {
        b.srv.create_agent(handle, "viktor").await;
    }
    let email = "viktor@sourceful.energy";

    // The agent was removed, or ran out, after the page was shown: refused, nothing swapped in.
    let form = choice_form(&b.choice_page(email).await);
    b.srv
        .admin()
        .delete("admin/agents/viktor-lab")
        .await
        .expect(204);
    let (status, error, description) = oauth_error(b.pick(&form, "viktor-lab").await).await;
    assert_eq!(
        (status, error.as_str()),
        (StatusCode::FORBIDDEN, "access_denied")
    );
    assert!(description.contains("viktor-lab"), "{description}");

    let form = choice_form(&b.choice_page(email).await);
    run_out(&b.srv, "viktor-temp").await;
    let (status, _, description) = oauth_error(b.pick(&form, "viktor-temp").await).await;
    assert_eq!(status, StatusCode::FORBIDDEN);
    assert!(description.contains("viktor-temp"), "{description}");

    // The person was removed after the page was shown.
    let form = choice_form(&b.choice_page(email).await);
    sqlx::query("update persons set removed_at = now() where handle = 'viktor'")
        .execute(&b.srv.pool)
        .await
        .unwrap();
    let (status, _, description) = oauth_error(b.pick(&form, "viktor-codex").await).await;
    assert_eq!(status, StatusCode::FORBIDDEN);
    assert!(description.contains("removed"), "{description}");

    // A person moved to a partner organisation is told so, not that they were removed.
    b.create_linked_person("petra").await;
    b.srv.create_agent("petra-mcp", "petra").await;
    b.srv.create_agent("petra-lab", "petra").await;
    let form = choice_form(&b.choice_page("petra@sourceful.energy").await);
    let org: i64 = sqlx::query_scalar(
        "insert into partner_orgs (slug, name) values ('acme', 'Acme') returning id",
    )
    .fetch_one(&b.srv.pool)
    .await
    .unwrap();
    sqlx::query("update persons set partner_org_id = $1 where handle = 'petra'")
        .bind(org)
        .execute(&b.srv.pool)
        .await
        .unwrap();
    let (status, error, description) = oauth_error(b.pick(&form, "petra-lab").await).await;
    assert_eq!(
        (status, error.as_str()),
        (StatusCode::FORBIDDEN, "access_denied")
    );
    assert!(!description.contains("removed"), "{description}");
    assert!(description.contains("host-organisation"), "{description}");

    assert_eq!(b.codes_issued().await, 0);
    assert!(b.choices_logged().await.is_empty());
}
