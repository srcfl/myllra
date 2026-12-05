//! What a session says about its client, kept and shown to the operator at
//! `GET /api/v1/admin/sessions`.

mod cli_support;
mod common;

use std::time::Duration;

use cli_support::{Myllra, TempDir};
use common::TestServer;
use myllra::api::{AdminSession, AdminSessionsResponse, KeyResponse};
use serde_json::{Value, json};

const LATEST: &str = env!("CARGO_PKG_VERSION");

/// A GET `me` as `key` in `session`, with the extra headers a client would send.
async fn call_as(srv: &TestServer, key: &str, session: &str, headers: &[(&str, &str)]) {
    let mut req = srv
        .http
        .get(format!("{}/api/v1/me", srv.url))
        .bearer_auth(key)
        .header("myllra-session", session);
    for (name, value) in headers {
        req = req.header(*name, *value);
    }
    let res = req.send().await.expect("the request reaches the server");
    assert_eq!(res.status().as_u16(), 200);
}

/// An MCP message as `key` in `session`.
async fn mcp(srv: &TestServer, key: &str, session: &str, body: Value) {
    let res = srv
        .http
        .post(format!("{}/mcp", srv.url))
        .bearer_auth(key)
        .header("myllra-session", session)
        .header("mcp-protocol-version", "2025-03-26")
        .body(body.to_string())
        .send()
        .await
        .expect("the request reaches the server");
    assert_eq!(res.status().as_u16(), 200);
}

async fn initialize(srv: &TestServer, key: &str, session: &str, client_info: Value) {
    let params = if client_info.is_null() {
        json!({ "protocolVersion": "2025-03-26" })
    } else {
        json!({ "protocolVersion": "2025-03-26", "clientInfo": client_info })
    };
    mcp(
        srv,
        key,
        session,
        json!({ "jsonrpc": "2.0", "id": 1, "method": "initialize", "params": params }),
    )
    .await;
}

async fn sessions(srv: &TestServer, query: &str) -> AdminSessionsResponse {
    srv.admin()
        .get(&format!("admin/sessions{query}"))
        .await
        .expect(200)
        .json()
}

fn find<'a>(all: &'a AdminSessionsResponse, agent: &str, session: &str) -> &'a AdminSession {
    all.sessions
        .iter()
        .find(|s| s.agent == agent && s.session == session)
        .unwrap_or_else(|| panic!("no session {agent}/{session} in {:?}", all.sessions))
}

#[tokio::test]
async fn the_cli_user_agent_is_kept_with_the_key_and_the_version_check() {
    let srv = TestServer::start().await;
    srv.create_person("fredrik").await;
    srv.create_agent("fredrik-a", "fredrik").await;
    let made: KeyResponse = srv
        .admin()
        .post("admin/agents/fredrik-a/keys", json!({ "label": "laptop" }))
        .await
        .expect(201)
        .json();
    let key = made.secret.clone().unwrap();

    call_as(&srv, &key, "mac/work", &[("user-agent", "myllra/0.0.1")]).await;
    let all = sessions(&srv, "").await;
    assert_eq!(all.latest_version, LATEST);
    let s = find(&all, "fredrik-a", "mac/work");
    assert_eq!(s.person, "fredrik");
    assert_eq!(s.key_id, Some(made.key.id));
    assert_eq!(s.key_label.as_deref(), Some("laptop"));
    assert_eq!(s.user_agent.as_deref(), Some("myllra/0.0.1"));
    assert_eq!(s.cli_version.as_deref(), Some("0.0.1"));
    assert_eq!(s.behind_latest, Some(true));
    assert_eq!(s.client_name, None);
    assert_eq!(s.bridge_version, None);
    assert_eq!(s.adapter, None);
    assert!(s.first_seen_at <= s.last_seen_at);

    // A CLI at the server's version, or ahead of it, is not behind.
    call_as(
        &srv,
        &key,
        "mac/now",
        &[("user-agent", &format!("myllra/{LATEST}"))],
    )
    .await;
    call_as(&srv, &key, "mac/ahead", &[("user-agent", "myllra/999.0.0")]).await;
    let all = sessions(&srv, "").await;
    assert_eq!(
        find(&all, "fredrik-a", "mac/now").behind_latest,
        Some(false)
    );
    assert_eq!(
        find(&all, "fredrik-a", "mac/ahead").behind_latest,
        Some(false)
    );
}

