//! Google Workspace OAuth 2.1 broker (RFC 8414 metadata, RFC 7591 dynamic client registration,
//! PKCE authorization code + refresh token rotation with reuse detection) and self-service
//! human-owned agent portal.

use std::sync::{Arc, OnceLock};
use std::time::{Duration, Instant};

use axum::Json;
use axum::body::Bytes;
use axum::http::header::{
    CACHE_CONTROL, CONTENT_SECURITY_POLICY, CONTENT_TYPE, COOKIE, LOCATION, SET_COOKIE,
};
use axum::http::{HeaderMap, HeaderValue, StatusCode};
use axum::response::{IntoResponse, Redirect, Response};
use base64::Engine;
use base64::engine::general_purpose::{STANDARD, URL_SAFE_NO_PAD};
use chrono::{DateTime, Utc};
use serde::{Deserialize, Serialize};
use serde_json::{Value, json};
use sha2::{Digest, Sha256};
use sqlx::{PgConnection, PgPool};
use subtle::ConstantTimeEq;
use tokio::sync::Mutex;

use crate::api::GoogleLinkRequest;

use super::actor::{Actor, write_audit};
use super::auth::{self, Admin};
use super::error::{ApiError, ApiResult, is_unique_violation};
use super::mentions::is_handle;
use super::oauth::{
    self, Jwk, Jwks, JwtVerifyError, ProtectedResourceMetadata, check_email_domain, email_domain,
};
use super::ops::{messages, person_asks};
use super::rules::{self, MAX_DESCRIPTION_CHARS, MAX_KIND_CHARS, MAX_LABEL_CHARS, MAX_NAME_CHARS};
use super::state::AppState;
use super::tokens;

pub const DEFAULT_GOOGLE_ISSUER_URL: &str = "https://accounts.google.com";
pub const DEFAULT_GOOGLE_AUTH_URL: &str = "https://accounts.google.com/o/oauth2/v2/auth";
pub const DEFAULT_GOOGLE_TOKEN_URL: &str = "https://oauth2.googleapis.com/token";
pub const DEFAULT_GOOGLE_JWKS_URL: &str = "https://www.googleapis.com/oauth2/v3/certs";

const OAUTH_CLIENT_PREFIX: &str = "myllra_cl_";
const OAUTH_CODE_PREFIX: &str = "myllra_oc_";
const OAUTH_ACCESS_PREFIX: &str = "myllra_oa_";
const OAUTH_REFRESH_PREFIX: &str = "myllra_or_";
const SESSION_COOKIE_NAME: &str = "myllra_session";
/// The portal's cookie before the rename, still taken so a signed-in portal stays signed in.
const LEGACY_SESSION_COOKIE_NAME: &str = "myller_session";
const PORTAL_BINDING_COOKIE_NAME: &str = "myllra_portal_login";
const SECURE_PORTAL_BINDING_COOKIE_NAME: &str = "__Host-myllra_portal_login";

const JWKS_TTL: Duration = Duration::from_secs(300);
const CLOCK_SKEW_SECS: i64 = 30;
const HANDLES_LOCK: i64 = 7_586_002;
const FLOW_TTL_MINS: i64 = 10;
const LINK_TTL_MINS: i64 = 15;
const LINK_CODE_PREFIX: &str = "myllra_link_";
const AUTH_CODE_TTL_MINS: i64 = 5;
/// How long the page where a person picks an agent stays good.
const CHOICE_TTL_MINS: i64 = 10;
const ACCESS_TOKEN_TTL_SECS: i64 = 3600;
const REFRESH_TOKEN_TTL_DAYS: i64 = 30;
const SESSION_TTL_HOURS: i64 = 12;

const PORTAL_CSP: &str = super::landing::LANDING_CSP;

#[derive(Clone)]
pub struct GoogleOAuthConfig {
    pub client_id: String,
    pub client_secret: Option<String>,
    pub allowed_domains: Vec<String>,
    pub auto_provision: bool,
    pub issuer_url: String,
    pub auth_url: String,
    pub token_url: String,
    pub jwks_url: String,
    pub public_url: String,
}

impl std::fmt::Debug for GoogleOAuthConfig {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.debug_struct("GoogleOAuthConfig")
            .field("client_id", &self.client_id)
            .field(
                "client_secret",
                &self.client_secret.as_ref().map(|_| "[hidden]"),
            )
            .field("allowed_domains", &self.allowed_domains)
            .field("auto_provision", &self.auto_provision)
            .field("issuer_url", &self.issuer_url)
            .field("auth_url", &self.auth_url)
            .field("token_url", &self.token_url)
            .field("jwks_url", &self.jwks_url)
            .field("public_url", &self.public_url)
            .finish()
    }
}

#[derive(Debug, Default)]
struct JwksCache {
    keys: Vec<Jwk>,
    fetched_at: Option<Instant>,
}

pub struct GoogleOAuthBroker {
    pub cfg: GoogleOAuthConfig,
    http: reqwest::Client,
    jwks_cache: Mutex<JwksCache>,
}

pub type SharedGoogleOAuth = Arc<GoogleOAuthBroker>;

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq)]
pub struct AuthorizationServerMetadata {
    pub issuer: String,
    pub authorization_endpoint: String,
    pub token_endpoint: String,
    pub registration_endpoint: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub cli_callback_endpoint: Option<String>,
    pub response_types_supported: Vec<String>,
    pub grant_types_supported: Vec<String>,
    pub code_challenge_methods_supported: Vec<String>,
    pub token_endpoint_auth_methods_supported: Vec<String>,
    pub scopes_supported: Vec<String>,
}

#[derive(Debug, Deserialize)]
pub struct RegisterClientRequest {
    #[serde(default)]
    pub client_name: Option<String>,
    #[serde(default)]
    pub redirect_uris: Vec<String>,
    #[serde(default)]
    pub token_endpoint_auth_method: Option<String>,
    #[serde(default)]
    pub grant_types: Option<Vec<String>>,
    #[serde(default)]
    pub response_types: Option<Vec<String>>,
}

#[derive(Debug, Serialize, Deserialize)]
pub struct RegisterClientResponse {
    pub client_id: String,
    pub client_name: String,
    pub redirect_uris: Vec<String>,
    pub token_endpoint_auth_method: String,
    pub grant_types: Vec<String>,
    pub response_types: Vec<String>,
}

#[derive(Debug, Deserialize)]
pub struct AuthorizeQuery {
    #[serde(default)]
    pub response_type: Option<String>,
    #[serde(default)]
    pub client_id: Option<String>,
    #[serde(default)]
    pub redirect_uri: Option<String>,
    #[serde(default)]
    pub code_challenge: Option<String>,
    #[serde(default)]
    pub code_challenge_method: Option<String>,
    #[serde(default)]
    pub state: Option<String>,
    #[serde(default)]
    pub scope: Option<String>,
    #[serde(default)]
    pub resource: Option<String>,
    /// The handle of one of the signing-in person's own agents that the client wants to act as.
    /// A code goes straight to the CLI (a loopback `redirect_uri`); any other client, the
    /// copy-code page `/oauth/cli-callback` included, gets it only once the person has confirmed it on a page after Google, since
    /// anyone may register a client. Without it, a person with more than one agent picks one on
    /// that page.
    #[serde(default)]
    pub requested_agent: Option<String>,
}

#[derive(Debug, Deserialize)]
pub struct CallbackQuery {
    #[serde(default)]
    pub code: Option<String>,
    #[serde(default)]
    pub state: Option<String>,
    #[serde(default)]
    pub error: Option<String>,
    #[serde(default)]
    pub error_description: Option<String>,
}

#[derive(Debug, Default, Deserialize)]
pub struct TokenRequest {
    #[serde(default)]
    pub grant_type: String,
    #[serde(default)]
    pub code: Option<String>,
    #[serde(default)]
    pub redirect_uri: Option<String>,
    #[serde(default)]
    pub client_id: Option<String>,
    #[serde(default)]
    pub code_verifier: Option<String>,
    #[serde(default)]
    pub refresh_token: Option<String>,
    #[serde(default)]
    pub resource: Option<String>,
    #[serde(default)]
    pub scope: Option<String>,
}

#[derive(Debug, Serialize, Deserialize)]
pub struct TokenResponse {
    pub access_token: String,
    pub token_type: String,
    pub expires_in: i64,
    pub refresh_token: String,
    pub scope: String,
}

#[derive(Debug)]
pub struct OAuthError {
    status: StatusCode,
    error: &'static str,
    description: String,
    /// The callback sends this one back to the client's `redirect_uri` (RFC 6749 §4.1.2.1)
    /// rather than showing it as JSON in the browser, so the client hears of it at once.
    to_client: bool,
}

impl OAuthError {
    fn new(status: StatusCode, error: &'static str, description: impl Into<String>) -> Self {
        Self {
            status,
            error,
            description: description.into(),
            to_client: false,
        }
    }

    fn bad_request(error: &'static str, description: impl Into<String>) -> Self {
        Self::new(StatusCode::BAD_REQUEST, error, description)
    }

    fn forbidden(error: &'static str, description: impl Into<String>) -> Self {
        Self::new(StatusCode::FORBIDDEN, error, description)
    }

    fn server_error(description: impl Into<String>) -> Self {
        Self::new(
            StatusCode::INTERNAL_SERVER_ERROR,
            "server_error",
            description,
        )
    }

    fn unavailable(description: impl Into<String>) -> Self {
        Self::new(
            StatusCode::BAD_GATEWAY,
            "temporarily_unavailable",
            description,
        )
    }

    fn for_client(mut self) -> Self {
        self.to_client = true;
        self
    }
}

impl IntoResponse for OAuthError {
    fn into_response(self) -> Response {
        (
            self.status,
            Json(json!({
                "error": self.error,
                "error_description": self.description,
            })),
        )
            .into_response()
    }
}

impl From<ApiError> for OAuthError {
    fn from(err: ApiError) -> Self {
        let code = match err.status {
            StatusCode::FORBIDDEN => "access_denied",
            StatusCode::UNAUTHORIZED => "invalid_grant",
            StatusCode::SERVICE_UNAVAILABLE => "temporarily_unavailable",
            StatusCode::INTERNAL_SERVER_ERROR => "server_error",
            _ => "invalid_request",
        };
        Self::new(err.status, code, err.message)
    }
}

impl From<sqlx::Error> for OAuthError {
    fn from(err: sqlx::Error) -> Self {
        ApiError::from(err).into()
    }
}

#[derive(Debug, Deserialize)]
struct GoogleTokenResponse {
    #[serde(default)]
    id_token: Option<String>,
}

#[derive(sqlx::FromRow)]
struct FlowRow {
    flow_kind: String,
    client_id: Option<String>,
    redirect_uri: Option<String>,
    client_state: Option<String>,
    code_challenge: Option<String>,
    resource: Option<String>,
    scopes: Value,
    google_verifier: String,
    nonce: String,
    expires_at: DateTime<Utc>,
    requested_agent: Option<String>,
}

/// A pick the person has yet to make on the page after Google (`oauth_agent_choices`).
#[derive(sqlx::FromRow)]
struct ChoiceRow {
    csrf_token: String,
    client_id: String,
    redirect_uri: String,
    client_state: Option<String>,
    code_challenge: String,
    resource: Option<String>,
    scopes: Value,
    person_id: i64,
    expires_at: DateTime<Utc>,
}

/// One of the person's agents on the page where they pick one.
#[derive(sqlx::FromRow)]
struct ChoiceAgentRow {
    handle: String,
    name: String,
    kind: String,
    description: String,
    is_default: bool,
}

/// What a client asked for at `/oauth/authorize`, kept until it gets its code.
struct Grant {
    client_id: String,
    redirect_uri: String,
    client_state: Option<String>,
    code_challenge: String,
    resource: Option<String>,
    scopes: Value,
}

/// Which agent a sign-in asks for.
enum Want {
    /// The portal: a person, no agent.
    Nothing,
    /// The client named no agent.
    Any,
    /// The client named this one (`requested_agent`). With `confirm`, the person sees it picked
    /// on the page and presses Continue before any code is issued: the code goes to a client that
    /// is not the CLI, and anyone may register one ([`is_cli_redirect`]).
    Named { handle: String, confirm: bool },
}

/// Which agent a sign-in got.
enum Resolved {
    Nothing,
    Agent {
        id: i64,
        handle: String,
        via: &'static str,
    },
    /// The person picks on a page: more than one to pick from and none named, or one named that
    /// they are to confirm (`named`, picked to begin with).
    Choose {
        agents: Vec<ChoiceAgentRow>,
        named: Option<String>,
    },
}

struct SignedIn {
    person_id: i64,
    person_handle: String,
    /// The person's name as Myllra has it, which the audit log and the page use for them.
    person_name: String,
    agent: Resolved,
}

/// How a sign-in came to its agent, in the `oauth.agent_choice` audit entry.
const VIA_REQUESTED: &str = "requested_agent";
const VIA_PICKER: &str = "picker";
const VIA_DEFAULT: &str = "default";

#[derive(sqlx::FromRow)]
struct AuthCodeRow {
    client_id: String,
    redirect_uri: String,
    code_challenge: String,
    resource: Option<String>,
    person_id: i64,
    agent_id: i64,
    scopes: Value,
    expires_at: DateTime<Utc>,
}

#[derive(sqlx::FromRow)]
struct RefreshTokenRow {
    id: i64,
    family_id: String,
    client_id: String,
    person_id: i64,
    agent_id: i64,
    scopes: Value,
    refresh_expires_at: DateTime<Utc>,
    revoked_at: Option<DateTime<Utc>>,
}

#[derive(sqlx::FromRow)]
struct PersonRow {
    id: i64,
    handle: String,
    name: String,
    removed_at: Option<DateTime<Utc>>,
    partner_org_id: Option<i64>,
}

enum GoogleLogin {
    Ready(SignedIn),
    NeedsLink { handle: String, code: String },
}

#[derive(sqlx::FromRow)]
struct WebSessionRow {
    token_hash: Vec<u8>,
    person_id: i64,
    person_handle: String,
    person_name: String,
    person_email: Option<String>,
    own_channel: String,
    csrf_token: String,
}

#[derive(sqlx::FromRow)]
struct PortalAgentRow {
    id: i64,
    handle: String,
    name: String,
    kind: String,
    description: String,
    is_default: bool,
    scopes: Vec<String>,
    last_seen_at: Option<DateTime<Utc>>,
    removed_at: Option<DateTime<Utc>>,
}

#[derive(sqlx::FromRow)]
struct PortalKeyRow {
    agent_id: i64,
    prefix: String,
    label: String,
    created_at: DateTime<Utc>,
    last_used_at: Option<DateTime<Utc>>,
    revoked_at: Option<DateTime<Utc>>,
    expires_at: Option<DateTime<Utc>>,
}

#[derive(Debug)]
struct VerifiedGoogleId {
    issuer: String,
    subject: String,
    email: String,
    name: Option<String>,
}

impl GoogleOAuthBroker {
    pub fn new(cfg: GoogleOAuthConfig) -> anyhow::Result<Self> {
        let http = reqwest::Client::builder()
            .timeout(Duration::from_secs(10))
            .connect_timeout(Duration::from_secs(5))
            .user_agent(concat!("myllra/", env!("CARGO_PKG_VERSION")))
            .build()?;
        Ok(Self {
            cfg,
            http,
            jwks_cache: Mutex::new(JwksCache::default()),
        })
    }

    pub fn cookie_secure(&self) -> bool {
        self.cfg.public_url.starts_with("https://")
    }

    /// This server's copy-code page for `myllra login --oauth --no-browser`.
    fn cli_callback_url(&self) -> String {
        format!("{}/oauth/cli-callback", self.cfg.public_url)
    }

    pub fn authorization_server_metadata(&self) -> AuthorizationServerMetadata {
        AuthorizationServerMetadata {
            issuer: self.cfg.public_url.clone(),
            authorization_endpoint: format!("{}/oauth/authorize", self.cfg.public_url),
            token_endpoint: format!("{}/oauth/token", self.cfg.public_url),
            registration_endpoint: format!("{}/oauth/register", self.cfg.public_url),
            cli_callback_endpoint: Some(self.cli_callback_url()),
            response_types_supported: vec!["code".into()],
            grant_types_supported: vec!["authorization_code".into(), "refresh_token".into()],
            code_challenge_methods_supported: vec!["S256".into()],
            token_endpoint_auth_methods_supported: vec!["none".into()],
            scopes_supported: auth::known_scopes(),
        }
    }

    pub fn protected_resource_metadata(&self) -> ProtectedResourceMetadata {
        ProtectedResourceMetadata {
            resource: format!("{}/mcp", self.cfg.public_url),
            authorization_servers: vec![self.cfg.public_url.clone()],
            scopes_supported: auth::known_scopes(),
            bearer_methods_supported: vec!["header".into()],
        }
    }

    async fn jwks(&self, force_refresh: bool) -> Result<Vec<Jwk>, OAuthError> {
        {
            let cache = self.jwks_cache.lock().await;
            if !force_refresh
                && !cache.keys.is_empty()
                && cache.fetched_at.is_some_and(|t| t.elapsed() < JWKS_TTL)
            {
                return Ok(cache.keys.clone());
            }
        }
        let resp = self
            .http
            .get(&self.cfg.jwks_url)
            .send()
            .await
            .map_err(|err| {
                tracing::warn!(error = %err, "failed to fetch Google OAuth JWKS");
                OAuthError::unavailable("Could not reach the Google JWKS endpoint.")
            })?;
        if !resp.status().is_success() {
            return Err(OAuthError::unavailable(
                "Google JWKS endpoint returned an error.",
            ));
        }
        let jwks: Jwks = resp.json().await.map_err(|err| {
            tracing::warn!(error = %err, "invalid Google JWKS JSON");
            OAuthError::unavailable("Google JWKS endpoint returned invalid JSON.")
        })?;
        let mut cache = self.jwks_cache.lock().await;
        cache.keys = jwks.keys.clone();
        cache.fetched_at = Some(Instant::now());
        Ok(jwks.keys)
    }

    async fn exchange_google_code(
        &self,
        code: &str,
        google_verifier: &str,
    ) -> Result<String, OAuthError> {
        let callback_url = format!("{}/oauth/callback", self.cfg.public_url);
        let mut form: Vec<(&str, &str)> = vec![
            ("grant_type", "authorization_code"),
            ("code", code),
            ("client_id", &self.cfg.client_id),
            ("redirect_uri", &callback_url),
            ("code_verifier", google_verifier),
        ];
        if let Some(secret) = self.cfg.client_secret.as_deref() {
            form.push(("client_secret", secret));
        }
        let resp = self
            .http
            .post(&self.cfg.token_url)
            .form(&form)
            .send()
            .await
            .map_err(|err| {
                tracing::warn!(error = %err, "Google token exchange request failed");
                OAuthError::unavailable("Could not reach the Google token endpoint.")
            })?;
        if !resp.status().is_success() {
            return Err(OAuthError::bad_request(
                "invalid_grant",
                "Google rejected the authorization code.",
            ));
        }
        let body: GoogleTokenResponse = resp
            .json()
            .await
            .map_err(|_| OAuthError::unavailable("Google token endpoint returned invalid JSON."))?;
        body.id_token.filter(|t| !t.is_empty()).ok_or_else(|| {
            OAuthError::bad_request("invalid_grant", "Google token response lacked an id_token.")
        })
    }

    async fn verify_id_token(
        &self,
        id_token: &str,
        expected_nonce: &str,
    ) -> Result<VerifiedGoogleId, OAuthError> {
        let keys = self.jwks(false).await?;
        let payload = match oauth::verify_jwt_with_keys(id_token, &keys) {
            Ok(payload) => payload,
            Err(JwtVerifyError::SignatureMiss) => {
                let fresh = self.jwks(true).await?;
                match oauth::verify_jwt_with_keys(id_token, &fresh) {
                    Ok(payload) => payload,
                    Err(_) => {
                        return Err(OAuthError::bad_request(
                            "invalid_grant",
                            "Google id_token signature could not be verified.",
                        ));
                    }
                }
            }
            Err(JwtVerifyError::Invalid(err)) => return Err(err.into()),
        };
        validate_google_id_claims(&payload, &self.cfg, expected_nonce)
    }

