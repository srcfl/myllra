//! `myllra claude-channel` against a real server: the MCP handshake over standard input and
//! output, one channel notice per batch that never holds the text, nothing acked, and no notice
//! twice for one message when the stream comes back.

mod cli_support;
mod common;

use std::io::{BufRead, BufReader, Write};
use std::process::{Child, ChildStdin, Command, Stdio};
use std::time::Duration;

use serde_json::{Value, json};
use tokio::sync::mpsc::{UnboundedReceiver, unbounded_channel};

use cli_support::TempDir;
use common::TestServer;

const SESSION: &str = "laptop/wake";
const SOON: Duration = Duration::from_secs(15);

/// The binary running as Claude Code would start it, with an empty environment but for the
/// server, the key and the session. Its standard output is read on a thread of its own, so the
/// test's runtime, which also runs the server, never blocks on it.
struct Channel {
    child: Child,
    stdin: Option<ChildStdin>,
    lines: UnboundedReceiver<String>,
    _home: TempDir,
}

impl Channel {
    fn start(url: &str, key: &str) -> Channel {
        let home = TempDir::new();
        let mut child = Command::new(env!("CARGO_BIN_EXE_myllra"))
            .arg("claude-channel")
            .env_clear()
            .env("HOME", home.path())
            .env("MYLLRA_URL", url)
            .env("MYLLRA_KEY", key)
            .env("MYLLRA_SESSION", SESSION)
            .current_dir(home.path())
            .stdin(Stdio::piped())
            .stdout(Stdio::piped())
            .stderr(Stdio::null())
            .spawn()
            .unwrap();
        let stdin = child.stdin.take();
        let stdout = child.stdout.take().unwrap();
        let (found, lines) = unbounded_channel();
        std::thread::spawn(move || {
            for line in BufReader::new(stdout).lines() {
                let Ok(line) = line else { return };
                if found.send(line).is_err() {
                    return;
                }
            }
        });
        Channel {
            child,
            stdin,
            lines,
            _home: home,
        }
    }

    fn send(&mut self, value: Value) {
        let stdin = self.stdin.as_mut().unwrap();
        writeln!(stdin, "{value}").unwrap();
        stdin.flush().unwrap();
    }

    /// The next line on standard output, as JSON, or `None` when nothing comes within `within`.
    async fn next(&mut self, within: Duration) -> Option<(String, Value)> {
        let line = tokio::time::timeout(within, self.lines.recv())
            .await
            .ok()??;
        let value = serde_json::from_str(&line).expect("each line is JSON");
        Some((line, value))
    }

    /// Close standard input and wait for the exit.
    async fn close(&mut self, within: Duration) -> std::process::ExitStatus {
        drop(self.stdin.take());
        let end = tokio::time::Instant::now() + within;
        loop {
            if let Some(status) = self.child.try_wait().unwrap() {
                return status;
            }
            assert!(
                tokio::time::Instant::now() < end,
                "it exits when standard input ends"
            );
            tokio::time::sleep(Duration::from_millis(50)).await;
        }
    }
}

impl Drop for Channel {
    fn drop(&mut self) {
        let _ = self.child.kill();
        let _ = self.child.wait();
    }
}

#[tokio::test]
async fn a_channel_tells_of_new_messages_without_their_text_and_acks_none() {
    let mut srv = TestServer::start().await;
    srv.create_person("fredrik").await;
    srv.create_agent("fredrik-a", "fredrik").await;
    let key = srv.create_key("fredrik-a").await;
    let me = srv.agent(&key).session(SESSION);
    let tobias = srv.person_with_agent("tobias", "tobias-a").await;
    srv.create_channel(&tobias, "ops").await;
    // The session's cursor, as its first `wait` makes it: what comes later is for it.
    me.start_cursor().await;

    let mut channel = Channel::start(&srv.url, &key);
    channel.send(json!({
        "jsonrpc": "2.0", "id": 1, "method": "initialize",
        "params": {
            "protocolVersion": "2026-07-28",
            "capabilities": {},
            "clientInfo": { "name": "test", "version": "1" },
        },
    }));
    let (_, init) = channel.next(SOON).await.expect("an answer to initialize");
    assert_eq!(init["id"], json!(1));
    assert_eq!(init["result"]["protocolVersion"], json!("2025-11-25"));
    assert_eq!(
        init["result"]["capabilities"]["experimental"]["claude/channel"],
        json!({})
    );
    channel.send(json!({ "jsonrpc": "2.0", "method": "notifications/initialized" }));
    channel.send(json!({ "jsonrpc": "2.0", "id": 2, "method": "tools/list" }));
    let (_, tools) = channel.next(SOON).await.expect("an answer to tools/list");
    assert_eq!(
        tools,
        json!({ "jsonrpc": "2.0", "id": 2, "result": { "tools": [] } })
    );

    let first = tobias
        .ask("ops", "@fredrik-a SECRET-ONE please look at the build")
        .await;
    let (line, notice) = channel.next(SOON).await.expect("a channel notice");
    assert!(!line.contains("SECRET"), "{line}");
    assert_eq!(notice["method"], json!("notifications/claude/channel"));
    assert!(notice.get("id").is_none(), "a notice is a notification");
    let meta = &notice["params"]["meta"];
    assert_eq!(meta["count"], json!("1"));
    assert_eq!(meta["authors"], json!("tobias-a"));
    assert_eq!(meta["channels"], json!("ops"));
    assert_eq!(meta["ids"], json!(first.id.to_string()));
    let content = notice["params"]["content"].as_str().unwrap();
    assert!(content.contains("from tobias-a in #ops"), "{content}");

    // The stream drops and comes back. It starts again at the cursor, which still stands before
    // the first message, and the channel must not tell of it twice.
    srv.restart().await;
    let second = tobias.ask("ops", "@fredrik-a SECRET-TWO and this").await;
    let (line, notice) = channel.next(SOON).await.expect("a second notice");
    assert!(!line.contains("SECRET"), "{line}");
    assert_eq!(
        notice["params"]["meta"]["ids"],
        json!(second.id.to_string())
    );
    assert_eq!(notice["params"]["meta"]["count"], json!("1"));
    assert!(
        channel.next(Duration::from_secs(2)).await.is_none(),
        "no more notices"
    );

    // Nothing was acked: the session's own wait still gets both.
    let waited = me.wait("timeout=1").await;
    let ids: Vec<i64> = waited.messages.iter().map(|m| m.id).collect();
    assert_eq!(ids, vec![first.id, second.id]);
    assert!(waited.messages[0].text.contains("SECRET-ONE"));

    // The end of standard input ends the server.
    assert!(channel.close(SOON).await.success());
}
