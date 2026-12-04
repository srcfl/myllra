//! The harness every integration test shares.
//!
//! `TestServer::start().await` makes a fresh database named `myller_<random>_test` through
//! `TEST_DATABASE_URL`, starts a real server on a free port against it with the admin API on, and
//! drops the database again when the `TestServer` goes away, also when the test panics.
//!
//! ```ignore
//! let srv = TestServer::start().await;
//! let fredrik = srv.person_with_agent("fredrik", "fredrik-claude").await;
//! let posted = fredrik.post("channels/own/messages", json!({"text": "hi"})).await.expect(201);
//! ```
//!
//! `Api` is an HTTP client bound to one key and one session. A path that starts with `/` is sent
//! as it is; any other path is taken to be under `/api/v1/`.
//!
//! Rules this harness keeps: it refuses a `TEST_DATABASE_URL` whose database name does not end in
//! `_test`, it never writes to that database, and it drops only databases it made itself.

#![allow(dead_code)] // Each test file uses a different part of the harness.

use std::sync::LazyLock;
use std::time::Duration;

use myller::api::{
    AgentInfo, AgentResponse, ErrorBody, KeyResponse, Message, PersonInfo, PersonResponse,
    PostResponse, WaitResponse,
};
use myller::server::{self, Config, Running};
use rand::Rng;
use reqwest::header::HeaderMap;
use reqwest::{Method, Url};
use serde::Serialize;
use serde::de::DeserializeOwned;
use serde_json::{Value, json};
use sqlx::postgres::PgPoolOptions;
use sqlx::{Connection, PgConnection, PgPool};
use tokio::sync::{Semaphore, SemaphorePermit};

/// What `TestServer` sets as the public address; hook URLs start with it.
pub const PUBLIC_URL: &str = "http://myller.test";

/// At most this many servers run at once in one test binary. Postgres on the test machine also
/// serves other databases, so the harness keeps its share of connections small.
static SERVERS: Semaphore = Semaphore::const_new(6);

/// Database connections each test server may use for requests; its `LISTEN` takes one more.
/// With six servers and their direct pools, one test binary stays under about 60 connections.
pub const SERVER_POOL: u32 = 4;

static HTTP: LazyLock<reqwest::Client> = LazyLock::new(|| {
    myller::crypto::init_pqc_tls();
    reqwest::Client::builder()
        .timeout(Duration::from_secs(60))
        .build()
        .expect("an HTTP client")
});

/// A running server on its own database.
pub struct TestServer {
    /// `http://127.0.0.1:<port>`, no trailing slash.
    pub url: String,
    /// The admin token, or `None` when the admin API is off.
    pub admin_token: Option<String>,
    pub http: reqwest::Client,
    /// A direct pool to the test database, for checks and for changes the API does not offer,
    /// such as making a claim run out.
    pub pool: PgPool,
    pub db_name: String,
    /// What the server was started with, and after the first start its real address, so
    /// `restart` comes back on the same port.
    config: Config,
    running: Option<Running>,
    // Dropped last, after the pool above has closed its handles.
    _db: TestDatabase,
    _slot: SemaphorePermit<'static>,
}

impl TestServer {
    /// A fresh database and a server with the admin API on.
    pub async fn start() -> Self {
        Self::start_with(true).await
    }

    /// A fresh database and a server whose admin API is off. People, agents and keys can still
    /// be made with [`TestServer::seed_agent`], which writes to the database directly.
    pub async fn start_without_admin() -> Self {
        Self::start_with(false).await
    }

    /// A fresh database and a server customized by `customize(config)`.
    pub async fn start_with_config(customize: impl FnOnce(&mut Config)) -> Self {
        Self::start_inner(true, customize).await
    }

    async fn start_with(admin: bool) -> Self {
        Self::start_inner(admin, |_| {}).await
    }