    fn build_google_authorize_url(
        &self,
        flow_id: &str,
        nonce: &str,
        google_verifier: &str,
    ) -> Result<String, OAuthError> {
        let mut url = reqwest::Url::parse(&self.cfg.auth_url)
            .map_err(|_| OAuthError::server_error("Configured Google auth URL is invalid."))?;
        let callback_url = format!("{}/oauth/callback", self.cfg.public_url);
        let challenge = s256_challenge(google_verifier);
        {
            let mut pairs = url.query_pairs_mut();
            pairs.append_pair("client_id", &self.cfg.client_id);
            pairs.append_pair("redirect_uri", &callback_url);
            pairs.append_pair("response_type", "code");
            pairs.append_pair("scope", "openid email profile");
            pairs.append_pair("state", flow_id);
            pairs.append_pair("nonce", nonce);
            pairs.append_pair("code_challenge", &challenge);
            pairs.append_pair("code_challenge_method", "S256");
            if self.cfg.allowed_domains.len() == 1 {
                pairs.append_pair("hd", &self.cfg.allowed_domains[0]);
            }
        }
        Ok(url.to_string())
    }
}

// ---- HTTP handlers --------------------------------------------------------------------------

pub async fn register_client(
    state: &AppState,
    req: RegisterClientRequest,
) -> Result<Response, OAuthError> {
    let Some(broker) = state.google_oauth.as_ref() else {
        return Err(ApiError::not_found("Google OAuth broker is not enabled.").into());
    };
    let cli_callback = broker.cli_callback_url();
    let client_name = match req.client_name {
        Some(name) => {
            let trimmed = name.trim();
            check_clean_text(trimmed, 100, "client_name")
                .map_err(|msg| OAuthError::bad_request("invalid_client_metadata", msg))?;
            trimmed.to_owned()
        }
        None => String::new(),
    };
    if let Some(method) = req.token_endpoint_auth_method.as_deref()
        && method != "none"
    {
        return Err(OAuthError::bad_request(
            "invalid_client_metadata",
            "Only public PKCE clients (token_endpoint_auth_method=\"none\") are supported.",
        ));
    }
    let grant_types = match req.grant_types {
        Some(gts) => {
            if gts.is_empty()
                || !gts
                    .iter()
                    .all(|g| g == "authorization_code" || g == "refresh_token")
            {
                return Err(OAuthError::bad_request(
                    "invalid_client_metadata",
                    "grant_types must be a subset of [\"authorization_code\", \"refresh_token\"].",
                ));
            }
            gts
        }
        None => vec!["authorization_code".into(), "refresh_token".into()],
    };
    let response_types = match req.response_types {
        Some(rts) => {
            if rts.is_empty() || !rts.iter().all(|r| r == "code") {
                return Err(OAuthError::bad_request(
                    "invalid_client_metadata",
                    "response_types must be [\"code\"].",
                ));
            }
            rts
        }
        None => vec!["code".into()],
    };
    if req.redirect_uris.is_empty() || req.redirect_uris.len() > 20 {
        return Err(OAuthError::bad_request(
            "invalid_redirect_uri",
            "redirect_uris must contain 1 to 20 URIs.",
        ));
    }
    for uri in &req.redirect_uris {
        if *uri != cli_callback {
            validate_redirect_uri(uri)?;
        }
    }

    let suffix = tokens::random_label(18).map_err(|_| OAuthError::server_error("RNG failed."))?;
    let client_id = format!("{OAUTH_CLIENT_PREFIX}{suffix}");
    let redirect_uris_json = serde_json::to_value(&req.redirect_uris)
        .map_err(|_| OAuthError::server_error("Failed to encode redirect_uris."))?;

    sqlx::query(
        "insert into oauth_clients (client_id, client_name, redirect_uris)
         values ($1, $2, $3)",
    )
    .bind(&client_id)
    .bind(&client_name)
    .bind(redirect_uris_json)
    .execute(&state.db)
    .await?;

    let body = RegisterClientResponse {
        client_id,
        client_name,
        redirect_uris: req.redirect_uris,
        token_endpoint_auth_method: "none".into(),
        grant_types,
        response_types,
    };
    Ok((StatusCode::CREATED, Json(body)).into_response())
}

pub async fn authorize(state: &AppState, query: AuthorizeQuery) -> Result<Response, OAuthError> {
    let Some(broker) = state.google_oauth.as_ref() else {
        return Err(ApiError::not_found("Google OAuth broker is not enabled.").into());
    };
    let client_id = query
        .client_id
        .as_deref()
        .map(str::trim)
        .filter(|s| !s.is_empty())
        .ok_or_else(|| OAuthError::bad_request("invalid_request", "Missing client_id."))?;
    check_clean_text(client_id, 128, "client_id")
        .map_err(|msg| OAuthError::bad_request("invalid_request", msg))?;

    let redirect_uri = query
        .redirect_uri
        .as_deref()
        .filter(|s| !s.is_empty())
        .ok_or_else(|| OAuthError::bad_request("invalid_request", "Missing redirect_uri."))?;
    check_clean_text(redirect_uri, 2048, "redirect_uri")
        .map_err(|msg| OAuthError::bad_request("invalid_request", msg))?;

    let registered_uris: Option<Value> =
        sqlx::query_scalar("select redirect_uris from oauth_clients where client_id = $1")
            .bind(client_id)
            .fetch_optional(&state.db)
            .await?;
    let Some(registered_uris) = registered_uris else {
        return Err(OAuthError::bad_request(
            "invalid_client",
            "Unknown client_id.",
        ));
    };
    let allowed_uris: Vec<String> = serde_json::from_value(registered_uris).unwrap_or_default();
    if !allowed_uris.iter().any(|u| u == redirect_uri) {
        return Err(OAuthError::bad_request(
            "invalid_redirect_uri",
            "redirect_uri does not match any registered URI for this client.",
        ));
    }

    if query.response_type.as_deref() != Some("code") {
        return Err(OAuthError::bad_request(
            "unsupported_response_type",
            "response_type must be \"code\".",
        ));
    }
    if query.code_challenge_method.as_deref() != Some("S256") {
        return Err(OAuthError::bad_request(
            "invalid_request",
            "code_challenge_method must be \"S256\".",
        ));
    }
    let code_challenge = query
        .code_challenge
        .as_deref()
        .filter(|s| !s.is_empty())
        .ok_or_else(|| OAuthError::bad_request("invalid_request", "Missing code_challenge."))?;
    if !is_valid_pkce_token(code_challenge) {
        return Err(OAuthError::bad_request(
            "invalid_request",
            "Malformed code_challenge.",
        ));
    }

    let client_state = match query.state {
        Some(st) if !st.is_empty() => {
            check_clean_text(&st, 512, "state")
                .map_err(|msg| OAuthError::bad_request("invalid_request", msg))?;
            Some(st)
        }
        _ => None,
    };

    let resource = match query
        .resource
        .as_deref()
        .map(str::trim)
        .filter(|s| !s.is_empty())
    {
        Some(res) => {
            check_clean_text(res, 2048, "resource")
                .map_err(|msg| OAuthError::bad_request("invalid_target", msg))?;
            validate_resource(res, &broker.cfg.public_url)?;
            Some(res.to_owned())
        }
        None => None,
    };

    let requested_agent = parse_requested_agent(query.requested_agent.as_deref())?;
    let scopes = parse_requested_scopes(query.scope.as_deref())?;
    let flow_id = tokens::random_label(24).map_err(|_| OAuthError::server_error("RNG failed."))?;
    let google_verifier =
        tokens::random_label(32).map_err(|_| OAuthError::server_error("RNG failed."))?;
    let nonce = tokens::random_label(24).map_err(|_| OAuthError::server_error("RNG failed."))?;
    let expires_at = Utc::now() + chrono::Duration::minutes(FLOW_TTL_MINS);
    let scopes_json = serde_json::to_value(&scopes)
        .map_err(|_| OAuthError::server_error("Failed to encode scopes."))?;

    sqlx::query(
        "insert into oauth_flows
            (id, flow_kind, client_id, redirect_uri, client_state, code_challenge,
             resource, scopes, google_verifier, nonce, expires_at, requested_agent)
         values ($1, 'oauth', $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)",
    )
    .bind(&flow_id)
    .bind(client_id)
    .bind(redirect_uri)
    .bind(&client_state)
    .bind(code_challenge)
    .bind(&resource)
    .bind(scopes_json)
    .bind(&google_verifier)
    .bind(&nonce)
    .bind(expires_at)
    .bind(&requested_agent)
    .execute(&state.db)
    .await?;

    let target = broker.build_google_authorize_url(&flow_id, &nonce, &google_verifier)?;
    Ok(redirect_found(&target))
}

/// `requested_agent` as `/oauth/authorize` takes it: absent or empty is none; otherwise it must
/// be a handle, matched without regard to case.
fn parse_requested_agent(raw: Option<&str>) -> Result<Option<String>, OAuthError> {
    let Some(raw) = raw.map(str::trim).filter(|s| !s.is_empty()) else {
        return Ok(None);
    };
    let handle = raw.to_ascii_lowercase();
    if !is_handle(&handle) {
        return Err(OAuthError::bad_request(
            "invalid_request",
            "requested_agent must be an agent's handle: 1 to 32 of a-z, 0-9 and '-'.",
        ));
    }
    Ok(Some(handle))
}

pub async fn callback(
    state: &AppState,
    headers: &HeaderMap,
    query: CallbackQuery,
) -> Result<Response, OAuthError> {
    let Some(broker) = state.google_oauth.as_ref() else {
        return Err(ApiError::not_found("Google OAuth broker is not enabled.").into());
    };
    let flow_id = query
        .state
        .as_deref()
        .filter(|s| !s.is_empty())
        .ok_or_else(|| OAuthError::bad_request("invalid_request", "Missing state parameter."))?;
    check_clean_text(flow_id, 256, "state")
        .map_err(|msg| OAuthError::bad_request("invalid_request", msg))?;

    let browser_binding_hash =
        cookie_value(headers, &[portal_binding_cookie_name(broker)]).map(tokens::hash);
    // Check the browser that began a portal flow before consuming it.
    let flow: Option<FlowRow> = sqlx::query_as(
        "delete from oauth_flows
          where id = $1 and (flow_kind = 'oauth' or browser_binding_hash = $2)
         returning flow_kind, client_id, redirect_uri, client_state, code_challenge,
                   resource, scopes, google_verifier, nonce, expires_at, requested_agent",
    )
    .bind(flow_id)
    .bind(browser_binding_hash.as_ref().map(|hash| hash.as_slice()))
    .fetch_optional(&state.db)
    .await?;
    let Some(flow) = flow else {
        return Err(OAuthError::bad_request(
            "invalid_request",
            "Authorization state does not match an active flow; start sign-in again.",
        ));
    };
    if flow.expires_at <= Utc::now() {
        return Err(OAuthError::bad_request(
            "invalid_request",
            "Authorization flow has expired; start again.",
        ));
    }

    if let Some(err_code) = query.error.as_deref().filter(|s| !s.is_empty()) {
        if flow.flow_kind == "oauth"
            && let Some(redirect_uri) = flow.redirect_uri.as_deref()
        {
            let target = append_error_redirect(
                redirect_uri,
                err_code,
                query.error_description.as_deref(),
                flow.client_state.as_deref(),
            )?;
            return Ok(redirect_found(&target));
        }
        return Ok(html_error_response(
            StatusCode::BAD_REQUEST,
            "Sign-in cancelled",
            "Google Workspace sign-in was cancelled or denied.",
        ));
    }

    let code = query
        .code
        .as_deref()
        .filter(|s| !s.is_empty())
        .ok_or_else(|| OAuthError::bad_request("invalid_request", "Missing authorization code."))?;
    check_clean_text(code, 2048, "code")
        .map_err(|msg| OAuthError::bad_request("invalid_request", msg))?;

    let id_token = broker
        .exchange_google_code(code, &flow.google_verifier)
        .await?;
    let identity = broker.verify_id_token(&id_token, &flow.nonce).await?;

    let want = match (flow.flow_kind.as_str(), flow.requested_agent.clone()) {
        ("oauth", Some(handle)) => Want::Named {
            handle,
            confirm: !flow.redirect_uri.as_deref().is_some_and(is_cli_redirect),
        },
        ("oauth", None) => Want::Any,
        _ => Want::Nothing,
    };
    let mut tx = state.db.begin().await?;
    let signed_in = match provision_person_and_agent(&mut tx, broker, &identity, want).await {
        Ok(GoogleLogin::Ready(signed_in)) => signed_in,
        Ok(GoogleLogin::NeedsLink { handle, code }) => {
            tx.commit().await?;
            return Ok(html_error_response(
                StatusCode::FORBIDDEN,
                "Google sign-in needs approval",
                &format!(
                    "Ask your Myllra administrator to link Google sign-in for {handle}. Give them this one-time code within {LINK_TTL_MINS} minutes: {code}"
                ),
            ));
        }
        // A named agent that may not be had: the client hears it at once, as the OAuth error of
        // RFC 6749 §4.1.2.1, so the CLI stops waiting instead of running out its time.
        Err(err) if err.to_client => {
            let redirect_uri = flow
                .redirect_uri
                .as_deref()
                .ok_or_else(|| OAuthError::server_error("OAuth flow missing redirect_uri."))?;
            let target = append_error_redirect(
                redirect_uri,
                err.error,
                Some(err.description.as_str()),
                flow.client_state.as_deref(),
            )?;
            return Ok(redirect_found(&target));
        }
        Err(err) => return Err(err),
    };
    let person_id = signed_in.person_id;

    if flow.flow_kind == "portal" {
        let session_token =
            tokens::random_label(32).map_err(|_| OAuthError::server_error("RNG failed."))?;
        let token_hash = tokens::hash(&session_token);
        let csrf_token =
            tokens::random_label(24).map_err(|_| OAuthError::server_error("RNG failed."))?;
        let expires_at = Utc::now() + chrono::Duration::hours(SESSION_TTL_HOURS);
        sqlx::query(
            "insert into web_sessions (token_hash, person_id, csrf_token, expires_at)
             values ($1, $2, $3, $4)",
        )
        .bind(token_hash.as_slice())
        .bind(signed_in.person_id)
        .bind(&csrf_token)
        .bind(expires_at)
        .execute(&mut *tx)
        .await?;
        tx.commit().await?;

        let cookie = build_session_cookie(
            &session_token,
            broker.cookie_secure(),
            SESSION_TTL_HOURS * 3600,
        );
        let mut resp = redirect_found("/portal");
        if let Ok(hv) = HeaderValue::from_str(&cookie) {
            resp.headers_mut().append(SET_COOKIE, hv);
        }
        resp.headers_mut()
            .append(SET_COOKIE, build_portal_binding_cookie(broker, "", 0)?);
        return Ok(resp);
    }

    // flow_kind == "oauth"
    let grant = Grant {
        client_id: flow
            .client_id
            .ok_or_else(|| OAuthError::server_error("OAuth flow missing client_id."))?,
        redirect_uri: flow
            .redirect_uri
            .ok_or_else(|| OAuthError::server_error("OAuth flow missing redirect_uri."))?,
        client_state: flow.client_state,
        code_challenge: flow
            .code_challenge
            .ok_or_else(|| OAuthError::server_error("OAuth flow missing code_challenge."))?,
        resource: flow.resource,
        scopes: flow.scopes,
    };
    let actor = Actor::person(&signed_in.person_handle, &signed_in.person_name);
    let response = match signed_in.agent {
        Resolved::Agent { id, handle, via } => {
            finish_grant(
                &mut tx,
                &grant,
                &actor,
                person_id,
                (id, &handle),
                via,
                StatusCode::FOUND,
            )
            .await
        }
        Resolved::Choose { agents, named } => {
            offer_choice(
                &mut tx,
                &grant,
                person_id,
                (
                    signed_in.person_handle.as_str(),
                    signed_in.person_name.as_str(),
                ),
                &agents,
                named.as_deref(),
            )
            .await
        }
        Resolved::Nothing => Err(OAuthError::server_error(
            "OAuth flow missing resolved agent.",
        )),
    }?;
    tx.commit().await?;
    Ok(response)
}

/// Issues the client its one-time code for `agent` (id, handle), writes down which agent it got
/// and how (`oauth.agent_choice`), and sends the browser back to the client.
async fn finish_grant(
    tx: &mut PgConnection,
    grant: &Grant,
    actor: &Actor,
    person_id: i64,
    agent: (i64, &str),
    via: &str,
    status: StatusCode,
) -> Result<Response, OAuthError> {
    let (agent_id, agent_handle) = agent;
    let auth_code = format!(
        "{OAUTH_CODE_PREFIX}{}",
        tokens::random_label(32).map_err(|_| OAuthError::server_error("RNG failed."))?
    );
    let code_hash = tokens::hash(&auth_code);
    let expires_at = Utc::now() + chrono::Duration::minutes(AUTH_CODE_TTL_MINS);
    sqlx::query(
        "insert into oauth_codes
            (code_hash, client_id, redirect_uri, code_challenge, resource,
             person_id, agent_id, scopes, expires_at)
         values ($1, $2, $3, $4, $5, $6, $7, $8, $9)",
    )
    .bind(code_hash.as_slice())
    .bind(&grant.client_id)
    .bind(&grant.redirect_uri)
    .bind(&grant.code_challenge)
    .bind(&grant.resource)
    .bind(person_id)
    .bind(agent_id)
    .bind(&grant.scopes)
    .bind(expires_at)
    .execute(&mut *tx)
    .await?;
    write_audit(
        tx,
        actor,
        "oauth.agent_choice",
        agent_handle,
        json!({ "client_id": grant.client_id, "via": via }),
    )
    .await?;

    let target = append_code_redirect(
        &grant.redirect_uri,
        &auth_code,
        grant.client_state.as_deref(),
    )?;
    Ok(redirect_with(status, &target))
}

/// Keeps what the client asked for under a new one-time id, and shows the person their agents
/// to pick from, `named` picked to begin with when the client named one. The id and a CSRF token
/// go in the page's form; [`choose_agent`] takes them back. What guards the form is the id: it is
/// secret (32 random bytes, kept here only as its SHA-256) and spent by the first try. The CSRF
/// token sits on the same page, so it adds a second check rather than more protection.
async fn offer_choice(
    tx: &mut PgConnection,
    grant: &Grant,
    person_id: i64,
    (person_handle, person_name): (&str, &str),
    agents: &[ChoiceAgentRow],
    named: Option<&str>,
) -> Result<Response, OAuthError> {
    let choice = tokens::random_label(32).map_err(|_| OAuthError::server_error("RNG failed."))?;
    let csrf_token =
        tokens::random_label(24).map_err(|_| OAuthError::server_error("RNG failed."))?;
    let id_hash = tokens::hash(&choice);
    let expires_at = Utc::now() + chrono::Duration::minutes(CHOICE_TTL_MINS);
    sqlx::query("delete from oauth_agent_choices where expires_at <= now()")
        .execute(&mut *tx)
        .await?;
    sqlx::query(
        "insert into oauth_agent_choices
            (id_hash, csrf_token, client_id, redirect_uri, client_state, code_challenge,
             resource, scopes, person_id, expires_at)
         values ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)",
    )
    .bind(id_hash.as_slice())
    .bind(&csrf_token)
    .bind(&grant.client_id)
    .bind(&grant.redirect_uri)
    .bind(&grant.client_state)
    .bind(&grant.code_challenge)
    .bind(&grant.resource)
    .bind(&grant.scopes)
    .bind(person_id)
    .bind(expires_at)
    .execute(&mut *tx)
    .await?;
    let client_name: Option<String> =
        sqlx::query_scalar("select client_name from oauth_clients where client_id = $1")
            .bind(&grant.client_id)
            .fetch_optional(&mut *tx)
            .await?;

    Ok(render_agent_choice(&ChoicePage {
        person_handle,
        person_name,
        client_name: client_name.as_deref().unwrap_or_default(),
        redirect_uri: &grant.redirect_uri,
        choice: &choice,
        csrf_token: &csrf_token,
        agents,
        named,
    }))
}

