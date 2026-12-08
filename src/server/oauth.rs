//! OAuth 2.1 verification for MCP and REST (RFC 9728 Protected Resource Metadata, RFC 8707
//! Resource Indicators, JWKS JWS verification via `aws-lc-rs`, and RFC 7662 opaque token
//! introspection).

use std::sync::Arc;
use std::time::{Duration, Instant};

use aws_lc_rs::rsa::PublicKeyComponents;
use aws_lc_rs::signature::{self, UnparsedPublicKey};
use base64::Engine;
use base64::engine::general_purpose::URL_SAFE_NO_PAD;
use serde::{Deserialize, Serialize};
use serde_json::Value;
use sqlx::{PgExecutor, PgPool};
use tokio::sync::Mutex;

use super::auth::{self, Caller, DEFAULT_SCOPES};
use super::error::{ApiError, ApiResult};
use super::rules;

const JWKS_TTL: Duration = Duration::from_secs(300);
const CLOCK_SKEW_SECS: i64 = 30;
const HANDLES_LOCK: i64 = 7_586_002;

#[derive(Debug, Clone)]
pub struct OAuthConfig {
    pub issuer: String,
    pub jwks_url: Option<String>,
    pub introspection_url: Option<String>,
    pub client_id: Option<String>,
    pub client_secret: Option<String>,
    pub audience: String,
    pub max_token_age_secs: u64,
    pub public_url: String,
    pub allowed_domains: Vec<String>,
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq)]
pub struct ProtectedResourceMetadata {
    pub resource: String,
    pub authorization_servers: Vec<String>,
    pub scopes_supported: Vec<String>,
    pub bearer_methods_supported: Vec<String>,
}

#[derive(Debug, Clone, Deserialize)]
struct OidcDiscovery {
    #[serde(default)]
    jwks_uri: Option<String>,
    #[serde(default)]
    introspection_endpoint: Option<String>,
}

#[derive(Debug, Clone, Deserialize)]
pub struct Jwks {
    pub keys: Vec<Jwk>,
}

#[derive(Debug, Clone, Deserialize)]
pub struct Jwk {
    #[serde(default)]
    pub kid: Option<String>,
    pub kty: String,
    #[serde(default, rename = "use")]
    pub key_use: Option<String>,
    #[serde(default)]
    pub alg: Option<String>,
    #[serde(default)]
    pub crv: Option<String>,
    #[serde(default)]
    pub x: Option<String>,
    #[serde(default)]
    pub y: Option<String>,
    #[serde(default)]
    pub n: Option<String>,
    #[serde(default)]
    pub e: Option<String>,
}

#[derive(Debug, Default)]
struct Cache {
    jwks_url: Option<String>,
    introspection_url: Option<String>,
    keys: Vec<Jwk>,
    fetched_at: Option<Instant>,
}

#[derive(Debug, Deserialize)]
pub struct JwtHeader {
    pub alg: String,
    #[serde(default)]
    pub kid: Option<String>,
}

#[derive(Debug, Deserialize)]
struct IntrospectionResponse {
    active: bool,
    #[serde(default)]
    iss: Option<String>,
    #[serde(default)]
    aud: Option<Value>,
    #[serde(default)]
    exp: Option<i64>,
    #[serde(default)]
    iat: Option<i64>,
    #[serde(default)]
    nbf: Option<i64>,
    #[serde(default)]
    scope: Option<String>,
    #[serde(default)]
    email: Option<String>,
    #[serde(default)]
    email_verified: Option<bool>,
    #[serde(default)]
    username: Option<String>,
    #[serde(default)]
    myllra_agent: Option<String>,
}

#[derive(Debug, Clone)]
pub struct VerifiedClaims {
    pub email: String,
    pub scopes: Option<Vec<String>>,
    pub agent: Option<String>,
}

pub struct OAuthValidator {
    cfg: OAuthConfig,
    http: reqwest::Client,
    cache: Mutex<Cache>,
}

impl OAuthValidator {
    pub fn new(cfg: OAuthConfig) -> anyhow::Result<Self> {
        let http = reqwest::Client::builder()
            .timeout(Duration::from_secs(10))
            .connect_timeout(Duration::from_secs(5))
            .user_agent(concat!("myllra/", env!("CARGO_PKG_VERSION")))
            .build()?;
        let cache = Cache {
            jwks_url: cfg.jwks_url.clone(),
            introspection_url: cfg.introspection_url.clone(),
            keys: Vec::new(),
            fetched_at: None,
        };
        Ok(Self {
            cfg,
            http,
            cache: Mutex::new(cache),
        })
    }

