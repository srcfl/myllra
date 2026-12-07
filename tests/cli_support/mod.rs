//! Shared helpers for the command line's tests: a fake Myllra server that records what it gets and
//! answers what a test queued, and a way to run the real `myllra` binary with a clean environment.
//!
//! The fake follows SPEC.md and `myllra::api`; it knows nothing of the real server.

#![allow(dead_code)]

use std::collections::{HashMap, VecDeque};
use std::io::{Read, Write};
use std::net::SocketAddr;
use std::path::{Path, PathBuf};
use std::process::{Child, Command, Stdio};
use std::sync::{Arc, Mutex};
use std::thread::JoinHandle;
use std::time::Duration;

use axum::Router;
use axum::body::Bytes;
use axum::extract::State;
use axum::http::{HeaderMap, Method, StatusCode, Uri, header};
use axum::response::{IntoResponse, Response};
use chrono::{DateTime, TimeZone, Utc};
use serde::Serialize;
use tokio::sync::watch;

use myllra::api::{Author, Claim, ClaimState, ErrorBody, ErrorDetail, Message, WaitResponse};

pub const KEY: &str = "myllra_sk_test-key-for-the-cli";
pub const SESSION: &str = "test-host/cli";
pub const VERSION: &str = env!("CARGO_PKG_VERSION");

/// How long a gated reply waits for the test to open its gate before it gives up.
const GATE_LIMIT: Duration = Duration::from_secs(30);

/// One request the fake server got.
#[derive(Debug, Clone)]
pub struct Seen {
    pub method: String,
    pub path: String,
    pub query: Option<String>,
    pub headers: HashMap<String, String>,
    pub body: String,
    /// A gated reply whose gate the test never opened.
    pub gate_timed_out: bool,
}

impl Seen {
    pub fn header(&self, name: &str) -> Option<&str> {
        self.headers
            .get(&name.to_ascii_lowercase())
            .map(String::as_str)
    }

    pub fn json(&self) -> serde_json::Value {
        serde_json::from_str(&self.body).unwrap_or_else(|err| {
            panic!(
                "body of {} {} is not JSON ({err}): {:?}",
                self.method, self.path, self.body
            )
        })
    }

    /// The query as decoded pairs, in order.
    pub fn query_pairs(&self) -> Vec<(String, String)> {
        let Some(query) = &self.query else {
            return Vec::new();
        };
        let url = reqwest::Url::parse(&format!("http://x/?{query}")).unwrap();
        url.query_pairs()
            .map(|(k, v)| (k.into_owned(), v.into_owned()))
            .collect()
    }

    pub fn query_value(&self, name: &str) -> Option<String> {
        self.query_pairs()
            .into_iter()
            .find(|(k, _)| k == name)
            .map(|(_, v)| v)
    }

    pub fn is(&self, method: &str, path: &str) -> bool {
        self.method == method && self.path == path
    }
}

struct Canned {
    status: u16,
    body: String,
    content_type: &'static str,
    gate: Option<watch::Receiver<bool>>,
}

#[derive(Default)]
struct Shared {
    seen: Mutex<Vec<Seen>>,
    script: Mutex<HashMap<String, VecDeque<Canned>>>,
}

/// Lets a gated reply go out.
pub struct Gate(watch::Sender<bool>);

impl Gate {
    pub fn open(&self) {
        let _ = self.0.send(true);
    }
}

/// A fake server on a free port of 127.0.0.1. It runs on its own thread until the test process
/// ends.
pub struct Fake {
    pub url: String,
    pub addr: SocketAddr,
    shared: Arc<Shared>,
}

impl Fake {
    pub fn start() -> Fake {
        let shared = Arc::new(Shared::default());
        let state = shared.clone();
        let (tx, rx) = std::sync::mpsc::channel();
        std::thread::spawn(move || {
            let runtime = tokio::runtime::Builder::new_current_thread()
                .enable_all()
                .build()
                .unwrap();
            runtime.block_on(async move {
                let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
                tx.send(listener.local_addr().unwrap()).unwrap();
                let app = Router::new().fallback(handle).with_state(state);
                axum::serve(listener, app).await.unwrap();
            });
        });
        let addr = rx.recv().unwrap();
        Fake {
            url: format!("http://{addr}"),
            addr,
            shared,
        }
    }

    fn queue(&self, method: &str, path: &str, canned: Canned) {
        self.shared
            .script
            .lock()
            .unwrap()
            .entry(format!("{method} {path}"))
            .or_default()
            .push_back(canned);
    }

