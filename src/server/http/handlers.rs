//! The REST handlers. Each pulls the request apart, calls one operation in `ops`, and picks the
//! status. Nothing else happens here.

use axum::Json as JsonBody;
use axum::extract::State;
use axum::http::{HeaderMap, StatusCode};
use axum::response::{IntoResponse, Response};
use serde::Deserialize;

use crate::api::{
    AckRequest, AckResponse, AdminSessionsQuery, AdminSessionsResponse, AgentResponse,
    AgentsResponse, AuditResponse, ChannelResponse, ChannelsResponse, ClaimRequest, ClaimResponse,
    CreateAgentRequest, CreateChannelRequest, CreateHookRequest, CreateKeyRequest,
    CreateOwnedAgentRequest, CreatePartnerRequest, CreatePersonRequest, CreateWebhookRequest,
    CreatedOwnedAgentResponse, DoneRequest, GateActionResponse, GateItemResponse, GateMaskRequest,
    GateQueueQuery, GateQueueResponse, GateReleaseRequest, GateStatus, GateStopRequest,
    GoogleLinkRequest, HookResponse, HooksResponse, KeyResponse, KeysResponse, Me,
    MergePersonRequest, MergePersonResponse, MessageResponse, MessagesResponse, OpenQuery,
    PartnerAllowlist, PartnerResponse, PartnersResponse, PersonAgents, PersonResponse, PostRequest,
    ReadQuery, RouteQuery, RouteResponse, RoutingFeedbackQuery, RoutingFeedbackResponse,
    SetDefaultAgentRequest, SetScopesRequest, SetSkillRequest, SkillsResponse, StreamQuery,
    UpdateAgentProfileRequest, UpdateChannelRequest, UpdatePartnerSideRequest, WaitQuery,
    WaitResponse, WebhookResponse, WebhooksResponse, Who, WhoQuery,
};

use super::super::auth::{self, Admin, Caller, ClientIp, GateOrAgentCaller};
use super::super::error::{ApiError, ApiResult};
use super::super::google_oauth::{self, AuthorizeQuery, CallbackQuery, RegisterClientRequest};
use super::super::landing;
use super::super::ops;
use super::super::state::AppState;
use super::extract::{Body, Json, OptionalJson, Path, Query};

type Answer<T> = ApiResult<JsonBody<T>>;

fn created<T: serde::Serialize>(body: T) -> Response {
    (StatusCode::CREATED, JsonBody(body)).into_response()
}

pub async fn landing(State(state): State<AppState>) -> Response {
    landing::render(&state)
}

pub async fn favicon_svg() -> Response {
    landing::favicon_svg()
}

pub async fn favicon_ico() -> Response {
    landing::favicon_ico()
}

pub async fn healthz(State(state): State<AppState>) -> ApiResult<Response> {
    ops::health(&state).await?;
    Ok(JsonBody(serde_json::json!({ "ok": true })).into_response())
}

pub async fn oauth_protected_resource(State(state): State<AppState>) -> ApiResult<Response> {
    if let Some(broker) = &state.google_oauth {
        return Ok(JsonBody(broker.protected_resource_metadata()).into_response());
    }
    let Some(oauth) = &state.oauth else {
        return Err(ApiError::not_found(
            "OAuth 2.1 is not enabled on this server.",
        ));
    };
    Ok(JsonBody(oauth.metadata()).into_response())
}

pub async fn oauth_authorization_server(State(state): State<AppState>) -> ApiResult<Response> {
    let Some(broker) = &state.google_oauth else {
        return Err(ApiError::not_found(
            "Google OAuth authorization server is not enabled on this server.",
        ));
    };
    Ok(JsonBody(broker.authorization_server_metadata()).into_response())
}

pub async fn oauth_register(
    State(state): State<AppState>,
    Json(req): Json<RegisterClientRequest>,
) -> Response {
    google_oauth::register_client(&state, req)
        .await
        .into_response()
}

pub async fn oauth_authorize(
    State(state): State<AppState>,
    Query(query): Query<AuthorizeQuery>,
) -> Response {
    google_oauth::authorize(&state, query).await.into_response()
}

pub async fn oauth_callback(
    State(state): State<AppState>,
    headers: HeaderMap,
    Query(query): Query<CallbackQuery>,
) -> Response {
    google_oauth::callback(&state, &headers, query)
        .await
        .into_response()
}