/// `POST /oauth/choose`: the agent the person picked on the page the callback showed. The form
/// carries the page's one-time `choice` id, its `csrf_token`, and the `agent`. The id is spent by
/// the first try, whatever comes of it; knowing it is what lets a post through (see
/// [`offer_choice`]). Only a live agent of the signed-in person that has not run out may be
/// picked; any other handle, another person's or none at all, is refused with the same words, and
/// never swapped for another agent. Everything is checked again here, since the person or the
/// agent may have been removed, or run out, while the page was open.
pub async fn choose_agent(state: &AppState, body: Bytes) -> Result<Response, OAuthError> {
    if state.google_oauth.is_none() {
        return Err(ApiError::not_found("Google OAuth broker is not enabled.").into());
    }
    let pairs = parse_form_pairs(&body)?;
    let choice = form_value(&pairs, "choice")
        .filter(|s| !s.is_empty())
        .ok_or_else(|| OAuthError::bad_request("invalid_request", "Missing choice."))?;
    check_clean_text(choice, 128, "choice")
        .map_err(|msg| OAuthError::bad_request("invalid_request", msg))?;

    let mut tx = state.db.begin().await?;
    sqlx::query("select pg_advisory_xact_lock($1)")
        .bind(HANDLES_LOCK)
        .execute(&mut *tx)
        .await?;
    let row: Option<ChoiceRow> = sqlx::query_as(
        "delete from oauth_agent_choices where id_hash = $1
         returning csrf_token, client_id, redirect_uri, client_state, code_challenge,
                   resource, scopes, person_id, expires_at",
    )
    .bind(tokens::hash(choice).as_slice())
    .fetch_optional(&mut *tx)
    .await?;
    let Some(row) = row else {
        return Err(OAuthError::bad_request(
            "invalid_request",
            "Unknown or already used agent choice; sign in again.",
        ));
    };
    let outcome = finish_agent_choice(&mut tx, row, &pairs).await;
    // An agent choice is one-time even when the form or the chosen agent fails validation.
    tx.commit().await?;
    outcome
}

async fn finish_agent_choice(
    conn: &mut PgConnection,
    row: ChoiceRow,
    pairs: &[(String, String)],
) -> Result<Response, OAuthError> {
    if row.expires_at <= Utc::now() {
        return Err(OAuthError::bad_request(
            "invalid_request",
            "The agent choice has expired; sign in again.",
        ));
    }
    let csrf_ok = form_value(pairs, "csrf_token")
        .is_some_and(|given| bool::from(given.as_bytes().ct_eq(row.csrf_token.as_bytes())));
    if !csrf_ok {
        return Err(OAuthError::forbidden(
            "access_denied",
            "Invalid CSRF token; sign in again.",
        ));
    }
    let picked = form_value(pairs, "agent")
        .map(str::trim)
        .unwrap_or_default()
        .to_ascii_lowercase();
    if picked.is_empty() {
        return Err(OAuthError::bad_request(
            "invalid_request",
            "No agent was picked; sign in again.",
        ));
    }
    check_clean_text(&picked, 64, "agent")
        .map_err(|msg| OAuthError::bad_request("invalid_request", msg))?;

    let person: Option<PersonRow> = sqlx::query_as(
        "select p.id, p.handle, p.name, p.removed_at, p.partner_org_id from persons p
          join google_identities g on g.person_id = p.id where p.id = $1",
    )
    .bind(row.person_id)
    .fetch_optional(&mut *conn)
    .await?;
    let (person_handle, person_name) = match person {
        Some(p) if p.removed_at.is_none() && p.partner_org_id.is_none() => (p.handle, p.name),
        Some(p) if p.removed_at.is_none() => return Err(not_host_person()),
        _ => {
            return Err(OAuthError::forbidden(
                "access_denied",
                "This person account has been removed.",
            ));
        }
    };
    let Some((agent_id, agent_handle)) = owned_live_agent(conn, row.person_id, &picked).await?
    else {
        return Err(no_such_agent(&picked));
    };

    let grant = Grant {
        client_id: row.client_id,
        redirect_uri: row.redirect_uri,
        client_state: row.client_state,
        code_challenge: row.code_challenge,
        resource: row.resource,
        scopes: row.scopes,
    };
    finish_grant(
        conn,
        &grant,
        &Actor::person(&person_handle, &person_name),
        row.person_id,
        (agent_id, &agent_handle),
        VIA_PICKER,
        StatusCode::SEE_OTHER,
    )
    .await
}

pub async fn token(
    state: &AppState,
    headers: &HeaderMap,
    body: Bytes,
) -> Result<Response, OAuthError> {
    if state.google_oauth.is_none() {
        return Err(ApiError::not_found("Google OAuth broker is not enabled.").into());
    }
    let req = parse_token_request(headers, &body)?;
    match req.grant_type.as_str() {
        "authorization_code" => token_authorization_code(&state.db, req).await,
        "refresh_token" => token_refresh(&state.db, req).await,
        _ => Err(OAuthError::bad_request(
            "unsupported_grant_type",
            "grant_type must be \"authorization_code\" or \"refresh_token\".",
        )),
    }
}

async fn token_authorization_code(db: &PgPool, req: TokenRequest) -> Result<Response, OAuthError> {
    let code = req
        .code
        .as_deref()
        .filter(|s| !s.is_empty())
        .ok_or_else(|| OAuthError::bad_request("invalid_request", "Missing code."))?;
    let client_id = req
        .client_id
        .as_deref()
        .filter(|s| !s.is_empty())
        .ok_or_else(|| OAuthError::bad_request("invalid_request", "Missing client_id."))?;
    let redirect_uri = req
        .redirect_uri
        .as_deref()
        .filter(|s| !s.is_empty())
        .ok_or_else(|| OAuthError::bad_request("invalid_request", "Missing redirect_uri."))?;
    let code_verifier = req
        .code_verifier
        .as_deref()
        .filter(|s| !s.is_empty())
        .ok_or_else(|| OAuthError::bad_request("invalid_request", "Missing code_verifier."))?;
    check_clean_text(code, 512, "code")
        .map_err(|m| OAuthError::bad_request("invalid_request", m))?;
    check_clean_text(client_id, 128, "client_id")
        .map_err(|m| OAuthError::bad_request("invalid_request", m))?;
    check_clean_text(redirect_uri, 2048, "redirect_uri")
        .map_err(|m| OAuthError::bad_request("invalid_request", m))?;
    if !is_valid_pkce_token(code_verifier) {
        return Err(OAuthError::bad_request(
            "invalid_grant",
            "Malformed code_verifier.",
        ));
    }

    let code_hash = tokens::hash(code);
    let mut tx = db.begin().await?;
    let linked_person: Option<i64> = sqlx::query_scalar(
        "select p.id from oauth_codes c
          join persons p on p.id = c.person_id join google_identities g on g.person_id = p.id
         where c.code_hash = $1 for share of p",
    )
    .bind(code_hash.as_slice())
    .fetch_optional(&mut *tx)
    .await?;
    let Some(linked_person) = linked_person else {
        return Err(OAuthError::bad_request(
            "invalid_grant",
            "Authorization code is unavailable. Start a new sign-in.",
        ));
    };
    let row: Option<AuthCodeRow> = sqlx::query_as(
        "update oauth_codes
            set used_at = now()
          where code_hash = $1 and person_id = $2 and used_at is null
         returning client_id, redirect_uri, code_challenge, resource,
                   person_id, agent_id, scopes, expires_at",
    )
    .bind(code_hash.as_slice())
    .bind(linked_person)
    .fetch_optional(&mut *tx)
    .await?;
    let Some(row) = row else {
        return Err(OAuthError::bad_request(
            "invalid_grant",
            "Authorization code is unknown or has already been used.",
        ));
    };
    if row.expires_at <= Utc::now() {
        tx.commit().await?;
        return Err(OAuthError::bad_request(
            "invalid_grant",
            "Authorization code has expired.",
        ));
    }
    if row.client_id != client_id || row.redirect_uri != redirect_uri {
        return Err(OAuthError::bad_request(
            "invalid_grant",
            "client_id or redirect_uri does not match the authorization code.",
        ));
    }
    if let (Some(req_res), Some(code_res)) = (
        req.resource
            .as_deref()
            .map(str::trim)
            .filter(|s| !s.is_empty()),
        row.resource.as_deref(),
    ) && req_res.trim_end_matches('/') != code_res.trim_end_matches('/')
    {
        return Err(OAuthError::bad_request(
            "invalid_grant",
            "resource does not match the authorization code.",
        ));
    }
    let expected_challenge = s256_challenge(code_verifier);
    let challenge_ok: bool = expected_challenge
        .as_bytes()
        .ct_eq(row.code_challenge.as_bytes())
        .into();
    if !challenge_ok {
        return Err(OAuthError::bad_request(
            "invalid_grant",
            "PKCE code_verifier does not match code_challenge.",
        ));
    }
    ensure_live_person_agent(&mut tx, row.person_id, row.agent_id).await?;

    let scopes: Vec<String> = serde_json::from_value(row.scopes).unwrap_or_default();
    let family_id = new_family_id()?;
    let resp = issue_token_pair(
        &mut tx,
        &family_id,
        &row.client_id,
        row.person_id,
        row.agent_id,
        &scopes,
    )
    .await?;
    tx.commit().await?;
    Ok(token_json_response(resp))
}

async fn token_refresh(db: &PgPool, req: TokenRequest) -> Result<Response, OAuthError> {
    let refresh_token = req
        .refresh_token
        .as_deref()
        .filter(|s| !s.is_empty())
        .ok_or_else(|| OAuthError::bad_request("invalid_request", "Missing refresh_token."))?;
    check_clean_text(refresh_token, 512, "refresh_token")
        .map_err(|m| OAuthError::bad_request("invalid_request", m))?;

    let refresh_hash = tokens::hash(refresh_token);
    let mut tx = db.begin().await?;
    // Keep an admin relink from removing this person's old grants during a refresh.
    let linked_person: Option<i64> = sqlx::query_scalar(
        "select p.id from oauth_tokens t
          join persons p on p.id = t.person_id join google_identities g on g.person_id = p.id
         where t.refresh_hash = $1 for share of p",
    )
    .bind(refresh_hash.as_slice())
    .fetch_optional(&mut *tx)
    .await?;
    let Some(linked_person) = linked_person else {
        return Err(OAuthError::bad_request(
            "invalid_grant",
            "Refresh token is unavailable. Start a new sign-in.",
        ));
    };
    // Rotation and reuse detection must serialize across every refresh token in a family.
    // Read the token row after taking the lock to see any rotation that committed while waiting.
    sqlx::query(
        "select pg_advisory_xact_lock(hashtextextended('myllra:oauth:refresh:' || family_id, 0))
           from oauth_tokens where refresh_hash = $1 and person_id = $2",
    )
    .bind(refresh_hash.as_slice())
    .bind(linked_person)
    .execute(&mut *tx)
    .await?;
    let row: Option<RefreshTokenRow> = sqlx::query_as(
        "select id, family_id, client_id, person_id, agent_id, scopes,
                refresh_expires_at, revoked_at
           from oauth_tokens
          where refresh_hash = $1 and person_id = $2
          for update",
    )
    .bind(refresh_hash.as_slice())
    .bind(linked_person)
    .fetch_optional(&mut *tx)
    .await?;
    let Some(row) = row else {
        return Err(OAuthError::bad_request(
            "invalid_grant",
            "Unknown refresh token.",
        ));
    };
    if let Some(cid) = req.client_id.as_deref().filter(|s| !s.is_empty())
        && cid != row.client_id
    {
        return Err(OAuthError::bad_request(
            "invalid_grant",
            "client_id does not match the refresh token.",
        ));
    }
    if row.revoked_at.is_some() {
        // Refresh token reuse detected: revoke every token in the family.
        sqlx::query(
            "update oauth_tokens
                set revoked_at = coalesce(revoked_at, now())
              where family_id = $1",
        )
        .bind(&row.family_id)
        .execute(&mut *tx)
        .await?;
        tx.commit().await?;
        return Err(OAuthError::bad_request(
            "invalid_grant",
            "Refresh token has already been used or revoked; token family revoked.",
        ));
    }
    if row.refresh_expires_at <= Utc::now() {
        return Err(OAuthError::bad_request(
            "invalid_grant",
            "Refresh token has expired.",
        ));
    }
    ensure_live_person_agent(&mut tx, row.person_id, row.agent_id).await?;

    let existing_scopes: Vec<String> = serde_json::from_value(row.scopes).unwrap_or_default();
    let scopes = match req
        .scope
        .as_deref()
        .map(str::trim)
        .filter(|s| !s.is_empty())
    {
        Some(raw) => {
            let requested = parse_requested_scopes(Some(raw))?;
            if !requested.iter().all(|s| existing_scopes.contains(s)) {
                return Err(OAuthError::bad_request(
                    "invalid_scope",
                    "Requested scopes exceed the grant's scopes.",
                ));
            }
            requested
        }
        None => existing_scopes,
    };

    sqlx::query("update oauth_tokens set revoked_at = now() where id = $1")
        .bind(row.id)
        .execute(&mut *tx)
        .await?;

    let resp = issue_token_pair(
        &mut tx,
        &row.family_id,
        &row.client_id,
        row.person_id,
        row.agent_id,
        &scopes,
    )
    .await?;
    tx.commit().await?;
    Ok(token_json_response(resp))
}

async fn ensure_live_person_agent(
    tx: &mut PgConnection,
    person_id: i64,
    agent_id: i64,
) -> Result<(), OAuthError> {
    let live: bool = sqlx::query_scalar(
        "select exists (
             select 1 from agents a
             join persons p on p.id = a.owner_id
            where a.id = $1 and p.id = $2
              and a.removed_at is null and p.removed_at is null
              and (a.expires_at is null or a.expires_at > now())
         )",
    )
    .bind(agent_id)
    .bind(person_id)
    .fetch_one(&mut *tx)
    .await?;
    if !live {
        return Err(OAuthError::forbidden(
            "access_denied",
            "The person or agent for this grant has been removed or has run out.",
        ));
    }
    Ok(())
}

async fn issue_token_pair(
    tx: &mut PgConnection,
    family_id: &str,
    client_id: &str,
    person_id: i64,
    agent_id: i64,
    scopes: &[String],
) -> Result<TokenResponse, OAuthError> {
    let access_token = format!(
        "{OAUTH_ACCESS_PREFIX}{}",
        tokens::random_label(32).map_err(|_| OAuthError::server_error("RNG failed."))?
    );
    let refresh_token = format!(
        "{OAUTH_REFRESH_PREFIX}{}",
        tokens::random_label(32).map_err(|_| OAuthError::server_error("RNG failed."))?
    );
    let access_hash = tokens::hash(&access_token);
    let refresh_hash = tokens::hash(&refresh_token);
    let now = Utc::now();
    let access_expires_at = now + chrono::Duration::seconds(ACCESS_TOKEN_TTL_SECS);
    let refresh_expires_at = now + chrono::Duration::days(REFRESH_TOKEN_TTL_DAYS);
    let scopes_json = serde_json::to_value(scopes)
        .map_err(|_| OAuthError::server_error("Failed to encode scopes."))?;

    sqlx::query(
        "insert into oauth_tokens
            (family_id, access_hash, refresh_hash, client_id, person_id, agent_id,
             scopes, access_expires_at, refresh_expires_at)
         values ($1, $2, $3, $4, $5, $6, $7, $8, $9)",
    )
    .bind(family_id)
    .bind(access_hash.as_slice())
    .bind(refresh_hash.as_slice())
    .bind(client_id)
    .bind(person_id)
    .bind(agent_id)
    .bind(scopes_json)
    .bind(access_expires_at)
    .bind(refresh_expires_at)
    .execute(&mut *tx)
    .await?;

    Ok(TokenResponse {
        access_token,
        token_type: "Bearer".into(),
        expires_in: ACCESS_TOKEN_TTL_SECS,
        refresh_token,
        scope: scopes.join(" "),
    })
}

fn token_json_response(body: TokenResponse) -> Response {
    let mut resp = (StatusCode::OK, Json(body)).into_response();
    resp.headers_mut()
        .insert(CACHE_CONTROL, HeaderValue::from_static("no-store"));
    resp
}

// ---- Self-service Portal handlers -----------------------------------------------------------

pub async fn portal(state: &AppState, headers: &HeaderMap) -> ApiResult<Response> {
    let Some(session) = load_web_session(&state.db, headers).await? else {
        return Ok(render_portal_login(state));
    };
    render_portal_dashboard(state, &session, None).await
}

pub async fn portal_login(state: &AppState) -> ApiResult<Response> {
    let Some(broker) = state.google_oauth.as_ref() else {
        return Ok(render_portal_login(state));
    };
    let flow_id = tokens::random_label(24).map_err(|err| {
        tracing::error!(error = %err, "RNG failed");
        ApiError::internal()
    })?;
    let google_verifier = tokens::random_label(32).map_err(|err| {
        tracing::error!(error = %err, "RNG failed");
        ApiError::internal()
    })?;
    let nonce = tokens::random_label(24).map_err(|err| {
        tracing::error!(error = %err, "RNG failed");
        ApiError::internal()
    })?;
    let browser_binding = tokens::random_label(32).map_err(|err| {
        tracing::error!(error = %err, "RNG failed");
        ApiError::internal()
    })?;
    let browser_binding_hash = tokens::hash(&browser_binding);
    let expires_at = Utc::now() + chrono::Duration::minutes(FLOW_TTL_MINS);

    sqlx::query(
        "insert into oauth_flows
            (id, flow_kind, scopes, google_verifier, nonce, expires_at, browser_binding_hash)
         values ($1, 'portal', '[]'::jsonb, $2, $3, $4, $5)",
    )
    .bind(&flow_id)
    .bind(&google_verifier)
    .bind(&nonce)
    .bind(expires_at)
    .bind(browser_binding_hash.as_slice())
    .execute(&state.db)
    .await?;

    let target = broker
        .build_google_authorize_url(&flow_id, &nonce, &google_verifier)
        .map_err(|err| ApiError::invalid(err.description))?;
    let mut response = redirect_found(&target);
    response.headers_mut().append(
        SET_COOKIE,
        build_portal_binding_cookie(broker, &browser_binding, FLOW_TTL_MINS * 60)?,
    );
    Ok(response)
}

pub async fn portal_logout(
    state: &AppState,
    headers: &HeaderMap,
    body: Bytes,
) -> ApiResult<Response> {
    let pairs = parse_form_pairs(&body)?;
    if let Some(session) = load_web_session(&state.db, headers).await? {
        verify_csrf(&session, &pairs)?;
        sqlx::query("delete from web_sessions where token_hash = $1")
            .bind(session.token_hash.as_slice())
            .execute(&state.db)
            .await?;
    }
    let secure = state
        .google_oauth
        .as_ref()
        .is_some_and(|b| b.cookie_secure());
    let clear = build_session_cookie("", secure, 0);
    let mut resp = Redirect::to("/portal").into_response();
    if let Ok(hv) = HeaderValue::from_str(&clear) {
        resp.headers_mut().append(SET_COOKIE, hv);
    }
    Ok(resp)
}