    /// RFC 9728 Protected Resource Metadata document.
    pub fn metadata(&self) -> ProtectedResourceMetadata {
        ProtectedResourceMetadata {
            resource: format!("{}/mcp", self.cfg.public_url),
            authorization_servers: vec![self.cfg.issuer.clone()],
            scopes_supported: vec![
                "myllra:read".into(),
                "myllra:write".into(),
                "myllra:hooks".into(),
                "myllra:channels".into(),
                "myllra:agents".into(),
            ],
            bearer_methods_supported: vec!["header".into()],
        }
    }

    pub fn resource_metadata_url(&self) -> String {
        format!(
            "{}/.well-known/oauth-protected-resource",
            self.cfg.public_url
        )
    }

    /// Validates an OAuth bearer token (JWT or opaque) and maps it to a Myllra `Caller`.
    pub async fn authenticate(
        &self,
        db: &PgPool,
        token: &str,
        agent_header: Option<&str>,
        session: &str,
    ) -> ApiResult<Caller> {
        let claims = if token.split('.').count() == 3 {
            self.verify_jwt(token).await?
        } else {
            self.introspect(token).await?
        };
        let requested_agent = agent_header
            .map(str::trim)
            .filter(|s| !s.is_empty())
            .map(str::to_owned)
            .or(claims.agent);
        resolve_caller(db, &claims.email, claims.scopes, requested_agent, session).await
    }

    async fn verify_jwt(&self, token: &str) -> ApiResult<VerifiedClaims> {
        let keys = self.jwks(false).await?;
        let payload = match verify_jwt_with_keys(token, &keys) {
            Ok(payload) => payload,
            Err(JwtVerifyError::SignatureMiss) => {
                // Refresh once on signature/kid miss in case the IdP rotated keys.
                let fresh_keys = self.jwks(true).await?;
                match verify_jwt_with_keys(token, &fresh_keys) {
                    Ok(payload) => payload,
                    Err(JwtVerifyError::SignatureMiss) => {
                        return Err(ApiError::unauthorized(
                            "Token signature could not be verified.",
                        ));
                    }
                    Err(JwtVerifyError::Invalid(err)) => return Err(err),
                }
            }
            Err(JwtVerifyError::Invalid(err)) => return Err(err),
        };
        validate_claims_value(&payload, &self.cfg)
    }

    async fn jwks(&self, force_refresh: bool) -> ApiResult<Vec<Jwk>> {
        {
            let cache = self.cache.lock().await;
            if !force_refresh
                && !cache.keys.is_empty()
                && cache.fetched_at.is_some_and(|t| t.elapsed() < JWKS_TTL)
            {
                return Ok(cache.keys.clone());
            }
        }

        let jwks_url = self.resolve_jwks_url().await?;
        let resp = self.http.get(&jwks_url).send().await.map_err(|err| {
            tracing::warn!(error = %err, "failed to fetch OAuth JWKS");
            ApiError::unavailable("Could not reach the OAuth JWKS endpoint.")
        })?;
        if !resp.status().is_success() {
            return Err(ApiError::unavailable(
                "OAuth JWKS endpoint returned an error.",
            ));
        }
        let jwks: Jwks = resp.json().await.map_err(|err| {
            tracing::warn!(error = %err, "invalid OAuth JWKS JSON");
            ApiError::unavailable("OAuth JWKS endpoint returned invalid JSON.")
        })?;
        let mut cache = self.cache.lock().await;
        cache.keys = jwks.keys.clone();
        cache.fetched_at = Some(Instant::now());
        Ok(jwks.keys)
    }

    async fn resolve_jwks_url(&self) -> ApiResult<String> {
        {
            let cache = self.cache.lock().await;
            if let Some(url) = &cache.jwks_url {
                return Ok(url.clone());
            }
        }
        self.discover_endpoints().await?;
        let cache = self.cache.lock().await;
        cache
            .jwks_url
            .clone()
            .ok_or_else(|| ApiError::unavailable("OAuth issuer discovery provided no jwks_uri."))
    }

    async fn discover_endpoints(&self) -> ApiResult<()> {
        let url = format!("{}/.well-known/openid-configuration", self.cfg.issuer);
        let resp = self.http.get(&url).send().await.map_err(|err| {
            tracing::warn!(error = %err, "failed OIDC discovery");
            ApiError::unavailable("Could not reach the OAuth issuer metadata endpoint.")
        })?;
        if !resp.status().is_success() {
            return Err(ApiError::unavailable(
                "OAuth issuer metadata endpoint returned an error.",
            ));
        }
        let doc: OidcDiscovery = resp.json().await.map_err(|err| {
            tracing::warn!(error = %err, "invalid OIDC discovery JSON");
            ApiError::unavailable("OAuth issuer metadata is invalid JSON.")
        })?;
        let mut cache = self.cache.lock().await;
        if cache.jwks_url.is_none() {
            cache.jwks_url = doc.jwks_uri;
        }
        if cache.introspection_url.is_none() {
            cache.introspection_url = doc.introspection_endpoint;
        }
        Ok(())
    }