pub async fn oauth_choose(State(state): State<AppState>, Body(body): Body) -> Response {
    google_oauth::choose_agent(&state, body)
        .await
        .into_response()
}

pub async fn oauth_cli_callback(Query(query): Query<google_oauth::CliCallbackQuery>) -> Response {
    google_oauth::cli_callback(query).await
}

pub async fn oauth_token(
    State(state): State<AppState>,
    headers: HeaderMap,
    Body(body): Body,
) -> Response {
    google_oauth::token(&state, &headers, body)
        .await
        .into_response()
}

pub async fn portal(State(state): State<AppState>, headers: HeaderMap) -> ApiResult<Response> {
    google_oauth::portal(&state, &headers).await
}

pub async fn portal_login(State(state): State<AppState>) -> ApiResult<Response> {
    google_oauth::portal_login(&state).await
}

pub async fn portal_logout(
    State(state): State<AppState>,
    headers: HeaderMap,
    Body(body): Body,
) -> ApiResult<Response> {
    google_oauth::portal_logout(&state, &headers, body).await
}

pub async fn portal_create_agent(
    State(state): State<AppState>,
    headers: HeaderMap,
    Body(body): Body,
) -> ApiResult<Response> {
    google_oauth::portal_create_agent(&state, &headers, body).await
}

pub async fn portal_create_key(
    State(state): State<AppState>,
    headers: HeaderMap,
    Path(handle): Path<String>,
    Body(body): Body,
) -> ApiResult<Response> {
    google_oauth::portal_create_key(&state, &headers, &handle, body).await
}

pub async fn portal_remove_agent(
    State(state): State<AppState>,
    headers: HeaderMap,
    Path(handle): Path<String>,
    Body(body): Body,
) -> ApiResult<Response> {
    google_oauth::portal_remove_agent(&state, &headers, &handle, body).await
}

pub async fn portal_update_description(
    State(state): State<AppState>,
    headers: HeaderMap,
    Path(handle): Path<String>,
    Body(body): Body,
) -> ApiResult<Response> {
    google_oauth::portal_update_description(&state, &headers, &handle, body).await
}

pub async fn portal_set_default_agent(
    State(state): State<AppState>,
    headers: HeaderMap,
    Path(handle): Path<String>,
    Body(body): Body,
) -> ApiResult<Response> {
    google_oauth::portal_set_default_agent(&state, &headers, &handle, body).await
}

pub async fn portal_ack_ask(
    State(state): State<AppState>,
    headers: HeaderMap,
    Path(id): Path<i64>,
    Body(body): Body,
) -> ApiResult<Response> {
    google_oauth::portal_ack_ask(&state, &headers, id, body).await
}

pub async fn portal_set_notify(
    State(state): State<AppState>,
    headers: HeaderMap,
    Body(body): Body,
) -> ApiResult<Response> {
    google_oauth::portal_set_notify(&state, &headers, body).await
}

pub async fn me(
    State(state): State<AppState>,
    GateOrAgentCaller(caller): GateOrAgentCaller,
) -> Answer<Me> {
    Ok(JsonBody(ops::people::me(&state, &caller).await?))
}

pub async fn update_profile(
    State(state): State<AppState>,
    caller: Caller,
    Json(req): Json<UpdateAgentProfileRequest>,
) -> Answer<AgentResponse> {
    Ok(JsonBody(
        ops::people::update_profile(&state, &caller, req).await?,
    ))
}

pub async fn who(
    State(state): State<AppState>,
    caller: Caller,
    Query(query): Query<WhoQuery>,
) -> Answer<Who> {
    Ok(JsonBody(
        ops::people::who_scoped(&state, &caller, query).await?,
    ))
}

pub async fn route(
    State(state): State<AppState>,
    caller: Caller,
    Query(query): Query<RouteQuery>,
) -> Answer<RouteResponse> {
    Ok(JsonBody(ops::routing::route(&state, &caller, query).await?))
}

pub async fn person_agents(
    State(state): State<AppState>,
    caller: Caller,
    Path(person): Path<String>,
) -> Answer<PersonAgents> {
    Ok(JsonBody(
        ops::people::agents_of(&state, &caller, &person).await?,
    ))
}