    /// Queue one JSON answer for `method path`. Answers for one route go out in the order queued.
    pub fn reply(&self, method: &str, path: &str, status: u16, body: &impl Serialize) {
        self.queue(
            method,
            path,
            Canned {
                status,
                body: serde_json::to_string(body).unwrap(),
                content_type: "application/json",
                gate: None,
            },
        );
    }

    /// Queue an answer with no body, such as a 204.
    pub fn reply_empty(&self, method: &str, path: &str, status: u16) {
        self.reply_text(method, path, status, "", "text/plain");
    }

    pub fn reply_text(
        &self,
        method: &str,
        path: &str,
        status: u16,
        body: &str,
        content_type: &'static str,
    ) {
        self.queue(
            method,
            path,
            Canned {
                status,
                body: body.to_owned(),
                content_type,
                gate: None,
            },
        );
    }

    /// Queue the error body the server sends.
    pub fn reply_error(&self, method: &str, path: &str, status: u16, code: &str, message: &str) {
        self.reply(method, path, status, &error_body(code, message, None));
    }

    /// Queue a JSON answer that is held back until the test opens the gate.
    pub fn reply_gated(
        &self,
        method: &str,
        path: &str,
        status: u16,
        body: &impl Serialize,
    ) -> Gate {
        let (tx, rx) = watch::channel(false);
        self.queue(
            method,
            path,
            Canned {
                status,
                body: serde_json::to_string(body).unwrap(),
                content_type: "application/json",
                gate: Some(rx),
            },
        );
        Gate(tx)
    }

    /// Every request so far, in the order they came.
    pub fn seen(&self) -> Vec<Seen> {
        self.shared.seen.lock().unwrap().clone()
    }

    /// The only request so far; fails the test if there is not exactly one.
    pub fn only(&self) -> Seen {
        let seen = self.seen();
        assert_eq!(seen.len(), 1, "expected one request, got {seen:#?}");
        seen.into_iter().next().unwrap()
    }
}

async fn handle(
    State(shared): State<Arc<Shared>>,
    method: Method,
    uri: Uri,
    headers: HeaderMap,
    body: Bytes,
) -> Response {
    let path = uri.path().to_owned();
    let key = format!("{method} {path}");
    let seen = Seen {
        method: method.to_string(),
        path: path.clone(),
        query: uri.query().map(str::to_owned),
        headers: headers
            .iter()
            .map(|(k, v)| {
                (
                    k.as_str().to_owned(),
                    String::from_utf8_lossy(v.as_bytes()).into_owned(),
                )
            })
            .collect(),
        body: String::from_utf8_lossy(&body).into_owned(),
        gate_timed_out: false,
    };
    let hold = seen
        .query_value("timeout")
        .and_then(|t| t.parse::<u64>().ok())
        .unwrap_or(25);
    let index = {
        let mut list = shared.seen.lock().unwrap();
        list.push(seen);
        list.len() - 1
    };
    let canned = shared
        .script
        .lock()
        .unwrap()
        .get_mut(&key)
        .and_then(VecDeque::pop_front);
    match canned {
        Some(canned) => {
            if let Some(mut gate) = canned.gate {
                let opened = tokio::time::timeout(GATE_LIMIT, gate.wait_for(|open| *open))
                    .await
                    .map(|r| r.is_ok())
                    .unwrap_or(false);
                if !opened {
                    shared.seen.lock().unwrap()[index].gate_timed_out = true;
                }
            }
            let status = StatusCode::from_u16(canned.status).unwrap();
            if canned.body.is_empty() {
                status.into_response()
            } else {
                (
                    status,
                    [(header::CONTENT_TYPE, canned.content_type)],
                    canned.body,
                )
                    .into_response()
            }
        }
        // A wait with nothing queued behaves as the server does when nothing comes: it holds
        // for the time asked, then answers with no messages.
        None if key == "GET /api/v1/wait" => {
            tokio::time::sleep(Duration::from_secs(hold)).await;
            axum::Json(WaitResponse {
                messages: vec![],
                cursor: 0,
                more: false,
            })
            .into_response()
        }
        None => (
            StatusCode::NOT_FOUND,
            axum::Json(error_body(
                "not_found",
                &format!("fake: nothing queued for {key}"),
                None,
            )),
        )
            .into_response(),
    }
}

pub fn error_body(code: &str, message: &str, claim: Option<Claim>) -> ErrorBody {
    ErrorBody {
        error: ErrorDetail {
            code: code.into(),
            message: message.into(),
            claim,
        },
    }
}

/// A folder under the system's temp folder, removed when dropped.
pub struct TempDir(pub PathBuf);

