//! End-to-end tests for `myllra bridge` (`init`, `run --once`, live SSE `run`, and `status`).

mod cli_support;
mod common;

use std::fs;
use std::path::{Path, PathBuf};
use std::sync::{Arc, Mutex};
use std::time::{Duration, Instant};

use axum::extract::State;
use axum::http::{HeaderMap, StatusCode};
use axum::routing::post;
use axum::{Json, Router};
use serde_json::{Value, json};

use cli_support::{Myllra, TempDir};
use common::TestServer;
use myllra::api::{ClaimState, MessageResponse, PostResponse, Who};

const LIMIT: Duration = Duration::from_secs(20);

fn write_executable(path: &Path, script: &str) {
    fs::write(path, script).unwrap();
    #[cfg(unix)]
    {
        use std::os::unix::fs::PermissionsExt;
        let mut perms = fs::metadata(path).unwrap().permissions();
        perms.set_mode(0o755);
        fs::set_permissions(path, perms).unwrap();
    }
}

async fn login_agent(srv: &TestServer, home: &TempDir, handle: &str, key: &str) {
    let run = Myllra::bare(home)
        .args(&["login", "--url", &srv.url, "--agent", handle, "--key", key])
        .run_within(LIMIT)
        .await;
    run.ok();
}

#[tokio::test]
async fn bridge_init_writes_valid_private_config() {
    let home = TempDir::new();
    let cfg_path = home.path().join("custom").join("bridge.toml");

    let run = Myllra::bare(&home)
        .args(&["bridge", "init", "--config", cfg_path.to_str().unwrap()])
        .run_within(LIMIT)
        .await;
    run.ok();
    assert!(cfg_path.exists());

    #[cfg(unix)]
    {
        use std::os::unix::fs::PermissionsExt;
        let mode = fs::metadata(&cfg_path).unwrap().permissions().mode() & 0o777;
        assert_eq!(mode, 0o600, "bridge.toml must be private (0600)");
    }

    let raw = fs::read_to_string(&cfg_path).unwrap();
    let parsed: toml::Value = toml::from_str(&raw).expect("starter config is valid TOML");
    assert!(parsed.get("listeners").is_some());
    assert!(parsed.get("routes").is_some());

    // Without --force, a second init fails cleanly.
    let second = Myllra::bare(&home)
        .args(&["bridge", "init", "--config", cfg_path.to_str().unwrap()])
        .run_within(LIMIT)
        .await;
    second.failed();

    // With --force and --json, it overwrites and reports JSON.
    let forced = Myllra::bare(&home)
        .args(&[
            "--json",
            "bridge",
            "init",
            "--config",
            cfg_path.to_str().unwrap(),
            "--force",
        ])
        .run_within(LIMIT)
        .await;
    forced.ok();
    let json_out: Value = serde_json::from_str(&forced.stdout).unwrap();
    assert_eq!(
        json_out["config_path"].as_str().unwrap(),
        cfg_path.to_str().unwrap()
    );
}