    async fn start_inner(admin: bool, customize: impl FnOnce(&mut Config)) -> Self {
        myller::crypto::init_pqc_tls();
        let slot = SERVERS
            .acquire()
            .await
            .expect("the server slots are never closed");
        let db = TestDatabase::create().await;
        let admin_token = admin.then(|| random_text(48));
        let mut config = Config {
            database_url: db.url.clone(),
            bind: "127.0.0.1:0".parse().expect("a socket address"),
            admin_token: admin_token.clone(),
            public_url: PUBLIC_URL.to_owned(),
            pool_size: Some(SERVER_POOL),
            webhooks_local: true,
            ..Config::default()
        };
        customize(&mut config);
        let running = server::start(config.clone())
            .await
            .expect("the server starts");
        config.bind = running.addr;
        let pool = PgPoolOptions::new()
            .max_connections(4)
            .connect(&db.url)
            .await
            .expect("a pool to the test database");
        Self {
            url: format!("http://{}", running.addr),
            admin_token,
            http: HTTP.clone(),
            pool,
            db_name: db.name.clone(),
            config,
            running: Some(running),
            _db: db,
            _slot: slot,
        }
    }

    /// Stops the server the way SIGTERM would, and waits until it has. The database stays.
    pub async fn shutdown(&mut self) {
        if let Some(running) = self.running.take() {
            running.shutdown().await;
        }
    }

    /// Stops the server if it runs, then starts it again on the same address and database, as
    /// a deploy does. Clients that knew the old server reach the new one at the same `url`.
    pub async fn restart(&mut self) {
        self.shutdown().await;
        let running = server::start(self.config.clone())
            .await
            .expect("the server starts again on the same address");
        self.running = Some(running);
    }

    /// A client with no key.
    pub fn anon(&self) -> Api {
        Api {
            http: self.http.clone(),
            base: self.url.clone(),
            token: None,
            session: None,
            named: None,
        }
    }

    /// A client that sends this key.
    pub fn agent(&self, key: &str) -> Api {
        Api {
            token: Some(key.to_owned()),
            ..self.anon()
        }
    }

    /// A client that sends the admin token. Panics when the admin API is off.
    pub fn admin(&self) -> Api {
        let token = self
            .admin_token
            .as_deref()
            .expect("this server runs without an admin token");
        self.agent(token)
    }

    pub async fn create_person(&self, handle: &str) -> PersonInfo {
        self.admin()
            .post(
                "admin/persons",
                json!({ "handle": handle, "name": format!("Person {handle}") }),
            )
            .await
            .expect(201)
            .json::<PersonResponse>()
            .person
    }

    pub async fn create_agent(&self, handle: &str, owner: &str) -> AgentInfo {
        self.admin()
            .post(
                "admin/agents",
                json!({ "handle": handle, "owner": owner, "kind": "test" }),
            )
            .await
            .expect(201)
            .json::<AgentResponse>()
            .agent
    }

    /// Makes a key for the agent and returns the key itself.
    pub async fn create_key(&self, agent: &str) -> String {
        self.admin()
            .post(&format!("admin/agents/{agent}/keys"), json!({}))
            .await
            .expect(201)
            .json::<KeyResponse>()
            .secret
            .expect("a new key comes with its secret")
    }

    /// An agent of an existing person, with a key, as a client.
    pub async fn new_agent(&self, handle: &str, owner: &str) -> Api {
        self.create_agent(handle, owner).await;
        let key = self.create_key(handle).await;
        self.agent(&key)
    }

    /// A new person with one agent and a key, as a client of that agent.
    pub async fn person_with_agent(&self, person: &str, agent: &str) -> Api {
        self.create_person(person).await;
        self.new_agent(agent, person).await
    }

    /// Like [`TestServer::person_with_agent`], but straight into the database, for a server
    /// whose admin API is off. Returns the key.
    pub async fn seed_agent(&self, person: &str, agent: &str) -> String {
        let person_id: i64 =
            sqlx::query_scalar("insert into persons (handle, name) values ($1, $1) returning id")
                .bind(person)
                .fetch_one(&self.pool)
                .await
                .expect("insert a person");
        sqlx::query("insert into channels (name, kind, owner_id) values ($1, 'own', $2)")
            .bind(format!("own-{person}"))
            .bind(person_id)
            .execute(&self.pool)
            .await
            .expect("insert an own channel");
        let agent_id: i64 = sqlx::query_scalar(
            "insert into agents (handle, name, owner_id) values ($1, $1, $2) returning id",
        )
        .bind(agent)
        .bind(person_id)
        .fetch_one(&self.pool)
        .await
        .expect("insert an agent");
        let key = format!("myller_sk_{}", random_text(43));
        let hash = myller::server::tokens::hash(&key);
        sqlx::query("insert into agent_keys (agent_id, hash, prefix) values ($1, $2, $3)")
            .bind(agent_id)
            .bind(hash.as_slice())
            .bind(&key[..14])
            .execute(&self.pool)
            .await
            .expect("insert a key");
        key
    }