pub async fn routing_feedback(
    State(state): State<AppState>,
    caller: Caller,
    Query(query): Query<RoutingFeedbackQuery>,
) -> Answer<RoutingFeedbackResponse> {
    Ok(JsonBody(
        ops::routing::feedback(&state, &caller, query).await?,
    ))
}

pub async fn set_skill(
    State(state): State<AppState>,
    caller: Caller,
    Path(name): Path<String>,
    OptionalJson(req): OptionalJson<SetSkillRequest>,
) -> Answer<SkillsResponse> {
    Ok(JsonBody(
        ops::skills::set(&state, &caller, &name, req).await?,
    ))
}

pub async fn remove_skill(
    State(state): State<AppState>,
    caller: Caller,
    Path(name): Path<String>,
) -> Answer<SkillsResponse> {
    Ok(JsonBody(ops::skills::remove(&state, &caller, &name).await?))
}

pub async fn list_channels(
    State(state): State<AppState>,
    caller: Caller,
) -> Answer<ChannelsResponse> {
    Ok(JsonBody(ops::channels::list(&state, &caller).await?))
}

pub async fn create_channel(
    State(state): State<AppState>,
    caller: Caller,
    Json(req): Json<CreateChannelRequest>,
) -> ApiResult<Response> {
    let body: ChannelResponse = ops::channels::create(&state, &caller, req).await?;
    Ok(created(body))
}

pub async fn update_channel(
    State(state): State<AppState>,
    caller: Caller,
    Path(channel): Path<String>,
    Json(req): Json<UpdateChannelRequest>,
) -> Answer<ChannelResponse> {
    Ok(JsonBody(
        ops::channels::update_topic(&state, &caller, &channel, req).await?,
    ))
}

pub async fn follow(
    State(state): State<AppState>,
    caller: Caller,
    Path(channel): Path<String>,
) -> ApiResult<StatusCode> {
    ops::channels::follow(&state, &caller, &channel, true).await?;
    Ok(StatusCode::NO_CONTENT)
}

pub async fn unfollow(
    State(state): State<AppState>,
    caller: Caller,
    Path(channel): Path<String>,
) -> ApiResult<StatusCode> {
    ops::channels::follow(&state, &caller, &channel, false).await?;
    Ok(StatusCode::NO_CONTENT)
}

pub async fn follow_all(State(state): State<AppState>, caller: Caller) -> ApiResult<StatusCode> {
    ops::channels::follow_all(&state, &caller, true).await?;
    Ok(StatusCode::NO_CONTENT)
}

pub async fn unfollow_all(State(state): State<AppState>, caller: Caller) -> ApiResult<StatusCode> {
    ops::channels::follow_all(&state, &caller, false).await?;
    Ok(StatusCode::NO_CONTENT)
}

pub async fn post_message(
    State(state): State<AppState>,
    caller: Caller,
    Path(channel): Path<String>,
    Json(req): Json<PostRequest>,
) -> ApiResult<Response> {
    let body = ops::messages::post(&state, &caller, &channel, req).await?;
    Ok(if body.duplicate {
        JsonBody(body).into_response()
    } else if body.message.gate_status == Some(GateStatus::Pending) {
        (StatusCode::ACCEPTED, JsonBody(body)).into_response()
    } else {
        created(body)
    })
}

pub async fn read_messages(
    State(state): State<AppState>,
    caller: Caller,
    Path(channel): Path<String>,
    Query(query): Query<ReadQuery>,
) -> Answer<MessagesResponse> {
    Ok(JsonBody(
        ops::messages::read(&state, &caller, &channel, query).await?,
    ))
}

pub async fn get_message(
    State(state): State<AppState>,
    caller: Caller,
    Path(id): Path<i64>,
) -> Answer<MessageResponse> {
    Ok(JsonBody(ops::messages::get(&state, &caller, id).await?))
}

pub async fn wait(
    State(state): State<AppState>,
    caller: Caller,
    Query(query): Query<WaitQuery>,
) -> Answer<WaitResponse> {
    Ok(JsonBody(ops::delivery::wait(&state, &caller, query).await?))
}

pub async fn ack(
    State(state): State<AppState>,
    caller: Caller,
    Json(req): Json<AckRequest>,
) -> Answer<AckResponse> {
    Ok(JsonBody(ops::delivery::ack(&state, &caller, req).await?))
}