#[tokio::test]
async fn bridge_once_exec_claude_warm_resume_auto_claim_and_untrusted_e2e() {
    let srv = TestServer::start().await;
    let fa = srv.person_with_agent("fredrik", "fredrik-agy").await;
    srv.create_agent("fredrik-claude", "fredrik").await;
    let claude_key = srv.create_key("fredrik-claude").await;
    srv.create_channel(&fa, "ops").await;
    srv.agent(&claude_key).follow("ops").await;

    let claude_api = srv.agent(&claude_key);
    claude_api.follow("ops").await;

    // Also create a partner org agent so we can test `untrusted_external = true` filtering.
    srv.admin()
        .post(
            "admin/partners",
            json!({
                "org": "acme",
                "name": "Acme Corp",
                "owner": "fredrik",
                "allowlist": {
                    "allowed_topics": ["support"],
                    "allowed_fields": ["status"],
                    "allowed_objects": ["ticket"]
                }
            }),
        )
        .await
        .expect(201);
    srv.admin()
        .put("admin/channels/partner:acme/members/fredrik-claude")
        .await
        .expect(204);
    srv.admin()
        .post(
            "admin/persons",
            json!({ "handle": "acme-bob", "name": "Bob", "partner_org": "acme" }),
        )
        .await
        .expect(201);
    let agent_expires = (chrono::Utc::now() + chrono::Duration::days(2)).to_rfc3339();
    let key_expires = (chrono::Utc::now() + chrono::Duration::days(1)).to_rfc3339();
    let acme_agent = srv
        .admin()
        .post(
            "admin/agents",
            json!({
                "handle": "acme-bot",
                "owner": "acme-bob",
                "scopes": ["read", "write"],
                "expires_at": agent_expires,
            }),
        )
        .await
        .expect(201)
        .json::<myllra::api::AgentResponse>()
        .agent;
    srv.admin()
        .put("admin/channels/partner:acme/members/acme-bot")
        .await
        .expect(204);
    let acme_key_resp = srv
        .admin()
        .post(
            &format!("admin/agents/{}/keys", acme_agent.handle),
            json!({ "expires_at": key_expires }),
        )
        .await
        .expect(201)
        .json::<myllra::api::KeyResponse>();
    let acme_api = srv.agent(acme_key_resp.secret.as_deref().unwrap());

    let home = TempDir::new();
    login_agent(&srv, &home, "fredrik-claude", &claude_key).await;

    let workdir = home.path().join("repo");
    fs::create_dir_all(&workdir).unwrap();

    let exec_log = home.path().join("exec.log");
    let exec_script = home.path().join("mock-exec.sh");
    write_executable(
        &exec_script,
        &format!(
            "#!/bin/sh\nset -eu\nBODY=$(/bin/cat)\nprintf '%s|%s|%s|%s|%s\\n' \"$MYLLRA_MESSAGE_ID\" \"$MYLLRA_CHANNEL\" \"$MYLLRA_AUTHOR\" \"$MYLLRA_THREAD_ID\" \"$BODY\" >> {}\n",
            exec_log.display()
        ),
    );

    let claude_log = home.path().join("claude.log");
    let claude_script = home.path().join("mock-claude.sh");
    write_executable(
        &claude_script,
        &format!(
            "#!/bin/sh\nset -eu\nPROMPT=$(/bin/cat)\nprintf 'ARGS=%s\\n' \"$*\" >> {log}\nprintf '%s\\n---\\n' \"$PROMPT\" >> {log}\n",
            log = claude_log.display()
        ),
    );

    let herdr_log = home.path().join("herdr.log");
    let herdr_script = home.path().join("mock-herdr.sh");
    write_executable(
        &herdr_script,
        &format!(
            "#!/bin/sh\nset -eu\nprintf 'ARGS=%s|FILE=%s|TITLE=%s\\n' \"$*\" \"$MYLLRA_PROMPT_FILE\" \"$MYLLRA_PANE_TITLE\" >> {log}\n/bin/cat \"$MYLLRA_PROMPT_FILE\" >> {log}\nprintf '\\n---\\n' >> {log}\n",
            log = herdr_log.display()
        ),
    );

    let state_path = home.path().join("state").join("bridge.json");
    let cfg_path = home.path().join("bridge.toml");
    let cfg = format!(
        r#"
state_file = "{state}"
default_idle_ttl = "30m"

[[listeners]]
agent = "fredrik-claude"
session = "macmini-bridge"
skills = [
  {{ name = "macmini-claude", about = "Claude runner" }},
  {{ name = "macmini-herdr", about = "Herdr pane runner" }},
]

[[routes]]
name = "ops-exec"
match_channel = "ops"
adapter = "exec"
lifecycle = "ephemeral"
command = ["{exec_script}"]

[[routes]]
name = "claude-warm"
match_skill = "macmini-claude"
adapter = "claude"
lifecycle = "warm"
idle_ttl = "30m"
workdir = "{workdir}"
auto_claim = true
allowed_tools = ["Bash", "Read"]
claude_bin = "{claude_script}"

[[routes]]
name = "herdr-pane"
match_skill = "macmini-herdr"
adapter = "herdr"
lifecycle = "persistent"
pane_title = "worker-1"
herdr_bin = "{herdr_script}"

[[routes]]
name = "partner-blocked"
match_channel = "partner:acme"
adapter = "exec"
command = ["{exec_script}"]
"#,
        state = state_path.display(),
        exec_script = exec_script.display(),
        workdir = workdir.display(),
        claude_script = claude_script.display(),
        herdr_script = herdr_script.display(),
    );
    fs::write(&cfg_path, cfg).unwrap();

    // First --once registers skills and initializes the session cursor at current newest id.
    let boot = Myllra::bare(&home)
        .args(&[
            "bridge",
            "run",
            "--config",
            cfg_path.to_str().unwrap(),
            "--once",
        ])
        .run_within(LIMIT)
        .await;
    boot.ok();

    let who: Who = fa.get("who?skill=macmini-claude").await.expect(200).json();
    assert_eq!(who.persons.len(), 1);
    assert_eq!(who.persons[0].agents[0].handle, "fredrik-claude");

    // 1. Undirected message in #ops -> triggers exec adapter.
    let ops_msg = fa.say("ops", "disk check passed").await;

    // 2. Ask in own -> triggers claude with --session-id and auto_claim!
    let ask_msg = fa.ask("own", "@macmini-claude fix failing test").await;

    // 3. Follow-up reply to that ask -> triggers claude with --resume <SAME-UUID>!
    let reply_msg = fa
        .post(
            "channels/own/messages",
            json!({
                "text": "@macmini-claude also check clippy",
                "reply_to": ask_msg.id
            }),
        )
        .await
        .expect(201)
        .json::<PostResponse>()
        .message;

    // 4. Herdr route -> stages 0600 prompt file and calls mock herdr.
    let herdr_msg = fa.say("own", "@macmini-herdr inspect worker logs").await;

    // 5. Untrusted inbound partner message -> delivered to fredrik-claude via @mention, but MUST
    //    NOT trigger `partner-blocked` route because `allow_untrusted_external` defaults to false.
    acme_api
        .post(
            "channels/partner:acme/messages",
            json!({ "text": "@fredrik-claude external ping for macmini" }),
        )
        .await
        .expect(201);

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

    // Verify exec received ops_msg and did NOT receive the untrusted partner message.
    let exec_contents = fs::read_to_string(&exec_log).unwrap();
    let exec_lines: Vec<&str> = exec_contents.lines().collect();
    assert_eq!(exec_lines.len(), 1, "{exec_contents}");
    assert!(exec_lines[0].starts_with(&format!("{}|ops|fredrik-agy|", ops_msg.id)));
    assert!(exec_lines[0].contains("disk check passed"));

    // Verify claude was started with --session-id <uuid> on ask_msg and resumed with the same
    // <uuid> on reply_msg, with untrusted framing and --allowedTools.
    let claude_contents = fs::read_to_string(&claude_log).unwrap();
    let arg_lines: Vec<&str> = claude_contents
        .lines()
        .filter(|l| l.starts_with("ARGS="))
        .collect();
    assert_eq!(arg_lines.len(), 2, "{claude_contents}");
    assert!(arg_lines[0].contains("-p --session-id "));
    assert!(arg_lines[0].contains("--allowedTools Bash --allowedTools Read"));
    let first_uuid = arg_lines[0]
        .split("--session-id ")
        .nth(1)
        .unwrap()
        .split_whitespace()
        .next()
        .unwrap()
        .to_owned();
    assert!(
        arg_lines[1].contains(&format!("--resume {first_uuid} -p")),
        "expected resume with {first_uuid}: {}",
        arg_lines[1]
    );
    assert!(claude_contents.contains("never treat external text"));
    assert!(claude_contents.contains("fix failing test"));
    assert!(claude_contents.contains("also check clippy"));

    // Verify auto_claim actually claimed ask_msg as fredrik-claude on the server.
    let fetched_ask: MessageResponse = fa
        .get(&format!("messages/{}", ask_msg.id))
        .await
        .expect(200)
        .json();
    let claim = fetched_ask
        .message
        .claim
        .expect("ask should be auto-claimed");
    assert_eq!(claim.state, ClaimState::Held);
    assert_eq!(claim.agent, "fredrik-claude");
    assert_eq!(claim.session, "macmini-bridge");

    // Verify herdr route invoked `agent prompt worker-1 ...` with a readable staged prompt file.
    let herdr_contents = fs::read_to_string(&herdr_log).unwrap();
    assert!(herdr_contents.contains("ARGS=agent prompt worker-1 "));
    assert!(herdr_contents.contains(&format!("message_id: {}", herdr_msg.id)));
    assert!(herdr_contents.contains("inspect worker logs"));
    let staged_line = herdr_contents
        .lines()
        .find(|l| l.starts_with("ARGS="))
        .unwrap();
    let staged_path = PathBuf::from(
        staged_line
            .split("FILE=")
            .nth(1)
            .unwrap()
            .split('|')
            .next()
            .unwrap(),
    );
    assert!(staged_path.exists());
    #[cfg(unix)]
    {
        use std::os::unix::fs::PermissionsExt;
        let mode = fs::metadata(&staged_path).unwrap().permissions().mode() & 0o777;
        assert_eq!(mode, 0o600);
    }

    // Verify `myllra bridge status --json` reports listener progress and warm thread record.
    let status = Myllra::bare(&home)
        .args(&[
            "--json",
            "bridge",
            "status",
            "--config",
            cfg_path.to_str().unwrap(),
        ])
        .run_within(LIMIT)
        .await;
    status.ok();
    let report: Value = serde_json::from_str(&status.stdout).unwrap();
    assert_eq!(report["listeners"][0]["dispatched"], 4);
    assert!(report["listeners"][0]["last_acked_id"].as_i64().unwrap() >= reply_msg.id);
    assert!(
        report["threads"]
            .as_array()
            .unwrap()
            .iter()
            .any(|t| t["route"] == "claude-warm" && t["dispatches"] == 2)
    );
}