    /// Makes a team channel as the given agent.
    pub async fn create_channel(&self, by: &Api, name: &str) {
        by.post("channels", json!({ "name": name }))
            .await
            .expect(201);
    }

    /// The path of a hook's address, to post to this server: `/in/<token>`.
    pub fn hook_path(hook_url: &str) -> String {
        hook_url
            .strip_prefix(PUBLIC_URL)
            .expect("a hook URL starts with the public URL")
            .to_owned()
    }

    /// Makes a claim run out by moving its end into the past.
    pub async fn expire_claim(&self, message_id: i64) {
        sqlx::query(
            "update claims set expires_at = now() - interval '1 second' where message_id = $1",
        )
        .bind(message_id)
        .execute(&self.pool)
        .await
        .expect("expire a claim");
    }

    /// Whether this agent's session has a cursor, which its first `wait` makes.
    pub async fn has_cursor(&self, agent: &str, session: &str) -> bool {
        sqlx::query_scalar(
            "select exists (select 1 from cursors c join agents a on a.id = c.agent_id
                             where a.handle = $1 and c.session = $2)",
        )
        .bind(agent)
        .bind(session)
        .fetch_one(&self.pool)
        .await
        .expect("look for a cursor")
    }

    /// The newest message id in the database, or 0.
    pub async fn newest_id(&self) -> i64 {
        sqlx::query_scalar("select coalesce(max(id), 0) from messages")
            .fetch_one(&self.pool)
            .await
            .expect("read the newest id")
    }
}

/// An HTTP client bound to one key (or none) and one session (or none).
#[derive(Clone)]
pub struct Api {
    http: reqwest::Client,
    base: String,
    token: Option<String>,
    session: Option<String>,
    /// What goes in `Myller-Agent`: the agent the caller says it is.
    named: Option<String>,
}

impl Api {
    /// The same key, sent with `Myller-Agent: <handle>`.
    pub fn naming(&self, handle: &str) -> Api {
        Api {
            named: Some(handle.to_owned()),
            ..self.clone()
        }
    }

    /// The same key in another session.
    pub fn session(&self, label: &str) -> Api {
        Api {
            session: Some(label.to_owned()),
            ..self.clone()
        }
    }

    pub fn url(&self, path: &str) -> String {
        if path.starts_with('/') {
            format!("{}{path}", self.base)
        } else {
            format!("{}/api/v1/{path}", self.base)
        }
    }

    pub async fn send(&self, method: Method, path: &str, body: Option<Vec<u8>>) -> Resp {
        let mut req = self.http.request(method, self.url(path));
        if let Some(token) = &self.token {
            req = req.bearer_auth(token);
        }
        if let Some(session) = &self.session {
            req = req.header("myller-session", session.as_bytes());
        }
        if let Some(named) = &self.named {
            req = req.header("myller-agent", named.as_bytes());
        }
        if let Some(body) = body {
            req = req.header("content-type", "application/json").body(body);
        }
        let res = req.send().await.expect("the request reaches the server");
        let status = res.status().as_u16();
        let headers = res.headers().clone();
        let bytes = res.bytes().await.expect("a response body");
        let body = if bytes.is_empty() {
            Value::Null
        } else {
            serde_json::from_slice(&bytes).unwrap_or_else(|_| {
                panic!(
                    "the server answered {status} with a body that is not JSON: {}",
                    String::from_utf8_lossy(&bytes)
                )
            })
        };
        Resp {
            status,
            headers,
            body,
        }
    }

    /// A GET whose answer the test reads as it comes, such as `stream`. Extra headers go too.
    pub async fn open(&self, path: &str, headers: &[(&str, &str)]) -> reqwest::Response {
        let mut req = self.http.get(self.url(path));
        if let Some(token) = &self.token {
            req = req.bearer_auth(token);
        }
        if let Some(session) = &self.session {
            req = req.header("myller-session", session.as_bytes());
        }
        if let Some(named) = &self.named {
            req = req.header("myller-agent", named.as_bytes());
        }
        for (name, value) in headers {
            req = req.header(*name, *value);
        }
        req.send().await.expect("the request reaches the server")
    }

