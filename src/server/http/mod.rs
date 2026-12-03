//! The REST surface: routes, the error answers for unknown routes and methods, the request log,
//! the body limit and the request timeout. `/mcp` is routed here too, under the same layers; the
//! MCP layer itself is in `server::mcp`.

mod extract;
mod handlers;

use std::time::{Duration, Instant};

use axum::Router;
use axum::extract::{DefaultBodyLimit, MatchedPath, Request};
use axum::middleware::{self, Next};
use axum::response::{IntoResponse, Response};
use axum::routing::{any, delete, get, post, put};

use crate::api::API_PREFIX;

use super::error::ApiError;
use super::state::AppState;
use handlers as h;

/// The largest body the server reads.
pub const MAX_BODY_BYTES: usize = 64 * 1024;
/// A request ends after this long at most.
pub const REQUEST_TIMEOUT: Duration = Duration::from_secs(35);

pub fn router(state: AppState) -> Router {
    let api = |path: &str| format!("{API_PREFIX}{path}");
    Router::new()
        .route("/healthz", get(h::healthz))
        .route(&api("/me"), get(h::me))
        .route(
            &api("/me/follow-all"),
            put(h::follow_all).delete(h::unfollow_all),
        )
        .route(
            &api("/me/skills/{name}"),
            put(h::set_skill).delete(h::remove_skill),
        )
        .route(&api("/who"), get(h::who))
        .route(
            &api("/channels"),
            get(h::list_channels).post(h::create_channel),
        )
        .route(
            &api("/channels/{channel}/follow"),
            put(h::follow).delete(h::unfollow),
        )
        .route(
            &api("/channels/{channel}/messages"),
            get(h::read_messages).post(h::post_message),
        )
        .route(
            &api("/channels/{channel}/hooks"),
            get(h::list_hooks).post(h::create_hook),
        )
        .route(&api("/messages/{id}"), get(h::get_message))
        .route(&api("/messages/{id}/claim"), post(h::claim))
        .route(&api("/messages/{id}/done"), post(h::done))
        .route(&api("/messages/{id}/release"), post(h::release))
        .route(&api("/wait"), get(h::wait))
        .route(&api("/ack"), post(h::ack))
        .route(&api("/stream"), get(h::stream))
        .route(&api("/open"), get(h::open))
        .route(&api("/hooks/{id}"), delete(h::revoke_hook))
        .route(
            &api("/webhooks"),
            get(h::list_webhooks).post(h::create_webhook),
        )
        .route(&api("/webhooks/{id}"), delete(h::remove_webhook))
        .route("/in/{token}", post(h::incoming))
        .route("/mcp", any(super::mcp::endpoint))
        .route(
            &api("/admin/persons"),
            get(h::admin_persons).post(h::admin_create_person),
        )
        .route(&api("/admin/agents"), post(h::admin_create_agent))
        .route(
            &api("/admin/agents/{handle}"),
            delete(h::admin_remove_agent),
        )
        .route(
            &api("/admin/agents/{handle}/keys"),
            get(h::admin_list_keys).post(h::admin_create_key),
        )
        .route(&api("/admin/keys/{id}"), delete(h::admin_revoke_key))
        .route(&api("/admin/messages/{id}/redact"), post(h::admin_redact))
        .fallback(no_route)
        .method_not_allowed_fallback(wrong_method)
        .layer(DefaultBodyLimit::max(MAX_BODY_BYTES))
        .layer(middleware::from_fn(time_limit))
        .layer(middleware::from_fn(log_request))
        .with_state(state)
}

async fn no_route() -> ApiError {
    ApiError::not_found("No route has this path; check the address against SPEC.md.")
}

async fn wrong_method() -> Response {
    let mut err = ApiError::invalid("This route does not take this method; check the method.");
    err.status = axum::http::StatusCode::METHOD_NOT_ALLOWED;
    err.into_response()
}

async fn time_limit(req: Request, next: Next) -> Response {
    match tokio::time::timeout(REQUEST_TIMEOUT, next.run(req)).await {
        Ok(response) => response,
        Err(_) => ApiError::unavailable("The request took longer than 35 seconds; try again.")
            .into_response(),
    }
}

/// One line per request: method, the route's pattern, status and time. Never the path itself,
/// which can hold a hook's token, and never a header or a body.
async fn log_request(req: Request, next: Next) -> Response {
    let method = req.method().clone();
    let route = req
        .extensions()
        .get::<MatchedPath>()
        .map_or_else(|| "-".to_owned(), |p| p.as_str().to_owned());
    let started = Instant::now();
    let response = next.run(req).await;
    let ms = u64::try_from(started.elapsed().as_millis()).unwrap_or(u64::MAX);
    tracing::info!(
        method = %method,
        route = %route,
        status = response.status().as_u16(),
        ms,
        "request"
    );
    response
}