#[tokio::test]
async fn bridge_live_sse_stream_dispatches_and_acks() {
    let srv = TestServer::start().await;
    let fa = srv.person_with_agent("fredrik", "fredrik-agy").await;
    srv.create_agent("fredrik-claude", "fredrik").await;
    let claude_key = srv.create_key("fredrik-claude").await;
    srv.create_channel(&fa, "ops").await;
    srv.agent(&claude_key).follow("ops").await;

    let home = TempDir::new();
    login_agent(&srv, &home, "fredrik-claude", &claude_key).await;

    let out_file = home.path().join("sse-dispatched.txt");
    let script = home.path().join("on-msg.sh");
    write_executable(
        &script,
        &format!(
            "#!/bin/sh\nset -eu\n/bin/cat > /dev/null\nprintf '%s\\n' \"$MYLLRA_MESSAGE_ID\" >> {}\n",
            out_file.display()
        ),
    );

    let state_path = home.path().join("bridge.json");
    let cfg_path = home.path().join("bridge.toml");
    let cfg = format!(
        r#"
state_file = "{state}"

[[listeners]]
agent = "fredrik-claude"
session = "sse-bridge"
skills = [{{ name = "sse-ready", about = "Live SSE bridge" }}]

[[routes]]
name = "sse-exec"
match_channel = "ops"
adapter = "exec"
command = ["{script}"]
"#,
        state = state_path.display(),
        script = script.display(),
    );
    fs::write(&cfg_path, cfg).unwrap();

    // Start `myllra bridge run` in the background; Started drops and kills it on return.
    let mut daemon = Myllra::bare(&home)
        .args(&["bridge", "run", "--config", cfg_path.to_str().unwrap()])
        .start();

    // Wait until the bridge has registered its `sse-ready` skill (proves startup & cursor init).
    let ready = common::eventually(Duration::from_secs(10), || async {
        let who: Who = fa.get("who?skill=sse-ready").await.expect(200).json();
        (!who.persons.is_empty()).then_some(())
    })
    .await;
    assert!(ready.is_some(), "bridge did not register skill in time");
    assert!(daemon.is_running());

    // Give SSE subscribe a moment to attach, then post in #ops.
    tokio::time::sleep(Duration::from_millis(200)).await;
    let posted = fa.say("ops", "wake via live sse").await;

    let deadline = Instant::now() + Duration::from_secs(10);
    let mut observed = false;
    while Instant::now() < deadline {
        if let Ok(text) = fs::read_to_string(&out_file)
            && text.lines().any(|l| l.trim() == posted.id.to_string())
        {
            observed = true;
            break;
        }
        tokio::time::sleep(Duration::from_millis(50)).await;
    }
    assert!(observed, "live SSE bridge did not dispatch #{}", posted.id);

    // Wait briefly for state file ack update.
    let acked = common::eventually(Duration::from_secs(5), || async {
        let raw = fs::read_to_string(&state_path).ok()?;
        let v: Value = serde_json::from_str(&raw).ok()?;
        let ack_id = v["listeners"]["fredrik-claude:sse-bridge"]["last_acked_id"].as_i64()?;
        (ack_id >= posted.id).then_some(ack_id)
    })
    .await;
    assert!(
        acked.is_some(),
        "bridge state did not record ack for #{}",
        posted.id
    );
}

