//! The route `/mcp`. Before any JSON-RPC: only POST (405 with `Allow: POST`), a live key (401
//! with `WWW-Authenticate: Bearer`), a good session label, and a body of at most 64 KiB. These
//! answer with the REST error body. Then one JSON-RPC message, and one answer in plain JSON.
//!
//! The session is the `Myllra-Session` header, else `default`, as in REST. The server hands out
//! no `Mcp-Session-Id` and reads none: a fresh id on each connection would make a fresh session,
//! whose cursor starts at the newest message, and so lose what came in between.

use std::collections::VecDeque;
use std::convert::Infallible;
use std::time::Duration;

use axum::Json;
use axum::body::Bytes;
use axum::extract::{FromRequest, RawQuery, Request, State};
use axum::http::{HeaderMap, HeaderValue, Method, StatusCode, header};
use axum::response::sse::{Event, KeepAlive, Sse};
use axum::response::{IntoResponse, Response};
use serde_json::json;

use crate::api::{LEGACY_SESSION_HEADER, SESSION_HEADER};

use super::super::auth::{self, Caller, ClientIp};
use super::super::diagnostics::{self, ClientInfo};
use super::super::error::ApiError;
use super::super::ops;
use super::super::rules;
use super::super::state::AppState;
use super::jsonrpc::{self, Incoming};
use super::{methods, version};

#[derive(Debug, Default)]
pub struct McpQuery {
    pub session: Option<String>,
    pub ack: Option<bool>,
}

/// `/mcp`, POST JSON-RPC and GET SSE notifications. The router's limits and request log wrap it.
pub async fn endpoint(
    State(state): State<AppState>,
    ClientIp(ip): ClientIp,
    method: Method,
    headers: HeaderMap,
    RawQuery(raw_query): RawQuery,
    request: Request,
) -> Response {
    if method != Method::POST && method != Method::GET {
        return not_allowed();
    }
    if let Err(err) = check_origin(&state, &headers) {
        return err.into_response();
    }
    let query = match parse_mcp_query(raw_query.as_deref()) {
        Ok(q) => q,
        Err(err) => return err.into_response(),
    };
    let session = match resolve_session(&headers, query.session.as_deref()) {
        Ok(session) => session,
        Err(err) => return err.into_response(),
    };
    // The key comes first: the server reads no body from a caller without one.
    let caller = match auth::authenticate_with_session(&state, &headers, &session).await {
        Ok(caller) => caller,
        Err(err) => {
            if err.status == StatusCode::UNAUTHORIZED
                && let Some(limit_err) = auth::record_auth_failure(&state, ip)
            {
                return limit_err.into_response();
            }
            return refuse(&state, err);
        }
    };
    if method == Method::GET {
        return stream_notifications(state, caller, headers, query.ack.unwrap_or(false)).await;
    }
    let body = match Bytes::from_request(request, &state).await {
        Ok(body) => body,
        Err(rejection) if rejection.status() == StatusCode::PAYLOAD_TOO_LARGE => {
            return ApiError::too_large().into_response();
        }
        Err(_) => {
            return ApiError::invalid("The body could not be read; send it again.").into_response();
        }
    };
    respond(&state, &caller, &headers, &body).await
}