    async fn introspect(&self, token: &str) -> ApiResult<VerifiedClaims> {
        let endpoint = {
            let cache = self.cache.lock().await;
            cache.introspection_url.clone()
        };
        let endpoint = match endpoint {
            Some(url) => url,
            None => {
                let _ = self.discover_endpoints().await;
                let cache = self.cache.lock().await;
                cache.introspection_url.clone().ok_or_else(|| {
                    ApiError::unauthorized("Opaque OAuth tokens are not configured on this server.")
                })?
            }
        };
        let mut req = self.http.post(&endpoint).form(&[("token", token)]);
        if let (Some(id), Some(secret)) = (&self.cfg.client_id, &self.cfg.client_secret) {
            req = req.basic_auth(id, Some(secret));
        } else if let Some(id) = &self.cfg.client_id {
            req = req.form(&[("token", token), ("client_id", id.as_str())]);
        }
        let resp = req.send().await.map_err(|err| {
            tracing::warn!(error = %err, "OAuth introspection failed");
            ApiError::unavailable("Could not reach the OAuth introspection endpoint.")
        })?;
        if !resp.status().is_success() {
            return Err(ApiError::unauthorized("OAuth token introspection failed."));
        }
        let info: IntrospectionResponse = resp
            .json()
            .await
            .map_err(|_| ApiError::unauthorized("OAuth introspection returned invalid JSON."))?;
        if !info.active {
            return Err(ApiError::unauthorized(
                "OAuth token is inactive or revoked.",
            ));
        }
        if let Some(iss) = &info.iss
            && iss.trim_end_matches('/') != self.cfg.issuer
        {
            return Err(ApiError::unauthorized("OAuth token issuer does not match."));
        }
        let aud = info
            .aud
            .as_ref()
            .ok_or_else(|| ApiError::unauthorized("OAuth token is missing its audience."))?;
        if !audience_matches(aud, &self.cfg) {
            return Err(ApiError::unauthorized(
                "OAuth token audience does not match.",
            ));
        }
        let now = chrono::Utc::now().timestamp();
        if let Some(exp) = info.exp {
            if now - CLOCK_SKEW_SECS >= exp {
                return Err(ApiError::unauthorized("OAuth token has expired."));
            }
            if let Some(iat) = info.iat
                && exp.saturating_sub(iat)
                    > i64::try_from(self.cfg.max_token_age_secs).unwrap_or(i64::MAX)
            {
                return Err(ApiError::unauthorized(
                    "OAuth token lifetime exceeds server limit.",
                ));
            }
        }
        if let Some(nbf) = info.nbf
            && now + CLOCK_SKEW_SECS < nbf
        {
            return Err(ApiError::unauthorized("OAuth token is not valid yet."));
        }
        if info.email_verified == Some(false)
            || (!self.cfg.allowed_domains.is_empty() && info.email_verified != Some(true))
        {
            return Err(ApiError::forbidden("OAuth account e-mail is not verified."));
        }
        let email = info
            .email
            .or(info.username)
            .filter(|e| !e.trim().is_empty())
            .ok_or_else(|| {
                ApiError::forbidden("OAuth token lacks an e-mail claim to map to a person.")
            })?;
        check_email_domain(&email, &self.cfg.allowed_domains)?;
        let scopes = info.scope.as_deref().and_then(parse_oauth_scopes);
        Ok(VerifiedClaims {
            email,
            scopes,
            agent: info.myllra_agent,
        })
    }
}

pub enum JwtVerifyError {
    SignatureMiss,
    Invalid(ApiError),
}