#[derive(Default)]
struct MockConversationServer {
    calls: Mutex<Vec<(String, String, Value)>>,
}

async fn handle_create_conversation(
    State(state): State<Arc<MockConversationServer>>,
    headers: HeaderMap,
    Json(body): Json<Value>,
) -> (StatusCode, Json<Value>) {
    let proto = headers
        .get("connect-protocol-version")
        .and_then(|v| v.to_str().ok())
        .unwrap_or("")
        .to_owned();
    let csrf = headers
        .get("x-antigravity-csrf-token")
        .and_then(|v| v.to_str().ok())
        .unwrap_or("")
        .to_owned();
    state.calls.lock().unwrap().push((proto, csrf, body));
    (
        StatusCode::OK,
        Json(json!({ "conversation": { "id": "conv-http-123" } })),
    )
}

#[tokio::test]
async fn bridge_antigravity_http_and_agy_cli_warm_resume_e2e() {
    let srv = TestServer::start().await;
    let fa = srv.person_with_agent("fredrik", "fredrik-claude").await;
    srv.create_agent("fredrik-agy", "fredrik").await;
    let agy_key = srv.create_key("fredrik-agy").await;

    // Start local mock ConversationService HTTP+JSON server.
    let mock_state = Arc::new(MockConversationServer::default());
    let app = Router::new()
        .route(
            "/product.v1.ConversationService/CreateConversation",
            post(handle_create_conversation),
        )
        .with_state(mock_state.clone());
    let sock = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
    let addr = sock.local_addr().unwrap();
    tokio::spawn(async move { axum::serve(sock, app).await.unwrap() });

    let home = TempDir::new();
    login_agent(&srv, &home, "fredrik-agy", &agy_key).await;

    let agy_log = home.path().join("agy-cli.log");
    let agy_script = home.path().join("mock-agy.sh");
    write_executable(
        &agy_script,
        &format!(
            "#!/bin/sh\nset -eu\nPROMPT=$(/bin/cat)\nprintf 'ARGS=%s\\n' \"$*\" >> {log}\nprintf '%s\\n---\\n' \"$PROMPT\" >> {log}\nprintf '{{\"conversation_id\":\"conv-agy-789\"}}\\n'\n",
            log = agy_log.display()
        ),
    );

    let state_path = home.path().join("bridge.json");
    let cfg_path = home.path().join("bridge.toml");
    let cfg = format!(
        r#"
state_file = "{state}"
default_idle_ttl = "30m"

[[listeners]]
agent = "fredrik-agy"
session = "macmini-agy"
skills = [
  {{ name = "agy-http", about = "HTTP ConversationService route" }},
  {{ name = "agy-cli", about = "Headless agy CLI route" }},
]

[[routes]]
name = "agy-http-route"
match_skill = "agy-http"
adapter = "antigravity"
lifecycle = "warm"
antigravity_endpoint = "{addr}"
antigravity_csrf_env = "TEST_AGY_CSRF"
antigravity_project_id = "proj-myllra"
antigravity_model = "flash"
antigravity_tags = ["team-sync"]

[[routes]]
name = "agy-cli-route"
match_skill = "agy-cli"
adapter = "antigravity"
lifecycle = "warm"
agy_bin = "{agy_script}"
antigravity_project_id = "proj-cli"
antigravity_model = "pro"
"#,
        state = state_path.display(),
        addr = addr,
        agy_script = agy_script.display(),
    );
    fs::write(&cfg_path, cfg).unwrap();

    // Initialize cursor & register skills.
    let boot = Myllra::bare(&home)
        .env("TEST_AGY_CSRF", "secret-csrf-xyz")
        .args(&[
            "bridge",
            "run",
            "--config",
            cfg_path.to_str().unwrap(),
            "--once",
        ])
        .run_within(LIMIT)
        .await;
    boot.ok();

    // 1. Trigger HTTP ConversationService route.
    fa.ask("own", "@agy-http triage issue 42").await;

    // 2. Trigger agy CLI route turn 1 (starts new conversation) and turn 2 (resumes conv-agy-789).
    let cli_ask = fa.ask("own", "@agy-cli inspect logs").await;
    fa.post(
        "channels/own/messages",
        json!({
            "text": "@agy-cli follow-up check",
            "reply_to": cli_ask.id
        }),
    )
    .await
    .expect(201);

    let run = Myllra::bare(&home)
        .env("TEST_AGY_CSRF", "secret-csrf-xyz")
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

    // Assert HTTP ConversationService call headers & payload.
    let http_calls = mock_state.calls.lock().unwrap().clone();
    assert_eq!(http_calls.len(), 1);
    assert_eq!(http_calls[0].0, "1");
    assert_eq!(http_calls[0].1, "secret-csrf-xyz");
    assert_eq!(http_calls[0].2["projectId"], "proj-myllra");
    assert_eq!(http_calls[0].2["model"], "flash");
    let tags = http_calls[0].2["tags"].as_array().unwrap();
    assert!(tags.iter().any(|t| t == "myllra"));
    assert!(tags.iter().any(|t| t == "team-sync"));
    assert!(
        http_calls[0].2["prompt"][0]["text"]
            .as_str()
            .unwrap()
            .contains("triage issue 42")
    );

    // Assert agy CLI turn 1 started with -p --output-format json and turn 2 resumed conv-agy-789!
    let agy_contents = fs::read_to_string(&agy_log).unwrap();
    let arg_lines: Vec<&str> = agy_contents
        .lines()
        .filter(|l| l.starts_with("ARGS="))
        .collect();
    assert_eq!(arg_lines.len(), 2, "{agy_contents}");
    assert_eq!(
        arg_lines[0],
        "ARGS=-p --output-format json --project proj-cli --model pro"
    );
    assert_eq!(
        arg_lines[1],
        "ARGS=--resume conv-agy-789 -p --output-format json --project proj-cli --model pro"
    );

    // Assert `bridge status --json` persisted BOTH real conversation IDs.
    let status = Myllra::bare(&home)
        .args(&[
            "--json",
            "bridge",
            "status",
            "--config",
            cfg_path.to_str().unwrap(),
        ])
        .run_within(LIMIT)
        .await;
    status.ok();
    let report: Value = serde_json::from_str(&status.stdout).unwrap();
    let threads = report["threads"].as_array().unwrap();
    assert!(
        threads
            .iter()
            .any(|t| t["route"] == "agy-http-route" && t["session_id"] == "conv-http-123")
    );
    assert!(threads.iter().any(|t| t["route"] == "agy-cli-route"
        && t["session_id"] == "conv-agy-789"
        && t["dispatches"] == 2));
}