pub async fn claim(
    State(state): State<AppState>,
    caller: Caller,
    Path(id): Path<i64>,
    OptionalJson(req): OptionalJson<ClaimRequest>,
) -> Answer<ClaimResponse> {
    Ok(JsonBody(
        ops::claims::claim(&state, &caller, id, req).await?,
    ))
}

pub async fn done(
    State(state): State<AppState>,
    caller: Caller,
    Path(id): Path<i64>,
    Json(req): Json<DoneRequest>,
) -> ApiResult<Response> {
    Ok(created(ops::claims::done(&state, &caller, id, req).await?))
}

pub async fn release(
    State(state): State<AppState>,
    caller: Caller,
    Path(id): Path<i64>,
) -> ApiResult<StatusCode> {
    ops::claims::release(&state, &caller, id).await?;
    Ok(StatusCode::NO_CONTENT)
}

pub async fn release_claim_in_session(
    State(state): State<AppState>,
    caller: Caller,
    Path(id): Path<i64>,
) -> ApiResult<StatusCode> {
    ops::claims::release_in_session(&state, &caller, id).await?;
    Ok(StatusCode::NO_CONTENT)
}

pub async fn open(
    State(state): State<AppState>,
    caller: Caller,
    Query(query): Query<OpenQuery>,
) -> Answer<MessagesResponse> {
    Ok(JsonBody(ops::claims::open(&state, &caller, query).await?))
}

pub async fn create_hook(
    State(state): State<AppState>,
    caller: Caller,
    Path(channel): Path<String>,
    Json(req): Json<CreateHookRequest>,
) -> ApiResult<Response> {
    let body: HookResponse = ops::hooks::create(&state, &caller, &channel, req).await?;
    Ok(created(body))
}

pub async fn list_hooks(
    State(state): State<AppState>,
    caller: Caller,
    Path(channel): Path<String>,
) -> Answer<HooksResponse> {
    Ok(JsonBody(ops::hooks::list(&state, &caller, &channel).await?))
}

pub async fn revoke_hook(
    State(state): State<AppState>,
    caller: Caller,
    Path(id): Path<i64>,
) -> ApiResult<StatusCode> {
    ops::hooks::revoke(&state, &caller, id).await?;
    Ok(StatusCode::NO_CONTENT)
}

pub async fn list_leases(
    State(state): State<AppState>,
    caller: Caller,
    Query(query): Query<crate::api::LeasesQuery>,
) -> Answer<crate::api::LeasesResponse> {
    Ok(JsonBody(ops::leases::list(&state, &caller, query).await?))
}

/// 201 for a new lease, 200 for a renewal.
pub async fn take_lease(
    State(state): State<AppState>,
    caller: Caller,
    Json(req): Json<crate::api::TakeLeaseRequest>,
) -> ApiResult<Response> {
    let body = ops::leases::take(&state, &caller, req).await?;
    Ok(if body.renewed {
        JsonBody(body).into_response()
    } else {
        created(body)
    })
}

pub async fn take_guarded_lease(
    State(state): State<AppState>,
    caller: Caller,
    headers: HeaderMap,
    Json(req): Json<crate::api::TakeLeaseRequest>,
) -> ApiResult<Response> {
    let guard = ops::leases::Guard::from_headers(&headers)?;
    Ok(created(
        ops::leases::take_guarded(&state, &caller, req, guard).await?,
    ))
}

pub async fn renew_guarded_lease(
    State(state): State<AppState>,
    caller: Caller,
    Path(id): Path<i64>,
    headers: HeaderMap,
    Json(req): Json<crate::api::RenewLeaseRequest>,
) -> Answer<crate::api::LeaseResponse> {
    let guard = ops::leases::Guard::from_headers(&headers)?;
    Ok(JsonBody(
        ops::leases::renew_guarded(&state, &caller, id, req, guard).await?,
    ))
}

pub async fn release_guarded_lease(
    State(state): State<AppState>,
    caller: Caller,
    Path(id): Path<i64>,
    headers: HeaderMap,
) -> ApiResult<StatusCode> {
    let guard = ops::leases::Guard::from_headers(&headers)?;
    ops::leases::release_guarded(&state, &caller, id, guard).await?;
    Ok(StatusCode::NO_CONTENT)
}

