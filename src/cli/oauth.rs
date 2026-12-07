//! Browser OAuth 2.1 PKCE login (`myllra login --oauth`) using RFC 8414 metadata discovery,
//! RFC 7591 dynamic client registration, and either a local loopback callback listener or a
//! hosted remote/SSH copy-code callback.

use std::io::{ErrorKind, IsTerminal, Write};
use std::process::Stdio;
use std::time::Duration;

use base64::Engine;
use base64::engine::general_purpose::URL_SAFE_NO_PAD;
use rand::TryRngCore;
use rand::rngs::OsRng;
use reqwest::Url;
use reqwest::header::USER_AGENT;
use serde::{Deserialize, Serialize};
use sha2::{Digest, Sha256};
use subtle::ConstantTimeEq;
use tokio::io::{AsyncBufReadExt, AsyncReadExt, AsyncWriteExt, BufReader};
use tokio::net::{TcpListener, TcpStream};
use tokio::time::Instant;
use zeroize::Zeroizing;

use crate::cli::client::USER_AGENT_VALUE;
use crate::cli::config::{self, RefreshSource};
use crate::cli::{Fail, Result, note, render};

const HTTP_TIMEOUT: Duration = Duration::from_secs(15);
const CALLBACK_TIMEOUT: Duration = Duration::from_secs(300);
const SOCKET_READ_TIMEOUT: Duration = Duration::from_secs(5);
const MAX_CALLBACK_BYTES: usize = 8192;
const OAUTH_SCOPES: &str = "read write hooks channels";

#[derive(Debug, Deserialize)]
struct AuthServerMetadata {
    authorization_endpoint: String,
    token_endpoint: String,
    #[serde(default)]
    registration_endpoint: Option<String>,
    #[serde(default)]
    cli_callback_endpoint: Option<String>,
    #[serde(default)]
    code_challenge_methods_supported: Vec<String>,
}

/// How `myllra login --oauth` collects the authorization code.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub(crate) enum LoginMode {
    Auto,
    Local,
    Remote,
}