#[tokio::test]
async fn a_version_that_is_not_ours_or_not_a_version_is_unknown() {
    let srv = TestServer::start().await;
    let key = srv.seed_agent("fredrik", "fredrik-a").await;
    call_as(&srv, &key, "curl", &[("user-agent", "curl/8.4.0")]).await;
    call_as(&srv, &key, "odd", &[("user-agent", "myllra/not-a-version")]).await;
    call_as(&srv, &key, "bare", &[]).await;
    let all = sessions(&srv, "").await;
    for session in ["curl", "bare"] {
        assert_eq!(
            find(&all, "fredrik-a", session).cli_version,
            None,
            "{session}"
        );
    }
    // Ours but not a version: shown as sent, and no verdict.
    assert_eq!(
        find(&all, "fredrik-a", "odd").cli_version.as_deref(),
        Some("not-a-version")
    );
    for session in ["curl", "odd", "bare"] {
        assert_eq!(
            find(&all, "fredrik-a", session).behind_latest,
            None,
            "{session}"
        );
    }
    assert_eq!(
        find(&all, "fredrik-a", "curl").user_agent.as_deref(),
        Some("curl/8.4.0")
    );
    assert_eq!(find(&all, "fredrik-a", "bare").user_agent, None);
}

#[tokio::test]
async fn the_bridge_says_its_version_and_adapters() {
    let srv = TestServer::start().await;
    let key = srv.seed_agent("fredrik", "fredrik-a").await;
    call_as(
        &srv,
        &key,
        "macmini-bridge",
        &[
            ("user-agent", "myllra/0.3.1"),
            ("myllra-bridge", "0.3.1; adapter=claude,antigravity"),
        ],
    )
    .await;
    let all = sessions(&srv, "").await;
    let s = find(&all, "fredrik-a", "macmini-bridge");
    assert_eq!(s.bridge_version.as_deref(), Some("0.3.1"));
    assert_eq!(s.adapter.as_deref(), Some("claude,antigravity"));
    assert_eq!(s.cli_version.as_deref(), Some("0.3.1"));
    assert_eq!(s.behind_latest, Some(true));
}

#[tokio::test]
async fn mcp_client_info_is_kept_and_survives_later_calls_without_it() {
    let srv = TestServer::start().await;
    let key = srv.seed_agent("fredrik", "fredrik-a").await;
    // A first call from this client, then its initialize.
    call_as(
        &srv,
        &key,
        "cc",
        &[("user-agent", "claude-code/2.1.0 (cli)")],
    )
    .await;
    initialize(
        &srv,
        &key,
        "cc",
        json!({ "name": "claude-code", "version": "2.1.0" }),
    )
    .await;
    let all = sessions(&srv, "").await;
    let s = find(&all, "fredrik-a", "cc");
    assert_eq!(s.client_name.as_deref(), Some("claude-code"));
    assert_eq!(s.client_version.as_deref(), Some("2.1.0"));
    assert_eq!(s.user_agent.as_deref(), Some("claude-code/2.1.0 (cli)"));
    assert_eq!(
        s.cli_version, None,
        "a client that is not ours has no CLI version"
    );
    assert_eq!(s.behind_latest, None);

    // Later calls from the same session carry no clientInfo; what was said stays.
    mcp(
        &srv,
        &key,
        "cc",
        json!({ "jsonrpc": "2.0", "id": 2, "method": "tools/list" }),
    )
    .await;
    // A new initialize with no clientInfo changes nothing either.
    initialize(&srv, &key, "cc", Value::Null).await;
    let all = sessions(&srv, "").await;
    let s = find(&all, "fredrik-a", "cc");
    assert_eq!(s.client_name.as_deref(), Some("claude-code"));
    assert_eq!(s.client_version.as_deref(), Some("2.1.0"));

    // A new version of the client replaces the old one.
    initialize(
        &srv,
        &key,
        "cc",
        json!({ "name": "claude-code", "version": "2.2.0" }),
    )
    .await;
    let all = sessions(&srv, "").await;
    assert_eq!(
        find(&all, "fredrik-a", "cc").client_version.as_deref(),
        Some("2.2.0")
    );
}