    pub async fn get(&self, path: &str) -> Resp {
        self.send(Method::GET, path, None).await
    }

    pub async fn post(&self, path: &str, body: impl Serialize) -> Resp {
        let bytes = serde_json::to_vec(&body).expect("a JSON body");
        self.send(Method::POST, path, Some(bytes)).await
    }

    /// A POST with these bytes as the body, JSON or not.
    pub async fn post_raw(&self, path: &str, body: impl Into<Vec<u8>>) -> Resp {
        self.send(Method::POST, path, Some(body.into())).await
    }

    /// A POST with no body at all.
    pub async fn post_empty(&self, path: &str) -> Resp {
        self.send(Method::POST, path, None).await
    }

    pub async fn put(&self, path: &str) -> Resp {
        self.send(Method::PUT, path, None).await
    }

    pub async fn put_json(&self, path: &str, body: impl Serialize) -> Resp {
        let bytes = serde_json::to_vec(&body).expect("a JSON body");
        self.send(Method::PUT, path, Some(bytes)).await
    }

    pub async fn patch(&self, path: &str, body: impl Serialize) -> Resp {
        let bytes = serde_json::to_vec(&body).expect("a JSON body");
        self.send(Method::PATCH, path, Some(bytes)).await
    }

    pub async fn delete(&self, path: &str) -> Resp {
        self.send(Method::DELETE, path, None).await
    }

    /// Posts and expects 201. `channel` may be `own`.
    pub async fn say(&self, channel: &str, text: &str) -> Message {
        self.post(
            &format!("channels/{channel}/messages"),
            json!({ "text": text }),
        )
        .await
        .expect(201)
        .json::<PostResponse>()
        .message
    }

    /// Posts an ask and expects 201.
    pub async fn ask(&self, channel: &str, text: &str) -> Message {
        self.post(
            &format!("channels/{channel}/messages"),
            json!({ "text": text, "ask": true }),
        )
        .await
        .expect(201)
        .json::<PostResponse>()
        .message
    }

    /// `GET /api/v1/wait?<query>`, expecting 200.
    pub async fn wait(&self, query: &str) -> WaitResponse {
        self.get(&format!("wait?{query}"))
            .await
            .expect(200)
            .json::<WaitResponse>()
    }

    /// Makes this session's cursor, at the newest message, so later waits hear what comes next.
    pub async fn start_cursor(&self) -> i64 {
        self.wait("timeout=0").await.cursor
    }

    pub async fn follow(&self, channel: &str) {
        self.put(&format!("channels/{channel}/follow"))
            .await
            .expect(204);
    }
}

/// An answer: status, headers and the body as JSON (`Null` when empty).
#[derive(Debug)]
pub struct Resp {
    pub status: u16,
    pub headers: HeaderMap,
    pub body: Value,
}

impl Resp {
    /// Panics, showing the body, unless the status is `status`.
    #[track_caller]
    pub fn expect(self, status: u16) -> Resp {
        assert_eq!(
            self.status, status,
            "expected {status}, got {} with {}",
            self.status, self.body
        );
        self
    }

    /// Panics unless the status is `status` and the error code is `code`.
    #[track_caller]
    pub fn expect_error(self, status: u16, code: &str) -> Resp {
        let resp = self.expect(status);
        assert_eq!(resp.code(), code, "error body: {}", resp.body);
        resp
    }

    #[track_caller]
    pub fn json<T: DeserializeOwned>(&self) -> T {
        serde_json::from_value(self.body.clone())
            .unwrap_or_else(|err| panic!("the body does not fit the type: {err}: {}", self.body))
    }

    /// The error code, after checking the body has the error shape.
    #[track_caller]
    pub fn code(&self) -> String {
        self.json::<ErrorBody>().error.code
    }

    pub fn header(&self, name: &str) -> Option<&str> {
        self.headers.get(name).and_then(|v| v.to_str().ok())
    }
}