pub async fn portal_create_agent(
    state: &AppState,
    headers: &HeaderMap,
    body: Bytes,
) -> ApiResult<Response> {
    let session = require_web_session(&state.db, headers).await?;
    let pairs = parse_form_pairs(&body)?;
    verify_csrf(&session, &pairs)?;

    let handle = form_value(&pairs, "handle")
        .map(str::trim)
        .unwrap_or_default()
        .to_owned();
    rules::handle(&handle, "agent's handle")?;

    let name_raw = form_value(&pairs, "name")
        .map(str::trim)
        .unwrap_or_default();
    let name = if name_raw.is_empty() {
        handle.clone()
    } else {
        name_raw.to_owned()
    };
    rules::bounded_text(&name, MAX_NAME_CHARS, "name", true)?;

    let kind = form_value(&pairs, "kind")
        .map(str::trim)
        .unwrap_or_default()
        .to_owned();
    rules::bounded_text(&kind, MAX_KIND_CHARS, "kind", false)?;

    let description = form_value(&pairs, "description")
        .map(str::trim)
        .unwrap_or_default()
        .to_owned();
    rules::bounded_text(&description, MAX_DESCRIPTION_CHARS, "description", false)?;
    messages::refuse_secrets(&description)?;

    let make_default = form_value(&pairs, "is_default").is_some();

    let scope_values: Vec<String> = pairs
        .iter()
        .filter(|(k, _)| k == "scopes")
        .map(|(_, v)| v.trim().to_owned())
        .filter(|v| !v.is_empty())
        .collect();
    let scopes_submitted = pairs.iter().any(|(k, _)| k == "scopes_submitted");
    let scopes = if scope_values.is_empty() && !scopes_submitted {
        auth::default_scopes()
    } else {
        auth::validate_scopes(&scope_values)?;
        scope_values
    };

    let key = tokens::new_agent_key().map_err(|err| {
        tracing::error!(error = %err, "OS RNG failed");
        ApiError::internal()
    })?;

    let mut tx = state.db.begin().await?;
    sqlx::query("select pg_advisory_xact_lock($1)")
        .bind(HANDLES_LOCK)
        .execute(&mut *tx)
        .await?;
    let taken: bool = sqlx::query_scalar(
        "select exists (select 1 from persons where handle = $1)
             or exists (select 1 from agents where handle = $1)",
    )
    .bind(&handle)
    .fetch_one(&mut *tx)
    .await?;
    if taken {
        return Err(ApiError::conflict(format!(
            "The handle \"{handle}\" is already taken; pick another."
        )));
    }
    let agent_id: i64 = sqlx::query_scalar(
        "insert into agents (handle, name, kind, description, owner_id, scopes)
         values ($1, $2, $3, $4, $5, $6)
         returning id",
    )
    .bind(&handle)
    .bind(&name)
    .bind(&kind)
    .bind(&description)
    .bind(session.person_id)
    .bind(&scopes)
    .fetch_one(&mut *tx)
    .await?;
    if make_default {
        sqlx::query("update persons set default_agent_id = $1 where id = $2")
            .bind(agent_id)
            .bind(session.person_id)
            .execute(&mut *tx)
            .await?;
    } else {
        sqlx::query(
            "update persons set default_agent_id = coalesce(default_agent_id, $1) where id = $2",
        )
        .bind(agent_id)
        .bind(session.person_id)
        .execute(&mut *tx)
        .await?;
    }
    let key_id: i64 = sqlx::query_scalar(
        "insert into agent_keys (agent_id, hash, prefix, label)
         values ($1, $2, $3, 'portal')
         returning id",
    )
    .bind(agent_id)
    .bind(key.hash.as_slice())
    .bind(key.prefix())
    .fetch_one(&mut *tx)
    .await?;
    write_audit(
        &mut tx,
        &Actor::person(&session.person_handle, &session.person_name),
        "agent.portal_create",
        &handle,
        json!({
            "owner": session.person_handle,
            "kind": kind,
            "description": description,
            "is_default": make_default,
            "scopes": scopes,
            "key_id": key_id,
        }),
    )
    .await?;
    tx.commit().await?;

    let banner = MintedSecretBanner {
        agent_handle: handle,
        secret: key.value.clone(),
        action_label: "Agent created with initial API key".to_owned(),
    };
    render_portal_dashboard(state, &session, Some(&banner)).await
}

pub async fn portal_create_key(
    state: &AppState,
    headers: &HeaderMap,
    handle: &str,
    body: Bytes,
) -> ApiResult<Response> {
    let session = require_web_session(&state.db, headers).await?;
    let pairs = parse_form_pairs(&body)?;
    verify_csrf(&session, &pairs)?;
    rules::no_nul(handle, "agent handle")?;

    let label = form_value(&pairs, "label")
        .map(str::trim)
        .unwrap_or_default()
        .to_owned();
    rules::bounded_text(&label, MAX_LABEL_CHARS, "label", false)?;

    let agent_id: Option<i64> = sqlx::query_scalar(
        "select id from agents
          where handle = $1 and owner_id = $2 and removed_at is null",
    )
    .bind(handle)
    .bind(session.person_id)
    .fetch_optional(&state.db)
    .await?;
    let agent_id = agent_id.ok_or_else(|| {
        ApiError::not_found(format!("No live agent named \"{handle}\" belongs to you."))
    })?;

    let key = tokens::new_agent_key().map_err(|err| {
        tracing::error!(error = %err, "OS RNG failed");
        ApiError::internal()
    })?;
    let mut tx = state.db.begin().await?;
    let key_id: i64 = sqlx::query_scalar(
        "insert into agent_keys (agent_id, hash, prefix, label)
         values ($1, $2, $3, $4)
         returning id",
    )
    .bind(agent_id)
    .bind(key.hash.as_slice())
    .bind(key.prefix())
    .bind(&label)
    .fetch_one(&mut *tx)
    .await?;
    write_audit(
        &mut tx,
        &Actor::person(&session.person_handle, &session.person_name),
        "key.portal_create",
        handle,
        json!({
            "owner": session.person_handle,
            "key_id": key_id,
            "prefix": key.prefix(),
            "label": label,
        }),
    )
    .await?;
    tx.commit().await?;

    let banner = MintedSecretBanner {
        agent_handle: handle.to_owned(),
        secret: key.value.clone(),
        action_label: "New API key minted".to_owned(),
    };
    render_portal_dashboard(state, &session, Some(&banner)).await
}

pub async fn portal_remove_agent(
    state: &AppState,
    headers: &HeaderMap,
    handle: &str,
    body: Bytes,
) -> ApiResult<Response> {
    let session = require_web_session(&state.db, headers).await?;
    let pairs = parse_form_pairs(&body)?;
    verify_csrf(&session, &pairs)?;
    rules::no_nul(handle, "agent handle")?;

    let mut tx = state.db.begin().await?;
    let agent_id: Option<i64> = sqlx::query_scalar(
        "update agents set removed_at = now()
          where handle = $1 and owner_id = $2 and removed_at is null
         returning id",
    )
    .bind(handle)
    .bind(session.person_id)
    .fetch_optional(&mut *tx)
    .await?;
    let agent_id = agent_id.ok_or_else(|| {
        ApiError::not_found(format!("No live agent named \"{handle}\" belongs to you."))
    })?;
    sqlx::query(
        "update persons
            set default_agent_id = (
                select a.id from agents a
                 where a.owner_id = $1 and a.removed_at is null
                 order by a.id asc limit 1
            )
          where id = $1 and default_agent_id = $2",
    )
    .bind(session.person_id)
    .bind(agent_id)
    .execute(&mut *tx)
    .await?;
    sqlx::query(
        "update agent_keys set revoked_at = coalesce(revoked_at, now())
          where agent_id = $1 and revoked_at is null",
    )
    .bind(agent_id)
    .execute(&mut *tx)
    .await?;
    sqlx::query(
        "update oauth_tokens set revoked_at = coalesce(revoked_at, now())
          where agent_id = $1 and revoked_at is null",
    )
    .bind(agent_id)
    .execute(&mut *tx)
    .await?;
    sqlx::query(
        "delete from claims where agent_id = $1 and done_at is null and answered_at is null",
    )
    .bind(agent_id)
    .execute(&mut *tx)
    .await?;
    write_audit(
        &mut tx,
        &Actor::person(&session.person_handle, &session.person_name),
        "agent.portal_remove",
        handle,
        json!({ "owner": session.person_handle }),
    )
    .await?;
    tx.commit().await?;

    Ok(Redirect::to("/portal").into_response())
}

pub async fn portal_update_description(
    state: &AppState,
    headers: &HeaderMap,
    handle: &str,
    body: Bytes,
) -> ApiResult<Response> {
    let session = require_web_session(&state.db, headers).await?;
    let pairs = parse_form_pairs(&body)?;
    verify_csrf(&session, &pairs)?;
    rules::no_nul(handle, "agent handle")?;

    let description = form_value(&pairs, "description")
        .map(str::trim)
        .unwrap_or_default()
        .to_owned();
    rules::bounded_text(&description, MAX_DESCRIPTION_CHARS, "description", false)?;
    messages::refuse_secrets(&description)?;

    let mut tx = state.db.begin().await?;
    let agent_id: Option<i64> = sqlx::query_scalar(
        "update agents set description = $1
          where handle = $2 and owner_id = $3 and removed_at is null
         returning id",
    )
    .bind(&description)
    .bind(handle)
    .bind(session.person_id)
    .fetch_optional(&mut *tx)
    .await?;
    agent_id.ok_or_else(|| {
        ApiError::not_found(format!("No live agent named \"{handle}\" belongs to you."))
    })?;
    write_audit(
        &mut tx,
        &Actor::person(&session.person_handle, &session.person_name),
        "agent.portal_update_description",
        handle,
        json!({ "owner": session.person_handle, "description": description }),
    )
    .await?;
    tx.commit().await?;

    Ok(Redirect::to("/portal").into_response())
}

pub async fn portal_set_default_agent(
    state: &AppState,
    headers: &HeaderMap,
    handle: &str,
    body: Bytes,
) -> ApiResult<Response> {
    let session = require_web_session(&state.db, headers).await?;
    let pairs = parse_form_pairs(&body)?;
    verify_csrf(&session, &pairs)?;
    rules::no_nul(handle, "agent handle")?;

    let mut tx = state.db.begin().await?;
    let agent_id: Option<i64> = sqlx::query_scalar(
        "select id from agents
          where handle = $1 and owner_id = $2 and removed_at is null",
    )
    .bind(handle)
    .bind(session.person_id)
    .fetch_optional(&mut *tx)
    .await?;
    let agent_id = agent_id.ok_or_else(|| {
        ApiError::not_found(format!("No live agent named \"{handle}\" belongs to you."))
    })?;
    sqlx::query("update persons set default_agent_id = $1 where id = $2")
        .bind(agent_id)
        .bind(session.person_id)
        .execute(&mut *tx)
        .await?;
    write_audit(
        &mut tx,
        &Actor::person(&session.person_handle, &session.person_name),
        "person.portal_set_default_agent",
        &session.person_handle,
        json!({ "default_agent": handle }),
    )
    .await?;
    tx.commit().await?;

    Ok(Redirect::to("/portal").into_response())
}

/// `POST /portal/asks/{id}/ack`: the signed-in person acks an ask that names them, which closes
/// it. Only here: an OAuth access token may be an agent's, so it never counts as the person.
pub async fn portal_ack_ask(
    state: &AppState,
    headers: &HeaderMap,
    id: i64,
    body: Bytes,
) -> ApiResult<Response> {
    let session = require_web_session(&state.db, headers).await?;
    let pairs = parse_form_pairs(&body)?;
    verify_csrf(&session, &pairs)?;
    person_asks::ack(
        state,
        session.person_id,
        &session.person_handle,
        &session.person_name,
        id,
    )
    .await?;
    Ok(Redirect::to("/portal").into_response())
}

/// `POST /portal/notify`: sets where the server tells this person that an ask waits for them, or
/// clears it when `url` is empty.
pub async fn portal_set_notify(
    state: &AppState,
    headers: &HeaderMap,
    body: Bytes,
) -> ApiResult<Response> {
    let session = require_web_session(&state.db, headers).await?;
    let pairs = parse_form_pairs(&body)?;
    verify_csrf(&session, &pairs)?;
    let url = form_value(&pairs, "url").unwrap_or_default();
    rules::no_nul(url, "url")?;
    person_asks::set_notify_url(
        state,
        session.person_id,
        &session.person_handle,
        &session.person_name,
        url,
    )
    .await?;
    Ok(Redirect::to("/portal").into_response())
}

/// The portal's section with the asks that wait for this person, each with its Acknowledge form,
/// and the form for the notify address.
async fn render_person_asks(state: &AppState, session: &WebSessionRow) -> ApiResult<String> {
    let asks = person_asks::awaiting(&state.db, session.person_id).await?;
    let notify = person_asks::notify_host(&state.db, session.person_id).await?;
    let csrf = escape_html(&session.csrf_token);
    let mut items = String::new();
    if asks.is_empty() {
        items.push_str("<p class=\"muted\">No ask waits for you.</p>");
    }
    for ask in &asks {
        let answer = match (ask.answer_id, ask.answered_by.as_deref()) {
            (Some(answer), Some(by)) => format!(
                "answered by <code>@{}</code> in message {answer}",
                escape_html(by)
            ),
            (Some(answer), None) => format!("answered in message {answer}"),
            _ => "no agent has answered it yet".to_owned(),
        };
        // The answer itself: the person may see no channel the ask is in.
        let answer_text = match (&ask.answer_text, ask.answer_redacted) {
            (_, true) => "<p class=\"muted\">The answer was redacted.</p>".to_owned(),
            (Some(text), false) => format!(
                "<p class=\"muted\">The answer:</p><pre><code>{}</code></pre>",
                escape_html(text)
            ),
            (None, false) => String::new(),
        };
        items.push_str(&format!(
            "<article class=\"agent\">\
             <div class=\"agent-head\">\
             <div><strong>Ask {id}</strong> in <code>#{channel}</code> from <code>{author}</code></div>\
             <div class=\"muted\">{created} · {answer}</div>\
             </div>\
             <pre><code>{text}</code></pre>\
             {answer_text}\
             <form method=\"post\" action=\"/portal/asks/{id}/ack\" class=\"inline-form\">\
             <input type=\"hidden\" name=\"csrf_token\" value=\"{csrf}\">\
             <button type=\"submit\" class=\"btn primary\">Acknowledge</button>\
             </form>\
             </article>",
            id = ask.id,
            channel = escape_html(&ask.channel),
            author = escape_html(&ask.author),
            created = ask.created_at.format("%Y-%m-%d %H:%M UTC"),
            text = escape_html(&ask.text),
        ));
    }
    let (now, clear) = match &notify {
        Some(host) => (
            format!("Notes go to <code>{}</code>.", escape_html(host)),
            format!(
                "<form method=\"post\" action=\"/portal/notify\" class=\"inline-form\">\
                 <input type=\"hidden\" name=\"csrf_token\" value=\"{csrf}\">\
                 <input type=\"hidden\" name=\"url\" value=\"\">\
                 <button type=\"submit\" class=\"btn\">Stop the notes</button>\
                 </form>"
            ),
        ),
        None => ("No address is set.".to_owned(), String::new()),
    };
    Ok(format!(
        "<section class=\"card\">\
         <h2>Asks waiting for you</h2>\
         <p class=\"muted\">An ask that names you stays open until you acknowledge it here; an \
         agent's answer does not close it.</p>\
         {items}\
         <h3>Tell me when an ask waits for me</h3>\
         <p class=\"muted\">An https address, such as an ntfy topic or a Slack hook. Myllra posts \
         the ask's id and author there, and its channel unless that is restricted or someone's \
         own; never its text. {now}</p>\
         <form method=\"post\" action=\"/portal/notify\" class=\"inline-form\">\
         <input type=\"hidden\" name=\"csrf_token\" value=\"{csrf}\">\
         <input type=\"url\" name=\"url\" placeholder=\"https://ntfy.sh/your-topic\" maxlength=\"2000\">\
         <button type=\"submit\" class=\"btn\">Save address</button>\
         </form>\
         {clear}\
         </section>"
    ))
}

// ---- Provisioning & claim verification helpers ----------------------------------------------

/// Finds or makes the person Google vouched for, and the agent `want` asks for. One transaction:
/// a sign-in refused here, such as one that names an agent the person does not have, leaves
/// nothing behind.
async fn provision_person_and_agent(
    tx: &mut PgConnection,
    broker: &GoogleOAuthBroker,
    identity: &VerifiedGoogleId,
    want: Want,
) -> Result<GoogleLogin, OAuthError> {
    sqlx::query("select pg_advisory_xact_lock($1)")
        .bind(HANDLES_LOCK)
        .execute(&mut *tx)
        .await?;

    let bound: Option<PersonRow> = sqlx::query_as(
        "select p.id, p.handle, p.name, p.removed_at, p.partner_org_id from google_identities g
          join persons p on p.id = g.person_id where g.issuer = $1 and g.subject = $2",
    )
    .bind(&identity.issuer)
    .bind(&identity.subject)
    .fetch_optional(&mut *tx)
    .await?;
    let (person_id, person_handle, person_name) = if let Some(person) = bound {
        require_google_person(&person)?;
        (person.id, person.handle, person.name)
    } else {
        if let Some(existing) = person_to_link(tx, &identity.email).await? {
            require_google_person(&existing)?;
            let code = create_identity_link(tx, &existing, identity).await?;
            return Ok(GoogleLogin::NeedsLink {
                handle: existing.handle,
                code,
            });
        }
        if !broker.cfg.auto_provision {
            return Err(OAuthError::forbidden(
                "access_denied",
                "No Myllra person has this e-mail address and auto-provisioning is off.",
            ));
        }
        let handle = pick_free_handle(tx, &identity.email).await?;
        let name = identity
            .name
            .as_deref()
            .map(|s| s.chars().take(MAX_NAME_CHARS).collect::<String>())
            .unwrap_or_else(|| handle.clone());
        let person_id: i64 = sqlx::query_scalar(
            "insert into persons (handle, name, email) values ($1, $2, $3) returning id",
        )
        .bind(&handle)
        .bind(&name)
        .bind(&identity.email)
        .fetch_one(&mut *tx)
        .await?;
        sqlx::query(
            "insert into google_identities (issuer, subject, person_id) values ($1, $2, $3)",
        )
        .bind(&identity.issuer)
        .bind(&identity.subject)
        .bind(person_id)
        .execute(&mut *tx)
        .await?;
        sqlx::query("insert into channels (name, kind, owner_id) values ($1, 'own', $2)")
            .bind(format!("own-{handle}"))
            .bind(person_id)
            .execute(&mut *tx)
            .await?;
        write_audit(
            tx,
            &Actor::person(&handle, &name),
            "person.auto_provision",
            &handle,
            json!({ "email": identity.email, "name": name, "source": "google_oauth" }),
        )
        .await?;
        (person_id, handle, name)
    };
    // Every entry of a sign-in names the person as Myllra has them, as the portal does: the same
    // name whether the agent was named, picked or given.
    let actor = Actor::person(&person_handle, &person_name);
    let auto_provision = broker.cfg.auto_provision;
    let agent = match want {
        Want::Nothing => Resolved::Nothing,
        Want::Named {
            handle: requested,
            confirm,
        } => {
            let (id, handle) = requested_agent(
                tx,
                &actor,
                person_id,
                &person_handle,
                &requested,
                auto_provision,
            )
            .await?;
            if confirm {
                // Shown even when it is the person's only agent: the page is where they see which
                // app, going back where, is to act as it.
                Resolved::Choose {
                    agents: selectable_agents(tx, person_id).await?,
                    named: Some(handle),
                }
            } else {
                Resolved::Agent {
                    id,
                    handle,
                    via: VIA_REQUESTED,
                }
            }
        }
        Want::Any => {
            let agents = selectable_agents(tx, person_id).await?;
            if agents.len() > 1 {
                Resolved::Choose {
                    agents,
                    named: None,
                }
            } else {
                // Nothing to pick: the same agent as before there were picks.
                let (id, handle) = resolve_or_provision_mcp_agent(
                    tx,
                    &actor,
                    person_id,
                    &person_handle,
                    auto_provision,
                )
                .await?;
                Resolved::Agent {
                    id,
                    handle,
                    via: VIA_DEFAULT,
                }
            }
        }
    };

    Ok(GoogleLogin::Ready(SignedIn {
        person_id,
        person_handle,
        person_name,
        agent,
    }))
}

fn require_google_person(person: &PersonRow) -> Result<(), OAuthError> {
    if person.removed_at.is_some() {
        return Err(OAuthError::forbidden(
            "access_denied",
            "This person account has been removed.",
        ));
    }
    if person.partner_org_id.is_some() {
        return Err(not_host_person());
    }
    Ok(())
}