pub async fn release_lease(
    State(state): State<AppState>,
    caller: Caller,
    Path(id): Path<i64>,
) -> ApiResult<StatusCode> {
    ops::leases::release(&state, &caller, ops::leases::Which::Id(id)).await?;
    Ok(StatusCode::NO_CONTENT)
}

pub async fn admin_release_lease(
    State(state): State<AppState>,
    admin: Admin,
    Path(id): Path<i64>,
) -> ApiResult<StatusCode> {
    ops::leases::admin_release(&state, admin, id).await?;
    Ok(StatusCode::NO_CONTENT)
}

/// Comments keep a quiet stream's connection open through proxies that close idle ones.
const STREAM_KEEP_ALIVE: std::time::Duration = std::time::Duration::from_secs(15);

pub async fn stream(
    State(state): State<AppState>,
    caller: Caller,
    Query(query): Query<StreamQuery>,
    headers: axum::http::HeaderMap,
) -> ApiResult<Response> {
    use axum::response::sse::{Event, KeepAlive, Sse};
    let guard = state
        .streams
        .acquire(caller.agent_id)
        .ok_or_else(|| ApiError::rate_limited(10))?;
    // A Last-Event-ID that is not a number is ignored, as if the client sent none.
    let last_event_id = headers
        .get("last-event-id")
        .and_then(|v| v.to_str().ok())
        .and_then(|v| v.trim().parse::<i64>().ok());
    let start = ops::delivery::open_stream(&state, &caller, last_event_id).await?;
    let (tx, rx) = tokio::sync::mpsc::channel(64);
    tokio::spawn(async move {
        let _guard = guard;
        ops::delivery::run_stream(
            state,
            caller,
            headers,
            start,
            query.ack.unwrap_or(false),
            tx,
        )
        .await;
    });
    let events = futures_util::stream::unfold(rx, |mut rx| async move {
        let message = rx.recv().await?;
        // A Message always turns into JSON; the text escapes its own line breaks.
        let data = serde_json::to_string(&message).unwrap_or_default();
        let event = Event::default()
            .id(message.id.to_string())
            .event("message")
            .data(data);
        Some((Ok::<Event, std::convert::Infallible>(event), rx))
    });
    Ok(Sse::new(events)
        .keep_alive(KeepAlive::new().interval(STREAM_KEEP_ALIVE))
        .into_response())
}

pub async fn create_webhook(
    State(state): State<AppState>,
    caller: Caller,
    Json(req): Json<CreateWebhookRequest>,
) -> ApiResult<Response> {
    let body: WebhookResponse = ops::webhooks::create(&state, &caller, req).await?;
    Ok(created(body))
}

pub async fn list_webhooks(
    State(state): State<AppState>,
    caller: Caller,
) -> Answer<WebhooksResponse> {
    Ok(JsonBody(ops::webhooks::list(&state, &caller).await?))
}

pub async fn remove_webhook(
    State(state): State<AppState>,
    caller: Caller,
    Path(id): Path<i64>,
) -> ApiResult<StatusCode> {
    ops::webhooks::remove(&state, &caller, id).await?;
    Ok(StatusCode::NO_CONTENT)
}

/// The query of `POST /in/{token}`. Other parameters are ignored.
#[derive(Debug, Default, Deserialize)]
pub struct IncomingQuery {
    pub key: Option<String>,
}

pub async fn incoming(
    State(state): State<AppState>,
    ClientIp(ip): ClientIp,
    Path(token): Path<String>,
    Query(query): Query<IncomingQuery>,
    Body(body): Body,
) -> ApiResult<Response> {
    let answer = match ops::hooks::post(&state, &token, query.key, &body).await {
        Ok(answer) => answer,
        Err(err) if err.status == StatusCode::NOT_FOUND => {
            if let Some(limited) = auth::record_auth_failure(&state, ip) {
                return Err(limited);
            }
            return Err(err);
        }
        Err(err) => return Err(err),
    };
    Ok(if answer.duplicate {
        JsonBody(answer).into_response()
    } else {
        created(answer)
    })
}

// ---- a person's own agents, for its default agent ------------------------------------------

