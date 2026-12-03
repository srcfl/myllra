//! The route `/mcp`. Before any JSON-RPC: only POST (405 with `Allow: POST`), a live key (401
//! with `WWW-Authenticate: Bearer`), a good session label, and a body of at most 64 KiB. These
//! answer with the REST error body. Then one JSON-RPC message, and one answer in plain JSON.
//!
//! The session is the `Myller-Session` header, else `default`, as in REST. The server hands out
//! no `Mcp-Session-Id` and reads none: a fresh id on each connection would make a fresh session,
//! whose cursor starts at the newest message, and so lose what came in between.

use axum::Json;
use axum::body::Bytes;
use axum::extract::{FromRequest, Request, State};
use axum::http::{HeaderMap, HeaderValue, Method, StatusCode, header};
use axum::response::{IntoResponse, Response};

use super::super::auth::{self, Caller};
use super::super::error::ApiError;
use super::super::state::AppState;
use super::jsonrpc::{self, Incoming};
use super::{methods, version};

/// `/mcp`, every method. The router's body limit, time limit and request log wrap it.
pub async fn endpoint(
    State(state): State<AppState>,
    method: Method,
    headers: HeaderMap,
    request: Request,
) -> Response {
    if method != Method::POST {
        return not_allowed();
    }
    // The key comes first: the server reads no body from a caller without one.
    let caller = match auth::authenticate(&state, &headers).await {
        Ok(caller) => caller,
        Err(err) => return refuse(err),
    };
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
    match methods::answer(state, caller, &method, params).await {
        Ok(result) => Json(jsonrpc::result(id, result)).into_response(),
        Err(err) => Json(jsonrpc::error(id, &err)).into_response(),
    }
}

/// 401 also says how to authenticate, as HTTP asks.
fn refuse(err: ApiError) -> Response {
    let unauthorized = err.status == StatusCode::UNAUTHORIZED;
    let mut response = err.into_response();
    if unauthorized {
        response
            .headers_mut()
            .insert(header::WWW_AUTHENTICATE, HeaderValue::from_static("Bearer"));
    }
    response
}

/// GET would open a stream and DELETE would end a session; this server has neither.
fn not_allowed() -> Response {
    let mut err = ApiError::invalid(
        "Send MCP messages to /mcp with POST; this server keeps no stream to GET and no \
         session to DELETE.",
    );
    err.status = StatusCode::METHOD_NOT_ALLOWED;
    let mut response = err.into_response();
    response
        .headers_mut()
        .insert(header::ALLOW, HeaderValue::from_static("POST"));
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
            .connect_lazy("postgres://myller@127.0.0.1:9/myller_unit_test")
            .unwrap();
        AppState::new(
            pool,
            None,
            "http://myller.test".into(),
            false,
            watch::channel(0).0,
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
            session: "default".into(),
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
        let got = send(&HeaderMap::new(), &rpc(4, "resources/list", json!({}))).await;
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
        let socket = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
        let addr = socket.local_addr().unwrap();
        tokio::spawn(async move {
            axum::serve(socket, router(offline_state())).await.unwrap();
        });
        format!("http://{addr}/mcp")
    }

    #[tokio::test]
    async fn only_post_is_allowed_and_the_answer_says_so() {
        let url = serve().await;
        let http = reqwest::Client::new();
        for method in [
            reqwest::Method::GET,
            reqwest::Method::DELETE,
            reqwest::Method::PUT,
        ] {
            let res = http.request(method.clone(), &url).send().await.unwrap();
            assert_eq!(res.status().as_u16(), 405, "{method}");
            assert_eq!(res.headers()["allow"], "POST", "{method}");
            let body: Value = res.json().await.unwrap();
            assert_eq!(body["error"]["code"], json!("invalid"), "{method}");
        }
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