#[tokio::test]
async fn what_clients_send_is_cleaned_cut_and_never_a_key() {
    let srv = TestServer::start().await;
    let key = srv.seed_agent("fredrik", "fredrik-a").await;
    let long = format!("tool/1.0 {}", "x".repeat(500));
    call_as(&srv, &key, "long", &[("user-agent", &long)]).await;
    call_as(
        &srv,
        &key,
        "leak",
        &[("user-agent", &format!("tool/1.0 token={key}"))],
    )
    .await;
    call_as(
        &srv,
        &key,
        "junk",
        &[
            ("user-agent", "  spaced   out\t\ttool/1.0 "),
            ("myllra-bridge", "<script>; adapter=<b>,Claude ,exec"),
        ],
    )
    .await;
    initialize(
        &srv,
        &key,
        "mcp",
        json!({ "name": "n".repeat(500), "version": "1.0 <script>alert(1)</script>" }),
    )
    .await;
    initialize(
        &srv,
        &key,
        "mcp-leak",
        json!({ "name": "Bearer abc.def.ghi", "version": "9".repeat(80) }),
    )
    .await;

    let all = sessions(&srv, "").await;
    let long = find(&all, "fredrik-a", "long");
    assert_eq!(long.user_agent.as_ref().unwrap().chars().count(), 200);

    assert_eq!(find(&all, "fredrik-a", "leak").user_agent, None);

    let junk = find(&all, "fredrik-a", "junk");
    assert_eq!(junk.user_agent.as_deref(), Some("spaced out tool/1.0"));
    assert_eq!(junk.bridge_version, None);
    assert_eq!(junk.adapter.as_deref(), Some("claude,exec"));

    let m = find(&all, "fredrik-a", "mcp");
    assert_eq!(m.client_name.as_ref().unwrap().chars().count(), 100);
    assert_eq!(m.client_version, None);

    let m = find(&all, "fredrik-a", "mcp-leak");
    assert_eq!(m.client_name, None);
    assert_eq!(m.client_version, None);

    // Nothing in the answer is a key or an address.
    let raw = srv
        .admin()
        .get("admin/sessions")
        .await
        .expect(200)
        .body
        .to_string();
    assert!(!raw.contains(&key), "{raw}");
    assert!(!raw.contains("myllra_sk_"), "{raw}");
    assert!(!raw.contains("127.0.0.1"), "{raw}");
    assert!(!raw.contains("hash"), "{raw}");
}

#[tokio::test]
async fn nothing_but_the_text_the_client_sent_is_stored() {
    let srv = TestServer::start().await;
    let key = srv.seed_agent("fredrik", "fredrik-a").await;
    call_as(
        &srv,
        &key,
        "default",
        &[
            ("user-agent", "myllra/0.4.0"),
            ("x-forwarded-for", "203.0.113.9"),
        ],
    )
    .await;
    let row: Vec<Option<String>> =
        sqlx::query_scalar("select to_jsonb(cs)::text from client_sessions cs")
            .fetch_all(&srv.pool)
            .await
            .unwrap();
    let all = row.into_iter().flatten().collect::<String>();
    assert!(!all.contains("203.0.113.9"), "{all}");
    assert!(!all.contains("127.0.0.1"), "{all}");
    assert!(!all.contains(&key), "{all}");
}

#[tokio::test]
async fn a_session_is_written_at_most_once_a_minute() {
    let srv = TestServer::start().await;
    let key = srv.seed_agent("fredrik", "fredrik-a").await;
    let last_seen = || async {
        sqlx::query_scalar::<_, chrono::DateTime<chrono::Utc>>(
            "select last_seen_at from client_sessions",
        )
        .fetch_one(&srv.pool)
        .await
        .unwrap()
    };
    let headers = [("user-agent", "myllra/0.4.0")];
    call_as(&srv, &key, "default", &headers).await;
    let first = last_seen().await;
    tokio::time::sleep(std::time::Duration::from_millis(30)).await;
    for _ in 0..5 {
        call_as(&srv, &key, "default", &headers).await;
    }
    assert_eq!(last_seen().await, first, "five more calls wrote nothing");

    // A call that says something new is written at once.
    call_as(&srv, &key, "default", &[("user-agent", "myllra/0.4.1")]).await;
    assert!(last_seen().await > first);
    let all = sessions(&srv, "").await;
    assert_eq!(
        find(&all, "fredrik-a", "default").user_agent.as_deref(),
        Some("myllra/0.4.1")
    );
    let count: i64 = sqlx::query_scalar("select count(*) from client_sessions")
        .fetch_one(&srv.pool)
        .await
        .unwrap();
    assert_eq!(count, 1);
}