pub async fn list_agents(State(state): State<AppState>, caller: Caller) -> Answer<AgentsResponse> {
    Ok(JsonBody(ops::agents::list(&state, &caller).await?))
}

pub async fn create_agent(
    State(state): State<AppState>,
    caller: Caller,
    Json(req): Json<CreateOwnedAgentRequest>,
) -> ApiResult<Response> {
    let body: CreatedOwnedAgentResponse = ops::agents::create(&state, &caller, req).await?;
    Ok(created(body))
}

pub async fn update_agent_description(
    State(state): State<AppState>,
    caller: Caller,
    Path(handle): Path<String>,
    Json(req): Json<UpdateAgentProfileRequest>,
) -> Answer<AgentResponse> {
    Ok(JsonBody(
        ops::agents::update_description(&state, &caller, &handle, req).await?,
    ))
}

pub async fn list_agent_keys(
    State(state): State<AppState>,
    caller: Caller,
    Path(handle): Path<String>,
) -> Answer<KeysResponse> {
    Ok(JsonBody(
        ops::agents::list_keys(&state, &caller, &handle).await?,
    ))
}

pub async fn create_agent_key(
    State(state): State<AppState>,
    caller: Caller,
    Path(handle): Path<String>,
    OptionalJson(req): OptionalJson<CreateKeyRequest>,
) -> ApiResult<Response> {
    let body: KeyResponse = ops::agents::create_key(&state, &caller, &handle, req).await?;
    Ok(created(body))
}

pub async fn revoke_agent_key(
    State(state): State<AppState>,
    caller: Caller,
    Path((handle, id)): Path<(String, i64)>,
) -> ApiResult<StatusCode> {
    ops::agents::revoke_key(&state, &caller, &handle, id).await?;
    Ok(StatusCode::NO_CONTENT)
}

// ---- partner channels & outbound gate approval queue ----------------------------------------

pub async fn list_partners(
    State(state): State<AppState>,
    caller: Caller,
) -> Answer<PartnersResponse> {
    Ok(JsonBody(
        ops::partners::list_visible(&state, &caller).await?,
    ))
}

pub async fn set_partner_side(
    State(state): State<AppState>,
    caller: Caller,
    Path(org): Path<String>,
    Json(req): Json<UpdatePartnerSideRequest>,
) -> Answer<PartnerResponse> {
    Ok(JsonBody(
        ops::partners::set_own_side(&state, &caller, &org, req).await?,
    ))
}

pub async fn list_gate_queue(
    State(state): State<AppState>,
    GateOrAgentCaller(caller): GateOrAgentCaller,
    Query(query): Query<GateQueueQuery>,
) -> Answer<GateQueueResponse> {
    Ok(JsonBody(
        ops::partners::list_queue(&state, &caller, query).await?,
    ))
}

pub async fn get_gate_item(
    State(state): State<AppState>,
    GateOrAgentCaller(caller): GateOrAgentCaller,
    Path(id): Path<i64>,
) -> Answer<GateItemResponse> {
    Ok(JsonBody(
        ops::partners::get_queue_item(&state, &caller, id).await?,
    ))
}

pub async fn release_gate_item(
    State(state): State<AppState>,
    GateOrAgentCaller(caller): GateOrAgentCaller,
    Path(id): Path<i64>,
    OptionalJson(req): OptionalJson<GateReleaseRequest>,
) -> Answer<GateActionResponse> {
    Ok(JsonBody(
        ops::partners::release_item(&state, &caller, id, req).await?,
    ))
}

pub async fn mask_gate_item(
    State(state): State<AppState>,
    GateOrAgentCaller(caller): GateOrAgentCaller,
    Path(id): Path<i64>,
    OptionalJson(req): OptionalJson<GateMaskRequest>,
) -> Answer<GateActionResponse> {
    Ok(JsonBody(
        ops::partners::mask_item(&state, &caller, id, req).await?,
    ))
}

pub async fn stop_gate_item(
    State(state): State<AppState>,
    GateOrAgentCaller(caller): GateOrAgentCaller,
    Path(id): Path<i64>,
    OptionalJson(req): OptionalJson<GateStopRequest>,
) -> Answer<GateActionResponse> {
    Ok(JsonBody(
        ops::partners::stop_item(&state, &caller, id, req).await?,
    ))
}