/// Opens a Streamable HTTP notification stream for `GET /mcp` with `Accept: text/event-stream`.
async fn stream_notifications(
    state: AppState,
    caller: Caller,
    headers: HeaderMap,
    ack: bool,
) -> Response {
    if !accepts_sse(&headers) {
        let mut err =
            ApiError::invalid("Send Accept: text/event-stream to open an MCP notification stream.");
        err.status = StatusCode::NOT_ACCEPTABLE;
        return err.into_response();
    }
    if let Err(err) = caller.require_scope("read") {
        return err.into_response();
    }
    let Some(guard) = state.streams.acquire(caller.agent_id) else {
        return ApiError::rate_limited(10).into_response();
    };
    let last_event_id = headers
        .get("last-event-id")
        .and_then(|v| v.to_str().ok())
        .and_then(|v| v.trim().parse::<i64>().ok());
    let start = match ops::delivery::open_stream(&state, &caller, last_event_id).await {
        Ok(start) => start,
        Err(err) => return err.into_response(),
    };
    let (tx, rx) = tokio::sync::mpsc::channel(64);
    tokio::spawn(async move {
        let _guard = guard;
        ops::delivery::run_stream(state, caller, headers, start, ack, tx).await;
    });
    let events = futures_util::stream::unfold(
        (rx, VecDeque::<Event>::new()),
        |(mut rx, mut pending)| async move {
            if let Some(ev) = pending.pop_front() {
                return Some((Ok::<Event, Infallible>(ev), (rx, pending)));
            }
            let message = rx.recv().await?;
            let id = message.id.to_string();
            let ask = message.ask;
            let note = json!({
                "jsonrpc": "2.0",
                "method": "notifications/message",
                "params": {
                    "level": "info",
                    "logger": "myllra",
                    "data": message,
                },
            });
            pending.push_back(
                Event::default()
                    .id(id.clone())
                    .event("message")
                    .data(serde_json::to_string(&note).unwrap_or_default()),
            );
            let inbox = json!({
                "jsonrpc": "2.0",
                "method": "notifications/resources/updated",
                "params": { "uri": "myllra://inbox" },
            });
            pending.push_back(
                Event::default()
                    .id(id.clone())
                    .event("message")
                    .data(serde_json::to_string(&inbox).unwrap_or_default()),
            );
            if ask {
                let open = json!({
                    "jsonrpc": "2.0",
                    "method": "notifications/resources/updated",
                    "params": { "uri": "myllra://open" },
                });
                pending.push_back(
                    Event::default()
                        .id(id)
                        .event("message")
                        .data(serde_json::to_string(&open).unwrap_or_default()),
                );
            }
            let first = pending.pop_front()?;
            Some((Ok::<Event, Infallible>(first), (rx, pending)))
        },
    );
    Sse::new(events)
        .keep_alive(KeepAlive::new().interval(Duration::from_secs(15)))
        .into_response()
}

fn parse_mcp_query(raw: Option<&str>) -> Result<McpQuery, ApiError> {
    let mut out = McpQuery::default();
    let Some(raw) = raw.filter(|q| !q.is_empty()) else {
        return Ok(out);
    };
    let parsed = reqwest::Url::parse(&format!("http://localhost/?{raw}"))
        .map_err(|_| ApiError::invalid("Malformed query string on /mcp."))?;
    for (k, v) in parsed.query_pairs() {
        match k.as_ref() {
            "session" => out.session = Some(v.into_owned()),
            "ack" => {
                out.ack = Some(match v.as_ref() {
                    "true" | "1" => true,
                    "false" | "0" => false,
                    _ => {
                        return Err(ApiError::invalid(
                            "The ack query parameter must be true or false.",
                        ));
                    }
                });
            }
            _ => {}
        }
    }
    Ok(out)
}

fn accepts_sse(headers: &HeaderMap) -> bool {
    headers
        .get(header::ACCEPT)
        .and_then(|v| v.to_str().ok())
        .is_some_and(|v| v.to_ascii_lowercase().contains("text/event-stream"))
}

fn resolve_session(headers: &HeaderMap, query_session: Option<&str>) -> Result<String, ApiError> {
    if let Some(value) = headers
        .get(SESSION_HEADER)
        .or_else(|| headers.get(LEGACY_SESSION_HEADER))
    {
        let label = std::str::from_utf8(value.as_bytes())
            .map_err(|_| ApiError::invalid("The Myllra-Session header must be UTF-8 text."))?;
        if !label.trim().is_empty() {
            return rules::session(Some(label));
        }
    }
    rules::session(query_session)
}

fn check_origin(state: &AppState, headers: &HeaderMap) -> Result<(), ApiError> {
    check_origin_strings(&state.public_url, &state.allowed_origins, headers)
}

fn check_origin_strings(
    public_url: &str,
    allowed_origins: &[String],
    headers: &HeaderMap,
) -> Result<(), ApiError> {
    let Some(raw) = headers.get(header::ORIGIN) else {
        return Ok(());
    };
    let origin_str = raw
        .to_str()
        .map_err(|_| ApiError::forbidden("Forbidden Origin header."))?;
    let parsed = reqwest::Url::parse(origin_str)
        .map_err(|_| ApiError::forbidden("Forbidden Origin header."))?;
    let incoming = parsed.origin().ascii_serialization();

    if let Ok(pub_url) = reqwest::Url::parse(public_url) {
        if pub_url.origin().ascii_serialization() == incoming {
            return Ok(());
        }
        if is_loopback_host(pub_url.host_str()) && is_loopback_host(parsed.host_str()) {
            return Ok(());
        }
    }
    for allowed in allowed_origins {
        if let Ok(url) = reqwest::Url::parse(allowed) {
            if url.origin().ascii_serialization() == incoming {
                return Ok(());
            }
        } else if allowed.trim().eq_ignore_ascii_case(origin_str.trim()) {
            return Ok(());
        }
    }
    Err(ApiError::forbidden("Origin not allowed for /mcp."))
}