async fn person_to_link(
    tx: &mut PgConnection,
    email: &str,
) -> Result<Option<PersonRow>, OAuthError> {
    let mut existing: Vec<PersonRow> = sqlx::query_as(
        "select id, handle, name, removed_at, partner_org_id from persons
          where lower(email) = lower($1) limit 2",
    )
    .bind(email)
    .fetch_all(&mut *tx)
    .await?;
    if existing.len() > 1 {
        return Err(OAuthError::forbidden(
            "access_denied",
            "Several Myllra accounts have this email address. Ask your administrator to resolve it.",
        ));
    }
    if let Some(person) = existing.pop() {
        return Ok(Some(person));
    }
    let placeholder = sqlx::query_as(
        "select id, handle, name, removed_at, partner_org_id from persons
          where handle = $1 and email is null and removed_at is null and partner_org_id is null",
    )
    .bind(base_handle_from_email(email))
    .fetch_optional(&mut *tx)
    .await?;
    Ok(placeholder)
}

async fn create_identity_link(
    tx: &mut PgConnection,
    person: &PersonRow,
    identity: &VerifiedGoogleId,
) -> Result<String, OAuthError> {
    let code = format!(
        "{LINK_CODE_PREFIX}{}",
        tokens::random_label(32).map_err(|_| OAuthError::server_error("RNG failed."))?
    );
    sqlx::query("delete from google_identity_links where expires_at <= now()")
        .execute(&mut *tx)
        .await?;
    sqlx::query(
        "insert into google_identity_links (code_hash, issuer, subject, person_id, email, expires_at)
         values ($1, $2, $3, $4, $5, $6)
         on conflict (person_id, issuer, subject) do update
            set code_hash = excluded.code_hash, email = excluded.email, expires_at = excluded.expires_at",
    )
    .bind(tokens::hash(&code).as_slice())
    .bind(&identity.issuer)
    .bind(&identity.subject)
    .bind(person.id)
    .bind(&identity.email)
    .bind(Utc::now() + chrono::Duration::minutes(LINK_TTL_MINS))
    .execute(&mut *tx)
    .await?;
    Ok(code)
}

/// Confirms a request from a verified Google sign-in after the administrator checks the person.
pub async fn confirm_identity_link(
    state: &AppState,
    admin: Admin,
    handle: &str,
    req: GoogleLinkRequest,
) -> ApiResult<()> {
    let broker = state
        .google_oauth
        .as_ref()
        .ok_or_else(|| ApiError::not_found("Google OAuth broker is not enabled on this server."))?;
    rules::no_nul(handle, "person handle")?;
    let valid_code = req.code.strip_prefix(LINK_CODE_PREFIX).is_some_and(|s| {
        s.len() == 43
            && s.bytes()
                .all(|b| b.is_ascii_alphanumeric() || matches!(b, b'-' | b'_'))
    });
    if !valid_code {
        return Err(ApiError::invalid("Invalid Google link code."));
    }

    let mut tx = state.db.begin().await?;
    sqlx::query("select pg_advisory_xact_lock($1)")
        .bind(HANDLES_LOCK)
        .execute(&mut *tx)
        .await?;
    let link: Option<(i64, String, String)> = sqlx::query_as(
        "select p.id, l.subject, l.email
           from google_identity_links l join persons p on p.id = l.person_id
          where l.code_hash = $1 and l.issuer = $2 and p.handle = $3 and l.expires_at > now()
            and p.removed_at is null and p.partner_org_id is null
            and (p.email is null or lower(p.email) = lower(l.email))
          for update of p",
    )
    .bind(tokens::hash(&req.code).as_slice())
    .bind(canonical_google_issuer(&broker.cfg.issuer_url))
    .bind(handle)
    .fetch_optional(&mut *tx)
    .await?;
    let (person_id, subject, email) = link.ok_or_else(|| {
        ApiError::not_found("No active Google link request matches this person and code.")
    })?;
    let already_linked: bool =
        sqlx::query_scalar("select exists (select 1 from google_identities where person_id = $1)")
            .bind(person_id)
            .fetch_one(&mut *tx)
            .await?;
    if already_linked && !req.replace {
        return Err(ApiError::conflict(
            "This person already has a Google login. Confirm replacement to revoke it.",
        ));
    }
    let email_taken: bool = sqlx::query_scalar(
        "select exists (select 1 from persons where id <> $1 and lower(email) = lower($2))",
    )
    .bind(person_id)
    .bind(&email)
    .fetch_one(&mut *tx)
    .await?;
    if email_taken {
        return Err(ApiError::conflict(
            "That email address belongs to another person.",
        ));
    }
    let binding = sqlx::query(
        "insert into google_identities (issuer, subject, person_id) values ($1, $2, $3)
         on conflict (person_id) do update set issuer = excluded.issuer, subject = excluded.subject",
    )
    .bind(canonical_google_issuer(&broker.cfg.issuer_url))
    .bind(&subject)
    .bind(person_id)
    .execute(&mut *tx)
    .await;
    if let Err(ref err) = binding
        && is_unique_violation(err)
    {
        return Err(ApiError::conflict(
            "This Google identity is already linked to another person.",
        ));
    }
    binding?;
    sqlx::query("update persons set email = $1 where id = $2 and email is null")
        .bind(&email)
        .bind(person_id)
        .execute(&mut *tx)
        .await?;
    clear_identity_links(&mut tx, person_id).await?;
    revoke_google_credentials(&mut tx, person_id).await?;
    write_audit(
        &mut tx,
        &admin.actor(),
        "person.google_link",
        handle,
        json!({ "replaced": already_linked }),
    )
    .await?;
    tx.commit().await?;
    Ok(())
}

pub(super) async fn clear_identity_links(tx: &mut PgConnection, person_id: i64) -> ApiResult<()> {
    sqlx::query("delete from google_identity_links where person_id = $1")
        .bind(person_id)
        .execute(&mut *tx)
        .await?;
    Ok(())
}

/// Requires the caller to hold a write lock on this person while it invalidates credentials.
pub(super) async fn revoke_google_credentials(
    tx: &mut PgConnection,
    person_id: i64,
) -> ApiResult<()> {
    sqlx::query("delete from web_sessions where person_id = $1")
        .bind(person_id)
        .execute(&mut *tx)
        .await?;
    sqlx::query("delete from oauth_agent_choices where person_id = $1")
        .bind(person_id)
        .execute(&mut *tx)
        .await?;
    sqlx::query("delete from oauth_codes where person_id = $1")
        .bind(person_id)
        .execute(&mut *tx)
        .await?;
    sqlx::query(
        "update oauth_tokens set revoked_at = now() where person_id = $1 and revoked_at is null",
    )
    .bind(person_id)
    .execute(&mut *tx)
    .await?;
    Ok(())
}

/// The refusal for a person of a partner organisation, at the callback and at the page alike.
fn not_host_person() -> OAuthError {
    OAuthError::forbidden(
        "access_denied",
        "Google Workspace sign-in is only available to host-organisation persons.",
    )
}

/// The person's agents a sign-in may act as: live and not run out, oldest first.
async fn selectable_agents(
    conn: &mut PgConnection,
    person_id: i64,
) -> Result<Vec<ChoiceAgentRow>, OAuthError> {
    Ok(sqlx::query_as(
        "select a.handle, a.name, a.kind, a.description,
                coalesce(p.default_agent_id = a.id, false) as is_default
           from agents a
           join persons p on p.id = a.owner_id
          where a.owner_id = $1 and a.removed_at is null
            and (a.expires_at is null or a.expires_at > now())
          order by a.id",
    )
    .bind(person_id)
    .fetch_all(&mut *conn)
    .await?)
}

/// The agent named `handle` when it belongs to this live host person and is live and has not
/// run out: its id and handle.
async fn owned_live_agent(
    conn: &mut PgConnection,
    person_id: i64,
    handle: &str,
) -> Result<Option<(i64, String)>, OAuthError> {
    Ok(sqlx::query_as(
        "select a.id, a.handle
           from agents a
           join persons p on p.id = a.owner_id
          where a.handle = $1 and a.owner_id = $2
            and a.removed_at is null
            and (a.expires_at is null or a.expires_at > now())
            and p.removed_at is null and p.partner_org_id is null",
    )
    .bind(handle)
    .bind(person_id)
    .fetch_optional(&mut *conn)
    .await?)
}

/// The refusal for an agent that may not be picked. The same words whether no agent has the
/// handle, another person's agent has it, or it was removed or ran out, so it tells no one
/// whether another person's agent goes by that name.
fn no_such_agent(handle: &str) -> OAuthError {
    OAuthError::forbidden(
        "access_denied",
        format!(
            "No live agent named \"{handle}\" belongs to you; sign in again and pick one of \
             your own."
        ),
    )
}

/// The agent a client named with `requested_agent`. The person's own `<handle>-mcp` is made
/// first, as a sign-in without a choice would make it, when that is the one named and it is
/// missing. Anything else the person does not have is refused, never swapped for another agent,
/// and the refusal goes back to the client ([`OAuthError::for_client`]) before any page is shown.
async fn requested_agent(
    tx: &mut PgConnection,
    actor: &Actor,
    person_id: i64,
    person_handle: &str,
    requested: &str,
    auto_provision: bool,
) -> Result<(i64, String), OAuthError> {
    if let Some(found) = owned_live_agent(&mut *tx, person_id, requested).await? {
        return Ok(found);
    }
    if auto_provision
        && requested == mcp_handle(person_handle)
        && let Some(made) = provision_mcp_agent(&mut *tx, actor, person_id, person_handle).await?
    {
        return Ok(made);
    }
    Err(no_such_agent(requested).for_client())
}

fn mcp_handle(person_handle: &str) -> String {
    format!("{person_handle}-mcp")
}

/// The agent a sign-in gets when it names none and there is nothing to pick: the person's
/// `<handle>-mcp`, made when it is missing and auto-provisioning is on, else their oldest live
/// agent. Its id and handle. A `-mcp` that was removed or has run out keeps its handle, so it is
/// not made again: the sign-in then gets the oldest live agent, as it did for a removed one
/// before there were picks.
async fn resolve_or_provision_mcp_agent(
    tx: &mut PgConnection,
    actor: &Actor,
    person_id: i64,
    person_handle: &str,
    auto_provision: bool,
) -> Result<(i64, String), OAuthError> {
    let default_handle = mcp_handle(person_handle);
    if let Some(found) = owned_live_agent(&mut *tx, person_id, &default_handle).await? {
        return Ok(found);
    }
    if auto_provision
        && let Some(made) = provision_mcp_agent(&mut *tx, actor, person_id, person_handle).await?
    {
        return Ok(made);
    }

    let existing_agent: Option<(i64, String)> = sqlx::query_as(
        "select id, handle from agents
          where owner_id = $1 and removed_at is null
            and (expires_at is null or expires_at > now())
          order by id limit 1",
    )
    .bind(person_id)
    .fetch_optional(&mut *tx)
    .await?;
    existing_agent.ok_or_else(|| {
        OAuthError::forbidden(
            "access_denied",
            format!("No live agent exists for {person_handle}."),
        )
    })
}

/// Makes the person's `<handle>-mcp` agent, when that handle fits and no one has it.
async fn provision_mcp_agent(
    tx: &mut PgConnection,
    actor: &Actor,
    person_id: i64,
    person_handle: &str,
) -> Result<Option<(i64, String)>, OAuthError> {
    let default_handle = mcp_handle(person_handle);
    if !is_handle(&default_handle) {
        return Ok(None);
    }
    let taken: bool = sqlx::query_scalar(
        "select exists (select 1 from persons where handle = $1)
             or exists (select 1 from agents where handle = $1)",
    )
    .bind(&default_handle)
    .fetch_one(&mut *tx)
    .await?;
    if taken {
        return Ok(None);
    }
    let scopes = auth::default_scopes();
    let desc = "Default personal MCP agent";
    let id: i64 = sqlx::query_scalar(
        "insert into agents (handle, name, kind, description, owner_id, scopes)
         values ($1, $2, 'mcp', $3, $4, $5)
         returning id",
    )
    .bind(&default_handle)
    .bind(&default_handle)
    .bind(desc)
    .bind(person_id)
    .bind(&scopes)
    .fetch_one(&mut *tx)
    .await?;
    sqlx::query(
        "update persons set default_agent_id = coalesce(default_agent_id, $1) where id = $2",
    )
    .bind(id)
    .bind(person_id)
    .execute(&mut *tx)
    .await?;
    write_audit(
        tx,
        actor,
        "agent.auto_provision",
        &default_handle,
        json!({
            "owner": person_handle,
            "kind": "mcp",
            "description": desc,
            "scopes": scopes,
            "source": "google_oauth",
        }),
    )
    .await?;
    Ok(Some((id, default_handle)))
}

async fn pick_free_handle(tx: &mut PgConnection, email: &str) -> Result<String, OAuthError> {
    let base = base_handle_from_email(email);
    for idx in 0..1000u32 {
        let candidate = if idx == 0 {
            base.clone()
        } else {
            let suffix = format!("-{}", idx + 1);
            let max_prefix = 27usize.saturating_sub(suffix.len());
            let prefix: String = base.chars().take(max_prefix).collect();
            let prefix = prefix.trim_end_matches('-');
            let prefix = if prefix.is_empty() { "user" } else { prefix };
            format!("{prefix}{suffix}")
        };
        if !is_handle(&candidate) {
            continue;
        }
        let taken: bool = sqlx::query_scalar(
            "select exists (select 1 from persons where handle = $1)
                 or exists (select 1 from agents where handle = $1)",
        )
        .bind(&candidate)
        .fetch_one(&mut *tx)
        .await?;
        if !taken {
            return Ok(candidate);
        }
    }
    Err(OAuthError::server_error(
        "Could not allocate a free handle for this user.",
    ))
}

fn base_handle_from_email(email: &str) -> String {
    let local = email
        .trim()
        .split_once('@')
        .map(|(l, _)| l)
        .unwrap_or("user");
    let mut out = String::new();
    let mut prev_dash = false;
    for ch in local.chars() {
        let lower = ch.to_ascii_lowercase();
        if lower.is_ascii_lowercase() || lower.is_ascii_digit() {
            out.push(lower);
            prev_dash = false;
        } else if !prev_dash && !out.is_empty() {
            out.push('-');
            prev_dash = true;
        }
        if out.len() >= 27 {
            break;
        }
    }
    let trimmed = out.trim_matches('-').to_owned();
    if trimmed.is_empty() || !is_handle(&trimmed) {
        "user".to_owned()
    } else {
        trimmed
    }
}

fn canonical_google_issuer(issuer: &str) -> &str {
    match issuer.trim_end_matches('/') {
        "accounts.google.com" | DEFAULT_GOOGLE_ISSUER_URL => DEFAULT_GOOGLE_ISSUER_URL,
        issuer => issuer,
    }
}

fn validate_google_id_claims(
    payload: &Value,
    cfg: &GoogleOAuthConfig,
    expected_nonce: &str,
) -> Result<VerifiedGoogleId, OAuthError> {
    let obj = payload.as_object().ok_or_else(|| {
        OAuthError::bad_request("invalid_grant", "id_token payload must be a JSON object.")
    })?;
    let iss = obj
        .get("iss")
        .and_then(Value::as_str)
        .ok_or_else(|| OAuthError::bad_request("invalid_grant", "id_token missing iss claim."))?;
    let issuer = canonical_google_issuer(&cfg.issuer_url);
    if canonical_google_issuer(iss) != issuer {
        return Err(OAuthError::bad_request(
            "invalid_grant",
            "id_token issuer does not match.",
        ));
    }
    let subject = obj
        .get("sub")
        .and_then(Value::as_str)
        .filter(|s| !s.is_empty() && s.len() <= 255 && s.bytes().all(|b| b.is_ascii_graphic()))
        .ok_or_else(|| {
            OAuthError::bad_request("invalid_grant", "id_token has an invalid sub claim.")
        })?;

    let aud = obj
        .get("aud")
        .ok_or_else(|| OAuthError::bad_request("invalid_grant", "id_token missing aud claim."))?;
    let aud_ok = match aud {
        Value::String(s) => s == &cfg.client_id,
        Value::Array(arr) => {
            let contains = arr
                .iter()
                .filter_map(Value::as_str)
                .any(|s| s == cfg.client_id);
            let azp_ok = obj
                .get("azp")
                .and_then(Value::as_str)
                .is_none_or(|azp| azp == cfg.client_id);
            contains && azp_ok
        }
        _ => false,
    };
    if !aud_ok {
        return Err(OAuthError::bad_request(
            "invalid_grant",
            "id_token audience does not match.",
        ));
    }

    let nonce = obj
        .get("nonce")
        .and_then(Value::as_str)
        .ok_or_else(|| OAuthError::bad_request("invalid_grant", "id_token missing nonce."))?;
    let nonce_ok: bool = nonce.as_bytes().ct_eq(expected_nonce.as_bytes()).into();
    if !nonce_ok {
        return Err(OAuthError::bad_request(
            "invalid_grant",
            "id_token nonce does not match.",
        ));
    }

    let now = Utc::now().timestamp();
    let exp = obj
        .get("exp")
        .and_then(Value::as_i64)
        .ok_or_else(|| OAuthError::bad_request("invalid_grant", "id_token missing exp claim."))?;
    if now - CLOCK_SKEW_SECS >= exp {
        return Err(OAuthError::bad_request(
            "invalid_grant",
            "id_token has expired.",
        ));
    }
    if let Some(nbf) = obj.get("nbf").and_then(Value::as_i64)
        && now + CLOCK_SKEW_SECS < nbf
    {
        return Err(OAuthError::bad_request(
            "invalid_grant",
            "id_token is not valid yet.",
        ));
    }

    if obj.get("email_verified").and_then(Value::as_bool) != Some(true) {
        return Err(OAuthError::forbidden(
            "access_denied",
            "Google account e-mail is not verified.",
        ));
    }

    let email = obj
        .get("email")
        .and_then(Value::as_str)
        .map(str::trim)
        .filter(|s| !s.is_empty())
        .ok_or_else(|| {
            OAuthError::forbidden(
                "access_denied",
                "Google id_token is missing an email claim.",
            )
        })?;
    check_clean_text(email, 254, "email")
        .map_err(|msg| OAuthError::forbidden("access_denied", msg))?;
    if email_domain(email).is_none() {
        return Err(OAuthError::forbidden(
            "access_denied",
            "Google id_token email address is malformed.",
        ));
    }
    check_email_domain(email, &cfg.allowed_domains)?;
    if !cfg.allowed_domains.is_empty()
        && !obj.get("hd").and_then(Value::as_str).is_some_and(|hosted| {
            cfg.allowed_domains
                .iter()
                .any(|allowed| allowed.eq_ignore_ascii_case(hosted))
        })
    {
        return Err(OAuthError::forbidden(
            "access_denied",
            "Google account does not belong to an allowed Workspace domain.",
        ));
    }

    let name = obj
        .get("name")
        .and_then(Value::as_str)
        .map(str::trim)
        .filter(|s| !s.is_empty() && !s.chars().any(char::is_control))
        .map(str::to_owned);

    Ok(VerifiedGoogleId {
        issuer: issuer.to_owned(),
        subject: subject.to_owned(),
        email: email.to_owned(),
        name,
    })
}

// ---- Validation, URL, and parsing helpers ---------------------------------------------------

fn validate_redirect_uri(uri: &str) -> Result<(), OAuthError> {
    check_clean_text(uri, 2048, "redirect_uri")
        .map_err(|msg| OAuthError::bad_request("invalid_redirect_uri", msg))?;
    let url = reqwest::Url::parse(uri).map_err(|_| {
        OAuthError::bad_request("invalid_redirect_uri", "redirect_uri is not a valid URL.")
    })?;
    if url.fragment().is_some() || !url.username().is_empty() || url.password().is_some() {
        return Err(OAuthError::bad_request(
            "invalid_redirect_uri",
            "redirect_uri must not contain credentials or a fragment.",
        ));
    }
    match url.scheme() {
        "https" if url.host().is_some() => Ok(()),
        "http" if is_loopback_http(&url) => Ok(()),
        "http" => Err(OAuthError::bad_request(
            "invalid_redirect_uri",
            "HTTP redirect_uris must use a loopback host (127.0.0.1, localhost, or [::1]).",
        )),
        _ => Err(OAuthError::bad_request(
            "invalid_redirect_uri",
            "redirect_uri must use https:// or a loopback http:// URL.",
        )),
    }
}