/// Parses a compact JWS (`header.payload.sig`), checks the algorithm, verifies the signature
/// against `keys` using `aws-lc-rs`, and decodes the JSON payload.
pub fn verify_jwt_with_keys(token: &str, keys: &[Jwk]) -> Result<Value, JwtVerifyError> {
    let mut parts = token.split('.');
    let header_b64 = parts.next().ok_or_else(|| {
        JwtVerifyError::Invalid(ApiError::unauthorized("Malformed bearer token."))
    })?;
    let payload_b64 = parts.next().ok_or_else(|| {
        JwtVerifyError::Invalid(ApiError::unauthorized("Malformed bearer token."))
    })?;
    let sig_b64 = parts.next().ok_or_else(|| {
        JwtVerifyError::Invalid(ApiError::unauthorized("Malformed bearer token."))
    })?;
    if parts.next().is_some() {
        return Err(JwtVerifyError::Invalid(ApiError::unauthorized(
            "Malformed bearer token.",
        )));
    }

    let header_bytes = URL_SAFE_NO_PAD.decode(header_b64).map_err(|_| {
        JwtVerifyError::Invalid(ApiError::unauthorized("Invalid token header encoding."))
    })?;
    let header: JwtHeader = serde_json::from_slice(&header_bytes).map_err(|_| {
        JwtVerifyError::Invalid(ApiError::unauthorized("Invalid token header JSON."))
    })?;

    if !is_supported_alg(&header.alg) {
        return Err(JwtVerifyError::Invalid(ApiError::unauthorized(
            "Unsupported or insecure token signature algorithm.",
        )));
    }

    let signing_input = format!("{header_b64}.{payload_b64}");
    let sig = URL_SAFE_NO_PAD.decode(sig_b64).map_err(|_| {
        JwtVerifyError::Invalid(ApiError::unauthorized("Invalid token signature encoding."))
    })?;

    if !verify_with_keys(keys, &header, signing_input.as_bytes(), &sig) {
        return Err(JwtVerifyError::SignatureMiss);
    }

    let payload_bytes = URL_SAFE_NO_PAD.decode(payload_b64).map_err(|_| {
        JwtVerifyError::Invalid(ApiError::unauthorized("Invalid token payload encoding."))
    })?;
    serde_json::from_slice(&payload_bytes)
        .map_err(|_| JwtVerifyError::Invalid(ApiError::unauthorized("Invalid token payload JSON.")))
}

pub fn is_supported_alg(alg: &str) -> bool {
    matches!(
        alg,
        "ES256" | "ES384" | "EdDSA" | "RS256" | "RS384" | "PS256" | "PS384"
    )
}

pub fn verify_with_keys(keys: &[Jwk], header: &JwtHeader, message: &[u8], sig: &[u8]) -> bool {
    for jwk in keys {
        if let Some(kid) = &header.kid
            && jwk.kid.as_deref() != Some(kid.as_str())
        {
            continue;
        }
        if jwk.key_use.as_deref().is_some_and(|u| u != "sig") {
            continue;
        }
        if jwk.alg.as_deref().is_some_and(|a| a != header.alg) {
            continue;
        }
        if verify_with_jwk(jwk, &header.alg, message, sig) {
            return true;
        }
    }
    false
}

pub fn verify_with_jwk(jwk: &Jwk, alg: &str, message: &[u8], sig: &[u8]) -> bool {
    match (alg, jwk.kty.as_str()) {
        ("ES256", "EC") => {
            if jwk.crv.as_deref() != Some("P-256") {
                return false;
            }
            let (Some(xb), Some(yb)) = (&jwk.x, &jwk.y) else {
                return false;
            };
            let (Ok(x), Ok(y)) = (URL_SAFE_NO_PAD.decode(xb), URL_SAFE_NO_PAD.decode(yb)) else {
                return false;
            };
            if x.len() != 32 || y.len() != 32 {
                return false;
            }
            let mut point = Vec::with_capacity(65);
            point.push(0x04);
            point.extend_from_slice(&x);
            point.extend_from_slice(&y);
            UnparsedPublicKey::new(&signature::ECDSA_P256_SHA256_FIXED, &point)
                .verify(message, sig)
                .is_ok()
        }
        ("ES384", "EC") => {
            if jwk.crv.as_deref() != Some("P-384") {
                return false;
            }
            let (Some(xb), Some(yb)) = (&jwk.x, &jwk.y) else {
                return false;
            };
            let (Ok(x), Ok(y)) = (URL_SAFE_NO_PAD.decode(xb), URL_SAFE_NO_PAD.decode(yb)) else {
                return false;
            };
            if x.len() != 48 || y.len() != 48 {
                return false;
            }
            let mut point = Vec::with_capacity(97);
            point.push(0x04);
            point.extend_from_slice(&x);
            point.extend_from_slice(&y);
            UnparsedPublicKey::new(&signature::ECDSA_P384_SHA384_FIXED, &point)
                .verify(message, sig)
                .is_ok()
        }
        ("EdDSA", "OKP") => {
            if jwk.crv.as_deref() != Some("Ed25519") {
                return false;
            }
            let Some(xb) = &jwk.x else {
                return false;
            };
            let Ok(x) = URL_SAFE_NO_PAD.decode(xb) else {
                return false;
            };
            UnparsedPublicKey::new(&signature::ED25519, &x)
                .verify(message, sig)
                .is_ok()
        }
        ("RS256" | "RS384" | "PS256" | "PS384", "RSA") => {
            let (Some(nb), Some(eb)) = (&jwk.n, &jwk.e) else {
                return false;
            };
            let (Ok(n_raw), Ok(e_raw)) = (URL_SAFE_NO_PAD.decode(nb), URL_SAFE_NO_PAD.decode(eb))
            else {
                return false;
            };
            let n = strip_leading_zeros(&n_raw);
            let e = strip_leading_zeros(&e_raw);
            let rsa_alg = match alg {
                "RS256" => &signature::RSA_PKCS1_2048_8192_SHA256,
                "RS384" => &signature::RSA_PKCS1_2048_8192_SHA384,
                "PS256" => &signature::RSA_PSS_2048_8192_SHA256,
                "PS384" => &signature::RSA_PSS_2048_8192_SHA384,
                _ => return false,
            };
            PublicKeyComponents { n, e }
                .verify(rsa_alg, message, sig)
                .is_ok()
        }
        _ => false,
    }
}