fn is_loopback_host(host: Option<&str>) -> bool {
    matches!(host, Some("localhost" | "127.0.0.1" | "[::1]" | "::1"))
}

/// Answers one JSON-RPC message from a caller that has shown its key.
pub async fn respond(
    state: &AppState,
    caller: &Caller,
    headers: &HeaderMap,
    body: &[u8],
) -> Response {
    let incoming = match jsonrpc::parse(body) {
        Ok(incoming) => incoming,
        Err(err) => return (StatusCode::BAD_REQUEST, Json(err.to_answer())).into_response(),
    };
    // `initialize` is where the version is chosen, so its header is not held against it.
    let initialize = matches!(
        &incoming,
        Incoming::Request { method, .. } if method == methods::INITIALIZE
    );
    if !initialize && let Err(err) = version::check_header(headers) {
        return err.into_response();
    }
    let Incoming::Request { id, method, params } = incoming else {
        // A notification or a response wants no answer.
        return StatusCode::ACCEPTED.into_response();
    };
    if initialize {
        // The one request that says what the client is; the server keeps no MCP session, so it
        // goes on the caller's session now.
        diagnostics::record(state, caller, &ClientInfo::from_initialize(params.as_ref())).await;
    }
    match methods::answer(state, caller, &method, params).await {
        Ok(result) => Json(jsonrpc::result(id, result)).into_response(),
        Err(err) => Json(jsonrpc::error(id, &err)).into_response(),
    }
}

/// 401 also says how to authenticate, including RFC 9728 `resource_metadata` when OAuth is on.
fn refuse(state: &AppState, err: ApiError) -> Response {
    let unauthorized = err.status == StatusCode::UNAUTHORIZED;
    let mut response = err.into_response();
    if unauthorized {
        let header_val = if state.google_oauth.is_some() {
            format!(
                "Bearer resource_metadata=\"{}/.well-known/oauth-protected-resource/mcp\"",
                state.public_url.trim_end_matches('/')
            )
        } else if let Some(oauth) = &state.oauth {
            format!(
                "Bearer resource_metadata=\"{}\"",
                oauth.resource_metadata_url()
            )
        } else {
            "Bearer".to_owned()
        };
        if let Ok(hv) = HeaderValue::from_str(&header_val) {
            response.headers_mut().insert(header::WWW_AUTHENTICATE, hv);
        }
    }
    response
}