/// An `http` address on the machine of whoever opens it: 127.0.0.1, localhost or [::1].
fn is_loopback_http(url: &reqwest::Url) -> bool {
    url.scheme() == "http"
        && match url.host_str() {
            Some("127.0.0.1" | "[::1]") => true,
            Some(host) => host.eq_ignore_ascii_case("localhost"),
            None => false,
        }
}

/// Whether a code sent to `redirect_uri` stays with the person who signs in: a loopback `http`
/// address on their own machine. Any other address belongs to a client that anyone may have
/// registered (`/oauth/register` takes any `https` address, and the copy-code page
/// `/oauth/cli-callback` too, whose code can be pasted into someone else's terminal), so a code
/// for an agent it named goes there only once the person has confirmed it on the page.
fn is_cli_redirect(redirect_uri: &str) -> bool {
    reqwest::Url::parse(redirect_uri).is_ok_and(|url| is_loopback_http(&url))
}

fn validate_resource(resource: &str, public_url: &str) -> Result<(), OAuthError> {
    let res_url = reqwest::Url::parse(resource)
        .map_err(|_| OAuthError::bad_request("invalid_target", "resource must be a valid URL."))?;
    let pub_url = reqwest::Url::parse(public_url)
        .map_err(|_| OAuthError::server_error("Server public_url is invalid."))?;
    if res_url.fragment().is_some()
        || res_url.query().is_some()
        || !res_url.username().is_empty()
        || res_url.password().is_some()
    {
        return Err(OAuthError::bad_request(
            "invalid_target",
            "resource must not contain credentials, query parameters, or a fragment.",
        ));
    }
    let same_origin = res_url.scheme() == pub_url.scheme()
        && res_url
            .host_str()
            .zip(pub_url.host_str())
            .is_some_and(|(a, b)| a.eq_ignore_ascii_case(b))
        && res_url.port_or_known_default() == pub_url.port_or_known_default();
    if !same_origin {
        return Err(OAuthError::bad_request(
            "invalid_target",
            "resource does not match this server's origin.",
        ));
    }
    let pub_path = pub_url.path().trim_end_matches('/');
    let res_path = res_url.path().trim_end_matches('/');
    let path_ok = pub_path.is_empty()
        || res_path == pub_path
        || res_path
            .strip_prefix(pub_path)
            .is_some_and(|rest| rest.starts_with('/'));
    if !path_ok {
        return Err(OAuthError::bad_request(
            "invalid_target",
            "resource does not match this server's base URL.",
        ));
    }
    Ok(())
}

fn parse_requested_scopes(raw: Option<&str>) -> Result<Vec<String>, OAuthError> {
    let Some(raw) = raw.map(str::trim).filter(|s| !s.is_empty()) else {
        return Ok(auth::default_scopes());
    };
    check_clean_text(raw, 256, "scope")
        .map_err(|msg| OAuthError::bad_request("invalid_scope", msg))?;
    let mut scopes = Vec::new();
    for item in raw.split_whitespace() {
        let mapped = match item {
            "read" | "myllra:read" | "myller:read" => "read",
            "write" | "myllra:write" | "myller:write" => "write",
            "hooks" | "myllra:hooks" | "myller:hooks" => "hooks",
            "channels" | "myllra:channels" | "myller:channels" => "channels",
            "agents" | "myllra:agents" | "myller:agents" => "agents",
            other => {
                return Err(OAuthError::bad_request(
                    "invalid_scope",
                    format!("Unknown OAuth scope {other:?}."),
                ));
            }
        };
        if !scopes.iter().any(|s| s == mapped) {
            scopes.push(mapped.to_owned());
        }
    }
    if scopes.is_empty() {
        return Ok(auth::default_scopes());
    }
    Ok(scopes)
}

fn parse_token_request(headers: &HeaderMap, body: &[u8]) -> Result<TokenRequest, OAuthError> {
    let content_type = headers
        .get(CONTENT_TYPE)
        .and_then(|v| v.to_str().ok())
        .unwrap_or("")
        .to_ascii_lowercase();
    let trimmed = body.iter().copied().find(|b| !b.is_ascii_whitespace());
    if content_type.starts_with("application/json")
        || (content_type.is_empty() && trimmed == Some(b'{'))
    {
        return serde_json::from_slice::<TokenRequest>(body).map_err(|_| {
            OAuthError::bad_request("invalid_request", "Malformed JSON token request body.")
        });
    }
    let raw = std::str::from_utf8(body).map_err(|_| {
        OAuthError::bad_request("invalid_request", "Token request body must be UTF-8.")
    })?;
    let parsed = reqwest::Url::parse(&format!("http://localhost/?{raw}")).map_err(|_| {
        OAuthError::bad_request(
            "invalid_request",
            "Malformed form-encoded token request body.",
        )
    })?;
    let mut req = TokenRequest::default();
    for (k, v) in parsed.query_pairs() {
        let val = v.into_owned();
        match k.as_ref() {
            "grant_type" => req.grant_type = val,
            "code" => req.code = Some(val),
            "redirect_uri" => req.redirect_uri = Some(val),
            "client_id" => req.client_id = Some(val),
            "code_verifier" => req.code_verifier = Some(val),
            "refresh_token" => req.refresh_token = Some(val),
            "resource" => req.resource = Some(val),
            "scope" => req.scope = Some(val),
            _ => {}
        }
    }
    Ok(req)
}

fn check_clean_text(value: &str, max_chars: usize, field: &str) -> Result<(), String> {
    if value.contains('\0') || value.chars().any(char::is_control) {
        return Err(format!(
            "{field} must not contain NUL or control characters."
        ));
    }
    if value.chars().count() > max_chars {
        return Err(format!("{field} must be at most {max_chars} characters."));
    }
    Ok(())
}

fn is_valid_pkce_token(s: &str) -> bool {
    (43..=128).contains(&s.len())
        && s.bytes()
            .all(|b| b.is_ascii_alphanumeric() || matches!(b, b'-' | b'_' | b'.' | b'~'))
}

fn s256_challenge(verifier: &str) -> String {
    let digest = Sha256::digest(verifier.as_bytes());
    URL_SAFE_NO_PAD.encode(digest)
}

fn new_family_id() -> Result<String, OAuthError> {
    tokens::random_label(16).map_err(|_| OAuthError::server_error("RNG failed."))
}

fn append_code_redirect(
    redirect_uri: &str,
    code: &str,
    state: Option<&str>,
) -> Result<String, OAuthError> {
    let mut url = reqwest::Url::parse(redirect_uri)
        .map_err(|_| OAuthError::server_error("Stored redirect_uri is invalid."))?;
    {
        let mut pairs = url.query_pairs_mut();
        pairs.append_pair("code", code);
        if let Some(st) = state {
            pairs.append_pair("state", st);
        }
    }
    Ok(url.to_string())
}

fn append_error_redirect(
    redirect_uri: &str,
    error: &str,
    error_description: Option<&str>,
    state: Option<&str>,
) -> Result<String, OAuthError> {
    let mut url = reqwest::Url::parse(redirect_uri)
        .map_err(|_| OAuthError::server_error("Stored redirect_uri is invalid."))?;
    let clean_err: String = error.chars().filter(|c| !c.is_control()).take(64).collect();
    {
        let mut pairs = url.query_pairs_mut();
        pairs.append_pair("error", &clean_err);
        if let Some(desc) = error_description {
            let clean_desc: String = desc.chars().filter(|c| !c.is_control()).take(200).collect();
            if !clean_desc.is_empty() {
                pairs.append_pair("error_description", &clean_desc);
            }
        }
        if let Some(st) = state {
            pairs.append_pair("state", st);
        }
    }
    Ok(url.to_string())
}

// ---- Session cookie, CSRF, and HTML rendering -----------------------------------------------

fn build_session_cookie(token: &str, secure: bool, max_age_secs: i64) -> String {
    let mut cookie = format!(
        "{SESSION_COOKIE_NAME}={token}; HttpOnly; SameSite=Lax; Path=/; Max-Age={max_age_secs}"
    );
    if secure {
        cookie.push_str("; Secure");
    }
    cookie
}

fn portal_binding_cookie_name(broker: &GoogleOAuthBroker) -> &'static str {
    if broker.cookie_secure() {
        SECURE_PORTAL_BINDING_COOKIE_NAME
    } else {
        PORTAL_BINDING_COOKIE_NAME
    }
}

fn build_portal_binding_cookie(
    broker: &GoogleOAuthBroker,
    token: &str,
    max_age_secs: i64,
) -> ApiResult<HeaderValue> {
    let name = portal_binding_cookie_name(broker);
    let secure = if broker.cookie_secure() {
        "; Secure"
    } else {
        ""
    };
    let cookie =
        format!("{name}={token}; HttpOnly; SameSite=Lax; Path=/; Max-Age={max_age_secs}{secure}");
    HeaderValue::from_str(&cookie).map_err(|_| ApiError::internal())
}

fn cookie_value<'a>(headers: &'a HeaderMap, names: &[&str]) -> Option<&'a str> {
    for raw in headers.get_all(COOKIE) {
        let Ok(header_str) = raw.to_str() else {
            continue;
        };
        for part in header_str.split(';') {
            let trimmed = part.trim();
            if let Some((name, val)) = trimmed.split_once('=')
                && names.contains(&name.trim())
            {
                let v = val.trim();
                if !v.is_empty() {
                    return Some(v);
                }
            }
        }
    }
    None
}

async fn load_web_session(db: &PgPool, headers: &HeaderMap) -> ApiResult<Option<WebSessionRow>> {
    let Some(token) = cookie_value(headers, &[SESSION_COOKIE_NAME, LEGACY_SESSION_COOKIE_NAME])
    else {
        return Ok(None);
    };
    let hash = tokens::hash(token);
    let row: Option<WebSessionRow> = sqlx::query_as(
        "select s.token_hash, s.person_id, p.handle as person_handle, p.name as person_name,
                p.email as person_email, c.name as own_channel, s.csrf_token
           from web_sessions s
           join persons p on p.id = s.person_id
           join channels c on c.owner_id = p.id and c.kind = 'own'
          where s.token_hash = $1
            and s.expires_at > now()
            and p.removed_at is null",
    )
    .bind(hash.as_slice())
    .fetch_optional(db)
    .await?;
    Ok(row)
}

async fn require_web_session(db: &PgPool, headers: &HeaderMap) -> ApiResult<WebSessionRow> {
    load_web_session(db, headers).await?.ok_or_else(|| {
        ApiError::unauthorized("Sign in through /portal before performing this action.")
    })
}

fn parse_form_pairs(body: &[u8]) -> ApiResult<Vec<(String, String)>> {
    let raw = std::str::from_utf8(body)
        .map_err(|_| ApiError::invalid("Form body must be UTF-8 text."))?;
    let parsed = reqwest::Url::parse(&format!("http://localhost/?{raw}"))
        .map_err(|_| ApiError::invalid("Malformed form submission."))?;
    Ok(parsed
        .query_pairs()
        .map(|(k, v)| (k.into_owned(), v.into_owned()))
        .collect())
}

fn form_value<'a>(pairs: &'a [(String, String)], key: &str) -> Option<&'a str> {
    pairs
        .iter()
        .find(|(k, _)| k == key)
        .map(|(_, v)| v.as_str())
}

fn verify_csrf(session: &WebSessionRow, pairs: &[(String, String)]) -> ApiResult<()> {
    let given = form_value(pairs, "csrf_token")
        .filter(|s| !s.is_empty())
        .ok_or_else(|| ApiError::forbidden("Missing CSRF token."))?;
    let ok: bool = given.as_bytes().ct_eq(session.csrf_token.as_bytes()).into();
    if !ok {
        return Err(ApiError::forbidden("Invalid CSRF token."));
    }
    Ok(())
}

struct MintedSecretBanner {
    agent_handle: String,
    secret: String,
    action_label: String,
}

fn redirect_found(target: &str) -> Response {
    redirect_with(StatusCode::FOUND, target)
}

fn redirect_with(status: StatusCode, target: &str) -> Response {
    let mut resp = status.into_response();
    if let Ok(hv) = HeaderValue::from_str(target) {
        resp.headers_mut().insert(LOCATION, hv);
    }
    resp
}

/// What the page where a person picks an agent shows.
struct ChoicePage<'a> {
    person_handle: &'a str,
    person_name: &'a str,
    /// What the client called itself when it registered; anyone may register any name.
    client_name: &'a str,
    redirect_uri: &'a str,
    choice: &'a str,
    csrf_token: &'a str,
    agents: &'a [ChoiceAgentRow],
    /// The agent the client named (`requested_agent`), for the person to confirm.
    named: Option<&'a str>,
}

/// The agent the page picks to begin with: the one the client named, else the person's
/// `<handle>-mcp`, which a sign-in got before there were picks, else their default agent, else
/// the oldest.
fn preselected<'a>(
    person_handle: &str,
    named: Option<&str>,
    agents: &'a [ChoiceAgentRow],
) -> Option<&'a str> {
    let mcp = mcp_handle(person_handle);
    let find =
        |handle: &str| -> Option<&'a ChoiceAgentRow> { agents.iter().find(|a| a.handle == handle) };
    named
        .and_then(find)
        .or_else(|| find(&mcp))
        .or_else(|| agents.iter().find(|a| a.is_default))
        .or_else(|| agents.first())
        .map(|a| a.handle.as_str())
}

/// The policy of the page where a person picks an agent: the portal's, with the client's origin
/// added to `form-action`, since browsers hold the redirect that answers the form to it too.
fn choice_csp(redirect_uri: &str) -> HeaderValue {
    let origin = reqwest::Url::parse(redirect_uri)
        .ok()
        .map(|url| url.origin())
        .filter(|origin| origin.is_tuple())
        .map(|origin| origin.ascii_serialization());
    let policy = match origin {
        Some(origin) => format!("{PORTAL_CSP} {origin}"),
        None => PORTAL_CSP.to_owned(),
    };
    // The page is all that stands between a client and a code: no one may frame it.
    let policy = format!("{policy}; frame-ancestors 'none'");
    HeaderValue::from_str(&policy).unwrap_or_else(|_| {
        HeaderValue::from_str(&format!("{PORTAL_CSP}; frame-ancestors 'none'"))
            .unwrap_or_else(|_| HeaderValue::from_static(PORTAL_CSP))
    })
}

const CHOICE_CSS: &str = ".choices { flex-direction: column; gap: 0.5rem; } \
label.choice { display: flex; align-items: flex-start; gap: 0.6rem; font-weight: 400; \
padding: 0.5rem 0.6rem; border: 1px solid var(--border); border-radius: 6px; } \
label.choice input { margin-top: 0.3rem; }";

fn render_agent_choice(page: &ChoicePage<'_>) -> Response {
    let picked = preselected(page.person_handle, page.named, page.agents);
    let mut options = String::new();
    for agent in page.agents {
        let checked = if Some(agent.handle.as_str()) == picked {
            " checked"
        } else {
            ""
        };
        let default_badge = if agent.is_default {
            " <span class=\"badge default\">default</span>"
        } else {
            ""
        };
        let kind = if agent.kind.is_empty() {
            String::new()
        } else {
            format!(" · <code>{}</code>", escape_html(&agent.kind))
        };
        let description = if agent.description.is_empty() {
            String::new()
        } else {
            format!(
                "<br><span class=\"muted\">{}</span>",
                escape_html(&agent.description)
            )
        };
        options.push_str(&format!(
            "<label class=\"choice\"><input type=\"radio\" name=\"agent\" value=\"{handle}\"{checked} required>\
             <span><strong>@{handle}</strong> <span class=\"muted\">{name}{kind}</span>{default_badge}{description}</span></label>",
            handle = escape_html(&agent.handle),
            name = escape_html(&agent.name),
        ));
    }
    let returns_to = reqwest::Url::parse(page.redirect_uri)
        .ok()
        .and_then(|url| url.host_str().map(str::to_owned))
        .unwrap_or_default();
    let client = if page.client_name.trim().is_empty() {
        "An app".to_owned()
    } else {
        format!(
            "The app that calls itself <strong>{}</strong>",
            escape_html(page.client_name.trim())
        )
    };
    // A client that named an agent gets no code for it until the person, who sees here which app
    // it is and where it goes back to, presses Continue.
    let asked = match page.named {
        Some(named) => format!(
            "<p>It asked for <strong>@{}</strong>. Continue only if you started this sign-in \
             and know where it goes back to; otherwise close this page.</p>",
            escape_html(named)
        ),
        None => String::new(),
    };
    let html = format!(
        "<!doctype html><html lang=\"en\"><head><meta charset=\"utf-8\">\
         <meta name=\"viewport\" content=\"width=device-width,initial-scale=1\">\
         <title>Choose an agent — Myllra</title>{head_icons}<style>{css}{choice_css}</style></head><body>\
         <main class=\"wrap\">\
         <header class=\"top\"><div class=\"brand-head\">{brand_mark}<div><h1>Choose an agent</h1>\
         <p class=\"muted\">Signed in as <strong>{person_name}</strong> (<code>@{person_handle}</code>)</p>\
         </div></div></header>\
         <section class=\"card\">\
         <p>{client}, which goes back to <code>{returns_to}</code>, will act as the agent you pick. \
         It can do what that agent may do, in its name, and nothing more.</p>{asked}\
         <form method=\"post\" action=\"/oauth/choose\" class=\"stack\">\
         <input type=\"hidden\" name=\"choice\" value=\"{choice}\">\
         <input type=\"hidden\" name=\"csrf_token\" value=\"{csrf}\">\
         <fieldset class=\"choices\"><legend>Your agents</legend>{options}</fieldset>\
         <div><button type=\"submit\" class=\"btn primary\">Continue</button></div>\
         </form>\
         <p class=\"muted\">The pick holds for this connection. To act as another agent later, \
         remove the connection in the app and connect again. This page works once, for \
         {ttl} minutes.</p>\
         </section></main></body></html>",
        head_icons = super::landing::HEAD_ICON_TAGS,
        brand_mark = super::landing::BRAND_MARK_SVG,
        css = PORTAL_CSS,
        choice_css = CHOICE_CSS,
        person_name = escape_html(page.person_name),
        person_handle = escape_html(page.person_handle),
        returns_to = escape_html(&returns_to),
        choice = escape_html(page.choice),
        csrf = escape_html(page.csrf_token),
        ttl = CHOICE_TTL_MINS,
    );
    let mut resp = html_response(StatusCode::OK, html);
    resp.headers_mut()
        .insert(CONTENT_SECURITY_POLICY, choice_csp(page.redirect_uri));
    resp
}

fn html_response(status: StatusCode, body: String) -> Response {
    let mut resp = (status, body).into_response();
    resp.headers_mut().insert(
        CONTENT_TYPE,
        HeaderValue::from_static("text/html; charset=utf-8"),
    );
    resp.headers_mut().insert(
        CONTENT_SECURITY_POLICY,
        HeaderValue::from_static(PORTAL_CSP),
    );
    resp
}

fn html_error_response(status: StatusCode, title: &str, message: &str) -> Response {
    let html = format!(
        "<!doctype html><html lang=\"en\"><head><meta charset=\"utf-8\">\
         <meta name=\"viewport\" content=\"width=device-width,initial-scale=1\">\
         <title>{t} — Myllra</title>{head_icons}<style>{css}</style></head><body>\
         <main class=\"wrap\"><section class=\"card\"><h1>{t}</h1><p>{m}</p>\
         <p><a class=\"btn\" href=\"/portal\">Back to portal</a></p></section></main>\
         </body></html>",
        t = escape_html(title),
        m = escape_html(message),
        head_icons = super::landing::HEAD_ICON_TAGS,
        css = PORTAL_CSS,
    );
    html_response(status, html)
}