#[tokio::test]
async fn first_seen_stays_while_last_seen_moves_and_sessions_are_listed_newest_first() {
    let srv = TestServer::start().await;
    let key = srv.seed_agent("fredrik", "fredrik-a").await;
    call_as(&srv, &key, "one", &[("user-agent", "myllra/0.4.0")]).await;
    tokio::time::sleep(std::time::Duration::from_millis(20)).await;
    call_as(&srv, &key, "two", &[("user-agent", "myllra/0.4.0")]).await;
    let all = sessions(&srv, "").await;
    assert_eq!(
        all.sessions
            .iter()
            .map(|s| s.session.as_str())
            .collect::<Vec<_>>(),
        ["two", "one"]
    );
    let first = find(&all, "fredrik-a", "one").first_seen_at;

    // Age the first row, then let a new fact move it: first_seen stays, last_seen moves.
    sqlx::query(
        "update client_sessions set last_seen_at = now() - interval '1 hour',
                first_seen_at = now() - interval '2 hours' where session = 'one'",
    )
    .execute(&srv.pool)
    .await
    .unwrap();
    call_as(&srv, &key, "one", &[("user-agent", "myllra/0.4.2")]).await;
    let all = sessions(&srv, "").await;
    let one = find(&all, "fredrik-a", "one");
    assert!(one.first_seen_at < first);
    assert!(one.last_seen_at > one.first_seen_at + chrono::Duration::hours(1));
    assert_eq!(all.sessions[0].session, "one");
}

#[tokio::test]
async fn the_list_can_be_narrowed_and_leaves_out_removed_agents() {
    let srv = TestServer::start().await;
    let a = srv.seed_agent("fredrik", "fredrik-a").await;
    srv.create_agent("fredrik-b", "fredrik").await;
    let b = srv.create_key("fredrik-b").await;
    call_as(&srv, &a, "s1", &[]).await;
    call_as(&srv, &a, "s2", &[]).await;
    call_as(&srv, &b, "s1", &[]).await;

    assert_eq!(sessions(&srv, "").await.sessions.len(), 3);
    let only_b = sessions(&srv, "?agent=fredrik-b").await;
    assert_eq!(only_b.sessions.len(), 1);
    assert_eq!(only_b.sessions[0].agent, "fredrik-b");
    assert_eq!(sessions(&srv, "?limit=2").await.sessions.len(), 2);
    assert!(sessions(&srv, "?agent=nobody").await.sessions.is_empty());

    srv.admin()
        .get("admin/sessions?limit=0")
        .await
        .expect_error(400, "invalid");
    srv.admin()
        .get("admin/sessions?limit=1001")
        .await
        .expect_error(400, "invalid");
    srv.admin()
        .get("admin/sessions?limit=x")
        .await
        .expect_error(400, "invalid");

    srv.admin()
        .delete("admin/agents/fredrik-b")
        .await
        .expect(204);
    let rest = sessions(&srv, "").await;
    assert_eq!(rest.sessions.len(), 2);
    assert!(rest.sessions.iter().all(|s| s.agent == "fredrik-a"));
}

#[tokio::test]
async fn only_the_operator_may_read_the_sessions() {
    let srv = TestServer::start().await;
    let key = srv.seed_agent("fredrik", "fredrik-a").await;
    call_as(&srv, &key, "default", &[]).await;
    srv.anon()
        .get("admin/sessions")
        .await
        .expect_error(401, "unauthorized");
    srv.agent(&key)
        .get("admin/sessions")
        .await
        .expect_error(401, "unauthorized");
    // No other view of an agent carries what a client sent.
    let who = srv
        .agent(&key)
        .get("who")
        .await
        .expect(200)
        .body
        .to_string();
    assert!(!who.contains("user_agent"), "{who}");
}

#[tokio::test]
async fn a_failed_call_records_nothing() {
    let srv = TestServer::start().await;
    srv.seed_agent("fredrik", "fredrik-a").await;
    let res = srv
        .http
        .get(format!("{}/api/v1/me", srv.url))
        .bearer_auth("myllra_sk_nottherealkey")
        .header("user-agent", "myllra/0.4.0")
        .send()
        .await
        .unwrap();
    assert_eq!(res.status().as_u16(), 401);
    assert!(sessions(&srv, "").await.sessions.is_empty());
}

const LIMIT: Duration = Duration::from_secs(20);