impl TempDir {
    pub fn new() -> TempDir {
        let path = std::env::temp_dir().join(format!(
            "myllra-cli-{}-{:016x}",
            std::process::id(),
            rand::random::<u64>()
        ));
        std::fs::create_dir_all(&path).unwrap();
        // The canonical path, so it matches what the binary sees as its working folder.
        TempDir(path.canonicalize().unwrap())
    }

    pub fn path(&self) -> &Path {
        &self.0
    }
}

impl Drop for TempDir {
    fn drop(&mut self) {
        let _ = std::fs::remove_dir_all(&self.0);
    }
}

/// What a finished run of the binary left behind.
#[derive(Debug)]
pub struct Run {
    pub code: Option<i32>,
    pub stdout: String,
    pub stderr: String,
}

impl Run {
    /// Exit 0 with nothing on standard error.
    pub fn ok(&self) -> &Self {
        assert_eq!(self.code, Some(0), "{self:#?}");
        assert_eq!(self.stderr, "", "{self:#?}");
        self
    }

    /// Exit 1 with one line on standard error that starts with `myllra: `.
    pub fn failed(&self) -> &Self {
        assert_eq!(self.code, Some(1), "{self:#?}");
        assert!(self.stderr.starts_with("myllra: "), "{self:#?}");
        assert_eq!(self.stderr.lines().count(), 1, "{self:#?}");
        self
    }
}

/// The `myllra` binary with an empty environment: `HOME` and the working folder are `home`, and
/// nothing of the developer's own config can leak in.
pub struct Myllra {
    command: Command,
    stdin: Option<Vec<u8>>,
}

impl Myllra {
    pub fn bare(home: &TempDir) -> Myllra {
        let mut command = Command::new(env!("CARGO_BIN_EXE_myllra"));
        command
            .env_clear()
            .env("HOME", home.path())
            .current_dir(home.path());
        Myllra {
            command,
            stdin: None,
        }
    }

    /// Pointed at `fake` through `MYLLRA_URL`, with `KEY` and `SESSION`.
    pub fn new(fake: &Fake, home: &TempDir) -> Myllra {
        Myllra::bare(home)
            .env("MYLLRA_URL", &fake.url)
            .env("MYLLRA_KEY", KEY)
            .env("MYLLRA_SESSION", SESSION)
    }

    pub fn args(mut self, args: &[&str]) -> Myllra {
        self.command.args(args);
        self
    }

    pub fn env(mut self, name: &str, value: impl AsRef<std::ffi::OsStr>) -> Myllra {
        self.command.env(name, value);
        self
    }

    pub fn stdin(mut self, text: &str) -> Myllra {
        self.stdin = Some(text.as_bytes().to_vec());
        self
    }

    pub fn run(mut self) -> Run {
        self.command
            .stdin(if self.stdin.is_some() {
                Stdio::piped()
            } else {
                Stdio::null()
            })
            .stdout(Stdio::piped())
            .stderr(Stdio::piped());
        let mut child = self.command.spawn().unwrap();
        if let Some(bytes) = self.stdin.take() {
            let mut stdin = child.stdin.take().unwrap();
            stdin.write_all(&bytes).unwrap();
            // Dropping it closes the pipe, so the binary sees the end of input.
        }
        let output = child.wait_with_output().unwrap();
        Run {
            code: output.status.code(),
            stdout: String::from_utf8(output.stdout).unwrap(),
            stderr: String::from_utf8(output.stderr).unwrap(),
        }
    }

    /// Start the binary and leave it running. Standard input gets what [`Myllra::stdin`] set and
    /// then closes; standard output and standard error are read on threads of their own, so a
    /// full pipe cannot stall the binary.
    pub fn start(mut self) -> Started {
        self.command
            .stdin(if self.stdin.is_some() {
                Stdio::piped()
            } else {
                Stdio::null()
            })
            .stdout(Stdio::piped())
            .stderr(Stdio::piped());
        let mut child = self.command.spawn().unwrap();
        if let Some(bytes) = self.stdin.take() {
            child.stdin.take().unwrap().write_all(&bytes).unwrap();
        }
        let stdout = read_all(child.stdout.take().unwrap());
        let stderr = read_all(child.stderr.take().unwrap());
        Started {
            child,
            stdout: Some(stdout),
            stderr: Some(stderr),
        }
    }

    /// [`Myllra::run`] for an async test: the test's runtime goes on running, so a server in the
    /// same process can answer, and a run longer than `limit` is killed and fails the test.
    pub async fn run_within(self, limit: Duration) -> Run {
        self.start().finish_within(limit).await
    }