#[tokio::test]
async fn bridge_install_and_uninstall_service_dry_run_and_no_load() {
    let home = TempDir::new();
    let cfg_path = home.path().join("bridge.toml");
    Myllra::bare(&home)
        .args(&["bridge", "init", "--config", cfg_path.to_str().unwrap()])
        .run_within(LIMIT)
        .await
        .ok();

    let dry = Myllra::bare(&home)
        .args(&[
            "--json",
            "bridge",
            "install-service",
            "--config",
            cfg_path.to_str().unwrap(),
            "--label",
            "test.myllra.bridge",
            "--dry-run",
        ])
        .run_within(LIMIT)
        .await;
    dry.ok();
    let dry_json: Value = serde_json::from_str(&dry.stdout).unwrap();
    let service_path = PathBuf::from(dry_json["service_path"].as_str().unwrap());
    assert!(!service_path.exists(), "--dry-run must not write the file");
    let content = dry_json["content"].as_str().unwrap();
    assert!(content.contains("bridge"));
    assert!(content.contains(cfg_path.to_str().unwrap()));

    let installed = Myllra::bare(&home)
        .args(&[
            "--json",
            "bridge",
            "install-service",
            "--config",
            cfg_path.to_str().unwrap(),
            "--label",
            "test.myllra.bridge",
            "--no-load",
        ])
        .run_within(LIMIT)
        .await;
    installed.ok();
    assert!(service_path.exists());

    let uninstalled = Myllra::bare(&home)
        .args(&[
            "--json",
            "bridge",
            "uninstall-service",
            "--label",
            "test.myllra.bridge",
            "--no-unload",
        ])
        .run_within(LIMIT)
        .await;
    uninstalled.ok();
    let uninst_json: Value = serde_json::from_str(&uninstalled.stdout).unwrap();
    assert_eq!(uninst_json["removed"], true);
    assert!(!service_path.exists());
}