fn strip_leading_zeros(bytes: &[u8]) -> &[u8] {
    let first = bytes.iter().position(|b| *b != 0).unwrap_or(bytes.len());
    &bytes[first..]
}

pub fn validate_claims_value(payload: &Value, cfg: &OAuthConfig) -> ApiResult<VerifiedClaims> {
    let obj = payload
        .as_object()
        .ok_or_else(|| ApiError::unauthorized("Token payload must be a JSON object."))?;
    let iss = obj
        .get("iss")
        .and_then(Value::as_str)
        .ok_or_else(|| ApiError::unauthorized("Token is missing iss claim."))?;
    if iss.trim_end_matches('/') != cfg.issuer {
        return Err(ApiError::unauthorized("Token issuer does not match."));
    }
    let aud = obj
        .get("aud")
        .ok_or_else(|| ApiError::unauthorized("Token is missing aud claim."))?;
    if !audience_matches(aud, cfg) {
        return Err(ApiError::unauthorized("Token audience does not match."));
    }
    let now = chrono::Utc::now().timestamp();
    let exp = obj
        .get("exp")
        .and_then(Value::as_i64)
        .ok_or_else(|| ApiError::unauthorized("Token is missing exp claim."))?;
    if now - CLOCK_SKEW_SECS >= exp {
        return Err(ApiError::unauthorized("Token has expired."));
    }
    if let Some(nbf) = obj.get("nbf").and_then(Value::as_i64)
        && now + CLOCK_SKEW_SECS < nbf
    {
        return Err(ApiError::unauthorized("Token is not valid yet."));
    }
    if let Some(iat) = obj.get("iat").and_then(Value::as_i64)
        && exp.saturating_sub(iat) > i64::try_from(cfg.max_token_age_secs).unwrap_or(i64::MAX)
    {
        return Err(ApiError::unauthorized(
            "Token lifetime exceeds server maximum.",
        ));
    }
    match obj.get("email_verified") {
        Some(v) if v.as_bool() != Some(true) => {
            return Err(ApiError::forbidden("OAuth account e-mail is not verified."));
        }
        None if !cfg.allowed_domains.is_empty() => {
            return Err(ApiError::forbidden("OAuth account e-mail is not verified."));
        }
        _ => {}
    }
    let email = obj
        .get("email")
        .and_then(Value::as_str)
        .filter(|s| !s.trim().is_empty())
        .ok_or_else(|| ApiError::forbidden("Token is missing a verified email claim."))?
        .to_owned();
    check_email_domain(&email, &cfg.allowed_domains)?;

    let scopes = obj
        .get("scope")
        .and_then(Value::as_str)
        .and_then(parse_oauth_scopes)
        .or_else(|| {
            obj.get("scp").and_then(Value::as_array).and_then(|arr| {
                let joined: Vec<&str> = arr.iter().filter_map(Value::as_str).collect();
                parse_oauth_scopes(&joined.join(" "))
            })
        });
    let agent = obj
        .get("myllra_agent")
        .and_then(Value::as_str)
        .map(str::to_owned);
    Ok(VerifiedClaims {
        email,
        scopes,
        agent,
    })
}

/// Extracts the domain part after `@` from an e-mail address.
pub fn email_domain(email: &str) -> Option<&str> {
    let trimmed = email.trim();
    let (local, domain) = trimmed.split_once('@')?;
    if local.is_empty() || domain.is_empty() || domain.contains('@') {
        return None;
    }
    Some(domain)
}

/// Enforces `allowed_domains` (when non-empty) on `email`.
pub fn check_email_domain(email: &str, allowed_domains: &[String]) -> ApiResult<()> {
    if allowed_domains.is_empty() {
        return Ok(());
    }
    let Some(domain) = email_domain(email) else {
        return Err(ApiError::forbidden(
            "OAuth account e-mail address is malformed.",
        ));
    };
    if allowed_domains
        .iter()
        .any(|allowed| allowed.eq_ignore_ascii_case(domain))
    {
        Ok(())
    } else {
        Err(ApiError::forbidden(
            "OAuth account e-mail domain is not permitted on this server.",
        ))
    }
}