// ---- admin ----------------------------------------------------------------------------------

pub async fn admin_persons(State(state): State<AppState>, admin: Admin) -> Answer<Who> {
    Ok(JsonBody(ops::admin::persons(&state, admin).await?))
}

pub async fn admin_create_person(
    State(state): State<AppState>,
    admin: Admin,
    Json(req): Json<CreatePersonRequest>,
) -> ApiResult<Response> {
    let body: PersonResponse = ops::admin::create_person(&state, admin, req).await?;
    Ok(created(body))
}

pub async fn admin_set_default_agent(
    State(state): State<AppState>,
    admin: Admin,
    Path(handle): Path<String>,
    Json(req): Json<SetDefaultAgentRequest>,
) -> Answer<PersonResponse> {
    Ok(JsonBody(
        ops::admin::set_default_agent(&state, admin, &handle, req).await?,
    ))
}

pub async fn admin_merge_person(
    State(state): State<AppState>,
    admin: Admin,
    Path(handle): Path<String>,
    Json(req): Json<MergePersonRequest>,
) -> Answer<MergePersonResponse> {
    Ok(JsonBody(
        ops::admin::merge_person(&state, admin, &handle, req).await?,
    ))
}

pub async fn admin_google_link_person(
    State(state): State<AppState>,
    admin: Admin,
    Path(handle): Path<String>,
    Json(req): Json<GoogleLinkRequest>,
) -> ApiResult<StatusCode> {
    google_oauth::confirm_identity_link(&state, admin, &handle, req).await?;
    Ok(StatusCode::NO_CONTENT)
}

pub async fn admin_create_agent(
    State(state): State<AppState>,
    admin: Admin,
    Json(req): Json<CreateAgentRequest>,
) -> ApiResult<Response> {
    let body: AgentResponse = ops::admin::create_agent(&state, admin, req).await?;
    Ok(created(body))
}

pub async fn admin_remove_agent(
    State(state): State<AppState>,
    admin: Admin,
    Path(handle): Path<String>,
) -> ApiResult<StatusCode> {
    ops::admin::remove_agent(&state, admin, &handle).await?;
    Ok(StatusCode::NO_CONTENT)
}

pub async fn admin_list_keys(
    State(state): State<AppState>,
    admin: Admin,
    Path(handle): Path<String>,
) -> Answer<KeysResponse> {
    Ok(JsonBody(
        ops::admin::list_keys(&state, admin, &handle).await?,
    ))
}

pub async fn admin_create_key(
    State(state): State<AppState>,
    admin: Admin,
    Path(handle): Path<String>,
    OptionalJson(req): OptionalJson<CreateKeyRequest>,
) -> ApiResult<Response> {
    let body = ops::admin::create_key(&state, admin, &handle, req, false).await?;
    Ok(created(body))
}

pub async fn admin_create_gate_approval_key(
    State(state): State<AppState>,
    admin: Admin,
    Path(handle): Path<String>,
    OptionalJson(req): OptionalJson<CreateKeyRequest>,
) -> ApiResult<Response> {
    let body = ops::admin::create_key(&state, admin, &handle, req, true).await?;
    Ok(created(body))
}

pub async fn admin_revoke_key(
    State(state): State<AppState>,
    admin: Admin,
    Path(id): Path<i64>,
) -> ApiResult<StatusCode> {
    ops::admin::revoke_key(&state, admin, id).await?;
    Ok(StatusCode::NO_CONTENT)
}

pub async fn admin_redact(
    State(state): State<AppState>,
    admin: Admin,
    Path(id): Path<i64>,
) -> ApiResult<StatusCode> {
    ops::admin::redact(&state, admin, id).await?;
    Ok(StatusCode::NO_CONTENT)
}

pub async fn admin_set_scopes(
    State(state): State<AppState>,
    admin: Admin,
    Path(handle): Path<String>,
    Json(req): Json<SetScopesRequest>,
) -> ApiResult<StatusCode> {
    ops::admin::set_agent_scopes(&state, admin, &handle, req).await?;
    Ok(StatusCode::NO_CONTENT)
}

pub async fn admin_add_channel_member(
    State(state): State<AppState>,
    admin: Admin,
    Path((channel, agent)): Path<(String, String)>,
) -> ApiResult<StatusCode> {
    ops::admin::set_channel_member(&state, admin, &channel, &agent, true).await?;
    Ok(StatusCode::NO_CONTENT)
}