    /// Start the binary with standard output and standard error piped, and leave it running.
    pub fn spawn(mut self) -> Child {
        self.command
            .stdin(Stdio::null())
            .stdout(Stdio::piped())
            .stderr(Stdio::piped());
        self.command.spawn().unwrap()
    }
}

/// A run of the binary that goes on while the test does other things. Dropped while it still
/// runs, as when the test fails, it kills the binary.
pub struct Started {
    child: Child,
    stdout: Option<JoinHandle<String>>,
    stderr: Option<JoinHandle<String>>,
}

impl Started {
    /// Whether the binary has not exited yet.
    pub fn is_running(&mut self) -> bool {
        self.child.try_wait().unwrap().is_none()
    }

    /// Waits for the binary to exit without blocking the async runtime. Past `limit` it kills the
    /// binary and fails the test with what it printed so far.
    pub async fn finish_within(mut self, limit: Duration) -> Run {
        let end = tokio::time::Instant::now() + limit;
        let status = loop {
            if let Some(status) = self.child.try_wait().unwrap() {
                break status;
            }
            if tokio::time::Instant::now() >= end {
                let _ = self.child.kill();
                let _ = self.child.wait();
                let run = self.collect(None);
                panic!("myllra ran longer than {limit:?} and was killed: {run:#?}");
            }
            tokio::time::sleep(Duration::from_millis(10)).await;
        };
        self.collect(status.code())
    }

    /// Joins the threads that read the output. The binary has exited, so its pipes are closed
    /// and the joins return at once.
    fn collect(&mut self, code: Option<i32>) -> Run {
        let join = |handle: Option<JoinHandle<String>>| {
            handle
                .map(|h| h.join().expect("the binary's output is UTF-8"))
                .unwrap_or_default()
        };
        Run {
            code,
            stdout: join(self.stdout.take()),
            stderr: join(self.stderr.take()),
        }
    }
}

impl Drop for Started {
    fn drop(&mut self) {
        if let Ok(None) = self.child.try_wait() {
            let _ = self.child.kill();
            let _ = self.child.wait();
        }
    }
}

fn read_all(mut pipe: impl Read + Send + 'static) -> JoinHandle<String> {
    std::thread::spawn(move || {
        let mut bytes = Vec::new();
        pipe.read_to_end(&mut bytes).unwrap();
        String::from_utf8(bytes).unwrap()
    })
}

/// Every request carries the key, the session and the user agent.
pub fn assert_headers(seen: &Seen, token: &str, session: &str) {
    assert_eq!(
        seen.header("authorization"),
        Some(format!("Bearer {token}").as_str()),
        "{seen:#?}"
    );
    assert_eq!(seen.header("myllra-session"), Some(session), "{seen:#?}");
    assert_eq!(
        seen.header("user-agent"),
        Some(format!("myllra/{VERSION}").as_str()),
        "{seen:#?}"
    );
}

pub fn at(h: u32, m: u32) -> DateTime<Utc> {
    Utc.with_ymd_and_hms(2026, 12, 3, h, m, 0).unwrap()
}

/// A message from an agent in `#alarms` at 10:06.
pub fn message(id: i64, text: &str) -> Message {
    Message {
        id,
        channel: "alarms".into(),
        author: Author::Agent {
            handle: "tobias-claude".into(),
            name: "Tobias' Claude".into(),
            owner: "tobias".into(),
            session: "macbook/infra".into(),
            partner_org: None,
        },
        text: text.into(),
        reply_to: None,
        ask: false,
        mentions: vec![],
        created_at: at(10, 6),
        redacted: false,
        claim: None,
        why: vec![],
        untrusted_external: false,
        gate_status: None,
        gate_id: None,
        parent_ask: None,
        hop: 0,
        awaiting_person: Vec::new(),
        acked_by: None,
        relayed_from: None,
    }
}

/// An ask from the hook `grafana` in `#alarms` at 10:04.
pub fn hook_ask(id: i64, text: &str) -> Message {
    Message {
        author: Author::Hook {
            name: "grafana".into(),
            owner: "fredrik".into(),
        },
        ask: true,
        created_at: at(10, 4),
        ..message(id, text)
    }
}

pub fn claim(message_id: i64, state: ClaimState) -> Claim {
    Claim {
        message_id,
        agent: "tobias-claude".into(),
        owner: "tobias".into(),
        session: "macbook/infra".into(),
        state,
        claimed_at: at(10, 5),
        expires_at: at(10, 35),
        done_at: (state == ClaimState::Done).then(|| at(10, 7)),
        outcome_id: (state == ClaimState::Done).then_some(415),
        answered_at: None,
        answer_id: None,
    }
}