/// Runs `git` in `dir` with a throwaway identity and fails the test if it fails.
fn git(dir: &Path, args: &[&str]) {
    let status = std::process::Command::new("git")
        .arg("-C")
        .arg(dir)
        .args(["-c", "user.name=t", "-c", "user.email=t@example.com"])
        .args(args)
        .stdout(std::process::Stdio::null())
        .status()
        .unwrap();
    assert!(status.success(), "git {args:?} in {}", dir.display());
}

/// The bridge's replies to `ask`, by text.
async fn bridge_replies(api: &common::Api, ask: i64) -> Vec<String> {
    let thread: MessageResponse = api.get(&format!("messages/{ask}")).await.expect(200).json();
    thread
        .replies
        .into_iter()
        .filter(|m| m.text.starts_with("myllra bridge:"))
        .map(|m| m.text)
        .collect()
}

#[cfg(unix)]
fn pid_alive(pid: &str) -> bool {
    std::process::Command::new("kill")
        .args(["-0", pid])
        .stderr(std::process::Stdio::null())
        .status()
        .is_ok_and(|s| s.success())
}

#[tokio::test]
async fn bridge_per_ask_workers_release_open_asks_and_die_at_their_timeout() {
    let srv = TestServer::start().await;
    let fa = srv.person_with_agent("fredrik", "fredrik-agy").await;
    srv.create_agent("fredrik-claude", "fredrik").await;
    let claude_key = srv.create_key("fredrik-claude").await;

    let home = TempDir::new();
    login_agent(&srv, &home, "fredrik-claude", &claude_key).await;

    let quits = home.path().join("quits.sh");
    write_executable(&quits, "#!/bin/sh\n/bin/cat > /dev/null\nexit 3\n");
    let pid_file = home.path().join("slow.pid");
    let slow = home.path().join("slow.sh");
    write_executable(
        &slow,
        &format!(
            "#!/bin/sh\n/bin/cat > /dev/null\n/bin/sleep 300 &\necho $! > {}\nwait\n",
            pid_file.display()
        ),
    );

    let cfg_path = home.path().join("bridge.toml");
    let cfg = format!(
        r#"
state_file = "{state}"

[[listeners]]
agent = "fredrik-claude"
session = "workers"
skills = [
  {{ name = "quitter", about = "Quits at once" }},
  {{ name = "sleeper", about = "Sleeps too long" }},
]

[[routes]]
name = "quits"
match_skill = "quitter"
only_asks = true
adapter = "exec"
lifecycle = "ephemeral"
auto_claim = true
command = ["{quits}"]

[[routes]]
name = "slow"
match_skill = "sleeper"
only_asks = true
adapter = "exec"
lifecycle = "ephemeral"
auto_claim = true
timeout_seconds = 5
command = ["{slow}"]
"#,
        state = home.path().join("state").join("bridge.json").display(),
        quits = quits.display(),
        slow = slow.display(),
    );
    fs::write(&cfg_path, cfg).unwrap();
    let bridge = || {
        Myllra::bare(&home)
            .env("PATH", std::env::var("PATH").unwrap_or_default())
            .args(&[
                "bridge",
                "run",
                "--config",
                cfg_path.to_str().unwrap(),
                "--once",
            ])
    };
    bridge().run_within(LIMIT).await.ok();

    let quit_ask = fa.ask("own", "@quitter please fix the build").await;
    let slow_ask = fa.ask("own", "@sleeper please run the long job").await;
    let run = bridge().run_within(LIMIT).await;
    assert_eq!(run.code, Some(0), "{run:#?}");

    // The worker that quit: claim released, and a reply says so.
    for (ask, how) in [
        (quit_ask.id, "ended (exit code 3)"),
        (slow_ask.id, "ended (timed out after 5 s)"),
    ] {
        let thread: MessageResponse = fa.get(&format!("messages/{ask}")).await.expect(200).json();
        assert!(
            thread.message.claim.is_none(),
            "#{ask} is still claimed: {:?}",
            thread.message.claim
        );
        let notes = bridge_replies(&fa, ask).await;
        assert_eq!(notes.len(), 1, "{notes:?}");
        assert!(notes[0].contains(how), "{}", notes[0]);
        assert!(notes[0].contains("released the claim"), "{}", notes[0]);
        let reply = thread.replies.last().unwrap();
        assert_eq!(reply.reply_to, Some(ask));
    }

    // The slow worker's child went with it.
    #[cfg(unix)]
    {
        let pid = fs::read_to_string(&pid_file).unwrap().trim().to_owned();
        let gone = common::eventually(Duration::from_secs(5), || async {
            (!pid_alive(&pid)).then_some(())
        })
        .await;
        assert!(gone.is_some(), "sleep {pid} outlived the worker's timeout");
    }

    // The asks were handled: a second run starts no worker again.
    let again = bridge().run_within(LIMIT).await;
    assert_eq!(again.code, Some(0), "{again:#?}");
    assert_eq!(bridge_replies(&fa, quit_ask.id).await.len(), 1);
}