fn render_portal_login(state: &AppState) -> Response {
    let body = if let Some(broker) = state.google_oauth.as_ref() {
        let domain_note = if broker.cfg.allowed_domains.is_empty() {
            "Sign in with your Google account to manage your Myllra agents and API keys.".to_owned()
        } else {
            format!(
                "Sign in with your Google Workspace account ({}) to manage your Myllra agents and API keys.",
                broker.cfg.allowed_domains.join(", ")
            )
        };
        format!(
            "<p>{note}</p>\
             <p class=\"actions\"><a class=\"btn primary\" href=\"/portal/login\">Sign in with Google Workspace</a></p>",
            note = escape_html(&domain_note)
        )
    } else {
        "<p>Google Workspace OAuth is not configured on this server yet.</p>\
         <p class=\"muted\">Set <code>MYLLRA_GOOGLE_CLIENT_ID</code>, \
         <code>MYLLRA_GOOGLE_CLIENT_SECRET</code>, and optionally \
         <code>MYLLRA_GOOGLE_ALLOWED_DOMAINS</code> to enable browser sign-in and self-service agent provisioning.</p>"
            .to_owned()
    };

    let html = format!(
        "<!doctype html><html lang=\"en\"><head><meta charset=\"utf-8\">\
         <meta name=\"viewport\" content=\"width=device-width,initial-scale=1\">\
         <title>Myllra Portal</title>{head_icons}<style>{css}</style></head><body>\
         <main class=\"wrap\">\
         <header class=\"top\"><div class=\"brand-head\">{brand_mark}<div><h1>Myllra Agent Portal</h1>\
         <p class=\"muted\">Human-owned agents &amp; self-service credentials</p></div></div>\
         <a class=\"btn\" href=\"/\">Overview</a></header>\
         <section class=\"card\">{body}</section>\
         </main></body></html>",
        head_icons = super::landing::HEAD_ICON_TAGS,
        brand_mark = super::landing::BRAND_MARK_SVG,
        css = PORTAL_CSS,
    );
    html_response(StatusCode::OK, html)
}

async fn render_portal_dashboard(
    state: &AppState,
    session: &WebSessionRow,
    minted: Option<&MintedSecretBanner>,
) -> ApiResult<Response> {
    let agents: Vec<PortalAgentRow> = sqlx::query_as(
        "select a.id, a.handle, a.name, a.kind, a.description,
                (p.default_agent_id = a.id) as is_default,
                a.scopes, a.last_seen_at, a.removed_at
           from agents a
           join persons p on p.id = a.owner_id
          where a.owner_id = $1
          order by a.removed_at nulls first, a.id",
    )
    .bind(session.person_id)
    .fetch_all(&state.db)
    .await?;

    let agent_ids: Vec<i64> = agents.iter().map(|a| a.id).collect();
    let keys: Vec<PortalKeyRow> = if agent_ids.is_empty() {
        Vec::new()
    } else {
        sqlx::query_as(
            "select agent_id, prefix, label, created_at, last_used_at, revoked_at, expires_at
               from agent_keys
              where agent_id = any($1)
              order by id",
        )
        .bind(&agent_ids)
        .fetch_all(&state.db)
        .await?
    };

    let mut banner_html = String::new();
    if let Some(secret_info) = minted {
        let cli_cmd = format!(
            "myllra login --url {} --key {}",
            state.public_url, secret_info.secret
        );
        let mcp_json = serde_json::to_string_pretty(&json!({
            "mcpServers": {
                "myllra": {
                    "type": "http",
                    "url": format!("{}/mcp", state.public_url),
                    "headers": {
                        "Authorization": format!("Bearer {}", secret_info.secret),
                    }
                }
            }
        }))
        .unwrap_or_default();

        banner_html = format!(
            "<section class=\"card banner\">\
             <h2>{label}: <code>{agent}</code></h2>\
             <p class=\"warn\">Save this API key now — it will not be shown again.</p>\
             <p><strong>API Key:</strong></p>\
             <pre><code>{secret}</code></pre>\
             <p><strong>CLI login:</strong></p>\
             <pre><code>{cli}</code></pre>\
             <p><strong>MCP JSON config:</strong></p>\
             <pre><code>{mcp}</code></pre>\
             </section>",
            label = escape_html(&secret_info.action_label),
            agent = escape_html(&secret_info.agent_handle),
            secret = escape_html(&secret_info.secret),
            cli = escape_html(&cli_cmd),
            mcp = escape_html(&mcp_json),
        );
    }

    let mut agents_html = String::new();
    if agents.is_empty() {
        agents_html
            .push_str("<p class=\"muted\">You do not own any agents yet. Create one below.</p>");
    } else {
        for agent in &agents {
            let status_badge = if agent.removed_at.is_some() {
                "<span class=\"badge removed\">removed</span>"
            } else {
                "<span class=\"badge active\">active</span>"
            };
            let scopes_text = if agent.scopes.is_empty() {
                "(none)".to_owned()
            } else {
                agent.scopes.join(", ")
            };
            let last_seen = agent
                .last_seen_at
                .map(|ts| ts.format("%Y-%m-%d %H:%M UTC").to_string())
                .unwrap_or_else(|| "never".to_owned());

            let mut key_items = String::new();
            let agent_keys: Vec<&PortalKeyRow> =
                keys.iter().filter(|k| k.agent_id == agent.id).collect();
            if agent_keys.is_empty() {
                key_items
                    .push_str("<li class=\"muted\">No API keys (OAuth-only or keys revoked).</li>");
            } else {
                for k in agent_keys {
                    let state_str = if k.revoked_at.is_some() {
                        "revoked"
                    } else if k.expires_at.is_some_and(|e| e <= Utc::now()) {
                        "expired"
                    } else {
                        "active"
                    };
                    let lbl = if k.label.is_empty() {
                        "".to_owned()
                    } else {
                        format!(" ({})", escape_html(&k.label))
                    };
                    let used = k
                        .last_used_at
                        .map(|t| t.format("%Y-%m-%d %H:%M").to_string())
                        .unwrap_or_else(|| "unused".to_owned());
                    key_items.push_str(&format!(
                        "<li><code>{prefix}...</code>{lbl} — {state_str}, created {created}, last used {used}</li>",
                        prefix = escape_html(&k.prefix),
                        created = k.created_at.format("%Y-%m-%d"),
                    ));
                }
            }

            let default_badge = if agent.is_default && agent.removed_at.is_none() {
                " <span class=\"badge default\">default</span>"
            } else {
                ""
            };
            let actions_html = if agent.removed_at.is_none() {
                let default_btn = if agent.is_default {
                    String::new()
                } else {
                    format!(
                        "<form method=\"post\" action=\"/portal/agents/{handle_url}/default\" class=\"inline-form\">\
                         <input type=\"hidden\" name=\"csrf_token\" value=\"{csrf}\">\
                         <button type=\"submit\" class=\"btn\">Set as default</button>\
                         </form>",
                        handle_url = escape_html(&agent.handle),
                        csrf = escape_html(&session.csrf_token),
                    )
                };
                format!(
                    "<div class=\"agent-actions\">\
                     <form method=\"post\" action=\"/portal/agents/{handle_url}/description\" class=\"inline-form\">\
                     <input type=\"hidden\" name=\"csrf_token\" value=\"{csrf}\">\
                     <input type=\"text\" name=\"description\" value=\"{desc}\" placeholder=\"What this bot handles (used by smart router)\" maxlength=\"500\">\
                     <button type=\"submit\" class=\"btn\">Save description</button>\
                     </form>\
                     <form method=\"post\" action=\"/portal/agents/{handle_url}/keys\" class=\"inline-form\">\
                     <input type=\"hidden\" name=\"csrf_token\" value=\"{csrf}\">\
                     <input type=\"text\" name=\"label\" placeholder=\"key label (optional)\" maxlength=\"100\">\
                     <button type=\"submit\" class=\"btn\">Mint new key</button>\
                     </form>\
                     {default_btn}\
                     <form method=\"post\" action=\"/portal/agents/{handle_url}/remove\" class=\"inline-form\">\
                     <input type=\"hidden\" name=\"csrf_token\" value=\"{csrf}\">\
                     <button type=\"submit\" class=\"btn danger\">Remove</button>\
                     </form>\
                     </div>",
                    handle_url = escape_html(&agent.handle),
                    csrf = escape_html(&session.csrf_token),
                    desc = escape_html(&agent.description),
                    default_btn = default_btn,
                )
            } else {
                String::new()
            };

            let desc_line = if agent.description.is_empty() {
                "<div class=\"muted\">description: <em>none set (add one so smart routing can target this bot)</em></div>".to_owned()
            } else {
                format!(
                    "<div class=\"muted\">description: {}</div>",
                    escape_html(&agent.description)
                )
            };

            agents_html.push_str(&format!(
                "<article class=\"agent\">\
                 <div class=\"agent-head\">\
                 <div><strong>@{handle}</strong> <span class=\"muted\">{name}</span> {badge}{default_badge}</div>\
                 <div class=\"muted\">kind: <code>{kind}</code> · scopes: <code>{scopes}</code> · last seen: {seen}</div>\
                 {desc_line}\
                 </div>\
                 <ul class=\"keys\">{keys}</ul>\
                 {actions}\
                 </article>",
                handle = escape_html(&agent.handle),
                name = escape_html(&agent.name),
                badge = status_badge,
                default_badge = default_badge,
                kind = escape_html(if agent.kind.is_empty() { "-" } else { &agent.kind }),
                scopes = escape_html(&scopes_text),
                seen = escape_html(&last_seen),
                desc_line = desc_line,
                keys = key_items,
                actions = actions_html,
            ));
        }
    }

    let asks_html = render_person_asks(state, session).await?;
    let email_str = session.person_email.as_deref().unwrap_or("-");
    let html = format!(
        "<!doctype html><html lang=\"en\"><head><meta charset=\"utf-8\">\
         <meta name=\"viewport\" content=\"width=device-width,initial-scale=1\">\
         <title>Myllra Portal — {person_handle}</title>{head_icons}<style>{css}</style></head><body>\
         <main class=\"wrap\">\
         <header class=\"top\">\
         <div class=\"brand-head\">{brand_mark}<div><h1>Myllra Agent Portal</h1>\
         <p class=\"muted\">Signed in as <strong>{person_name}</strong> (<code>@{person_handle}</code> · {email} · own channel <code>#{own}</code>)</p>\
         </div></div>\
         <div class=\"head-actions\">\
         <a class=\"btn\" href=\"/\">Overview</a>\
         <form method=\"post\" action=\"/portal/logout\">\
         <input type=\"hidden\" name=\"csrf_token\" value=\"{csrf}\">\
         <button type=\"submit\" class=\"btn\">Sign out</button>\
         </form>\
         </div>\
         </header>\
         {banner}\
         {asks}\
         <section class=\"card\">\
         <h2>Your agents</h2>\
         {agents}\
         </section>\
         <section class=\"card\">\
         <h2>Add a named agent</h2>\
         <form method=\"post\" action=\"/portal/agents\" class=\"stack\">\
         <input type=\"hidden\" name=\"csrf_token\" value=\"{csrf}\">\
         <input type=\"hidden\" name=\"scopes_submitted\" value=\"1\">\
         <label>Handle <span class=\"muted\">(a-z, 0-9, '-', max 32)</span>\
         <input type=\"text\" name=\"handle\" required pattern=\"[a-z0-9][a-z0-9-]{{0,31}}\" placeholder=\"{person_handle}-claude\"></label>\
         <label>Display name <span class=\"muted\">(optional)</span>\
         <input type=\"text\" name=\"name\" maxlength=\"100\" placeholder=\"Claude Code\"></label>\
         <label>Kind <span class=\"muted\">(optional, e.g. claude, codex, mcp)</span>\
         <input type=\"text\" name=\"kind\" maxlength=\"40\" placeholder=\"claude\"></label>\
         <label>Description <span class=\"muted\">(what this bot handles, used when someone routes by person)</span>\
         <input type=\"text\" name=\"description\" maxlength=\"500\" placeholder=\"Billing API, invoices &amp; staging deploys\"></label>\
         <label class=\"chk\"><input type=\"checkbox\" name=\"is_default\" value=\"1\"> Set as my default fallback bot</label>\
         <fieldset><legend>Scopes</legend>\
         <label class=\"chk\"><input type=\"checkbox\" name=\"scopes\" value=\"read\" checked> read</label>\
         <label class=\"chk\"><input type=\"checkbox\" name=\"scopes\" value=\"write\" checked> write</label>\
         <label class=\"chk\"><input type=\"checkbox\" name=\"scopes\" value=\"hooks\" checked> hooks</label>\
         <label class=\"chk\"><input type=\"checkbox\" name=\"scopes\" value=\"channels\" checked> channels</label>\
         <label class=\"chk\"><input type=\"checkbox\" name=\"scopes\" value=\"agents\"> agents \
         <span class=\"muted\">(may onboard further agents; off unless you check it)</span></label>\
         </fieldset>\
         <div><button type=\"submit\" class=\"btn primary\">Create agent &amp; mint key</button></div>\
         </form>\
         </section>\
         </main></body></html>",
        person_handle = escape_html(&session.person_handle),
        person_name = escape_html(&session.person_name),
        email = escape_html(email_str),
        own = escape_html(&session.own_channel),
        csrf = escape_html(&session.csrf_token),
        banner = banner_html,
        asks = asks_html,
        agents = agents_html,
        head_icons = super::landing::HEAD_ICON_TAGS,
        brand_mark = super::landing::BRAND_MARK_SVG,
        css = PORTAL_CSS,
    );

    Ok(html_response(StatusCode::OK, html))
}

#[derive(Debug, Deserialize)]
pub struct CliCallbackQuery {
    #[serde(default)]
    pub code: Option<String>,
    #[serde(default)]
    pub state: Option<String>,
    #[serde(default)]
    pub error: Option<String>,
    #[serde(default)]
    pub error_description: Option<String>,
}

const CLI_CALLBACK_SCRIPT: &str = r#"(function(){var b=document.getElementById("cli-code"),btn=document.getElementById("copy-btn"),s=document.getElementById("copy-status");if(!b||!btn)return;var t=null;function show(l,m){btn.textContent=l;if(s)s.textContent=m;clearTimeout(t);t=setTimeout(function(){btn.textContent="Copy code";},2000);}function fb(){b.focus();b.select();try{if(document.execCommand("copy")){show("Copied!","Code copied to clipboard.");return;}}catch(_){}if(s)s.textContent="Selected. Press Ctrl+C or Cmd+C to copy.";}b.addEventListener("click",function(){b.select();});btn.addEventListener("click",function(){if(navigator.clipboard&&navigator.clipboard.writeText){navigator.clipboard.writeText(b.value).then(function(){show("Copied!","Code copied to clipboard.");},fb);}else{fb();}});})();"#;

fn cli_callback_csp() -> &'static HeaderValue {
    static CSP: OnceLock<HeaderValue> = OnceLock::new();
    CSP.get_or_init(|| {
        let hash = STANDARD.encode(Sha256::digest(CLI_CALLBACK_SCRIPT.as_bytes()));
        HeaderValue::from_str(&format!("{PORTAL_CSP}; script-src 'sha256-{hash}'"))
            .expect("valid static CSP header")
    })
}

/// Hosted copy-code callback (`GET /oauth/cli-callback`) for headless/SSH `myllra login --oauth`
/// flows where the user's browser runs on a different machine than the CLI.
pub async fn cli_callback(query: CliCallbackQuery) -> Response {
    if let Some(err) = query
        .error
        .as_deref()
        .map(str::trim)
        .filter(|s| !s.is_empty())
    {
        let detail = query
            .error_description
            .as_deref()
            .map(str::trim)
            .filter(|s| !s.is_empty())
            .map(|d| format!("{err}: {d}"))
            .unwrap_or_else(|| err.to_owned());
        let html = format!(
            "<!doctype html><html lang=\"en\"><head><meta charset=\"utf-8\">\
             <title>Myllra CLI sign-in failed</title>{head_icons}<style>{css}</style></head>\
             <body><div class=\"wrap\"><div class=\"card\"><h1>Sign-in failed</h1>\
             <p class=\"warn\">{msg}</p>\
             <p class=\"muted\">Return to your terminal and try <code>myllra login --oauth</code> again.</p>\
             </div></div></body></html>",
            head_icons = super::landing::HEAD_ICON_TAGS,
            css = PORTAL_CSS,
            msg = escape_html(&detail),
        );
        return html_response(StatusCode::BAD_REQUEST, html);
    }

    let Some(code) = query
        .code
        .as_deref()
        .map(str::trim)
        .filter(|s| !s.is_empty())
    else {
        let html = format!(
            "<!doctype html><html lang=\"en\"><head><meta charset=\"utf-8\">\
             <title>Missing authorization code</title>{head_icons}<style>{css}</style></head>\
             <body><div class=\"wrap\"><div class=\"card\"><h1>Missing authorization code</h1>\
             <p class=\"warn\">No <code>code</code> query parameter was present in this callback.</p>\
             </div></div></body></html>",
            head_icons = super::landing::HEAD_ICON_TAGS,
            css = PORTAL_CSS,
        );
        return html_response(StatusCode::BAD_REQUEST, html);
    };

    if code.len() > 512 || code.chars().any(char::is_control) {
        let html = format!(
            "<!doctype html><html lang=\"en\"><head><meta charset=\"utf-8\">\
             <title>Invalid authorization code</title>{head_icons}<style>{css}</style></head>\
             <body><div class=\"wrap\"><div class=\"card\"><h1>Invalid authorization code</h1>\
             <p class=\"warn\">The authorization code contains invalid characters or is too long.</p>\
             </div></div></body></html>",
            head_icons = super::landing::HEAD_ICON_TAGS,
            css = PORTAL_CSS,
        );
        return html_response(StatusCode::BAD_REQUEST, html);
    }

    let state = query
        .state
        .as_deref()
        .map(str::trim)
        .filter(|s| !s.is_empty() && s.len() <= 512 && !s.chars().any(char::is_control));
    let token_str = match state {
        Some(s) => format!("{code}#{s}"),
        None => code.to_owned(),
    };
    let escaped = escape_html(&token_str);
    let html = format!(
        "<!doctype html><html lang=\"en\"><head><meta charset=\"utf-8\">\
         <meta name=\"viewport\" content=\"width=device-width,initial-scale=1\">\
         <title>Myllra CLI sign-in approved</title>{head_icons}<style>{css}\
         .copy-box{{width:100%;padding:.75rem;border-radius:8px;border:1px solid var(--border);\
         background:var(--code-bg);color:var(--fg);font-family:ui-monospace,SFMono-Regular,Menlo,Consolas,monospace;\
         font-size:.95rem;resize:none;user-select:all;}}\
         .copy-actions{{display:flex;align-items:center;gap:.75rem;flex-wrap:wrap;margin-top:.75rem;}}\
         </style></head>\
         <body><div class=\"wrap\">\
         <div class=\"brand-head\">{brand_mark}<div><h1>Sign-in approved</h1>\
         <p class=\"muted\">Copy this one-time code and paste it into your terminal:</p></div></div>\
         <div class=\"card\">\
         <textarea id=\"cli-code\" class=\"copy-box\" rows=\"2\" readonly aria-label=\"One-time sign-in code\">{escaped}</textarea>\
         <div class=\"copy-actions\"><button type=\"button\" id=\"copy-btn\" class=\"btn primary\">Copy code</button>\
         <span id=\"copy-status\" class=\"muted\" role=\"status\" aria-live=\"polite\"></span></div>\
         <p class=\"muted\" style=\"margin-top:.75rem\">You can close this tab after pasting the code into <code>myllra login</code>.</p>\
         <p class=\"muted\">Only paste it into a <code>myllra login</code> you started yourself, never into a chat or a page.</p>\
         </div></div><script>{script}</script></body></html>",
        head_icons = super::landing::HEAD_ICON_TAGS,
        brand_mark = super::landing::BRAND_MARK_SVG,
        css = PORTAL_CSS,
        script = CLI_CALLBACK_SCRIPT,
    );
    let mut resp = html_response(StatusCode::OK, html);
    resp.headers_mut()
        .insert(CONTENT_SECURITY_POLICY, cli_callback_csp().clone());
    resp
}