#[derive(Debug, Serialize)]
struct RegisterClientRequest<'a> {
    client_name: &'a str,
    redirect_uris: [&'a str; 1],
    token_endpoint_auth_method: &'a str,
    grant_types: [&'a str; 2],
    response_types: [&'a str; 1],
}

#[derive(Debug, Deserialize)]
struct RegisterClientResponse {
    client_id: String,
}

#[derive(Debug, Deserialize)]
struct TokenResponse {
    access_token: String,
    #[serde(default)]
    refresh_token: Option<String>,
    /// Seconds the access token lives.
    #[serde(default)]
    expires_in: Option<i64>,
}

/// Result of a completed OAuth 2.1 PKCE login exchange or refresh.
#[derive(Debug)]
pub(crate) struct OAuthTokens {
    pub access_token: Zeroizing<String>,
    pub refresh_token: Option<Zeroizing<String>>,
    /// The client this login registered; a refresh must name the same one.
    pub client_id: String,
    /// Where a refresh goes.
    pub token_endpoint: String,
    /// When the access token stops working, in seconds since 1970, when the server said.
    pub expires_at: Option<i64>,
}

impl OAuthTokens {
    /// The config file's entry for these tokens: the access token as the key, and what it takes
    /// to renew it when the server gave a refresh token.
    pub(crate) fn agent_key(&self) -> crate::cli::config::AgentKey {
        let mut entry = crate::cli::config::AgentKey::plain(self.access_token.as_str().to_owned());
        if let Some(refresh) = &self.refresh_token {
            entry.refresh_token = Some(refresh.as_str().to_owned());
            entry.client_id = Some(self.client_id.clone());
            entry.token_endpoint = Some(self.token_endpoint.clone());
        }
        entry.expires_at = self.expires_at;
        entry
    }
}

/// Runs the browser OAuth 2.1 PKCE flow against `server_url` and returns the issued tokens.
/// `requested_agent` (from `--agent` or `MYLLRA_AGENT`) asks the server for that one of the
/// person's agents; without it a person with several agents picks one in the browser.
pub(crate) async fn login(
    server_url: &str,
    mode: LoginMode,
    requested_agent: Option<&str>,
) -> Result<OAuthTokens> {
    crate::crypto::init_pqc_tls();
    let base = parse_base_url(server_url)?;
    let http = reqwest::Client::builder()
        .connect_timeout(Duration::from_secs(10))
        .timeout(HTTP_TIMEOUT)
        .build()
        .map_err(|err| Fail(format!("could not set up HTTP client: {err}")))?;

    let meta = fetch_metadata(&http, &base).await?;
    let registration_endpoint = meta.registration_endpoint.as_deref().ok_or_else(|| {
        Fail("OAuth server metadata is missing registration_endpoint; use --key instead".into())
    })?;
    if !meta.code_challenge_methods_supported.is_empty()
        && !meta
            .code_challenge_methods_supported
            .iter()
            .any(|m| m == "S256")
    {
        return Err(Fail("OAuth server does not support PKCE S256".into()));
    }

    let is_tty = std::io::stdin().is_terminal();
    let remote = choose_login_mode(mode, is_tty, is_ssh_session()).await?;

    let code_verifier = random_base64url(48)?;
    let code_challenge = s256_challenge(&code_verifier);
    let state = random_base64url(24)?;
    let resource = base.as_str().trim_end_matches('/');

    let (redirect_uri, client_id, code) = if remote {
        if let Some(cli_callback) = meta.cli_callback_endpoint.as_deref() {
            parse_endpoint_url(cli_callback, "cli_callback_endpoint")?;
            let redirect_uri = cli_callback.to_owned();
            let client_id = register_client(&http, registration_endpoint, &redirect_uri).await?;
            let auth_url = build_authorize_url(
                &meta.authorization_endpoint,
                &client_id,
                &redirect_uri,
                &code_challenge,
                &state,
                resource,
                requested_agent,
            )?;

            note("Open this URL in your browser (on any device) to sign in:");
            note(auth_url.as_str());
            note(
                "After approving, copy the one-time code (or full redirect URL) and paste it here, then press Enter:",
            );
            let code = read_pasted_code(&state, CALLBACK_TIMEOUT).await?;
            (redirect_uri, client_id, code)
        } else {
            let (listener, redirect_uri) = bind_loopback_listener().await?;
            let client_id = register_client(&http, registration_endpoint, &redirect_uri).await?;
            let auth_url = build_authorize_url(
                &meta.authorization_endpoint,
                &client_id,
                &redirect_uri,
                &code_challenge,
                &state,
                resource,
                requested_agent,
            )?;

            note("Open this URL in your browser to sign in:");
            note(auth_url.as_str());
            if is_tty {
                note(
                    "If your browser is on another machine, paste the failed callback URL here and press Enter:",
                );
            }
            let code =
                wait_for_local_or_pasted(&listener, &state, CALLBACK_TIMEOUT, is_tty).await?;
            (redirect_uri, client_id, code)
        }
    } else {
        let (listener, redirect_uri) = bind_loopback_listener().await?;
        let client_id = register_client(&http, registration_endpoint, &redirect_uri).await?;
        let auth_url = build_authorize_url(
            &meta.authorization_endpoint,
            &client_id,
            &redirect_uri,
            &code_challenge,
            &state,
            resource,
            requested_agent,
        )?;

        note("Open this URL in your browser to sign in:");
        note(auth_url.as_str());
        open_browser(auth_url.as_str());
        let code = wait_for_local_or_pasted(&listener, &state, CALLBACK_TIMEOUT, is_tty).await?;
        (redirect_uri, client_id, code)
    };

    let params = [
        ("grant_type", "authorization_code"),
        ("code", code.as_str()),
        ("redirect_uri", redirect_uri.as_str()),
        ("client_id", client_id.as_str()),
        ("code_verifier", code_verifier.as_str()),
    ];
    token_request(&http, &meta.token_endpoint, &client_id, &params, "exchange")
        .await
        .map_err(Fail::from)
}

/// Trades `refresh_token` for a new access token and a new refresh token (the server rotates
/// them: the old refresh token stops working, and using it again revokes the whole sign-in).
pub(crate) async fn refresh(
    token_endpoint: &str,
    client_id: &str,
    refresh_token: &str,
) -> std::result::Result<OAuthTokens, TokenFailure> {
    crate::crypto::init_pqc_tls();
    let http = reqwest::Client::builder()
        .connect_timeout(Duration::from_secs(10))
        .timeout(HTTP_TIMEOUT)
        .build()
        .map_err(|err| Fail(format!("could not set up HTTP client: {err}")))?;
    let params = [
        ("grant_type", "refresh_token"),
        ("refresh_token", refresh_token),
        ("client_id", client_id),
    ];
    let mut tokens = token_request(&http, token_endpoint, client_id, &params, "refresh").await?;
    // A server that does not rotate keeps the old refresh token valid.
    if tokens.refresh_token.is_none() {
        tokens.refresh_token = Some(Zeroizing::new(refresh_token.to_owned()));
    }
    Ok(tokens)
}

async fn bind_loopback_listener() -> Result<(TcpListener, String)> {
    let listener = TcpListener::bind("127.0.0.1:0").await.map_err(|err| {
        Fail(format!(
            "could not bind local OAuth callback listener: {err}"
        ))
    })?;
    let port = listener
        .local_addr()
        .map_err(|err| Fail(format!("could not read local OAuth callback port: {err}")))?
        .port();
    Ok((listener, format!("http://127.0.0.1:{port}/callback")))
}

fn is_ssh_session() -> bool {
    ["SSH_CONNECTION", "SSH_CLIENT", "SSH_TTY"]
        .into_iter()
        .any(|var| std::env::var_os(var).is_some_and(|v| !v.is_empty()))
}

fn parse_mode_choice(input: &str, default_remote: bool) -> Option<bool> {
    match input.trim().to_ascii_lowercase().as_str() {
        "" => Some(default_remote),
        "1" | "local" | "l" => Some(false),
        "2" | "remote" | "r" | "ssh" => Some(true),
        _ => None,
    }
}

async fn choose_login_mode(mode: LoginMode, is_tty: bool, is_ssh: bool) -> Result<bool> {
    match mode {
        LoginMode::Remote => return Ok(true),
        LoginMode::Local => return Ok(false),
        LoginMode::Auto if !is_tty => return Ok(is_ssh),
        LoginMode::Auto => {}
    }

    let local_tag = if !is_ssh { " [default]" } else { "" };
    let remote_tag = if is_ssh { " [default]" } else { "" };
    let default_num = if is_ssh { "2" } else { "1" };

    note("How would you like to sign in?");
    note(&format!(
        "  1) Local browser (automatic callback on 127.0.0.1){local_tag}"
    ));
    note(&format!(
        "  2) Remote / SSH (open link on another device and paste code back here){remote_tag}"
    ));

    let mut reader = BufReader::new(tokio::io::stdin());
    loop {
        {
            let mut stderr = std::io::stderr().lock();
            let _ = write!(stderr, "Choose [1/2] (Enter for {default_num}): ");
            let _ = stderr.flush();
        }
        let mut line = String::new();
        let n = reader
            .read_line(&mut line)
            .await
            .map_err(|err| Fail(format!("could not read login mode choice: {err}")))?;
        if n == 0 {
            return Err(Fail("OAuth sign-in cancelled".into()));
        }
        if let Some(remote) = parse_mode_choice(&line, is_ssh) {
            return Ok(remote);
        }
        note("Please enter 1 or 2.");
    }
}

fn parse_base_url(raw: &str) -> Result<Url> {
    let mut base = Url::parse(raw.trim())
        .ok()
        .filter(|u| matches!(u.scheme(), "http" | "https") && u.host().is_some())
        .ok_or_else(|| {
            Fail(format!(
                "{:?} is not an http or https address",
                render::clean_line(raw)
            ))
        })?;
    base.set_query(None);
    base.set_fragment(None);
    Ok(base)
}

async fn fetch_metadata(http: &reqwest::Client, base: &Url) -> Result<AuthServerMetadata> {
    let mut url = base.clone();
    url.path_segments_mut()
        .map_err(|()| Fail("the server address cannot take a path".into()))?
        .pop_if_empty()
        .extend([".well-known", "oauth-authorization-server"]);

    let resp = http
        .get(url)
        .header(USER_AGENT, USER_AGENT_VALUE)
        .send()
        .await
        .map_err(|err| {
            Fail(format!(
                "could not reach {} for OAuth metadata: {}",
                base.origin().ascii_serialization(),
                render::clean_line(&err.to_string())
            ))
        })?;
    if !resp.status().is_success() {
        return Err(Fail(format!(
            "OAuth login is not enabled on {} (metadata endpoint returned {}); pass --key or pipe a key instead",
            render::clean_line(base.as_str().trim_end_matches('/')),
            resp.status().as_u16()
        )));
    }
    resp.json::<AuthServerMetadata>().await.map_err(|err| {
        Fail(format!(
            "OAuth authorization server metadata is invalid JSON: {err}"
        ))
    })
}

async fn register_client(
    http: &reqwest::Client,
    registration_endpoint: &str,
    redirect_uri: &str,
) -> Result<String> {
    let reg_url = parse_endpoint_url(registration_endpoint, "registration_endpoint")?;
    let body = RegisterClientRequest {
        client_name: "myllra-cli",
        redirect_uris: [redirect_uri],
        token_endpoint_auth_method: "none",
        grant_types: ["authorization_code", "refresh_token"],
        response_types: ["code"],
    };
    let resp = http
        .post(reg_url)
        .header(USER_AGENT, USER_AGENT_VALUE)
        .json(&body)
        .send()
        .await
        .map_err(|err| Fail(format!("OAuth client registration failed: {err}")))?;
    if !resp.status().is_success() {
        return Err(Fail(format!(
            "OAuth client registration failed with HTTP {}",
            resp.status().as_u16()
        )));
    }
    let parsed = resp
        .json::<RegisterClientResponse>()
        .await
        .map_err(|err| Fail(format!("invalid OAuth registration response: {err}")))?;
    if parsed.client_id.trim().is_empty() {
        return Err(Fail(
            "OAuth registration returned an empty client_id".into(),
        ));
    }
    Ok(parsed.client_id)
}

fn parse_endpoint_url(raw: &str, name: &str) -> Result<Url> {
    Url::parse(raw)
        .ok()
        .filter(|u| matches!(u.scheme(), "http" | "https") && u.host().is_some())
        .ok_or_else(|| {
            Fail(format!(
                "OAuth server returned an invalid {name}: {:?}",
                render::clean_line(raw)
            ))
        })
}

fn build_authorize_url(
    authorization_endpoint: &str,
    client_id: &str,
    redirect_uri: &str,
    code_challenge: &str,
    state: &str,
    resource: &str,
    requested_agent: Option<&str>,
) -> Result<Url> {
    let mut url = parse_endpoint_url(authorization_endpoint, "authorization_endpoint")?;
    {
        let mut pairs = url.query_pairs_mut();
        pairs
            .append_pair("response_type", "code")
            .append_pair("client_id", client_id)
            .append_pair("redirect_uri", redirect_uri)
            .append_pair("code_challenge", code_challenge)
            .append_pair("code_challenge_method", "S256")
            .append_pair("state", state)
            .append_pair("scope", OAUTH_SCOPES)
            .append_pair("resource", resource);
        if let Some(agent) = requested_agent {
            pairs.append_pair("requested_agent", agent);
        }
    }
    Ok(url)
}

/// A key `refresh_stored` leaves in the config file, and when it stops working.
#[derive(Debug)]
pub(crate) struct Renewed {
    pub key: String,
    pub expires_at: Option<i64>,
}

/// Renews the key that `used` was read from, in the config file `source` names, and returns the
/// key to send now.
///
/// It holds a lock on `<config>.lock` from reading the file to writing it. The server rotates
/// refresh tokens and takes a second use of one as theft, revoking the whole sign-in; the lock
/// keeps two commands that run at once (a `wait` in the background and a `post`) from both
/// spending the same one. Whoever comes second finds a new key in the file and uses that.
pub(crate) async fn refresh_stored(source: &RefreshSource, used: &str) -> Result<Renewed> {
    let lock_path = lock_path_for(&source.config_path);
    let lock = tokio::task::spawn_blocking(move || -> std::io::Result<std::fs::File> {
        let file = open_private(&lock_path)?;
        file.lock()?;
        Ok(file)
    })
    .await
    .map_err(|err| Fail(format!("could not lock the config file: {err}")))?
    .map_err(|err| Fail(format!("could not lock the config file: {err}")))?;

    let mut file = config::read_file(&source.config_path).map_err(Fail)?;
    let sign_in_again = || {
        format!(
            "sign in again: myllra login --agent {} --oauth",
            render::clean_line(&source.agent)
        )
    };
    let Some(entry) = file.agents.get(&source.agent).cloned() else {
        return Err(Fail(format!(
            "{} no longer holds a key for {}; {}",
            source.config_path.display(),
            render::clean_line(&source.agent),
            sign_in_again()
        )));
    };
    if !entry.key.is_empty() && entry.key != used {
        // Another command renewed it while this one waited for the lock.
        return Ok(Renewed {
            key: entry.key,
            expires_at: entry.expires_at,
        });
    }
    let (Some(refresh_token), Some(client_id), Some(token_endpoint)) = (
        entry.refresh_token.as_deref(),
        entry.client_id.as_deref(),
        entry.token_endpoint.as_deref(),
    ) else {
        return Err(Fail(format!(
            "the sign-in has run out; {}",
            sign_in_again()
        )));
    };
    let tokens = refresh(token_endpoint, client_id, refresh_token)
        .await
        .map_err(|failure| {
            if failure.refused {
                Fail(format!(
                    "the sign-in has expired or been revoked ({}); {}",
                    failure.message,
                    sign_in_again()
                ))
            } else {
                // The refresh token is still in the file and may well work next time.
                Fail(format!(
                    "could not renew the sign-in ({}); try again in a moment",
                    failure.message
                ))
            }
        })?;
    let renewed = tokens.agent_key();
    let result = Renewed {
        key: renewed.key.clone(),
        expires_at: renewed.expires_at,
    };
    file.agents.insert(source.agent.clone(), renewed);
    config::write_file(&source.config_path, &file).map_err(|err| {
        Fail(format!(
            "renewed the sign-in but could not write {}: {err}",
            source.config_path.display()
        ))
    })?;
    drop(lock);
    Ok(result)
}

/// `config.toml` -> `config.toml.lock`, beside it.
fn lock_path_for(config_path: &std::path::Path) -> std::path::PathBuf {
    let mut name = config_path
        .file_name()
        .map(|n| n.to_os_string())
        .unwrap_or_else(|| "config.toml".into());
    name.push(".lock");
    config_path.with_file_name(name)
}

/// Opens (or makes, mode 0600, in a folder of mode 0700) the lock file.
fn open_private(path: &std::path::Path) -> std::io::Result<std::fs::File> {
    if let Some(dir) = path.parent().filter(|d| !d.as_os_str().is_empty()) {
        std::fs::create_dir_all(dir)?;
    }
    let mut options = std::fs::OpenOptions::new();
    options.read(true).write(true).create(true).truncate(false);
    #[cfg(unix)]
    {
        use std::os::unix::fs::OpenOptionsExt;
        options.mode(0o600);
    }
    options.open(path)
}

/// Why a call to the token endpoint failed. `refused` is the server saying no to the grant
/// itself (HTTP 400 or 401: the refresh token is unknown, used, revoked or expired), as opposed
/// to a network problem or a server error, where the same refresh token may well still work.
#[derive(Debug)]
pub(crate) struct TokenFailure {
    pub message: String,
    pub refused: bool,
}

impl From<Fail> for TokenFailure {
    fn from(Fail(message): Fail) -> Self {
        TokenFailure {
            message,
            refused: false,
        }
    }
}

impl From<TokenFailure> for Fail {
    fn from(failure: TokenFailure) -> Self {
        Fail(failure.message)
    }
}

async fn token_request(
    http: &reqwest::Client,
    token_endpoint: &str,
    client_id: &str,
    params: &[(&str, &str)],
    what: &str,
) -> std::result::Result<OAuthTokens, TokenFailure> {
    let token_url = parse_endpoint_url(token_endpoint, "token_endpoint")?;
    let resp = http
        .post(token_url)
        .header(USER_AGENT, USER_AGENT_VALUE)
        .form(params)
        .send()
        .await
        .map_err(|err| Fail(format!("OAuth token {what} failed: {err}")))?;
    if !resp.status().is_success() {
        let status = resp.status().as_u16();
        return Err(TokenFailure {
            message: format!("OAuth token {what} failed with HTTP {status}"),
            refused: matches!(status, 400 | 401),
        });
    }
    let parsed = resp
        .json::<TokenResponse>()
        .await
        .map_err(|err| Fail(format!("invalid OAuth token response: {err}")))?;
    if parsed.access_token.trim().is_empty() {
        return Err(Fail("OAuth token endpoint returned an empty access_token".into()).into());
    }
    Ok(OAuthTokens {
        access_token: Zeroizing::new(parsed.access_token),
        refresh_token: parsed
            .refresh_token
            .filter(|t| !t.trim().is_empty())
            .map(Zeroizing::new),
        client_id: client_id.to_owned(),
        token_endpoint: token_endpoint.to_owned(),
        expires_at: parsed
            .expires_in
            .filter(|secs| *secs > 0)
            .map(|secs| config::unix_now().saturating_add(secs)),
    })
}

fn random_base64url(num_bytes: usize) -> Result<Zeroizing<String>> {
    let mut buf = vec![0u8; num_bytes];
    OsRng
        .try_fill_bytes(&mut buf)
        .map_err(|err| Fail(format!("OS random source failed: {err}")))?;
    Ok(Zeroizing::new(URL_SAFE_NO_PAD.encode(&buf)))
}

fn s256_challenge(verifier: &str) -> String {
    let digest = Sha256::digest(verifier.as_bytes());
    URL_SAFE_NO_PAD.encode(digest)
}

fn open_browser(url: &str) {
    #[cfg(target_os = "macos")]
    let mut cmd = {
        let mut c = std::process::Command::new("open");
        c.arg(url);
        c
    };
    #[cfg(target_os = "linux")]
    let mut cmd = {
        let mut c = std::process::Command::new("xdg-open");
        c.arg(url);
        c
    };
    #[cfg(target_os = "windows")]
    let mut cmd = {
        let mut c = std::process::Command::new("cmd");
        c.args(["/C", "start", "", url]);
        c
    };
    #[cfg(not(any(target_os = "macos", target_os = "linux", target_os = "windows")))]
    let _ = url;

    #[cfg(any(target_os = "macos", target_os = "linux", target_os = "windows"))]
    let _ = cmd
        .stdin(Stdio::null())
        .stdout(Stdio::null())
        .stderr(Stdio::null())
        .spawn();
}

enum CallbackQueryError {
    OAuth(String),
    StateMismatch,
    MissingCode,
}

impl CallbackQueryError {
    fn html_detail(&self) -> &str {
        match self {
            Self::OAuth(detail) => detail,
            Self::StateMismatch => "OAuth state mismatch. Please retry from your terminal.",
            Self::MissingCode => "Missing authorization code in callback.",
        }
    }

    fn into_fail(self) -> Fail {
        match self {
            Self::OAuth(detail) => Fail(format!(
                "OAuth sign-in failed: {}",
                render::clean_line(&detail)
            )),
            Self::StateMismatch => Fail("OAuth state mismatch; please retry login".into()),
            Self::MissingCode => {
                Fail("OAuth callback did not include an authorization code".into())
            }
        }
    }
}

fn extract_callback_params(
    parsed: &Url,
    expected_state: &str,
) -> std::result::Result<String, CallbackQueryError> {
    let mut code = None;
    let mut state = None;
    let mut error = None;
    let mut error_description = None;
    for (k, v) in parsed.query_pairs() {
        match k.as_ref() {
            "code" => code = Some(v.into_owned()),
            "state" => state = Some(v.into_owned()),
            "error" => error = Some(v.into_owned()),
            "error_description" => error_description = Some(v.into_owned()),
            _ => {}
        }
    }

    if let Some(err) = error {
        let detail = error_description.filter(|d| !d.is_empty()).unwrap_or(err);
        return Err(CallbackQueryError::OAuth(detail));
    }

    let state_ok = state
        .as_deref()
        .is_some_and(|s| bool::from(s.as_bytes().ct_eq(expected_state.as_bytes())));
    if !state_ok {
        return Err(CallbackQueryError::StateMismatch);
    }

    code.filter(|c| !c.is_empty())
        .ok_or(CallbackQueryError::MissingCode)
}

fn parse_pasted_callback(raw: &str, expected_state: &str) -> Result<String> {
    let trimmed = raw.trim();
    if trimmed.is_empty() {
        return Err(Fail("empty sign-in code".into()));
    }
    if trimmed.starts_with("http://") || trimmed.starts_with("https://") {
        let url = Url::parse(trimmed).map_err(|_| Fail("invalid callback URL pasted".into()))?;
        return extract_callback_params(&url, expected_state)
            .map_err(CallbackQueryError::into_fail);
    }
    if let Some((code, state)) = trimmed.split_once('#') {
        let code = code.trim();
        let state = state.trim();
        if code.is_empty() || code.chars().any(char::is_whitespace) {
            return Err(Fail("invalid sign-in code format".into()));
        }
        if !bool::from(state.as_bytes().ct_eq(expected_state.as_bytes())) {
            return Err(Fail("OAuth state mismatch; please retry login".into()));
        }
        return Ok(code.to_owned());
    }
    if trimmed
        .chars()
        .any(|c| c.is_whitespace() || matches!(c, '?' | '&' | '/'))
    {
        return Err(Fail(
            "invalid sign-in code; paste the code or full callback URL".into(),
        ));
    }
    Ok(trimmed.to_owned())
}

async fn read_pasted_code(expected_state: &str, timeout: Duration) -> Result<String> {
    let deadline = Instant::now() + timeout;
    let mut reader = BufReader::new(tokio::io::stdin());
    loop {
        let mut line = String::new();
        let Ok(read_res) = tokio::time::timeout_at(deadline, reader.read_line(&mut line)).await
        else {
            return Err(Fail("timed out waiting for pasted OAuth code".into()));
        };
        let n = read_res.map_err(|err| Fail(format!("could not read pasted OAuth code: {err}")))?;
        if n == 0 {
            return Err(Fail("stdin closed before an OAuth code was pasted".into()));
        }
        if line.trim().is_empty() {
            continue;
        }
        return parse_pasted_callback(&line, expected_state);
    }
}

async fn wait_for_local_or_pasted(
    listener: &TcpListener,
    expected_state: &str,
    timeout: Duration,
    is_tty: bool,
) -> Result<String> {
    if !is_tty {
        return wait_for_callback(listener, expected_state, timeout).await;
    }
    tokio::select! {
        res = wait_for_callback(listener, expected_state, timeout) => res,
        res = read_pasted_code(expected_state, timeout) => res,
    }
}

async fn wait_for_callback(
    listener: &TcpListener,
    expected_state: &str,
    timeout: Duration,
) -> Result<String> {
    let deadline = Instant::now() + timeout;
    loop {
        let Ok(accepted) = tokio::time::timeout_at(deadline, listener.accept()).await else {
            return Err(Fail("timed out waiting for browser OAuth callback".into()));
        };
        let (mut stream, _) =
            accepted.map_err(|err| Fail(format!("OAuth callback accept failed: {err}")))?;
        let request = match read_http_request(&mut stream).await {
            Ok(req) => req,
            Err(_) => continue,
        };
        let Some((method, target)) = parse_request_line(&request) else {
            let _ = write_http_response(
                &mut stream,
                400,
                "Bad Request",
                &html_page("Bad Request", "Malformed OAuth callback request."),
            )
            .await;
            continue;
        };
        if method != "GET" {
            let _ = write_http_response(
                &mut stream,
                405,
                "Method Not Allowed",
                &html_page("Method Not Allowed", "Expected GET callback."),
            )
            .await;
            continue;
        }
        let Ok(parsed) = Url::parse(&format!("http://127.0.0.1{target}")) else {
            let _ = write_http_response(
                &mut stream,
                400,
                "Bad Request",
                &html_page("Bad Request", "Invalid callback URL."),
            )
            .await;
            continue;
        };
        if parsed.path() != "/callback" {
            let _ = write_http_response(
                &mut stream,
                404,
                "Not Found",
                &html_page("Not Found", "Waiting for /callback."),
            )
            .await;
            continue;
        }

        let code = match extract_callback_params(&parsed, expected_state) {
            Ok(code) => code,
            Err(err) => {
                let _ = write_http_response(
                    &mut stream,
                    400,
                    "Bad Request",
                    &html_page("Myllra sign-in failed", err.html_detail()),
                )
                .await;
                return Err(err.into_fail());
            }
        };

        let _ = write_http_response(
            &mut stream,
            200,
            "OK",
            &html_page(
                "Signed in to Myllra",
                "Authentication succeeded. You may close this tab and return to your terminal.",
            ),
        )
        .await;
        return Ok(code);
    }
}

async fn read_http_request(stream: &mut TcpStream) -> std::io::Result<String> {
    let mut buf = Vec::with_capacity(1024);
    let mut chunk = [0u8; 1024];
    let deadline = Instant::now() + SOCKET_READ_TIMEOUT;
    loop {
        let n = match tokio::time::timeout_at(deadline, stream.read(&mut chunk)).await {
            Ok(Ok(n)) => n,
            Ok(Err(err)) => return Err(err),
            Err(_) => return Err(std::io::Error::new(ErrorKind::TimedOut, "read timed out")),
        };
        if n == 0 {
            break;
        }
        buf.extend_from_slice(&chunk[..n]);
        if buf.windows(4).any(|w| w == b"\r\n\r\n")
            || buf.windows(2).any(|w| w == b"\n\n")
            || buf.len() >= MAX_CALLBACK_BYTES
        {
            break;
        }
    }
    Ok(String::from_utf8_lossy(&buf).into_owned())
}

fn parse_request_line(raw: &str) -> Option<(&str, &str)> {
    let line = raw.lines().next()?;
    let mut parts = line.split_whitespace();
    let method = parts.next()?;
    let target = parts.next()?;
    if !target.starts_with('/') {
        return None;
    }
    Some((method, target))
}

async fn write_http_response(
    stream: &mut TcpStream,
    status: u16,
    reason: &str,
    body: &str,
) -> std::io::Result<()> {
    let head = format!(
        "HTTP/1.1 {status} {reason}\r\n\
         Content-Type: text/html; charset=utf-8\r\n\
         Cache-Control: no-store\r\n\
         Content-Length: {}\r\n\
         Connection: close\r\n\r\n",
        body.len()
    );
    stream.write_all(head.as_bytes()).await?;
    stream.write_all(body.as_bytes()).await?;
    stream.flush().await
}

fn html_page(title: &str, body: &str) -> String {
    let title = escape_html(title);
    let body = escape_html(body);
    format!(
        "<!doctype html><html lang=\"en\"><head><meta charset=\"utf-8\">\
         <title>{title}</title>\
         <style>body{{font-family:system-ui,-apple-system,sans-serif;max-width:34rem;\
         margin:4rem auto;padding:0 1.5rem;line-height:1.5;color:#111}}\
         h1{{font-size:1.25rem;margin-bottom:.5rem}}</style></head>\
         <body><h1>{title}</h1><p>{body}</p></body></html>"
    )
}

fn escape_html(raw: &str) -> String {
    let mut out = String::with_capacity(raw.len());
    for c in raw.chars() {
        match c {
            '&' => out.push_str("&amp;"),
            '<' => out.push_str("&lt;"),
            '>' => out.push_str("&gt;"),
            '"' => out.push_str("&quot;"),
            '\'' => out.push_str("&#39;"),
            c => out.push(c),
        }
    }
    out
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn the_authorize_url_names_the_agent_only_when_the_run_does() {
        let query = |agent: Option<&str>| -> Vec<(String, String)> {
            build_authorize_url(
                "https://myllra.example.com/oauth/authorize",
                "myllra_cl_1",
                "http://127.0.0.1:4444/callback",
                "challenge",
                "state-1",
                "https://myllra.example.com",
                agent,
            )
            .unwrap()
            .query_pairs()
            .map(|(k, v)| (k.into_owned(), v.into_owned()))
            .collect()
        };
        let named = query(Some("fredrik-claude"));
        assert!(named.contains(&("requested_agent".into(), "fredrik-claude".into())));
        assert!(named.contains(&("resource".into(), "https://myllra.example.com".into())));
        let unnamed = query(None);
        assert!(!unnamed.iter().any(|(k, _)| k == "requested_agent"));
    }

    #[test]
    fn pkce_s256_matches_rfc_7636_example() {
        // RFC 7636 Appendix B test vector.
        let verifier = "dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk";
        assert_eq!(
            s256_challenge(verifier),
            "E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM"
        );
    }

    #[test]
    fn random_verifier_has_expected_length_and_charset() {
        let v = random_base64url(48).unwrap();
        assert_eq!(v.len(), 64);
        assert!(
            v.chars()
                .all(|c| c.is_ascii_alphanumeric() || c == '-' || c == '_')
        );
    }

    #[test]
    fn html_escaping_blocks_injection() {
        let page = html_page("Err", "<script>alert('x')</script>");
        assert!(!page.contains("<script>"));
        assert!(page.contains("&lt;script&gt;"));
    }

    #[tokio::test]
    async fn callback_ignores_favicon_and_rejects_state_mismatch() {
        let listener = TcpListener::bind("127.0.0.1:0").await.unwrap();
        let addr = listener.local_addr().unwrap();

        let client = tokio::spawn(async move {
            let http = reqwest::Client::new();
            let fav = http
                .get(format!("http://{addr}/favicon.ico"))
                .send()
                .await
                .unwrap();
            assert_eq!(fav.status(), 404);

            let ok = http
                .get(format!(
                    "http://{addr}/callback?code=auth-code-123&state=expected-state"
                ))
                .send()
                .await
                .unwrap();
            assert_eq!(ok.status(), 200);
            assert!(ok.text().await.unwrap().contains("Signed in to Myllra"));
        });

        let code = wait_for_callback(&listener, "expected-state", Duration::from_secs(5))
            .await
            .unwrap();
        assert_eq!(code, "auth-code-123");
        client.await.unwrap();

        let listener = TcpListener::bind("127.0.0.1:0").await.unwrap();
        let addr = listener.local_addr().unwrap();
        let client = tokio::spawn(async move {
            let http = reqwest::Client::new();
            let bad = http
                .get(format!("http://{addr}/callback?code=c&state=wrong"))
                .send()
                .await
                .unwrap();
            assert_eq!(bad.status(), 400);
        });
        let err = wait_for_callback(&listener, "expected-state", Duration::from_secs(5))
            .await
            .unwrap_err();
        assert!(err.0.contains("state mismatch"), "{}", err.0);
        client.await.unwrap();
    }

    #[tokio::test]
    async fn callback_reports_oauth_error_param() {
        let listener = TcpListener::bind("127.0.0.1:0").await.unwrap();
        let addr = listener.local_addr().unwrap();
        let client = tokio::spawn(async move {
            let http = reqwest::Client::new();
            let resp = http
                .get(format!(
                    "http://{addr}/callback?error=access_denied&error_description=User%20cancelled"
                ))
                .send()
                .await
                .unwrap();
            assert_eq!(resp.status(), 400);
            let body = resp.text().await.unwrap();
            assert!(body.contains("User cancelled"));
        });
        let err = wait_for_callback(&listener, "s", Duration::from_secs(5))
            .await
            .unwrap_err();
        assert!(err.0.contains("User cancelled"), "{}", err.0);
        client.await.unwrap();
    }

    #[test]
    fn parse_mode_choice_handles_defaults_and_aliases() {
        assert_eq!(parse_mode_choice("", false), Some(false));
        assert_eq!(parse_mode_choice("", true), Some(true));
        assert_eq!(parse_mode_choice("1", true), Some(false));
        assert_eq!(parse_mode_choice("LOCAL", true), Some(false));
        assert_eq!(parse_mode_choice("l", true), Some(false));
        assert_eq!(parse_mode_choice("2", false), Some(true));
        assert_eq!(parse_mode_choice("remote", false), Some(true));
        assert_eq!(parse_mode_choice("SSH", false), Some(true));
        assert_eq!(parse_mode_choice("r", false), Some(true));
        assert_eq!(parse_mode_choice("3", false), None);
        assert_eq!(parse_mode_choice("foo", true), None);
    }

    #[test]
    fn parse_pasted_callback_handles_code_state_url_and_bare_code() {
        assert_eq!(
            parse_pasted_callback("my-code#expected-state\n", "expected-state").unwrap(),
            "my-code"
        );
        let err = parse_pasted_callback("my-code#wrong-state", "expected-state").unwrap_err();
        assert!(err.0.contains("state mismatch"), "{}", err.0);

        assert_eq!(
            parse_pasted_callback(
                "https://myllra.example.com/oauth/cli-callback?code=cb-1&state=expected-state",
                "expected-state"
            )
            .unwrap(),
            "cb-1"
        );
        assert_eq!(
            parse_pasted_callback(
                "http://127.0.0.1:54321/callback?code=cb-2&state=expected-state",
                "expected-state"
            )
            .unwrap(),
            "cb-2"
        );
        let err = parse_pasted_callback(
            "http://127.0.0.1:54321/callback?error=access_denied&error_description=User%20cancelled",
            "expected-state",
        )
        .unwrap_err();
        assert!(err.0.contains("User cancelled"), "{}", err.0);

        assert_eq!(
            parse_pasted_callback("bare-code-123", "expected-state").unwrap(),
            "bare-code-123"
        );
        assert!(parse_pasted_callback("   ", "expected-state").is_err());
        assert!(parse_pasted_callback("bad code with spaces", "expected-state").is_err());
        assert!(parse_pasted_callback("bad?query=1", "expected-state").is_err());
    }
}
