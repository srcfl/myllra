//! The REST surface: routes, the error answers for unknown routes and methods, the request log,
//! the body limit and the request timeout. `/mcp` is routed here too, under the same layers; the
//! MCP layer itself is in `server::mcp`.

mod extract;
mod handlers;

use std::sync::atomic::Ordering;
use std::time::{Duration, Instant};

use axum::Router;
use axum::extract::{DefaultBodyLimit, MatchedPath, Request, State};
use axum::http::{HeaderValue, header};
use axum::middleware::{self, Next};
use axum::response::{IntoResponse, Response};
use axum::routing::{any, delete, get, patch, post, put};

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
        .route("/", get(h::landing))
        .route("/favicon.svg", get(h::favicon_svg))
        .route("/favicon.ico", get(h::favicon_ico))
        .route("/healthz", get(h::healthz))
        .route(
            "/.well-known/oauth-protected-resource",
            get(h::oauth_protected_resource),
        )
        .route(
            "/.well-known/oauth-protected-resource/mcp",
            get(h::oauth_protected_resource),
        )
        .route(
            "/.well-known/oauth-authorization-server",
            get(h::oauth_authorization_server),
        )
        .route("/oauth/register", post(h::oauth_register))
        .route("/oauth/authorize", get(h::oauth_authorize))
        .route("/oauth/callback", get(h::oauth_callback))
        .route("/oauth/choose", post(h::oauth_choose))
        .route("/oauth/cli-callback", get(h::oauth_cli_callback))
        .route("/oauth/token", post(h::oauth_token))
        .route("/portal", get(h::portal))
        .route("/portal/login", get(h::portal_login))
        .route("/portal/logout", post(h::portal_logout))
        .route("/portal/agents", post(h::portal_create_agent))
        .route(
            "/portal/agents/{handle}/description",
            post(h::portal_update_description),
        )
        .route(
            "/portal/agents/{handle}/default",
            post(h::portal_set_default_agent),
        )
        .route("/portal/agents/{handle}/keys", post(h::portal_create_key))
        .route(
            "/portal/agents/{handle}/remove",
            post(h::portal_remove_agent),
        )
        .route("/portal/asks/{id}/ack", post(h::portal_ack_ask))
        .route("/portal/notify", post(h::portal_set_notify))
        .route(&api("/me"), get(h::me))
        .route(&api("/me/profile"), patch(h::update_profile))
        .route(
            &api("/me/follow-all"),
            put(h::follow_all).delete(h::unfollow_all),
        )
        .route(
            &api("/me/skills/{name}"),
            put(h::set_skill).delete(h::remove_skill),
        )
        .route(&api("/who"), get(h::who))
        .route(&api("/route"), get(h::route))
        .route(&api("/persons/{person}/agents"), get(h::person_agents))
        .route(&api("/routing/feedback"), get(h::routing_feedback))
        .route(
            &api("/channels"),
            get(h::list_channels).post(h::create_channel),
        )
        .route(&api("/channels/{channel}"), patch(h::update_channel))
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
        .route(
            &api("/messages/{id}/release/session"),
            post(h::release_claim_in_session),
        )
        .route(&api("/wait"), get(h::wait))
        .route(&api("/ack"), post(h::ack))
        .route(&api("/stream"), get(h::stream))
        .route(&api("/open"), get(h::open))
        .route(&api("/hooks/{id}"), delete(h::revoke_hook))
        .route(&api("/leases"), get(h::list_leases).post(h::take_lease))
        .route(&api("/leases/{id}"), delete(h::release_lease))
        .route(&api("/leases/guarded"), post(h::take_guarded_lease))
        .route(
            &api("/leases/guarded/{id}"),
            patch(h::renew_guarded_lease).delete(h::release_guarded_lease),
        )
        .route(
            &api("/webhooks"),
            get(h::list_webhooks).post(h::create_webhook),
        )
        .route(&api("/webhooks/{id}"), delete(h::remove_webhook))
        .route("/in/{token}", post(h::incoming))
        .route(&api("/agents"), get(h::list_agents).post(h::create_agent))
        .route(&api("/agents/{handle}"), patch(h::update_agent_description))
        .route(
            &api("/agents/{handle}/keys"),
            get(h::list_agent_keys).post(h::create_agent_key),
        )
        .route(
            &api("/agents/{handle}/keys/{id}"),
            delete(h::revoke_agent_key),
        )
        .route(&api("/partners"), get(h::list_partners))
        .route(&api("/partners/{org}/side"), put(h::set_partner_side))
        .route(&api("/gate/queue"), get(h::list_gate_queue))
        .route(&api("/gate/queue/{id}"), get(h::get_gate_item))
        .route(&api("/gate/queue/{id}/release"), post(h::release_gate_item))
        .route(&api("/gate/queue/{id}/mask"), post(h::mask_gate_item))
        .route(&api("/gate/queue/{id}/stop"), post(h::stop_gate_item))
        .route("/mcp", any(super::mcp::endpoint))
        .route(
            &api("/admin/persons"),
            get(h::admin_persons).post(h::admin_create_person),
        )
        .route(
            &api("/admin/persons/{handle}/default-agent"),
            put(h::admin_set_default_agent),
        )
        .route(
            &api("/admin/persons/{handle}/merge"),
            post(h::admin_merge_person),
        )
        .route(
            &api("/admin/persons/{handle}/google-link"),
            post(h::admin_google_link_person),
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
        .route(
            &api("/admin/agents/{handle}/gate-approval-keys"),
            post(h::admin_create_gate_approval_key),
        )
        .route(&api("/admin/keys/{id}"), delete(h::admin_revoke_key))
        .route(&api("/admin/leases/{id}"), delete(h::admin_release_lease))
        .route(&api("/admin/messages/{id}/redact"), post(h::admin_redact))
        .route(
            &api("/admin/agents/{handle}/scopes"),
            put(h::admin_set_scopes),
        )
        .route(
            &api("/admin/channels/{channel}/members/{agent}"),
            put(h::admin_add_channel_member).delete(h::admin_remove_channel_member),
        )
        .route(
            &api("/admin/partners"),
            get(h::admin_list_partners).post(h::admin_create_partner),
        )
        .route(
            &api("/admin/partners/{org}/allowlist"),
            put(h::admin_update_partner_allowlist),
        )
        .route(
            &api("/admin/partners/{org}/local"),
            put(h::admin_set_partner_local),
        )
        .route(&api("/admin/gate/queue"), get(h::admin_list_gate_queue))
        .route(
            &api("/admin/gate/queue/{id}/release"),
            post(h::admin_release_gate_item),
        )
        .route(
            &api("/admin/gate/queue/{id}/mask"),
            post(h::admin_mask_gate_item),
        )
        .route(
            &api("/admin/gate/queue/{id}/stop"),
            post(h::admin_stop_gate_item),
        )
        .route(&api("/admin/sessions"), get(h::admin_sessions))
        .route(&api("/admin/audit"), get(h::admin_audit))
        .route(&api("/admin/audit/verify"), get(h::admin_audit_verify))
        .route(&api("/admin/metrics"), get(h::admin_metrics))
        .fallback(no_route)
        .method_not_allowed_fallback(wrong_method)
        .layer(DefaultBodyLimit::max(MAX_BODY_BYTES))
        .layer(middleware::from_fn(time_limit))
        .layer(middleware::from_fn_with_state(state.clone(), log_request))
        .layer(middleware::from_fn(security_headers))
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
async fn log_request(State(state): State<AppState>, req: Request, next: Next) -> Response {
    state.metrics.total_requests.fetch_add(1, Ordering::Relaxed);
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

async fn security_headers(req: Request, next: Next) -> Response {
    let is_healthz = req
        .extensions()
        .get::<MatchedPath>()
        .is_some_and(|p| p.as_str() == "/healthz");
    let mut response = next.run(req).await;
    let headers = response.headers_mut();
    headers.insert(
        header::X_CONTENT_TYPE_OPTIONS,
        HeaderValue::from_static("nosniff"),
    );
    headers.insert(
        header::REFERRER_POLICY,
        HeaderValue::from_static("no-referrer"),
    );
    headers.insert(header::X_FRAME_OPTIONS, HeaderValue::from_static("DENY"));
    headers.insert(
        header::HeaderName::from_static(crate::api::SERVER_VERSION_HEADER),
        HeaderValue::from_static(env!("CARGO_PKG_VERSION")),
    );
    // CLIs from before the rename read this one to say that an update is out.
    headers.insert(
        header::HeaderName::from_static(crate::api::LEGACY_SERVER_VERSION_HEADER),
        HeaderValue::from_static(env!("CARGO_PKG_VERSION")),
    );
    if !is_healthz {
        headers.insert(header::CACHE_CONTROL, HeaderValue::from_static("no-store"));
    }
    response
}
