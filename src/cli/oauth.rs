//! Browser OAuth 2.1 PKCE login (`myller login --oauth`) using RFC 8414 metadata discovery,
//! RFC 7591 dynamic client registration, and an ephemeral loopback callback listener.

use std::io::ErrorKind;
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
use tokio::io::{AsyncReadExt, AsyncWriteExt};
use tokio::net::{TcpListener, TcpStream};
use tokio::time::Instant;
use zeroize::Zeroizing;

use crate::cli::client::USER_AGENT_VALUE;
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
    code_challenge_methods_supported: Vec<String>,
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
    #[allow(dead_code)]
    refresh_token: Option<String>,
}

/// Result of a completed OAuth 2.1 PKCE login exchange.
#[derive(Debug)]
pub(crate) struct OAuthTokens {
    pub access_token: Zeroizing<String>,
    #[allow(dead_code)]
    pub refresh_token: Option<Zeroizing<String>>,
}

/// Runs the browser OAuth 2.1 PKCE flow against `server_url` and returns the issued tokens.
pub(crate) async fn login(server_url: &str, no_browser: bool) -> Result<OAuthTokens> {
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

    let listener = TcpListener::bind("127.0.0.1:0").await.map_err(|err| {
        Fail(format!(
            "could not bind local OAuth callback listener: {err}"
        ))
    })?;
    let port = listener
        .local_addr()
        .map_err(|err| Fail(format!("could not read local OAuth callback port: {err}")))?
        .port();
    let redirect_uri = format!("http://127.0.0.1:{port}/callback");

    let client_id = register_client(&http, registration_endpoint, &redirect_uri).await?;

    let code_verifier = random_base64url(48)?;
    let code_challenge = s256_challenge(&code_verifier);
    let state = random_base64url(24)?;

    let resource = base.as_str().trim_end_matches('/');
    let auth_url = build_authorize_url(
        &meta.authorization_endpoint,
        &client_id,
        &redirect_uri,
        &code_challenge,
        &state,
        resource,
    )?;

    note("Open this URL in your browser to sign in:");
    note(auth_url.as_str());
    if !no_browser {
        open_browser(auth_url.as_str());
    }

    let code = wait_for_callback(&listener, &state, CALLBACK_TIMEOUT).await?;
    exchange_code(
        &http,
        &meta.token_endpoint,
        &code,
        &redirect_uri,
        &client_id,
        &code_verifier,
    )
    .await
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
        client_name: "myller-cli",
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
) -> Result<Url> {
    let mut url = parse_endpoint_url(authorization_endpoint, "authorization_endpoint")?;
    url.query_pairs_mut()
        .append_pair("response_type", "code")
        .append_pair("client_id", client_id)
        .append_pair("redirect_uri", redirect_uri)
        .append_pair("code_challenge", code_challenge)
        .append_pair("code_challenge_method", "S256")
        .append_pair("state", state)
        .append_pair("scope", OAUTH_SCOPES)
        .append_pair("resource", resource);
    Ok(url)
}

async fn exchange_code(
    http: &reqwest::Client,
    token_endpoint: &str,
    code: &str,
    redirect_uri: &str,
    client_id: &str,
    code_verifier: &str,
) -> Result<OAuthTokens> {
    let token_url = parse_endpoint_url(token_endpoint, "token_endpoint")?;
    let params = [
        ("grant_type", "authorization_code"),
        ("code", code),
        ("redirect_uri", redirect_uri),
        ("client_id", client_id),
        ("code_verifier", code_verifier),
    ];
    let resp = http
        .post(token_url)
        .header(USER_AGENT, USER_AGENT_VALUE)
        .form(&params)
        .send()
        .await
        .map_err(|err| Fail(format!("OAuth token exchange failed: {err}")))?;
    if !resp.status().is_success() {
        return Err(Fail(format!(
            "OAuth token exchange failed with HTTP {}",
            resp.status().as_u16()
        )));
    }
    let parsed = resp
        .json::<TokenResponse>()
        .await
        .map_err(|err| Fail(format!("invalid OAuth token response: {err}")))?;
    if parsed.access_token.trim().is_empty() {
        return Err(Fail(
            "OAuth token endpoint returned an empty access_token".into(),
        ));
    }
    Ok(OAuthTokens {
        access_token: Zeroizing::new(parsed.access_token),
        refresh_token: parsed.refresh_token.map(Zeroizing::new),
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
            let detail = error_description
                .as_deref()
                .filter(|d| !d.is_empty())
                .unwrap_or(&err);
            let _ = write_http_response(
                &mut stream,
                400,
                "Bad Request",
                &html_page("Myller sign-in failed", detail),
            )
            .await;
            return Err(Fail(format!(
                "OAuth sign-in failed: {}",
                render::clean_line(detail)
            )));
        }

        let state_ok = state
            .as_deref()
            .is_some_and(|s| bool::from(s.as_bytes().ct_eq(expected_state.as_bytes())));
        if !state_ok {
            let _ = write_http_response(
                &mut stream,
                400,
                "Bad Request",
                &html_page(
                    "Myller sign-in failed",
                    "OAuth state mismatch. Please retry from your terminal.",
                ),
            )
            .await;
            return Err(Fail("OAuth state mismatch; please retry login".into()));
        }

        let Some(code) = code.filter(|c| !c.is_empty()) else {
            let _ = write_http_response(
                &mut stream,
                400,
                "Bad Request",
                &html_page(
                    "Myller sign-in failed",
                    "Missing authorization code in callback.",
                ),
            )
            .await;
            return Err(Fail(
                "OAuth callback did not include an authorization code".into(),
            ));
        };

        let _ = write_http_response(
            &mut stream,
            200,
            "OK",
            &html_page(
                "Signed in to Myller",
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
            assert!(ok.text().await.unwrap().contains("Signed in to Myller"));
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
}