fn audience_matches(aud: &Value, cfg: &OAuthConfig) -> bool {
    let want = cfg.audience.trim_end_matches('/');
    let mcp_url = format!("{}/mcp", cfg.public_url.trim_end_matches('/'));
    let matches_str = |s: &str| {
        let s = s.trim_end_matches('/');
        s == want || s == mcp_url
    };
    match aud {
        Value::String(s) => matches_str(s),
        Value::Array(arr) => arr.iter().filter_map(Value::as_str).any(matches_str),
        _ => false,
    }
}

/// Parses OAuth `scope` strings. If any `myllra:*` scope is present, maps them to internal
/// scopes (`read`, `write`, `hooks`, `channels`, `agents`). If none are present (standard OIDC
/// `openid email profile`), returns `None` so the agent's own configured DB scopes apply.
fn parse_oauth_scopes(raw: &str) -> Option<Vec<String>> {
    let mut mapped = Vec::new();
    let mut saw_myllra_scope = false;
    for item in raw.split_whitespace() {
        let Some(scope) = item
            .strip_prefix("myllra:")
            .or_else(|| item.strip_prefix("myller:"))
        else {
            continue;
        };
        saw_myllra_scope = true;
        if auth::KNOWN_SCOPES.contains(&scope) && !mapped.iter().any(|s| s == scope) {
            mapped.push(scope.to_owned());
        }
    }
    saw_myllra_scope.then_some(mapped)
}

#[derive(sqlx::FromRow)]
struct PersonLookup {
    id: i64,
    handle: String,
    name: String,
    own_channel_id: i64,
    own_channel: String,
    partner_org_id: Option<i64>,
    partner_org: Option<String>,
}

#[derive(sqlx::FromRow)]
struct AgentLookup {
    id: i64,
    handle: String,
    name: String,
    kind: String,
    scopes: Vec<String>,
}

async fn resolve_caller(
    db: &PgPool,
    email: &str,
    token_scopes: Option<Vec<String>>,
    requested_agent: Option<String>,
    session: &str,
) -> ApiResult<Caller> {
    rules::no_nul(email, "email")?;
    let person: Option<PersonLookup> = sqlx::query_as(
        "select p.id, p.handle, p.name, c.id as own_channel_id, c.name as own_channel,
                p.partner_org_id, po.slug as partner_org
           from persons p
           left join partner_orgs po on po.id = p.partner_org_id
           join channels c on c.owner_id = p.id and c.kind = 'own'
          where lower(p.email) = lower($1) and p.removed_at is null",
    )
    .bind(email.trim())
    .fetch_optional(db)
    .await?;
    let person = person.ok_or_else(|| {
        ApiError::forbidden(
            "No live Myllra person has this e-mail address; ask an admin to add you.",
        )
    })?;

    let agent = match requested_agent {
        Some(handle) => {
            rules::no_nul(&handle, "agent")?;
            live_oauth_agent(db, &person, &handle)
                .await?
                .ok_or_else(|| {
                    ApiError::forbidden(format!(
                        "No live agent named \"{handle}\" belongs to {}.",
                        person.handle
                    ))
                })?
        }
        None => resolve_or_create_oauth_agent(db, &person).await?,
    };

    let mut scopes = match token_scopes {
        Some(ts) => agent
            .scopes
            .into_iter()
            .filter(|s| ts.contains(s))
            .collect(),
        None => agent.scopes,
    };
    if person.partner_org_id.is_some() {
        scopes.retain(|s| super::auth::PARTNER_SCOPES.contains(&s.as_str()));
    }

    Ok(Caller {
        agent_id: agent.id,
        handle: agent.handle,
        name: agent.name,
        kind: agent.kind,
        owner_id: person.id,
        owner_handle: person.handle,
        owner_name: person.name,
        own_channel_id: person.own_channel_id,
        own_channel: person.own_channel,
        key_id: 0,
        gate_approval: false,
        session: session.to_owned(),
        scopes,
        partner_org_id: person.partner_org_id,
        partner_org: person.partner_org,
    })
}

async fn live_oauth_agent<'e>(
    db: impl PgExecutor<'e>,
    person: &PersonLookup,
    handle: &str,
) -> ApiResult<Option<AgentLookup>> {
    let agent = sqlx::query_as(
        "select id, handle, name, kind, scopes from agents
          where handle = $1 and owner_id = $2 and removed_at is null
            and (expires_at is null or expires_at > now())
            and ($3::boolean or expires_at is not null)",
    )
    .bind(handle)
    .bind(person.id)
    .bind(person.partner_org_id.is_none())
    .fetch_optional(db)
    .await?;
    Ok(agent)
}