pub async fn admin_remove_channel_member(
    State(state): State<AppState>,
    admin: Admin,
    Path((channel, agent)): Path<(String, String)>,
) -> ApiResult<StatusCode> {
    ops::admin::set_channel_member(&state, admin, &channel, &agent, false).await?;
    Ok(StatusCode::NO_CONTENT)
}

pub async fn admin_list_partners(
    State(state): State<AppState>,
    admin: Admin,
) -> Answer<PartnersResponse> {
    Ok(JsonBody(ops::partners::admin_list(&state, admin).await?))
}

pub async fn admin_create_partner(
    State(state): State<AppState>,
    admin: Admin,
    Json(req): Json<CreatePartnerRequest>,
) -> ApiResult<Response> {
    let body: PartnerResponse = ops::partners::admin_create(&state, admin, req).await?;
    Ok(created(body))
}

pub async fn admin_update_partner_allowlist(
    State(state): State<AppState>,
    admin: Admin,
    Path(org): Path<String>,
    Json(allowlist): Json<PartnerAllowlist>,
) -> Answer<PartnerResponse> {
    Ok(JsonBody(
        ops::partners::admin_update_allowlist(&state, admin, &org, allowlist).await?,
    ))
}

pub async fn admin_set_partner_local(
    State(state): State<AppState>,
    admin: Admin,
    Path(org): Path<String>,
    Json(req): Json<UpdatePartnerSideRequest>,
) -> Answer<PartnerResponse> {
    Ok(JsonBody(
        ops::partners::admin_set_local_enabled(&state, admin, &org, req).await?,
    ))
}

pub async fn admin_list_gate_queue(
    State(state): State<AppState>,
    admin: Admin,
    Query(query): Query<GateQueueQuery>,
) -> Answer<GateQueueResponse> {
    Ok(JsonBody(
        ops::partners::admin_list_queue(&state, admin, query).await?,
    ))
}

pub async fn admin_release_gate_item(
    State(state): State<AppState>,
    admin: Admin,
    Path(id): Path<i64>,
    OptionalJson(req): OptionalJson<GateReleaseRequest>,
) -> Answer<GateActionResponse> {
    Ok(JsonBody(
        ops::partners::admin_release_item(&state, admin, id, req).await?,
    ))
}

pub async fn admin_mask_gate_item(
    State(state): State<AppState>,
    admin: Admin,
    Path(id): Path<i64>,
    OptionalJson(req): OptionalJson<GateMaskRequest>,
) -> Answer<GateActionResponse> {
    Ok(JsonBody(
        ops::partners::admin_mask_item(&state, admin, id, req).await?,
    ))
}

pub async fn admin_stop_gate_item(
    State(state): State<AppState>,
    admin: Admin,
    Path(id): Path<i64>,
    OptionalJson(req): OptionalJson<GateStopRequest>,
) -> Answer<GateActionResponse> {
    Ok(JsonBody(
        ops::partners::admin_stop_item(&state, admin, id, req).await?,
    ))
}

pub async fn admin_sessions(
    State(state): State<AppState>,
    admin: Admin,
    Query(query): Query<AdminSessionsQuery>,
) -> Answer<AdminSessionsResponse> {
    Ok(JsonBody(ops::admin::sessions(&state, admin, query).await?))
}

pub async fn admin_audit(
    State(state): State<AppState>,
    admin: Admin,
    Query(query): Query<crate::api::AuditQuery>,
) -> Answer<AuditResponse> {
    Ok(JsonBody(ops::admin::audit(&state, admin, query).await?))
}

pub async fn admin_audit_verify(
    State(state): State<AppState>,
    admin: Admin,
) -> Answer<crate::api::AuditVerifyResponse> {
    Ok(JsonBody(ops::admin::audit_verify(&state, admin).await?))
}

pub async fn admin_metrics(State(state): State<AppState>, admin: Admin) -> Response {
    let body = ops::admin::metrics(&state, admin);
    (
        [(
            axum::http::header::CONTENT_TYPE,
            "text/plain; version=0.0.4; charset=utf-8",
        )],
        body,
    )
        .into_response()
}