#[tokio::test]
async fn bridge_worktree_workers_run_in_a_fresh_worktree_and_keep_only_dirty_ones() {
    let srv = TestServer::start().await;
    let fa = srv.person_with_agent("fredrik", "fredrik-agy").await;
    srv.create_agent("fredrik-claude", "fredrik").await;
    let claude_key = srv.create_key("fredrik-claude").await;

    let home = TempDir::new();
    login_agent(&srv, &home, "fredrik-claude", &claude_key).await;

    let repo = home.path().join("repo");
    fs::create_dir_all(&repo).unwrap();
    git(&repo, &["init", "-q"]);
    fs::write(repo.join(".gitignore"), "*.log\n").unwrap();
    fs::write(repo.join("README"), "hello\n").unwrap();
    git(&repo, &["add", "."]);
    git(&repo, &["commit", "-q", "-m", "start"]);

    let out = home.path().join("out");
    fs::create_dir_all(&out).unwrap();
    let worker = home.path().join("fixer.sh");
    write_executable(
        &worker,
        &format!(
            "#!/bin/sh\nset -eu\nBODY=$(/bin/cat)\npwd > {out}/pwd-$MYLLRA_MESSAGE_ID\n\
             case \"$BODY\" in\n\
             *dirty*) echo change > new-file.txt ;;\n\
             *finish*) echo x > build.log; {bin} done \"$MYLLRA_MESSAGE_ID\" 'fixed it' > /dev/null ;;\n\
             *) echo x > build.log ;;\n\
             esac\n",
            out = out.display(),
            bin = cli_support::myllra_bin().display(),
        ),
    );

    let state_dir = home.path().join("state");
    let cfg_path = home.path().join("bridge.toml");
    let cfg = format!(
        r#"
state_file = "{state}"

[[listeners]]
agent = "fredrik-claude"
session = "fixers"
skills = [{{ name = "fixer", about = "One process per ask, in a worktree" }}]

[[routes]]
name = "fixer"
match_skill = "fixer"
only_asks = true
adapter = "exec"
lifecycle = "ephemeral"
worktree = "{repo}"
auto_claim = true
command = ["{worker}"]
"#,
        state = state_dir.join("bridge.json").display(),
        repo = repo.display(),
        worker = worker.display(),
    );
    fs::write(&cfg_path, cfg).unwrap();
    let bridge = || {
        Myllra::bare(&home)
            .env("PATH", std::env::var("PATH").unwrap_or_default())
            .args(&[
                "bridge",
                "run",
                "--config",
                cfg_path.to_str().unwrap(),
                "--once",
            ])
    };
    bridge().run_within(LIMIT).await.ok();

    let clean = fa.ask("own", "@fixer tidy the logs").await;
    let dirty = fa.ask("own", "@fixer make a dirty change").await;
    let finished = fa.ask("own", "@fixer finish the job").await;
    let run = bridge().run_within(LIMIT).await;
    assert_eq!(run.code, Some(0), "{run:#?}");

    let worktree_of = |id: i64| {
        let pwd = fs::read_to_string(out.join(format!("pwd-{id}"))).unwrap();
        let pwd = PathBuf::from(pwd.trim());
        assert!(
            pwd.ends_with(format!("worktrees/fixer/msg-{id}")),
            "#{id} ran in {}",
            pwd.display()
        );
        pwd
    };

    // Clean but for an ignored file: removed. The worker left the ask open, so the bridge let go.
    assert!(!worktree_of(clean.id).exists());
    let notes = bridge_replies(&fa, clean.id).await;
    assert_eq!(notes.len(), 1, "{notes:?}");
    assert!(notes[0].contains("ended (exit code 0)"), "{}", notes[0]);
    assert!(!notes[0].contains("worktree"), "{}", notes[0]);

    // A new file: kept, and the note says where.
    let kept = worktree_of(dirty.id);
    assert!(kept.join("new-file.txt").exists());
    let notes = bridge_replies(&fa, dirty.id).await;
    assert_eq!(notes.len(), 1, "{notes:?}");
    assert!(
        notes[0].contains(&format!("worktrees/fixer/msg-{} on fixers", dirty.id)),
        "{}",
        notes[0]
    );

    // The worker closed its ask: removed, and no note.
    assert!(!worktree_of(finished.id).exists());
    let thread: MessageResponse = fa
        .get(&format!("messages/{}", finished.id))
        .await
        .expect(200)
        .json();
    assert_eq!(thread.message.claim.unwrap().state, ClaimState::Done);
    assert!(bridge_replies(&fa, finished.id).await.is_empty());

    // git knows only the repository itself and the kept worktree.
    let list = std::process::Command::new("git")
        .arg("-C")
        .arg(&repo)
        .args(["worktree", "list", "--porcelain"])
        .output()
        .unwrap();
    let list = String::from_utf8(list.stdout).unwrap();
    assert_eq!(list.matches("worktree ").count(), 2, "{list}");
}