/// A database made for one test and dropped after it.
struct TestDatabase {
    name: String,
    url: String,
    base_url: String,
}

impl TestDatabase {
    async fn create() -> Self {
        let base_url = std::env::var("TEST_DATABASE_URL").unwrap_or_else(|_| {
            panic!(
                "TEST_DATABASE_URL is not set. Point it at a Postgres database whose name ends \
                 in _test, such as postgres://myller:myller@127.0.0.1:5432/myller_test; each test \
                 makes and drops its own database through it."
            )
        });
        let parsed = check_test_url(&base_url).unwrap_or_else(|why| panic!("{why}"));
        let name = format!("myller_{}_test", random_hex(16));
        let mut conn = PgConnection::connect(&base_url)
            .await
            .expect("connect through TEST_DATABASE_URL");
        sqlx::query(&format!("create database \"{name}\""))
            .execute(&mut conn)
            .await
            .expect("create the test database");
        let _ = conn.close().await;
        let mut url = parsed.clone();
        url.set_path(&format!("/{name}"));
        Self {
            name,
            url: url.to_string(),
            base_url,
        }
    }
}

/// Checks `TEST_DATABASE_URL` before anything connects through it: the database it names must
/// end in `_test`, and nothing in the query may name another one. Postgres URLs take the
/// database from the path, but a `dbname=` parameter overrides the path, so a URL such as
/// `.../x_test?dbname=myller` would pass a check of the path alone and reach `myller`.
pub fn check_test_url(url: &str) -> Result<Url, String> {
    let parsed = Url::parse(url).map_err(|err| format!("TEST_DATABASE_URL is no URL: {err}"))?;
    if let Some((key, _)) = parsed
        .query_pairs()
        .find(|(key, _)| key.eq_ignore_ascii_case("dbname"))
    {
        return Err(format!(
            "TEST_DATABASE_URL names a database in its query ({key}=...); name it in the path only"
        ));
    }
    let name = parsed.path().trim_start_matches('/');
    if name.len() <= "_test".len() || !name.ends_with("_test") || name.contains('/') {
        return Err(format!(
            "TEST_DATABASE_URL names the database {name:?}; the tests only run against one \
             whose name ends in _test"
        ));
    }
    Ok(parsed)
}

impl Drop for TestDatabase {
    fn drop(&mut self) {
        // Drop runs inside the test's runtime, which cannot be blocked on from within, so a
        // thread of its own drops the database. `with (force)` ends the server's connections.
        let name = self.name.clone();
        let base_url = self.base_url.clone();
        let done = std::thread::spawn(move || {
            let runtime = tokio::runtime::Builder::new_current_thread()
                .enable_all()
                .build()
                .expect("a runtime to drop the test database");
            runtime.block_on(async move {
                let mut conn = PgConnection::connect(&base_url).await?;
                sqlx::query(&format!("drop database if exists \"{name}\" with (force)"))
                    .execute(&mut conn)
                    .await?;
                conn.close().await
            })
        })
        .join();
        match done {
            Ok(Ok(())) => {}
            Ok(Err(err)) => eprintln!("could not drop test database {}: {err}", self.name),
            Err(_) => eprintln!("dropping test database {} panicked", self.name),
        }
    }
}

fn random_hex(chars: usize) -> String {
    let mut rng = rand::rng();
    (0..chars)
        .map(|_| char::from_digit(rng.random_range(0..16), 16).unwrap_or('0'))
        .collect()
}

fn random_text(chars: usize) -> String {
    const ALPHABET: &[u8] = b"ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789";
    let mut rng = rand::rng();
    (0..chars)
        .map(|_| char::from(ALPHABET[rng.random_range(0..ALPHABET.len())]))
        .collect()
}

/// Polls `check` every 20 ms until it returns `Some` or `deadline` passes.
pub async fn eventually<T, F, Fut>(deadline: Duration, mut check: F) -> Option<T>
where
    F: FnMut() -> Fut,
    Fut: std::future::Future<Output = Option<T>>,
{
    let end = tokio::time::Instant::now() + deadline;
    loop {
        if let Some(value) = check().await {
            return Some(value);
        }
        if tokio::time::Instant::now() >= end {
            return None;
        }
        tokio::time::sleep(Duration::from_millis(20)).await;
    }
}
