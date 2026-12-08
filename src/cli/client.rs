//! A typed client for Myllra's REST API, one method per route. This is the only place in the
//! command line that knows the paths.
//!
//! Every method returns the parsed answer together with the body as it came, so `--json` can
//! print the server's own bytes.

use std::fmt;
use std::sync::atomic::{AtomicBool, AtomicI64, Ordering};
use std::sync::{Arc, OnceLock, RwLock};
use std::time::Duration;

use reqwest::header::{AUTHORIZATION, HeaderValue, USER_AGENT};
use reqwest::{Method, RequestBuilder, StatusCode, Url};
use serde::de::DeserializeOwned;
use serde::{Deserialize, Serialize};
use serde_json::Value;

use crate::api::{
    AGENT_HEADER, API_PREFIX, AckRequest, AckResponse, AgentResponse, AgentsResponse,
    BRIDGE_HEADER, ChannelResponse, ChannelsResponse, ClaimRequest, ClaimResponse, ClaimState,
    CreateAgentRequest, CreateChannelRequest, CreateHookRequest, CreateKeyRequest,
    CreateOwnedAgentRequest, CreatePersonRequest, CreateWebhookRequest, CreatedOwnedAgentResponse,
    DoneRequest, DoneResponse, ErrorBody, ErrorDetail, GateQueueQuery, GateQueueResponse,
    GoogleLinkRequest, HookResponse, HooksResponse, KeyResponse, KeysResponse, LEASE_TOKEN_HEADER,
    LeaseResponse, LeasesQuery, LeasesResponse, Me, MergePersonRequest, MergePersonResponse,
    MessageResponse, MessagesResponse, OpenQuery, PersonAgents, PersonResponse, PostRequest,
    PostResponse, ReadQuery, RenewLeaseRequest, RouteQuery, RouteResponse, RoutingFeedbackQuery,
    RoutingFeedbackResponse, SERVER_VERSION_HEADER, SESSION_HEADER, SetDefaultAgentRequest,
    SetSkillRequest, SkillsResponse, TakeLeaseRequest, UpdateAgentProfileRequest,
    UpdateChannelRequest, WaitQuery, WaitResponse, WebhookResponse, WebhooksResponse, Who,
    WhoQuery, Why,
};
use crate::cli::config::RefreshSource;
use crate::cli::render;

/// `myllra/<version>`, sent as `User-Agent` on every request.
pub const USER_AGENT_VALUE: &str = concat!("myllra/", env!("CARGO_PKG_VERSION"));

const CONNECT_TIMEOUT: Duration = Duration::from_secs(10);
const REQUEST_TIMEOUT: Duration = Duration::from_secs(30);
/// The server holds a wait for up to 25 seconds; the rest leaves room for the trip.
const WAIT_TIMEOUT: Duration = Duration::from_secs(40);

/// A parsed answer and the body it came in.
#[derive(Debug, Clone)]
pub struct Reply<T> {
    pub value: T,
    pub body: String,
}

/// Why a call failed.
#[derive(Debug)]
pub enum Error {
    /// The request could not be made: a bad url, or a key that cannot go in a header.
    Setup(String),
    /// The request got no answer: the server is unreachable, the connection broke, or the time
    /// ran out.
    Network(reqwest::Error),
    /// The server answered with its own error body.
    Api {
        status: StatusCode,
        error: Box<ErrorDetail>,
    },
    /// The server answered with a status and a body that is not Myllra's, such as a proxy's page.
    Status(StatusCode),
    /// A success whose body this client could not read, most likely because the server is newer.
    /// `json` holds the body when it is at least JSON, so `--json` can still print it.
    Answer {
        status: StatusCode,
        problem: String,
        json: Option<String>,
    },
}

impl Error {
    pub fn status(&self) -> Option<StatusCode> {
        match self {
            Error::Api { status, .. } | Error::Status(status) | Error::Answer { status, .. } => {
                Some(*status)
            }
            Error::Setup(_) | Error::Network(_) => None,
        }
    }

    /// The error code from the server's body, if it sent one.
    pub fn code(&self) -> Option<&str> {
        match self {
            Error::Api { error, .. } => Some(&error.code),
            _ => None,
        }
    }

    /// Worth trying again: no answer at all, or a 5xx.
    pub fn is_transient(&self) -> bool {
        match self {
            Error::Network(_) => true,
            Error::Api { status, .. } | Error::Status(status) => status.is_server_error(),
            Error::Setup(_) | Error::Answer { .. } => false,
        }
    }
}

/// One line, without the `myllra: ` that the caller puts in front.
impl fmt::Display for Error {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        match self {
            Error::Setup(message) => f.write_str(message),
            Error::Network(err) => {
                let place = err
                    .url()
                    .map(|u| u.origin().ascii_serialization())
                    .unwrap_or_else(|| "the server".to_owned());
                if err.is_timeout() {
                    write!(f, "no answer from {place} in time")
                } else {
                    write!(f, "could not reach {place}: {}", root_cause(err))
                }
            }
            Error::Api { error, .. } => {
                write!(
                    f,
                    "{} ({})",
                    render::clean_line(&error.message),
                    render::clean_line(&error.code)
                )?;
                if let Some(claim) = &error.claim {
                    let who = format!(
                        "{} ({}) {}",
                        render::clean_line(&claim.agent),
                        render::clean_line(&claim.owner),
                        render::clean_line(&claim.session)
                    );
                    match claim.state {
                        ClaimState::Held => write!(
                            f,
                            "; {who} holds it until {}",
                            render::time(&claim.expires_at)
                        )?,
                        ClaimState::Expired => write!(
                            f,
                            "; {who} held it until {}",
                            render::time(&claim.expires_at)
                        )?,
                        ClaimState::Done => {
                            write!(f, "; {who} did it")?;
                            if let Some(at) = &claim.done_at {
                                write!(f, " at {}", render::time(at))?;
                            }
                            if let Some(id) = claim.outcome_id {
                                write!(f, ", outcome in {id}")?;
                            }
                        }
                        ClaimState::AwaitingPerson => {
                            write!(f, "; {who} answered it")?;
                            if let Some(id) = claim.answer_id {
                                write!(f, " in {id}")?;
                            }
                            write!(f, ", and it waits for a person to ack it in /portal")?;
                        }
                        ClaimState::Unknown => {}
                    }
                }
                Ok(())
            }
            Error::Status(status) => write!(f, "the server answered {}", status_text(*status)),
            Error::Answer {
                status, problem, ..
            } => write!(
                f,
                "the server answered {} with a body this client cannot read; is myllra older than the server? {}",
                status_text(*status),
                render::clean_line(problem)
            ),
        }
    }
}