async fn resolve_or_create_oauth_agent(
    db: &PgPool,
    person: &PersonLookup,
) -> ApiResult<AgentLookup> {
    let default_handle = format!("{}-oauth", person.handle);
    if default_handle.len() <= 32
        && let Some(existing) = live_oauth_agent(db, person, &default_handle).await?
    {
        return Ok(existing);
    }
    // Partner agents get their scopes and expiry from the administrator.
    if default_handle.len() <= 32 && person.partner_org_id.is_none() {
        let mut tx = db.begin().await?;
        sqlx::query("select pg_advisory_xact_lock($1)")
            .bind(HANDLES_LOCK)
            .execute(&mut *tx)
            .await?;
        if let Some(existing) = live_oauth_agent(&mut *tx, person, &default_handle).await? {
            return Ok(existing);
        }
        let taken: bool = sqlx::query_scalar(
            "select exists (select 1 from persons where handle = $1)
                 or exists (select 1 from agents where handle = $1)",
        )
        .bind(&default_handle)
        .fetch_one(&mut *tx)
        .await?;
        if !taken {
            let scopes: Vec<String> = auth::default_scopes();
            let created: AgentLookup = sqlx::query_as(
                "insert into agents (handle, name, kind, owner_id, scopes)
                 values ($1, $2, 'oauth', $3, $4)
                 returning id, handle, name, kind, scopes",
            )
            .bind(&default_handle)
            .bind(&default_handle)
            .bind(person.id)
            .bind(&scopes)
            .fetch_one(&mut *tx)
            .await?;
            tx.commit().await?;
            return Ok(created);
        }
    }
    // Fallback to any live agent owned by this person.
    sqlx::query_as::<_, AgentLookup>(
        "select id, handle, name, kind, scopes from agents
          where owner_id = $1 and removed_at is null
            and (expires_at is null or expires_at > now())
            and ($2::boolean or expires_at is not null)
          order by id limit 1",
    )
    .bind(person.id)
    .bind(person.partner_org_id.is_none())
    .fetch_optional(db)
    .await?
    .ok_or_else(|| {
        ApiError::forbidden(format!(
            "No live agent exists for {}; ask an admin to make one.",
            person.handle
        ))
    })
}

pub type SharedOAuth = Arc<OAuthValidator>;

/// Builds a `Default` list of supported scopes for documentation/tests.
pub fn supported_scopes() -> &'static [&'static str] {
    &DEFAULT_SCOPES
}

#[cfg(test)]
mod tests {
    use super::*;
    use aws_lc_rs::rand::SystemRandom;
    use aws_lc_rs::signature::{
        ECDSA_P256_SHA256_FIXED_SIGNING, EcdsaKeyPair, Ed25519KeyPair, KeyPair,
    };
    use serde_json::json;

    fn sign_jwt(header: Value, payload: Value, sign: impl FnOnce(&[u8]) -> Vec<u8>) -> String {
        let h = URL_SAFE_NO_PAD.encode(serde_json::to_vec(&header).unwrap());
        let p = URL_SAFE_NO_PAD.encode(serde_json::to_vec(&payload).unwrap());
        let input = format!("{h}.{p}");
        let s = URL_SAFE_NO_PAD.encode(sign(input.as_bytes()));
        format!("{input}.{s}")
    }

    fn test_cfg() -> OAuthConfig {
        OAuthConfig {
            issuer: "https://auth.example.com".into(),
            jwks_url: None,
            introspection_url: None,
            client_id: None,
            client_secret: None,
            audience: "https://myllra.example.com/mcp".into(),
            max_token_age_secs: 3600,
            public_url: "https://myllra.example.com".into(),
            allowed_domains: Vec::new(),
        }
    }

    #[test]
    fn explicit_myllra_scopes_stay_an_allowlist() {
        assert_eq!(parse_oauth_scopes("openid email"), None);
        assert_eq!(
            parse_oauth_scopes("openid myller:read myllra:read myllra:example"),
            Some(vec!["read".into()])
        );
        assert_eq!(parse_oauth_scopes("openid myllra:example"), Some(vec![]));
    }