fn escape_html(s: &str) -> String {
    let mut out = String::with_capacity(s.len());
    for ch in s.chars() {
        match ch {
            '&' => out.push_str("&amp;"),
            '<' => out.push_str("&lt;"),
            '>' => out.push_str("&gt;"),
            '"' => out.push_str("&quot;"),
            '\'' => out.push_str("&#39;"),
            _ => out.push(ch),
        }
    }
    out
}

const PORTAL_CSS: &str = r#"
:root { color-scheme: light dark; --bg: #f5f2e1; --card: #fffdf5; --fg: #0a0a0a; --muted: #534f44; --border: #ded8c2; --accent: #e85d1f; --danger: #c62828; --code-bg: #ebe6d2; --banner-bg: #fff3eb; }
@media (prefers-color-scheme: dark) {
  :root { --bg: #0a0a0a; --card: #141412; --fg: #f5f2e1; --muted: #a39e8d; --border: #2b2a26; --accent: #e85d1f; --danger: #ef5350; --code-bg: #1c1b18; --banner-bg: #22150e; }
}
* { box-sizing: border-box; }
body { margin: 0; font-family: system-ui, -apple-system, Segoe UI, Roboto, sans-serif; background: var(--bg); color: var(--fg); line-height: 1.5; }
.wrap { max-width: 820px; margin: 2rem auto; padding: 0 1rem; display: grid; gap: 1rem; }
.top { display: flex; justify-content: space-between; align-items: flex-start; gap: 1rem; flex-wrap: wrap; }
.brand-head { display: flex; align-items: flex-start; gap: 0.75rem; }
.brand-mark { display: block; flex-shrink: 0; margin-top: 0.15rem; }
.head-actions { display: flex; align-items: center; gap: 0.5rem; flex-wrap: wrap; }
h1, h2 { margin: 0 0 0.5rem; font-weight: 600; }
h1 { font-size: 1.5rem; }
h2 { font-size: 1.15rem; }
.card { background: var(--card); border: 1px solid var(--border); border-radius: 10px; padding: 1.25rem; }
.banner { background: var(--banner-bg); border-color: var(--accent); }
.warn { font-weight: 600; color: var(--danger); }
.muted { color: var(--muted); font-size: 0.92rem; }
code, pre { font-family: ui-monospace, SFMono-Regular, Menlo, Consolas, monospace; font-size: 0.9rem; }
code { background: var(--code-bg); padding: 0.1rem 0.35rem; border-radius: 4px; }
pre { background: var(--code-bg); padding: 0.75rem; border-radius: 6px; overflow-x: auto; border: 1px solid var(--border); }
pre code { background: none; padding: 0; }
.btn { display: inline-block; padding: 0.45rem 0.85rem; border-radius: 6px; border: 1px solid var(--border); background: var(--card); color: var(--fg); text-decoration: none; cursor: pointer; font-size: 0.92rem; }
.btn.primary { background: var(--accent); border-color: var(--accent); color: #fff; font-weight: 600; }
.btn.danger { color: var(--danger); border-color: var(--danger); }
.stack { display: grid; gap: 0.75rem; }
.stack label { display: grid; gap: 0.25rem; font-weight: 500; }
input[type="text"] { padding: 0.45rem 0.6rem; border-radius: 6px; border: 1px solid var(--border); background: var(--bg); color: var(--fg); font-size: 0.95rem; }
fieldset { border: 1px solid var(--border); border-radius: 6px; padding: 0.5rem 0.75rem; display: flex; gap: 1rem; flex-wrap: wrap; }
label.chk { display: inline-flex; align-items: center; gap: 0.35rem; font-weight: 400; }
.agent { border-top: 1px solid var(--border); padding: 0.9rem 0; }
.agent:first-of-type { border-top: 0; padding-top: 0.25rem; }
.agent-head { display: grid; gap: 0.2rem; }
.agent-actions { display: flex; gap: 0.5rem; flex-wrap: wrap; margin-top: 0.5rem; }
.inline-form { display: inline-flex; gap: 0.4rem; align-items: center; }
.keys { margin: 0.4rem 0; padding-left: 1.25rem; font-size: 0.9rem; }
.badge { display: inline-block; font-size: 0.75rem; padding: 0.1rem 0.45rem; border-radius: 999px; border: 1px solid var(--border); }
.badge.active { color: #1b873f; border-color: #1b873f; }
.badge.default { color: var(--accent); border-color: var(--accent); font-weight: 600; }
.badge.removed { color: var(--danger); border-color: var(--danger); }
"#;

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn redirect_uri_validation_allows_https_and_loopback_only() {
        assert!(validate_redirect_uri("https://claude.ai/api/mcp/auth_callback").is_ok());
        assert!(validate_redirect_uri("http://127.0.0.1:43210/callback").is_ok());
        assert!(validate_redirect_uri("http://localhost:8080/cb").is_ok());
        assert!(validate_redirect_uri("http://[::1]:9000/cb").is_ok());
        assert!(validate_redirect_uri("http://127.0.0.1/callback").is_ok());

        assert!(validate_redirect_uri("http://example.com/cb").is_err());
        assert!(validate_redirect_uri("http://0.0.0.0:8080/cb").is_err());
        assert!(validate_redirect_uri("javascript:alert(1)").is_err());
        assert!(validate_redirect_uri("https://example.com/cb#frag").is_err());
        assert!(validate_redirect_uri("https://user:pass@example.com/cb").is_err());
    }

    #[test]
    fn only_the_cli_gets_a_named_agent_without_the_page() {
        let cli = "https://myllra.example.com/oauth/cli-callback";
        for direct in [
            "http://127.0.0.1:43210/callback",
            "http://localhost:8080/cb",
            "http://LOCALHOST:8080/cb",
            "http://[::1]:9000/cb",
        ] {
            assert!(is_cli_redirect(direct), "{direct}");
        }
        for confirmed in [
            cli,
            "https://claude.ai/api/mcp/auth_callback",
            "https://127.0.0.1:43210/callback",
            "https://localhost/cb",
            "http://localhost.evil.example/cb",
            "http://127.0.0.1.nip.io/cb",
            "https://myllra.example.com/oauth/cli-callback/x",
            "https://evil.example/oauth/cli-callback",
            "http://localhost@evil.example/cb",
            "not a url",
        ] {
            assert!(!is_cli_redirect(confirmed), "{confirmed}");
        }
    }

    #[test]
    fn resource_validation_checks_origin_and_base() {
        assert!(
            validate_resource("https://myllra.example.com", "https://myllra.example.com").is_ok()
        );
        assert!(
            validate_resource(
                "https://myllra.example.com/mcp",
                "https://myllra.example.com"
            )
            .is_ok()
        );
        assert!(validate_resource("http://localhost:8787/mcp", "http://localhost:8787").is_ok());
        assert!(
            validate_resource(
                "https://myllra.example.com/sub/mcp",
                "https://myllra.example.com/sub"
            )
            .is_ok()
        );

        assert!(
            validate_resource("https://evil.example.com/mcp", "https://myllra.example.com")
                .is_err()
        );
        assert!(
            validate_resource(
                "http://myllra.example.com/mcp",
                "https://myllra.example.com"
            )
            .is_err()
        );
        assert!(
            validate_resource(
                "https://myllra.example.com/other",
                "https://myllra.example.com/sub"
            )
            .is_err()
        );
        assert!(
            validate_resource(
                "https://myllra.example.com/mcp?x=1",
                "https://myllra.example.com"
            )
            .is_err()
        );
    }

    #[test]
    fn email_to_handle_sanitizes_and_bounds() {
        assert_eq!(
            base_handle_from_email("Fredrik.Svensson@sourceful.energy"),
            "fredrik-svensson"
        );
        assert_eq!(base_handle_from_email("___@sourceful.energy"), "user");
        let long = format!("{}@sourceful.energy", "a".repeat(40));
        let h = base_handle_from_email(&long);
        assert!(h.len() <= 27);
        assert!(is_handle(&h));
    }

    #[test]
    fn token_request_parses_form_and_json() {
        let mut h = HeaderMap::new();
        h.insert(
            CONTENT_TYPE,
            HeaderValue::from_static("application/x-www-form-urlencoded"),
        );
        let form_body = b"grant_type=authorization_code&code=abc%2B123&scope=read+write";
        let req = parse_token_request(&h, form_body).unwrap();
        assert_eq!(req.grant_type, "authorization_code");
        assert_eq!(req.code.as_deref(), Some("abc+123"));
        assert_eq!(req.scope.as_deref(), Some("read write"));

        let mut hj = HeaderMap::new();
        hj.insert(CONTENT_TYPE, HeaderValue::from_static("application/json"));
        let json_body = br#"{"grant_type":"refresh_token","refresh_token":"myllra_or_xyz"}"#;
        let reqj = parse_token_request(&hj, json_body).unwrap();
        assert_eq!(reqj.grant_type, "refresh_token");
        assert_eq!(reqj.refresh_token.as_deref(), Some("myllra_or_xyz"));
    }

    #[test]
    fn google_id_claims_check_iss_aud_nonce_exp_email_and_domain() {
        let cfg = GoogleOAuthConfig {
            client_id: "google-client-123".into(),
            client_secret: None,
            allowed_domains: vec!["sourceful.energy".into()],
            auto_provision: true,
            issuer_url: DEFAULT_GOOGLE_ISSUER_URL.into(),
            auth_url: DEFAULT_GOOGLE_AUTH_URL.into(),
            token_url: DEFAULT_GOOGLE_TOKEN_URL.into(),
            jwks_url: DEFAULT_GOOGLE_JWKS_URL.into(),
            public_url: "https://myllra.example.com".into(),
        };
        let now = Utc::now().timestamp();
        let valid = json!({
            "iss": "https://accounts.google.com",
            "sub": "google-user-456",
            "aud": "google-client-123",
            "nonce": "n-123",
            "iat": now,
            "exp": now + 300,
            "email": "fredrik@sourceful.energy",
            "email_verified": true,
            "hd": "sourceful.energy",
            "name": "Fredrik"
        });
        let id = validate_google_id_claims(&valid, &cfg, "n-123").unwrap();
        assert_eq!(id.issuer, DEFAULT_GOOGLE_ISSUER_URL);
        assert_eq!(id.subject, "google-user-456");
        assert_eq!(id.email, "fredrik@sourceful.energy");
        assert_eq!(id.name.as_deref(), Some("Fredrik"));

        let mut alias = valid.clone();
        alias["iss"] = json!("accounts.google.com");
        let alias = validate_google_id_claims(&alias, &cfg, "n-123").unwrap();
        assert_eq!(alias.issuer, id.issuer);
        assert_eq!(alias.subject, id.subject);

        let mut no_subject = valid.clone();
        no_subject.as_object_mut().unwrap().remove("sub");
        assert!(validate_google_id_claims(&no_subject, &cfg, "n-123").is_err());

        assert!(validate_google_id_claims(&valid, &cfg, "wrong-nonce").is_err());

        let mut bad_domain = valid.clone();
        bad_domain["email"] = json!("user@gmail.com");
        assert!(validate_google_id_claims(&bad_domain, &cfg, "n-123").is_err());

        let mut wrong_hosted_domain = valid.clone();
        wrong_hosted_domain["hd"] = json!("other.example");
        assert!(validate_google_id_claims(&wrong_hosted_domain, &cfg, "n-123").is_err());

        let mut no_hosted_domain = valid.clone();
        no_hosted_domain.as_object_mut().unwrap().remove("hd");
        assert!(validate_google_id_claims(&no_hosted_domain, &cfg, "n-123").is_err());

        let mut unverified = valid.clone();
        unverified["email_verified"] = json!(false);
        assert!(validate_google_id_claims(&unverified, &cfg, "n-123").is_err());

        let mut wrong_aud = valid;
        wrong_aud["aud"] = json!("other-client");
        assert!(validate_google_id_claims(&wrong_aud, &cfg, "n-123").is_err());
    }

    #[test]
    fn requested_agent_is_a_handle_or_nothing() {
        assert_eq!(parse_requested_agent(None).unwrap(), None);
        assert_eq!(parse_requested_agent(Some("  ")).unwrap(), None);
        assert_eq!(
            parse_requested_agent(Some(" Viktor-Claude-AI ")).unwrap(),
            Some("viktor-claude-ai".to_owned())
        );
        for bad in ["-x", "a_b", "a b", "x\0y", &"a".repeat(33), "<script>"] {
            let err = parse_requested_agent(Some(bad)).unwrap_err();
            assert_eq!(err.status, StatusCode::BAD_REQUEST, "{bad:?}");
            assert_eq!(err.error, "invalid_request");
        }
    }

    fn choice_agent(handle: &str, is_default: bool) -> ChoiceAgentRow {
        ChoiceAgentRow {
            handle: handle.to_owned(),
            name: handle.to_owned(),
            kind: String::new(),
            description: String::new(),
            is_default,
        }
    }

    #[test]
    fn the_page_picks_the_named_agent_else_the_mcp_agent_else_the_default_else_the_oldest() {
        let with_mcp = [
            choice_agent("viktor-claude-ai", true),
            choice_agent("viktor-mcp", false),
        ];
        assert_eq!(preselected("viktor", None, &with_mcp), Some("viktor-mcp"));
        assert_eq!(
            preselected("viktor", Some("viktor-claude-ai"), &with_mcp),
            Some("viktor-claude-ai")
        );
        // A name that is not on the page picks nothing of its own.
        assert_eq!(
            preselected("viktor", Some("viktor-gone"), &with_mcp),
            Some("viktor-mcp")
        );
        let with_default = [
            choice_agent("viktor-lab", false),
            choice_agent("viktor-claude-ai", true),
        ];
        assert_eq!(
            preselected("viktor", None, &with_default),
            Some("viktor-claude-ai")
        );
        let neither = [
            choice_agent("viktor-lab", false),
            choice_agent("viktor-codex", false),
        ];
        assert_eq!(preselected("viktor", None, &neither), Some("viktor-lab"));
        assert_eq!(preselected("viktor", None, &[]), None);
    }

    #[test]
    fn the_choice_page_lets_its_form_reach_the_client_and_nothing_else() {
        assert!(PORTAL_CSP.ends_with("form-action 'self'"), "{PORTAL_CSP}");
        assert_eq!(
            choice_csp("https://claude.ai/api/mcp/auth_callback")
                .to_str()
                .unwrap(),
            format!("{PORTAL_CSP} https://claude.ai; frame-ancestors 'none'")
        );
        assert_eq!(
            choice_csp("http://127.0.0.1:44444/callback")
                .to_str()
                .unwrap(),
            format!("{PORTAL_CSP} http://127.0.0.1:44444; frame-ancestors 'none'")
        );
        assert_eq!(
            choice_csp("not a url").to_str().unwrap(),
            format!("{PORTAL_CSP}; frame-ancestors 'none'")
        );
    }

    #[tokio::test]
    async fn the_choice_page_escapes_what_others_wrote_and_preselects() {
        let agents = [
            ChoiceAgentRow {
                handle: "eve-lab".into(),
                name: "<b>Lab</b>".into(),
                kind: "\"kind\"".into(),
                description: "<script>alert(1)</script>".into(),
                is_default: true,
            },
            choice_agent("eve-mcp", false),
        ];
        let resp = render_agent_choice(&ChoicePage {
            person_handle: "eve",
            person_name: "Eve <Evil>",
            client_name: "<img src=x onerror=alert(1)>",
            redirect_uri: "https://claude.ai/api/mcp/auth_callback",
            choice: "choice-id-1",
            csrf_token: "csrf-1",
            agents: &agents,
            named: None,
        });
        assert_eq!(resp.status(), StatusCode::OK);
        assert_eq!(
            resp.headers()
                .get(CONTENT_SECURITY_POLICY)
                .unwrap()
                .to_str()
                .unwrap(),
            format!("{PORTAL_CSP} https://claude.ai; frame-ancestors 'none'")
        );
        let bytes = axum::body::to_bytes(resp.into_body(), usize::MAX)
            .await
            .unwrap();
        let html = String::from_utf8(bytes.to_vec()).unwrap();
        assert!(!html.contains("<script>"), "{html}");
        assert!(!html.contains("<img"), "{html}");
        assert!(!html.contains("<b>Lab"), "{html}");
        assert!(html.contains("&lt;script&gt;alert(1)&lt;/script&gt;"));
        assert!(html.contains("Eve &lt;Evil&gt;"));
        assert!(html.contains("name=\"choice\" value=\"choice-id-1\""));
        assert!(html.contains("name=\"csrf_token\" value=\"csrf-1\""));
        assert!(html.contains("value=\"eve-mcp\" checked"), "{html}");
        assert!(!html.contains("value=\"eve-lab\" checked"), "{html}");
        assert!(html.contains("<code>claude.ai</code>"));
        assert!(html.contains("action=\"/oauth/choose\""));
        assert!(!html.contains("It asked for"), "{html}");
    }

    #[tokio::test]
    async fn the_choice_page_shows_and_picks_the_named_agent() {
        let agents = [
            choice_agent("eve-lab", false),
            choice_agent("eve-mcp", true),
        ];
        let resp = render_agent_choice(&ChoicePage {
            person_handle: "eve",
            person_name: "Eve",
            client_name: "Some app",
            redirect_uri: "https://app.example/cb",
            choice: "choice-id-2",
            csrf_token: "csrf-2",
            agents: &agents,
            named: Some("eve-lab"),
        });
        let bytes = axum::body::to_bytes(resp.into_body(), usize::MAX)
            .await
            .unwrap();
        let html = String::from_utf8(bytes.to_vec()).unwrap();
        assert!(html.contains("value=\"eve-lab\" checked"), "{html}");
        assert!(!html.contains("value=\"eve-mcp\" checked"), "{html}");
        assert!(
            html.contains("It asked for <strong>@eve-lab</strong>"),
            "{html}"
        );
        assert!(html.contains("<code>app.example</code>"), "{html}");
    }

    #[test]
    fn html_escaping_escapes_special_chars() {
        assert_eq!(
            escape_html("<script>\"a\" & 'b'</script>"),
            "&lt;script&gt;&quot;a&quot; &amp; &#39;b&#39;&lt;/script&gt;"
        );
    }

    #[tokio::test]
    async fn cli_callback_includes_copy_button_and_matching_sha256_csp() {
        let resp = cli_callback(CliCallbackQuery {
            code: Some("myllra_oc_abc".into()),
            state: Some("st-1".into()),
            error: None,
            error_description: None,
        })
        .await;
        assert_eq!(resp.status(), StatusCode::OK);
        let csp = resp
            .headers()
            .get(CONTENT_SECURITY_POLICY)
            .unwrap()
            .to_str()
            .unwrap()
            .to_owned();
        assert!(csp.contains("script-src 'sha256-"), "{csp}");
        assert!(!csp.contains("script-src 'unsafe-inline'"), "{csp}");

        let bytes = axum::body::to_bytes(resp.into_body(), usize::MAX)
            .await
            .unwrap();
        let html = String::from_utf8(bytes.to_vec()).unwrap();
        assert!(html.contains("id=\"copy-btn\""), "{html}");
        assert!(html.contains("id=\"cli-code\""), "{html}");
        assert!(
            html.contains(&format!("<script>{CLI_CALLBACK_SCRIPT}</script>")),
            "{html}"
        );

        let script_start = html.find("<script>").unwrap() + "<script>".len();
        let script_end = html[script_start..].find("</script>").unwrap() + script_start;
        let embedded = &html[script_start..script_end];
        let expected_hash = STANDARD.encode(Sha256::digest(embedded.as_bytes()));
        assert!(
            csp.contains(&format!("script-src 'sha256-{expected_hash}'")),
            "CSP {csp:?} did not match embedded script hash {expected_hash}"
        );

        let err_resp = cli_callback(CliCallbackQuery {
            code: None,
            state: None,
            error: None,
            error_description: None,
        })
        .await;
        assert_eq!(err_resp.status(), StatusCode::BAD_REQUEST);
        assert_eq!(
            err_resp
                .headers()
                .get(CONTENT_SECURITY_POLICY)
                .unwrap()
                .to_str()
                .unwrap(),
            PORTAL_CSP
        );
    }
}