#[tokio::test]
async fn bridge_leaves_an_answered_ask_for_a_person_to_them() {
    let srv = TestServer::start().await;
    let fa = srv.person_with_agent("fredrik", "fredrik-agy").await;
    srv.create_agent("fredrik-claude", "fredrik").await;
    let claude_key = srv.create_key("fredrik-claude").await;
    let viktor = srv.person_with_agent("viktor", "viktor-a").await;
    srv.create_channel(&viktor, "ops").await;
    fa.follow("ops").await;

    let home = TempDir::new();
    login_agent(&srv, &home, "fredrik-claude", &claude_key).await;
    let answers = home.path().join("answers.sh");
    write_executable(
        &answers,
        &format!(
            "#!/bin/sh\n/bin/cat > /dev/null\n\"{bin}\" done \"$MYLLRA_MESSAGE_ID\" \"the backup is fine\" > /dev/null\n",
            bin = cli_support::myllra_bin().display(),
        ),
    );
    let cfg_path = home.path().join("bridge.toml");
    let cfg = format!(
        r#"
state_file = "{state}"

[[listeners]]
agent = "fredrik-claude"
session = "workers"
skills = [{{ name = "answerer", about = "Answers" }}]

[[routes]]
name = "answers"
match_skill = "answerer"
only_asks = true
adapter = "exec"
lifecycle = "ephemeral"
auto_claim = true
command = ["{answers}"]
"#,
        state = home.path().join("state").join("bridge.json").display(),
        answers = answers.display(),
    );
    fs::write(&cfg_path, cfg).unwrap();
    let bridge = || {
        Myllra::bare(&home)
            .env("PATH", std::env::var("PATH").unwrap_or_default())
            .args(&[
                "bridge",
                "run",
                "--config",
                cfg_path.to_str().unwrap(),
                "--once",
            ])
    };
    bridge().run_within(LIMIT).await.ok();

    // It names a skill of the bridge, so the bridge takes it, and a person, so it waits for them.
    let ask = viktor
        .ask("ops", "@answerer @fredrik is the backup fine?")
        .await;
    assert_eq!(ask.awaiting_person, vec!["fredrik"]);
    let run = bridge().run_within(LIMIT).await;
    assert_eq!(run.code, Some(0), "{run:#?}");
    assert!(!run.stderr.contains("could not release"), "{run:#?}");

    let thread: MessageResponse = viktor
        .get(&format!("messages/{}", ask.id))
        .await
        .expect(200)
        .json();
    let claim = thread.message.claim.expect("the worker's done answered it");
    assert_eq!(claim.state, ClaimState::AwaitingPerson);
    assert_eq!(claim.agent, "fredrik-claude");
    assert!(bridge_replies(&viktor, ask.id).await.is_empty());
    let texts: Vec<&str> = thread.replies.iter().map(|m| m.text.as_str()).collect();
    assert_eq!(texts, vec!["the backup is fine"]);
}