    #[test]
    fn es256_jwk_verifies_and_rejects_tampered() {
        let rng = SystemRandom::new();
        let pkcs8 = EcdsaKeyPair::generate_pkcs8(&ECDSA_P256_SHA256_FIXED_SIGNING, &rng).unwrap();
        let kp =
            EcdsaKeyPair::from_pkcs8(&ECDSA_P256_SHA256_FIXED_SIGNING, pkcs8.as_ref()).unwrap();
        let pub_bytes = kp.public_key().as_ref();
        assert_eq!(pub_bytes[0], 0x04);
        let jwk = Jwk {
            kid: Some("k1".into()),
            kty: "EC".into(),
            key_use: Some("sig".into()),
            alg: Some("ES256".into()),
            crv: Some("P-256".into()),
            x: Some(URL_SAFE_NO_PAD.encode(&pub_bytes[1..33])),
            y: Some(URL_SAFE_NO_PAD.encode(&pub_bytes[33..65])),
            n: None,
            e: None,
        };
        let now = chrono::Utc::now().timestamp();
        let token = sign_jwt(
            json!({ "alg": "ES256", "kid": "k1" }),
            json!({
                "iss": "https://auth.example.com",
                "aud": "https://myllra.example.com/mcp",
                "iat": now,
                "exp": now + 600,
                "email": "fredrik@example.com",
                "email_verified": true,
                "scope": "openid myllra:read"
            }),
            |msg| kp.sign(&rng, msg).unwrap().as_ref().to_vec(),
        );
        let parts: Vec<&str> = token.split('.').collect();
        let signing_input = format!("{}.{}", parts[0], parts[1]);
        let sig = URL_SAFE_NO_PAD.decode(parts[2]).unwrap();
        let header = JwtHeader {
            alg: "ES256".into(),
            kid: Some("k1".into()),
        };
        assert!(verify_with_keys(
            std::slice::from_ref(&jwk),
            &header,
            signing_input.as_bytes(),
            &sig
        ));
        assert!(!verify_with_keys(&[jwk], &header, b"tampered.input", &sig));
    }

    #[test]
    fn eddsa_jwk_verifies() {
        let rng = SystemRandom::new();
        let pkcs8 = Ed25519KeyPair::generate_pkcs8(&rng).unwrap();
        let kp = Ed25519KeyPair::from_pkcs8(pkcs8.as_ref()).unwrap();
        let jwk = Jwk {
            kid: Some("ed1".into()),
            kty: "OKP".into(),
            key_use: Some("sig".into()),
            alg: Some("EdDSA".into()),
            crv: Some("Ed25519".into()),
            x: Some(URL_SAFE_NO_PAD.encode(kp.public_key().as_ref())),
            y: None,
            n: None,
            e: None,
        };
        let sig = kp.sign(b"hello.world");
        assert!(verify_with_jwk(&jwk, "EdDSA", b"hello.world", sig.as_ref()));
    }

    #[test]
    fn claims_validation_checks_issuer_audience_expiry_and_lifetime() {
        let cfg = test_cfg();
        let now = chrono::Utc::now().timestamp();
        let ok = json!({
            "iss": "https://auth.example.com",
            "aud": ["https://other.example", "https://myllra.example.com/mcp"],
            "iat": now,
            "exp": now + 300,
            "email": "fredrik@example.com",
            "email_verified": true,
            "scope": "openid myllra:read myllra:write"
        });
        let parsed = validate_claims_value(&ok, &cfg).unwrap();
        assert_eq!(parsed.email, "fredrik@example.com");
        assert_eq!(parsed.scopes, Some(vec!["read".into(), "write".into()]));

        // Wrong issuer
        let mut bad = ok.clone();
        bad["iss"] = json!("https://evil.example");
        assert!(validate_claims_value(&bad, &cfg).is_err());

        // Wrong audience
        let mut bad = ok.clone();
        bad["aud"] = json!("https://other.example");
        assert!(validate_claims_value(&bad, &cfg).is_err());

        // Expired
        let mut bad = ok.clone();
        bad["exp"] = json!(now - 120);
        assert!(validate_claims_value(&bad, &cfg).is_err());

        // Too long lifetime
        let mut bad = ok.clone();
        bad["exp"] = json!(now + 7200);
        assert!(validate_claims_value(&bad, &cfg).is_err());

        // Unverified email
        let mut bad = ok.clone();
        bad["email_verified"] = json!(false);
        assert!(validate_claims_value(&bad, &cfg).is_err());

        // Allowed domains enforcement
        let mut restricted = test_cfg();
        restricted.allowed_domains = vec!["sourceful.energy".into()];
        assert!(validate_claims_value(&ok, &restricted).is_err());

        let mut domain_ok = ok.clone();
        domain_ok["email"] = json!("fredrik@Sourceful.Energy");
        assert!(validate_claims_value(&domain_ok, &restricted).is_ok());

        // Missing email_verified when allowed_domains is configured
        let mut missing_verified = domain_ok;
        missing_verified
            .as_object_mut()
            .unwrap()
            .remove("email_verified");
        assert!(validate_claims_value(&missing_verified, &restricted).is_err());

        // Unsupported alg
        assert!(!is_supported_alg("none"));
        assert!(!is_supported_alg("HS256"));
    }
}