impl std::error::Error for Error {}

fn status_text(status: StatusCode) -> String {
    match status.canonical_reason() {
        Some(reason) => format!("{} {reason}", status.as_u16()),
        None => status.as_u16().to_string(),
    }
}

/// The innermost cause, which is the part that says what went wrong ("Connection refused").
fn root_cause(err: &(dyn std::error::Error + 'static)) -> String {
    let mut cause = err;
    while let Some(next) = cause.source() {
        cause = next;
    }
    render::clean_line(&cause.to_string())
}

/// A connection to one server with one bearer token and one session label.
#[derive(Debug, Clone)]
pub struct Client {
    http: reqwest::Client,
    stream_http: reqwest::Client,
    base: Url,
    /// `Bearer <token>`. Shared by the clones of a client, so a token one of them renews is the
    /// one they all send next.
    auth: Arc<RwLock<HeaderValue>>,
    /// Where the token came from when it can be renewed (`myllra login --oauth`).
    refresh: Option<Arc<RefreshSource>>,
    /// When the token stops working, seconds since 1970; 0 when not known.
    expires_at: Arc<AtomicI64>,
    /// One renewal at a time within this process; the file lock covers other processes.
    renewing: Arc<tokio::sync::Mutex<()>>,
    session: HeaderValue,
    /// The agent the token should belong to, sent as `Myllra-Agent` when the client knows.
    agent: Option<HeaderValue>,
    /// Sent as `Myllra-Bridge` by the local bridge, so the server can tell it from a plain CLI.
    bridge: Option<HeaderValue>,
}

impl Client {
    /// `url` is the server's address, with or without a trailing slash, and may carry a path
    /// prefix. `token` is an agent key or the admin token.
    pub fn new(url: &str, token: &str, session: &str) -> Result<Self, Error> {
        crate::crypto::init_pqc_tls();
        let mut base = Url::parse(url.trim())
            .ok()
            .filter(|u| matches!(u.scheme(), "http" | "https") && u.host().is_some())
            .ok_or_else(|| {
                Error::Setup(format!(
                    "{:?} is not an http or https address",
                    render::clean_line(url)
                ))
            })?;
        base.set_query(None);
        base.set_fragment(None);
        let auth = bearer_value(token)?;
        // As raw UTF-8: `from_str` takes ASCII only, and a label may hold any letter. The server
        // reads the header's bytes as UTF-8.
        let session = HeaderValue::from_bytes(session.as_bytes()).map_err(|_| {
            Error::Setup("the session label holds characters that cannot go in a header".into())
        })?;
        let http = reqwest::Client::builder()
            .connect_timeout(CONNECT_TIMEOUT)
            .timeout(REQUEST_TIMEOUT)
            .build()
            .map_err(|err| Error::Setup(format!("could not set up HTTP: {err}")))?;
        let stream_http = reqwest::Client::builder()
            .connect_timeout(CONNECT_TIMEOUT)
            .build()
            .map_err(|err| Error::Setup(format!("could not set up HTTP stream: {err}")))?;
        Ok(Client {
            http,
            stream_http,
            base,
            auth: Arc::new(RwLock::new(auth)),
            refresh: None,
            expires_at: Arc::new(AtomicI64::new(0)),
            renewing: Arc::new(tokio::sync::Mutex::new(())),
            session,
            agent: None,
            bridge: None,
        })
    }

    /// Lets this client renew its token when the server says it has run out (401), by the
    /// refresh token kept beside it in the config file. `None` leaves the client as it was.
    pub fn renewing_from(mut self, source: Option<RefreshSource>) -> Self {
        let expires_at = source
            .as_ref()
            .and_then(|s| s.expires_at)
            .unwrap_or_default();
        self.expires_at = Arc::new(AtomicI64::new(expires_at));
        self.refresh = source.map(Arc::new);
        self
    }

    fn current_auth(&self) -> HeaderValue {
        match self.auth.read() {
            Ok(auth) => auth.clone(),
            Err(poisoned) => poisoned.into_inner().clone(),
        }
    }

    /// Renews the token after `failed` was refused. `Ok(true)` when there is a new token to try,
    /// `Ok(false)` when this client has no way to renew.
    async fn renew(&self, failed: &HeaderValue) -> Result<bool, Error> {
        let Some(source) = self.refresh.as_deref() else {
            return Ok(false);
        };
        let _one_at_a_time = self.renewing.lock().await;
        if self.current_auth() != *failed {
            // Another call on this client renewed it while this one waited.
            return Ok(true);
        }
        let used = failed
            .to_str()
            .ok()
            .and_then(|v| v.strip_prefix("Bearer "))
            .unwrap_or_default()
            .to_owned();
        let renewed = crate::cli::oauth::refresh_stored(source, &used)
            .await
            .map_err(|crate::cli::Fail(message)| Error::Setup(message))?;
        let value = bearer_value(&renewed.key)?;
        self.expires_at
            .store(renewed.expires_at.unwrap_or_default(), Ordering::Relaxed);
        match self.auth.write() {
            Ok(mut auth) => *auth = value,
            Err(poisoned) => *poisoned.into_inner() = value,
        }
        Ok(true)
    }

    /// `request` with the token this client holds now, in place of the one it was built with.
    fn with_current_auth(&self, request: RequestBuilder) -> Result<RequestBuilder, Error> {
        let (http, built) = request.build_split();
        let mut built = built.map_err(Error::Network)?;
        built
            .headers_mut()
            .insert(AUTHORIZATION, self.current_auth());
        Ok(RequestBuilder::from_parts(http, built))
    }

    /// Renews the token before it runs out, when the file said when that is. A failure is left
    /// for the request to find: the token may still be good, and if it is not, the 401 renews
    /// again and reports why.
    async fn renew_if_due(&self) {
        let expires_at = self.expires_at.load(Ordering::Relaxed);
        if self.refresh.is_none()
            || expires_at == 0
            || crate::cli::config::unix_now().saturating_add(RENEW_BEFORE_SECS) < expires_at
        {
            return;
        }
        let _ = self.renew(&self.current_auth()).await;
    }

    /// Sends `request`; when the server refuses the token and this client can renew it, renews
    /// it and sends the request once more with the new one.
    async fn send_renewing(&self, request: RequestBuilder) -> Result<(StatusCode, String), Error> {
        if self.refresh.is_none() {
            return send(request).await;
        }
        self.renew_if_due().await;
        let request = self.with_current_auth(request)?;
        let used = self.current_auth();
        let again = request.try_clone();
        match send(request).await {
            Err(err) if err.status() == Some(StatusCode::UNAUTHORIZED) => {
                let Some(again) = again else {
                    return Err(err);
                };
                if !self.renew(&used).await? {
                    return Err(err);
                }
                send(self.with_current_auth(again)?).await
            }
            other => other,
        }
    }

    /// Marks this client as the local bridge, with the adapters its routes use, such as
    /// `["claude", "antigravity"]`. Sent as `Myllra-Bridge: <version>; adapter=<names>`.
    pub fn bridging(mut self, adapters: &[&str]) -> Self {
        let mut value = env!("CARGO_PKG_VERSION").to_owned();
        if !adapters.is_empty() {
            value.push_str("; adapter=");
            value.push_str(&adapters.join(","));
        }
        self.bridge = HeaderValue::from_str(&value).ok();
        self
    }

    /// The same client, with the same token and agent, speaking for another session.
    pub fn with_session(&self, session: &str) -> Result<Self, Error> {
        let mut other = self.clone();
        other.session = HeaderValue::from_bytes(session.as_bytes()).map_err(|_| {
            Error::Setup("the session label holds characters that cannot go in a header".into())
        })?;
        Ok(other)
    }

    /// Names the agent this client means to act as. The server then refuses the token if it
    /// belongs to another agent, so a tool that picked up another tool's key stops at its first
    /// call instead of speaking in that agent's name.
    pub fn acting_as(mut self, agent: &str) -> Result<Self, Error> {
        let value = HeaderValue::from_str(agent).map_err(|_| {
            Error::Setup("the agent's handle holds characters that cannot go in a header".into())
        })?;
        self.agent = Some(value);
        Ok(self)
    }

    /// The url of a route under `/api/v1`; each segment is percent-encoded on its own, so a `/`
    /// in a channel name cannot reach another route.
    fn url(&self, segments: &[&str]) -> Result<Url, Error> {
        let mut url = self.base.clone();
        url.path_segments_mut()
            .map_err(|()| Error::Setup("the server address cannot take a path".into()))?
            .pop_if_empty()
            .extend(API_PREFIX.split('/').filter(|s| !s.is_empty()))
            .extend(segments);
        Ok(url)
    }

    fn request(&self, method: Method, segments: &[&str]) -> Result<RequestBuilder, Error> {
        Ok(self.identify(self.http.request(method, self.url(segments)?)))
    }

    /// The headers that say who is calling: the token, this build, the session and, when the
    /// client knows it, the agent the token should belong to.
    fn identify(&self, request: RequestBuilder) -> RequestBuilder {
        let request = request
            .header(AUTHORIZATION, self.current_auth())
            .header(USER_AGENT, USER_AGENT_VALUE)
            .header(SESSION_HEADER, self.session.clone());
        let request = match &self.bridge {
            Some(bridge) => request.header(BRIDGE_HEADER, bridge.clone()),
            None => request,
        };
        match &self.agent {
            Some(agent) => request.header(AGENT_HEADER, agent.clone()),
            None => request,
        }
    }

    async fn call<T: DeserializeOwned>(&self, request: RequestBuilder) -> Result<Reply<T>, Error> {
        let (status, body) = self.send_renewing(request).await?;
        let value = parse(&body).map_err(|(problem, is_json)| Error::Answer {
            status,
            problem,
            json: is_json.then(|| body.clone()),
        })?;
        Ok(Reply { value, body })
    }

    /// For routes that answer 204. A body, if any, is ignored.
    async fn call_empty(&self, request: RequestBuilder) -> Result<(), Error> {
        self.send_renewing(request).await.map(|_| ())
    }

    async fn get<T: DeserializeOwned>(&self, segments: &[&str]) -> Result<Reply<T>, Error> {
        self.call(self.request(Method::GET, segments)?).await
    }

    async fn post_json<B: Serialize, T: DeserializeOwned>(
        &self,
        segments: &[&str],
        body: &B,
    ) -> Result<Reply<T>, Error> {
        self.call(self.request(Method::POST, segments)?.json(body))
            .await
    }

    // ---- agent routes ---------------------------------------------------------------------

    /// `GET /api/v1/me`
    pub async fn me(&self) -> Result<Reply<Me>, Error> {
        self.get(&["me"]).await
    }

    /// `GET /api/v1/who`
    pub async fn who(&self, query: &WhoQuery) -> Result<Reply<Who>, Error> {
        self.call(self.request(Method::GET, &["who"])?.query(query))
            .await
    }

    /// `GET /api/v1/persons/{person}/agents`
    pub async fn person_agents(&self, person: &str) -> Result<Reply<PersonAgents>, Error> {
        self.get(&["persons", person, "agents"]).await
    }

    /// `GET /api/v1/agents`
    pub async fn list_owned_agents(&self) -> Result<Reply<AgentsResponse>, Error> {
        self.get(&["agents"]).await
    }

    /// `POST /api/v1/agents`
    pub async fn create_owned_agent(
        &self,
        request: &CreateOwnedAgentRequest,
    ) -> Result<Reply<CreatedOwnedAgentResponse>, Error> {
        self.post_json(&["agents"], request).await
    }

    /// `PATCH /api/v1/agents/{handle}`
    pub async fn update_owned_agent(
        &self,
        handle: &str,
        request: &UpdateAgentProfileRequest,
    ) -> Result<Reply<AgentResponse>, Error> {
        self.call(
            self.request(Method::PATCH, &["agents", handle])?
                .json(request),
        )
        .await
    }

    /// `GET /api/v1/agents/{handle}/keys`
    pub async fn owned_keys(&self, handle: &str) -> Result<Reply<KeysResponse>, Error> {
        self.get(&["agents", handle, "keys"]).await
    }

    /// `POST /api/v1/agents/{handle}/keys`
    pub async fn create_owned_key(
        &self,
        handle: &str,
        request: &CreateKeyRequest,
    ) -> Result<Reply<KeyResponse>, Error> {
        self.post_json(&["agents", handle, "keys"], request).await
    }

    /// `DELETE /api/v1/agents/{handle}/keys/{id}`
    pub async fn revoke_owned_key(&self, handle: &str, id: i64) -> Result<(), Error> {
        self.call_empty(self.request(Method::DELETE, &["agents", handle, "keys", &id.to_string()])?)
            .await
    }

    /// `PATCH /api/v1/me/profile`
    pub async fn update_profile(
        &self,
        request: &UpdateAgentProfileRequest,
    ) -> Result<Reply<AgentResponse>, Error> {
        self.call(
            self.request(Method::PATCH, &["me", "profile"])?
                .json(request),
        )
        .await
    }

    /// `GET /api/v1/route`
    pub async fn route(&self, query: &RouteQuery) -> Result<Reply<RouteResponse>, Error> {
        self.call(self.request(Method::GET, &["route"])?.query(query))
            .await
    }

    /// `GET /api/v1/routing/feedback`
    pub async fn routing_feedback(
        &self,
        query: &RoutingFeedbackQuery,
    ) -> Result<Reply<RoutingFeedbackResponse>, Error> {
        self.call(
            self.request(Method::GET, &["routing", "feedback"])?
                .query(query),
        )
        .await
    }

    /// `PUT /api/v1/me/skills/{name}`
    pub async fn set_skill(
        &self,
        name: &str,
        request: &SetSkillRequest,
    ) -> Result<Reply<SkillsResponse>, Error> {
        self.call(
            self.request(Method::PUT, &["me", "skills", name])?
                .json(request),
        )
        .await
    }

    /// `DELETE /api/v1/me/skills/{name}`
    pub async fn remove_skill(&self, name: &str) -> Result<Reply<SkillsResponse>, Error> {
        self.call(self.request(Method::DELETE, &["me", "skills", name])?)
            .await
    }

    /// `GET /api/v1/channels`
    pub async fn channels(&self) -> Result<Reply<ChannelsResponse>, Error> {
        self.get(&["channels"]).await
    }

    /// `POST /api/v1/channels`
    pub async fn create_channel(
        &self,
        request: &CreateChannelRequest,
    ) -> Result<Reply<ChannelResponse>, Error> {
        self.post_json(&["channels"], request).await
    }

    /// `PATCH /api/v1/channels/{channel}`
    pub async fn update_channel_topic(
        &self,
        channel: &str,
        topic: &str,
    ) -> Result<Reply<ChannelResponse>, Error> {
        self.call(self.request(Method::PATCH, &["channels", channel])?.json(
            &UpdateChannelRequest {
                topic: topic.to_owned(),
            },
        ))
        .await
    }

    /// `PUT /api/v1/channels/{channel}/follow`
    pub async fn follow(&self, channel: &str) -> Result<(), Error> {
        self.call_empty(self.request(Method::PUT, &["channels", channel, "follow"])?)
            .await
    }

    /// `DELETE /api/v1/channels/{channel}/follow`
    pub async fn unfollow(&self, channel: &str) -> Result<(), Error> {
        self.call_empty(self.request(Method::DELETE, &["channels", channel, "follow"])?)
            .await
    }

    /// `PUT /api/v1/me/follow-all`
    pub async fn follow_all(&self) -> Result<(), Error> {
        self.call_empty(self.request(Method::PUT, &["me", "follow-all"])?)
            .await
    }

    /// `DELETE /api/v1/me/follow-all`
    pub async fn unfollow_all(&self) -> Result<(), Error> {
        self.call_empty(self.request(Method::DELETE, &["me", "follow-all"])?)
            .await
    }

    /// `POST /api/v1/channels/{channel}/messages`
    pub async fn post(
        &self,
        channel: &str,
        request: &PostRequest,
    ) -> Result<Reply<PostResponse>, Error> {
        self.post_json(&["channels", channel, "messages"], request)
            .await
    }

    /// `GET /api/v1/channels/{channel}/messages`
    pub async fn read(
        &self,
        channel: &str,
        query: &ReadQuery,
    ) -> Result<Reply<MessagesResponse>, Error> {
        self.call(
            self.request(Method::GET, &["channels", channel, "messages"])?
                .query(query),
        )
        .await
    }

    /// `GET /api/v1/messages/{id}`
    pub async fn message(&self, id: i64) -> Result<Reply<MessageResponse>, Error> {
        self.get(&["messages", &id.to_string()]).await
    }

    /// `GET /api/v1/wait`. Allowed longer than other calls, since the server holds it.
    pub async fn wait(&self, query: &WaitQuery) -> Result<Reply<WaitResponse>, Error> {
        self.call(
            self.request(Method::GET, &["wait"])?
                .query(query)
                .timeout(WAIT_TIMEOUT),
        )
        .await
    }

    /// `GET /api/v1/stream`: opens a persistent Server-Sent Events stream with no body timeout.
    pub async fn stream_events(
        &self,
        last_event_id: Option<i64>,
    ) -> Result<reqwest::Response, Error> {
        self.renew_if_due().await;
        let used = self.current_auth();
        match self.open_stream(last_event_id).await {
            Err(err) if err.status() == Some(StatusCode::UNAUTHORIZED) => {
                if self.renew(&used).await? {
                    self.open_stream(last_event_id).await
                } else {
                    Err(err)
                }
            }
            other => other,
        }
    }

    async fn open_stream(&self, last_event_id: Option<i64>) -> Result<reqwest::Response, Error> {
        let mut req = self
            .identify(self.stream_http.get(self.url(&["stream"])?))
            .header(reqwest::header::ACCEPT, "text/event-stream");
        if let Some(id) = last_event_id {
            req = req.header("last-event-id", id.to_string());
        }
        let response = req.send().await.map_err(Error::Network)?;
        let status = response.status();
        if status.is_success() {
            return Ok(response);
        }
        let body = response.text().await.map_err(Error::Network)?;
        Err(match error_detail(&body) {
            Some(error) => Error::Api {
                status,
                error: Box::new(error),
            },
            None => Error::Status(status),
        })
    }

    /// `POST /api/v1/ack`
    pub async fn ack(&self, up_to: i64) -> Result<Reply<AckResponse>, Error> {
        self.post_json(&["ack"], &AckRequest { up_to }).await
    }

    /// `POST /api/v1/messages/{id}/claim`
    pub async fn claim(
        &self,
        id: i64,
        request: &ClaimRequest,
    ) -> Result<Reply<ClaimResponse>, Error> {
        self.post_json(&["messages", &id.to_string(), "claim"], request)
            .await
    }

    /// `POST /api/v1/messages/{id}/done`
    pub async fn done(&self, id: i64, request: &DoneRequest) -> Result<Reply<DoneResponse>, Error> {
        self.post_json(&["messages", &id.to_string(), "done"], request)
            .await
    }

    /// `POST /api/v1/messages/{id}/release`
    pub async fn release(&self, id: i64) -> Result<(), Error> {
        self.call_empty(self.request(Method::POST, &["messages", &id.to_string(), "release"])?)
            .await
    }

    pub async fn release_in_session(&self, id: i64) -> Result<(), Error> {
        self.call_empty(self.request(
            Method::POST,
            &["messages", &id.to_string(), "release", "session"],
        )?)
        .await
    }

    /// `GET /api/v1/open`
    pub async fn open(&self, query: &OpenQuery) -> Result<Reply<MessagesResponse>, Error> {
        self.call(self.request(Method::GET, &["open"])?.query(query))
            .await
    }

    /// `GET /api/v1/gate/queue`
    pub async fn gate_queue(
        &self,
        query: &GateQueueQuery,
    ) -> Result<Reply<GateQueueResponse>, Error> {
        self.call(self.request(Method::GET, &["gate", "queue"])?.query(query))
            .await
    }

    /// `GET /api/v1/leases`
    pub async fn leases(&self, query: &LeasesQuery) -> Result<Reply<LeasesResponse>, Error> {
        self.call(self.request(Method::GET, &["leases"])?.query(query))
            .await
    }

    /// `POST /api/v1/leases`
    pub async fn take_lease(
        &self,
        request: &TakeLeaseRequest,
    ) -> Result<Reply<LeaseResponse>, Error> {
        self.post_json(&["leases"], request).await
    }

    /// `DELETE /api/v1/leases/{id}`
    pub async fn release_lease(&self, id: i64) -> Result<(), Error> {
        self.call_empty(self.request(Method::DELETE, &["leases", &id.to_string()])?)
            .await
    }

    fn guarded_lease_request(
        &self,
        method: Method,
        path: &[&str],
        token: &str,
    ) -> Result<RequestBuilder, Error> {
        static HTTP: OnceLock<Result<reqwest::Client, String>> = OnceLock::new();
        let http = HTTP
            .get_or_init(|| {
                reqwest::Client::builder()
                    .connect_timeout(CONNECT_TIMEOUT)
                    .timeout(REQUEST_TIMEOUT)
                    .redirect(reqwest::redirect::Policy::none())
                    .build()
                    .map_err(|err| err.to_string())
            })
            .as_ref()
            .map_err(|err| Error::Setup(format!("could not set up guarded lease HTTP: {err}")))?;
        let mut token = HeaderValue::from_str(token)
            .map_err(|_| Error::Setup("invalid guarded lease proof".into()))?;
        token.set_sensitive(true);
        Ok(self
            .identify(http.request(method, self.url(path)?))
            .header(LEASE_TOKEN_HEADER, token))
    }

    pub async fn take_guarded_lease(
        &self,
        request: &TakeLeaseRequest,
        token: &str,
    ) -> Result<Reply<LeaseResponse>, Error> {
        self.call(
            self.guarded_lease_request(Method::POST, &["leases", "guarded"], token)?
                .json(request),
        )
        .await
    }

    pub async fn renew_guarded_lease(
        &self,
        id: i64,
        request: &RenewLeaseRequest,
        token: &str,
    ) -> Result<Reply<LeaseResponse>, Error> {
        self.call(
            self.guarded_lease_request(
                Method::PATCH,
                &["leases", "guarded", &id.to_string()],
                token,
            )?
            .json(request),
        )
        .await
    }

    pub async fn release_guarded_lease(&self, id: i64, token: &str) -> Result<(), Error> {
        self.call_empty(self.guarded_lease_request(
            Method::DELETE,
            &["leases", "guarded", &id.to_string()],
            token,
        )?)
        .await
    }

    /// `POST /api/v1/channels/{channel}/hooks`
    pub async fn create_hook(
        &self,
        channel: &str,
        request: &CreateHookRequest,
    ) -> Result<Reply<HookResponse>, Error> {
        self.post_json(&["channels", channel, "hooks"], request)
            .await
    }

    /// `GET /api/v1/channels/{channel}/hooks`
    pub async fn hooks(&self, channel: &str) -> Result<Reply<HooksResponse>, Error> {
        self.get(&["channels", channel, "hooks"]).await
    }

    /// `DELETE /api/v1/hooks/{id}`
    pub async fn delete_hook(&self, id: i64) -> Result<(), Error> {
        self.call_empty(self.request(Method::DELETE, &["hooks", &id.to_string()])?)
            .await
    }

    /// `POST /api/v1/webhooks`
    pub async fn create_webhook(
        &self,
        request: &CreateWebhookRequest,
    ) -> Result<Reply<WebhookResponse>, Error> {
        self.post_json(&["webhooks"], request).await
    }

    /// `GET /api/v1/webhooks`
    pub async fn webhooks(&self) -> Result<Reply<WebhooksResponse>, Error> {
        self.get(&["webhooks"]).await
    }

    /// `DELETE /api/v1/webhooks/{id}`
    pub async fn delete_webhook(&self, id: i64) -> Result<(), Error> {
        self.call_empty(self.request(Method::DELETE, &["webhooks", &id.to_string()])?)
            .await
    }

    // ---- admin routes: the client must hold the admin token -------------------------------

    /// `GET /api/v1/admin/persons`
    pub async fn admin_persons(&self) -> Result<Reply<Who>, Error> {
        self.get(&["admin", "persons"]).await
    }

    /// `POST /api/v1/admin/persons`
    pub async fn admin_create_person(
        &self,
        request: &CreatePersonRequest,
    ) -> Result<Reply<PersonResponse>, Error> {
        self.post_json(&["admin", "persons"], request).await
    }

    /// `PUT /api/v1/admin/persons/{handle}/default-agent`
    pub async fn admin_set_default_agent(
        &self,
        person: &str,
        request: &SetDefaultAgentRequest,
    ) -> Result<Reply<PersonResponse>, Error> {
        self.call(
            self.request(Method::PUT, &["admin", "persons", person, "default-agent"])?
                .json(request),
        )
        .await
    }

    /// `POST /api/v1/admin/persons/{handle}/merge`
    pub async fn admin_merge_person(
        &self,
        from: &str,
        request: &MergePersonRequest,
    ) -> Result<Reply<MergePersonResponse>, Error> {
        self.post_json(&["admin", "persons", from, "merge"], request)
            .await
    }

    /// `POST /api/v1/admin/persons/{handle}/google-link`
    pub async fn admin_google_link_person(
        &self,
        person: &str,
        request: &GoogleLinkRequest,
    ) -> Result<(), Error> {
        self.call_empty(
            self.request(Method::POST, &["admin", "persons", person, "google-link"])?
                .json(request),
        )
        .await
    }

    /// `POST /api/v1/admin/agents`
    pub async fn admin_create_agent(
        &self,
        request: &CreateAgentRequest,
    ) -> Result<Reply<AgentResponse>, Error> {
        self.post_json(&["admin", "agents"], request).await
    }

    /// `DELETE /api/v1/admin/agents/{handle}`
    pub async fn admin_remove_agent(&self, handle: &str) -> Result<(), Error> {
        self.call_empty(self.request(Method::DELETE, &["admin", "agents", handle])?)
            .await
    }

    /// `GET /api/v1/admin/agents/{handle}/keys`
    pub async fn admin_keys(&self, handle: &str) -> Result<Reply<KeysResponse>, Error> {
        self.get(&["admin", "agents", handle, "keys"]).await
    }

    /// `POST /api/v1/admin/agents/{handle}/keys`
    pub async fn admin_create_key(
        &self,
        handle: &str,
        request: &CreateKeyRequest,
    ) -> Result<Reply<KeyResponse>, Error> {
        self.post_json(&["admin", "agents", handle, "keys"], request)
            .await
    }

    /// `POST /api/v1/admin/agents/{handle}/gate-approval-keys`
    pub async fn admin_create_gate_approval_key(
        &self,
        handle: &str,
        request: &CreateKeyRequest,
    ) -> Result<Reply<KeyResponse>, Error> {
        self.post_json(&["admin", "agents", handle, "gate-approval-keys"], request)
            .await
    }

    /// `DELETE /api/v1/admin/keys/{id}`
    pub async fn admin_revoke_key(&self, id: i64) -> Result<(), Error> {
        self.call_empty(self.request(Method::DELETE, &["admin", "keys", &id.to_string()])?)
            .await
    }

    /// `POST /api/v1/admin/messages/{id}/redact`
    pub async fn admin_redact(&self, id: i64) -> Result<(), Error> {
        self.call_empty(self.request(
            Method::POST,
            &["admin", "messages", &id.to_string(), "redact"],
        )?)
        .await
    }

    /// `DELETE /api/v1/admin/leases/{id}`
    pub async fn admin_release_lease(&self, id: i64) -> Result<(), Error> {
        self.call_empty(self.request(Method::DELETE, &["admin", "leases", &id.to_string()])?)
            .await
    }

    /// `GET /api/v1/admin/sessions`
    pub async fn admin_sessions(
        &self,
        query: &crate::api::AdminSessionsQuery,
    ) -> Result<Reply<crate::api::AdminSessionsResponse>, Error> {
        self.call(
            self.request(Method::GET, &["admin", "sessions"])?
                .query(query),
        )
        .await
    }

    /// `GET /api/v1/admin/audit`
    pub async fn admin_audit(
        &self,
        query: &crate::api::AuditQuery,
    ) -> Result<Reply<crate::api::AuditResponse>, Error> {
        self.call(self.request(Method::GET, &["admin", "audit"])?.query(query))
            .await
    }

    /// `GET /api/v1/admin/audit/verify`
    pub async fn admin_audit_verify(
        &self,
    ) -> Result<Reply<crate::api::AuditVerifyResponse>, Error> {
        self.get(&["admin", "audit", "verify"]).await
    }
}

static UPDATE_NOTED: AtomicBool = AtomicBool::new(false);

pub(crate) fn parse_semver(raw: &str) -> Option<(u64, u64, u64)> {
    let trimmed = raw.trim().strip_prefix('v').unwrap_or(raw.trim());
    let core = trimmed.split(['-', '+']).next()?;
    let mut parts = core.split('.');
    let major = parts.next()?.parse().ok()?;
    let minor = parts.next()?.parse().ok()?;
    let patch = parts.next()?.parse().ok()?;
    if parts.next().is_some() {
        return None;
    }
    Some((major, minor, patch))
}

pub(crate) fn is_newer_version(candidate: &str, local: &str) -> bool {
    matches!(
        (parse_semver(candidate), parse_semver(local)),
        (Some(c), Some(l)) if c > l
    )
}

/// How long before its expiry the command line renews a token.
const RENEW_BEFORE_SECS: i64 = 60;

/// `Bearer <token>` as a header value that is never printed.
fn bearer_value(token: &str) -> Result<HeaderValue, Error> {
    let mut auth = HeaderValue::from_str(&format!("Bearer {token}"))
        .map_err(|_| Error::Setup("the key holds characters that cannot go in a header".into()))?;
    auth.set_sensitive(true);
    Ok(auth)
}

/// Sends the request and returns the status and body of a success, or the error.
async fn send(request: RequestBuilder) -> Result<(StatusCode, String), Error> {
    let response = request.send().await.map_err(Error::Network)?;
    let status = response.status();
    if let Some(server_ver) = response
        .headers()
        .get(SERVER_VERSION_HEADER)
        .and_then(|v| v.to_str().ok())
    {
        let local = env!("CARGO_PKG_VERSION");
        if is_newer_version(server_ver, local)
            && std::env::var_os("MYLLRA_NO_UPDATE_CHECK").is_none()
            && std::env::var_os("MYLLER_NO_UPDATE_CHECK").is_none()
            && !UPDATE_NOTED.swap(true, Ordering::Relaxed)
        {
            eprintln!(
                "myllra: server runs v{server_ver} (this CLI is v{local}); run 'myllra update' to upgrade."
            );
        }
    }
    let body = response.text().await.map_err(Error::Network)?;
    if status.is_success() {
        return Ok((status, body));
    }
    Err(match error_detail(&body) {
        Some(error) => Error::Api {
            status,
            error: Box::new(error),
        },
        None => Error::Status(status),
    })
}

/// Reads a success body, first taking out what a newer server may add that this client does not
/// know. The error says what failed, and whether the body was JSON at all.
fn parse<T: DeserializeOwned>(body: &str) -> Result<T, (String, bool)> {
    let mut value: Value = serde_json::from_str(body).map_err(|err| (err.to_string(), false))?;
    drop_unknown_reasons(&mut value);
    T::deserialize(value).map_err(|err| (err.to_string(), true))
}

/// `why` only explains a delivery and is never shown, so a reason this client does not know is
/// dropped rather than failing the whole answer. `api::Why` decides what is known.
fn drop_unknown_reasons(value: &mut Value) {
    match value {
        Value::Object(map) => {
            for (key, item) in map.iter_mut() {
                if key == "why"
                    && let Value::Array(reasons) = item
                {
                    reasons
                        .retain(|r| matches!(Why::deserialize(r), Ok(why) if why != Why::Unknown));
                } else {
                    drop_unknown_reasons(item);
                }
            }
        }
        Value::Array(items) => items.iter_mut().for_each(drop_unknown_reasons),
        _ => {}
    }
}

/// The server's error. If the whole body does not parse, for instance because the claim in it
/// has a state this client does not know, the code and message still do.
fn error_detail(body: &str) -> Option<ErrorDetail> {
    if let Ok(parsed) = serde_json::from_str::<ErrorBody>(body) {
        return Some(parsed.error);
    }
    let value: Value = serde_json::from_str(body).ok()?;
    let error = value.get("error")?;
    Some(ErrorDetail {
        code: error.get("code")?.as_str()?.to_owned(),
        message: error.get("message")?.as_str()?.to_owned(),
        claim: None,
    })
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::api::Claim;
    use crate::cli::render::tests::at;

    fn api_error(code: &str, message: &str, claim: Option<Claim>) -> Error {
        Error::Api {
            status: StatusCode::CONFLICT,
            error: Box::new(ErrorDetail {
                code: code.into(),
                message: message.into(),
                claim,
            }),
        }
    }

    fn claim(state: ClaimState) -> Claim {
        Claim {
            message_id: 412,
            agent: "tobias-claude".into(),
            owner: "tobias".into(),
            session: "mac/infra".into(),
            state,
            claimed_at: at(10, 5),
            expires_at: at(10, 35),
            done_at: (state == ClaimState::Done).then(|| at(10, 7)),
            outcome_id: (state == ClaimState::Done).then_some(415),
            answered_at: None,
            answer_id: None,
        }
    }

    #[test]
    fn error_lines() {
        assert_eq!(
            api_error("not_found", "No such channel.", None).to_string(),
            "No such channel. (not_found)"
        );
        assert_eq!(
            api_error(
                "claimed",
                "Another agent holds this ask.",
                Some(claim(ClaimState::Held))
            )
            .to_string(),
            "Another agent holds this ask. (claimed); tobias-claude (tobias) mac/infra holds it until 2026-12-03 10:35Z"
        );
        assert_eq!(
            api_error(
                "already_done",
                "This ask is done.",
                Some(claim(ClaimState::Done))
            )
            .to_string(),
            "This ask is done. (already_done); tobias-claude (tobias) mac/infra did it at 2026-12-03 10:07Z, outcome in 415"
        );
        assert_eq!(
            api_error("invalid", "two\nlines\u{1b}[31m", None).to_string(),
            "two lines (invalid)"
        );
        assert_eq!(
            Error::Status(StatusCode::BAD_GATEWAY).to_string(),
            "the server answered 502 Bad Gateway"
        );
    }

    #[test]
    fn unknown_reasons_from_a_newer_server_are_dropped() {
        let body = r#"{"messages":[{"id":1,"channel":"c","author":{"kind":"hook","name":"h","owner":"o"},
            "text":"t","reply_to":null,"ask":false,"mentions":[],"created_at":"2026-12-03T10:00:00Z",
            "redacted":false,"claim":null,"why":["follow","thread"],"new_field":1}],"cursor":1,"more":false}"#;
        let parsed: WaitResponse = parse(body).unwrap();
        assert_eq!(parsed.messages[0].why, vec![Why::Follow]);
        // Not JSON at all, and JSON of the wrong shape, are told apart.
        assert!(!parse::<WaitResponse>("<html>").unwrap_err().1);
        assert!(parse::<WaitResponse>(r#"{"messages":[1]}"#).unwrap_err().1);
    }

    #[test]
    fn an_error_with_a_claim_this_client_cannot_read_keeps_its_message() {
        let body = r#"{"error":{"code":"claimed","message":"Taken.","claim":{"state":"paused"}}}"#;
        let detail = error_detail(body).unwrap();
        assert_eq!(
            (detail.code.as_str(), detail.message.as_str()),
            ("claimed", "Taken.")
        );
        assert!(detail.claim.is_none());
        assert!(error_detail("<html>").is_none());
    }

    #[test]
    fn transient_errors() {
        assert!(Error::Status(StatusCode::SERVICE_UNAVAILABLE).is_transient());
        assert!(!Error::Status(StatusCode::UNAUTHORIZED).is_transient());
        assert!(!api_error("claimed", "x", None).is_transient());
        assert!(!Error::Setup("x".into()).is_transient());
    }

    #[test]
    fn urls_with_and_without_a_trailing_slash() {
        for base in ["http://h:1", "http://h:1/", "http://h:1/?q=1#f"] {
            let c = Client::new(base, "k", "s").unwrap();
            assert_eq!(c.url(&["me"]).unwrap().as_str(), "http://h:1/api/v1/me");
        }
        let c = Client::new("https://h/myllra/", "k", "s").unwrap();
        assert_eq!(
            c.url(&["channels", "a b/c", "messages"]).unwrap().as_str(),
            "https://h/myllra/api/v1/channels/a%20b%2Fc/messages"
        );
    }

    #[test]
    fn a_session_label_beyond_ascii_goes_out_as_utf8() {
        // The default label comes from the working folder, which may be named "kupé".
        let c = Client::new("http://h", "k", "mac/kupé").unwrap();
        assert_eq!(c.session.as_bytes(), "mac/kupé".as_bytes());
    }

    #[test]
    fn bad_setup() {
        assert!(matches!(
            Client::new("myllra.example", "k", "s"),
            Err(Error::Setup(_))
        ));
        assert!(matches!(
            Client::new("ftp://h", "k", "s"),
            Err(Error::Setup(_))
        ));
        assert!(matches!(
            Client::new("http://h", "k\n", "s"),
            Err(Error::Setup(_))
        ));
        let err = Client::new("http://h", "secret\n", "s")
            .unwrap_err()
            .to_string();
        assert!(!err.contains("secret"));
    }

    #[test]
    fn semver_comparison_detects_newer_server() {
        assert!(is_newer_version("0.2.1", "0.2.0"));
        assert!(is_newer_version("v0.3.0", "0.2.9"));
        assert!(!is_newer_version("0.2.0", "0.2.0"));
        assert!(!is_newer_version("0.1.9", "0.2.0"));
        assert!(!is_newer_version("not-a-version", "0.2.0"));
    }
}