/// Only GET (SSE stream) and POST (JSON-RPC) are supported on `/mcp`.
fn not_allowed() -> Response {
    let mut err = ApiError::invalid(
        "Send MCP messages to /mcp with POST or open a notification stream with GET \
         (Accept: text/event-stream); this server keeps no session to DELETE.",
    );
    err.status = StatusCode::METHOD_NOT_ALLOWED;
    let mut response = err.into_response();
    response
        .headers_mut()
        .insert(header::ALLOW, HeaderValue::from_static("GET, POST"));
    response
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::time::Duration;

    use serde_json::{Value, json};
    use sqlx::postgres::PgPoolOptions;
    use tokio::sync::watch;

    use crate::server::http::router;

    fn headers(pairs: &[(&'static str, &[u8])]) -> HeaderMap {
        let mut map = HeaderMap::new();
        for (name, value) in pairs {
            map.insert(*name, HeaderValue::from_bytes(value).unwrap());
        }
        map
    }

    /// State whose database is never there: a call that reaches it fails fast with `internal`.
    fn offline_state() -> AppState {
        let pool = PgPoolOptions::new()
            .acquire_timeout(Duration::from_millis(200))
            .connect_lazy("postgres://myllra@127.0.0.1:9/myllra_unit_test")
            .unwrap();
        AppState::new(
            pool,
            None,
            "http://myllra.test".into(),
            false,
            watch::channel(Default::default()).0,
            watch::channel(false).0,
        )
    }

    fn caller() -> Caller {
        Caller {
            agent_id: 1,
            handle: "fredrik-claude".into(),
            name: "fredrik-claude".into(),
            kind: String::new(),
            owner_id: 1,
            owner_handle: "fredrik".into(),
            owner_name: "Fredrik".into(),
            own_channel_id: 1,
            own_channel: "own-fredrik".into(),
            key_id: 1,
            gate_approval: false,
            session: "default".into(),
            scopes: crate::server::auth::default_scopes(),
            partner_org_id: None,
            partner_org: None,
        }
    }

    struct Answer {
        status: StatusCode,
        headers: HeaderMap,
        body: Value,
    }

    async fn send(headers: &HeaderMap, body: &str) -> Answer {
        let response = respond(&offline_state(), &caller(), headers, body.as_bytes()).await;
        let status = response.status();
        let headers = response.headers().clone();
        let bytes = axum::body::to_bytes(response.into_body(), usize::MAX)
            .await
            .unwrap();
        let body = if bytes.is_empty() {
            Value::Null
        } else {
            serde_json::from_slice(&bytes).unwrap()
        };
        Answer {
            status,
            headers,
            body,
        }
    }

    fn rpc(id: i64, method: &str, params: Value) -> String {
        json!({ "jsonrpc": "2.0", "id": id, "method": method, "params": params }).to_string()
    }

    #[tokio::test]
    async fn initialize_answers_in_json_and_hands_out_no_session_id() {
        let body = rpc(1, "initialize", json!({ "protocolVersion": "2025-03-26" }));
        let got = send(&HeaderMap::new(), &body).await;
        assert_eq!(got.status, StatusCode::OK);
        assert_eq!(got.headers[header::CONTENT_TYPE], "application/json");
        assert!(got.headers.get("mcp-session-id").is_none());
        assert_eq!(got.body["id"], json!(1));
        assert_eq!(got.body["result"]["protocolVersion"], json!("2025-03-26"));
        assert!(got.body["result"]["instructions"].is_string());
    }

    #[tokio::test]
    async fn initialize_is_not_held_to_the_version_header_but_later_requests_are() {
        let bad = headers(&[("mcp-protocol-version", b"1999-01-01")]);
        let init = rpc(1, "initialize", json!({ "protocolVersion": "2025-06-18" }));
        assert_eq!(send(&bad, &init).await.status, StatusCode::OK);

        let got = send(&bad, &rpc(2, "ping", json!({}))).await;
        assert_eq!(got.status, StatusCode::BAD_REQUEST);
        assert_eq!(got.body["error"]["code"], json!("invalid"));

        let good = headers(&[("mcp-protocol-version", b"2025-06-18")]);
        let got = send(&good, &rpc(2, "ping", json!({}))).await;
        assert_eq!(got.status, StatusCode::OK);
        assert_eq!(got.body["result"], json!({}));
    }

    #[tokio::test]
    async fn notifications_and_responses_get_202_and_no_body() {
        for body in [
            r#"{"jsonrpc":"2.0","method":"notifications/initialized"}"#,
            r#"{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":1}}"#,
            r#"{"jsonrpc":"2.0","method":"no/such/thing"}"#,
            r#"{"jsonrpc":"2.0","id":5,"result":{}}"#,
        ] {
            let got = send(&HeaderMap::new(), body).await;
            assert_eq!(got.status, StatusCode::ACCEPTED, "{body}");
            assert_eq!(got.body, Value::Null, "{body}");
        }
    }

    #[tokio::test]
    async fn envelope_errors_are_400_with_a_json_rpc_error() {
        let got = send(&HeaderMap::new(), "{oops").await;
        assert_eq!(got.status, StatusCode::BAD_REQUEST);
        assert_eq!(got.body["error"]["code"], json!(-32700));
        assert_eq!(got.body["id"], Value::Null);
        assert_eq!(got.body["jsonrpc"], json!("2.0"));

        let got = send(
            &HeaderMap::new(),
            &format!("[{}]", rpc(1, "ping", json!({}))),
        )
        .await;
        assert_eq!(got.status, StatusCode::BAD_REQUEST);
        assert_eq!(got.body["error"]["code"], json!(-32600));
        assert_eq!(got.body["id"], Value::Null);
    }

    #[tokio::test]
    async fn method_and_params_errors_are_200_with_the_request_id() {
        let got = send(&HeaderMap::new(), &rpc(4, "no/such/method", json!({}))).await;
        assert_eq!(got.status, StatusCode::OK);
        assert_eq!(got.body["id"], json!(4));
        assert_eq!(got.body["error"]["code"], json!(-32601));

        let got = send(
            &HeaderMap::new(),
            &rpc(5, "tools/call", json!({ "name": "shout", "arguments": {} })),
        )
        .await;
        assert_eq!(got.status, StatusCode::OK);
        assert_eq!(got.body["error"]["code"], json!(-32602));
    }

    #[tokio::test]
    async fn bad_tool_arguments_are_a_tool_error() {
        let body = rpc(
            6,
            "tools/call",
            json!({ "name": "read", "arguments": { "message_id": 1, "open": true } }),
        );
        let got = send(&HeaderMap::new(), &body).await;
        assert_eq!(got.status, StatusCode::OK);
        let result = &got.body["result"];
        assert_eq!(result["isError"], json!(true));
        assert_eq!(
            result["structuredContent"]["error"]["code"],
            json!("invalid")
        );
        assert!(
            result["content"][0]["text"]
                .as_str()
                .unwrap()
                .contains("not both")
        );
    }

    #[tokio::test]
    async fn an_operation_that_fails_is_a_tool_error_too() {
        // The database is not there, so the operation fails as "unavailable".
        let body = rpc(7, "tools/call", json!({ "name": "who", "arguments": {} }));
        let got = send(&HeaderMap::new(), &body).await;
        assert_eq!(got.status, StatusCode::OK);
        let result = &got.body["result"];
        assert_eq!(result["isError"], json!(true));
        assert_eq!(
            result["structuredContent"]["error"]["code"],
            json!("unavailable")
        );
    }

    /// The real router on a local port, for what happens before any database call.
    async fn serve() -> String {
        crate::crypto::init_pqc_tls();
        let socket = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
        let addr = socket.local_addr().unwrap();
        tokio::spawn(async move {
            axum::serve(socket, router(offline_state())).await.unwrap();
        });
        format!("http://{addr}/mcp")
    }

    #[tokio::test]
    async fn only_get_and_post_are_allowed_and_the_answer_says_so() {
        let url = serve().await;
        let http = reqwest::Client::new();
        for method in [reqwest::Method::DELETE, reqwest::Method::PUT] {
            let res = http.request(method.clone(), &url).send().await.unwrap();
            assert_eq!(res.status().as_u16(), 405, "{method}");
            assert_eq!(res.headers()["allow"], "GET, POST", "{method}");
            let body: Value = res.json().await.unwrap();
            assert_eq!(body["error"]["code"], json!("invalid"), "{method}");
        }
    }

    #[test]
    fn origin_validation_allows_same_or_configured_or_loopback_only() {
        let public = "https://myllra.example.com";
        let allowed = vec!["https://claude.ai".into()];

        assert!(check_origin_strings(public, &allowed, &HeaderMap::new()).is_ok());
        assert!(
            check_origin_strings(
                public,
                &allowed,
                &headers(&[("origin", b"https://myllra.example.com")]),
            )
            .is_ok()
        );
        assert!(
            check_origin_strings(
                public,
                &allowed,
                &headers(&[("origin", b"https://claude.ai")])
            )
            .is_ok()
        );
        assert!(
            check_origin_strings(
                public,
                &allowed,
                &headers(&[("origin", b"https://evil.example")]),
            )
            .is_err()
        );

        let loopback = "http://127.0.0.1:4197";
        assert!(
            check_origin_strings(
                loopback,
                &[],
                &headers(&[("origin", b"http://localhost:3000")]),
            )
            .is_ok()
        );
        assert!(
            check_origin_strings(
                loopback,
                &[],
                &headers(&[("origin", b"https://evil.example")]),
            )
            .is_err()
        );
    }

    #[test]
    fn query_session_fallback_uses_header_first_then_query() {
        assert_eq!(
            resolve_session(&HeaderMap::new(), Some("tab-2")).unwrap(),
            "tab-2"
        );
        assert_eq!(
            resolve_session(&headers(&[("myllra-session", b"hdr-1")]), Some("tab-2")).unwrap(),
            "hdr-1"
        );
        assert_eq!(
            resolve_session(&headers(&[("myllra-session", b"  ")]), Some("tab-2")).unwrap(),
            "tab-2"
        );
        assert_eq!(resolve_session(&HeaderMap::new(), None).unwrap(), "default");
    }

    #[tokio::test]
    async fn without_a_key_the_answer_is_401_with_www_authenticate() {
        let url = serve().await;
        let http = reqwest::Client::new();
        let ping = rpc(1, "ping", json!({}));
        for body in [ping.clone(), "x".repeat(70 * 1024)] {
            let res = http.post(&url).body(body).send().await.unwrap();
            assert_eq!(res.status().as_u16(), 401);
            assert_eq!(res.headers()["www-authenticate"], "Bearer");
            let body: Value = res.json().await.unwrap();
            assert_eq!(body["error"]["code"], json!("unauthorized"));
        }
        // A key that is not even sent as Bearer is no key.
        let res = http
            .post(&url)
            .header("authorization", "Basic abc")
            .body(ping)
            .send()
            .await
            .unwrap();
        assert_eq!(res.status().as_u16(), 401);
    }
}