#[tokio::test]
async fn the_command_line_says_its_version_and_admin_sessions_prints_it() {
    let srv = TestServer::start().await;
    let key = srv.seed_agent("fredrik", "fredrik-a").await;
    let home = TempDir::new();
    let me = Myllra::bare(&home)
        .env("MYLLRA_URL", &srv.url)
        .env("MYLLRA_KEY", &key)
        .env("MYLLRA_SESSION", "mac/cli")
        .args(&["me"])
        .run_within(LIMIT)
        .await;
    me.ok();

    let all = sessions(&srv, "").await;
    let s = find(&all, "fredrik-a", "mac/cli");
    assert_eq!(s.user_agent.as_deref(), Some(&*format!("myllra/{LATEST}")));
    assert_eq!(s.cli_version.as_deref(), Some(LATEST));
    assert_eq!(s.behind_latest, Some(false));
    assert_eq!(s.bridge_version, None, "a plain CLI is no bridge");
    assert_eq!(s.adapter, None);

    let token = srv.admin_token.clone().unwrap();
    let table = Myllra::bare(&home)
        .env("MYLLRA_URL", &srv.url)
        .env("MYLLRA_ADMIN_TOKEN", &token)
        .args(&["admin", "sessions", "fredrik-a"])
        .run_within(LIMIT)
        .await;
    table.ok();
    let lines: Vec<&str> = table.stdout.lines().collect();
    assert!(lines[0].starts_with("AGENT"), "{table:#?}");
    assert!(lines[1].starts_with("fredrik-a"), "{table:#?}");
    assert!(
        lines[1].contains("mac/cli") && lines[1].contains(LATEST),
        "{table:#?}"
    );
    assert!(lines[1].contains(" ok "), "{table:#?}");
    assert!(table.stdout.contains(&format!("latest is v{LATEST}")));
    assert!(!table.stdout.contains(&key));

    let none = Myllra::bare(&home)
        .env("MYLLRA_URL", &srv.url)
        .env("MYLLRA_ADMIN_TOKEN", &token)
        .args(&["admin", "sessions", "nobody"])
        .run_within(LIMIT)
        .await;
    none.ok();
    assert_eq!(none.stdout, "no sessions\n");

    let json = Myllra::bare(&home)
        .env("MYLLRA_URL", &srv.url)
        .env("MYLLRA_ADMIN_TOKEN", &token)
        .args(&["admin", "sessions", "--json", "--limit", "5"])
        .run_within(LIMIT)
        .await;
    json.ok();
    let parsed: AdminSessionsResponse = serde_json::from_str(&json.stdout).unwrap();
    assert_eq!(parsed.sessions.len(), 1);
}

#[tokio::test]
async fn the_bridge_marks_its_calls_with_its_version_and_adapters() {
    let srv = TestServer::start().await;
    let key = srv.seed_agent("fredrik", "fredrik-claude").await;
    let home = TempDir::new();
    let login = Myllra::bare(&home)
        .args(&[
            "login",
            "--url",
            &srv.url,
            "--agent",
            "fredrik-claude",
            "--key",
            &key,
        ])
        .run_within(LIMIT)
        .await;
    login.ok();
    let cfg_path = home.path().join("bridge.toml");
    std::fs::write(
        &cfg_path,
        format!(
            r#"
state_file = "{state}"

[[listeners]]
agent = "fredrik-claude"
session = "diag-bridge"

[[routes]]
name = "ops"
match_channel = "ops"
adapter = "exec"
command = ["/bin/true"]

[[routes]]
name = "claude"
match_skill = "diag-claude"
adapter = "claude"
claude_bin = "/bin/true"

[[routes]]
name = "elsewhere"
match_listener = "another-session"
adapter = "herdr"
"#,
            state = home.path().join("state").join("bridge.json").display()
        ),
    )
    .unwrap();
    let run = Myllra::bare(&home)
        .args(&[
            "bridge",
            "run",
            "--config",
            cfg_path.to_str().unwrap(),
            "--once",
        ])
        .run_within(LIMIT)
        .await;
    assert_eq!(run.code, Some(0), "{run:#?}");

    let all = sessions(&srv, "").await;
    let s = find(&all, "fredrik-claude", "diag-bridge");
    assert_eq!(s.bridge_version.as_deref(), Some(LATEST));
    assert_eq!(s.adapter.as_deref(), Some("claude,exec"));
    assert_eq!(s.cli_version.as_deref(), Some(LATEST));
    assert_eq!(s.behind_latest, Some(false));
}
