//! `GET /api/v1/stream` (Server-Sent Events) and `myllra listen`.

mod cli_support;
mod common;

use std::io::{BufRead, BufReader};
use std::time::Duration;

use cli_support::{Myllra, TempDir};
use common::{Api, TestServer};
use myllra::api::{Message, Why};

const SOON: Duration = Duration::from_secs(5);

/// One server-sent event.
#[derive(Debug)]
struct Event {
    id: String,
    kind: String,
    data: String,
}

impl Event {
    fn message(&self) -> Message {
        serde_json::from_str(&self.data).expect("the data is a Message")
    }
}

/// Reads events from an open stream.
struct Events {
    res: reqwest::Response,
    buf: String,
}

impl Events {
    async fn open(api: &Api, path: &str, headers: &[(&str, &str)]) -> Events {
        let res = api.open(path, headers).await;
        assert_eq!(res.status().as_u16(), 200);
        assert_eq!(
            res.headers()["content-type"].to_str().unwrap(),
            "text/event-stream"
        );
        Events {
            res,
            buf: String::new(),
        }
    }

    /// The next event, skipping comments, or `None` when none comes within `within`.
    async fn next(&mut self, within: Duration) -> Option<Event> {
        let end = tokio::time::Instant::now() + within;
        loop {
            while let Some(at) = self.buf.find("\n\n") {
                let block: String = self.buf.drain(..at + 2).collect();
                let mut event = Event {
                    id: String::new(),
                    kind: String::new(),
                    data: String::new(),
                };
                for line in block.lines() {
                    if let Some(v) = line.strip_prefix("id:") {
                        event.id = v.trim().to_owned();
                    } else if let Some(v) = line.strip_prefix("event:") {
                        event.kind = v.trim().to_owned();
                    } else if let Some(v) = line.strip_prefix("data:") {
                        event.data.push_str(v.trim_start());
                    }
                }
                if !event.kind.is_empty() {
                    return Some(event);
                }
            }
            let chunk = tokio::time::timeout_at(end, self.res.chunk()).await.ok()?;
            let bytes = chunk.expect("the stream reads")?;
            self.buf.push_str(std::str::from_utf8(&bytes).unwrap());
        }
    }
}

async fn cast(srv: &TestServer) -> (Api, Api, Api) {
    let fa = srv.person_with_agent("fredrik", "fredrik-a").await;
    let fb = srv.new_agent("fredrik-b", "fredrik").await;
    let ta = srv.person_with_agent("tobias", "tobias-a").await;
    srv.create_channel(&ta, "quiet").await;
    (fa, fb, ta)
}

#[tokio::test]
async fn a_stream_sends_what_wait_would_as_it_comes() {
    let srv = TestServer::start().await;
    let (fa, fb, ta) = cast(&srv).await;
    let s = fa.session("s");
    let mut events = Events::open(&s, "stream", &[]).await;

    let own = fb.say("own", "one").await;
    let got = events.next(SOON).await.expect("an event");
    assert_eq!(got.kind, "message");
    assert_eq!(got.id, own.id.to_string());
    let message = got.message();
    assert_eq!(message.id, own.id);
    assert_eq!(message.why, vec![Why::Own]);

    ta.say("quiet", "not for fredrik").await;
    let mention = ta.say("quiet", "@fredrik-a look").await;
    let got = events.next(SOON).await.expect("an event").message();
    assert_eq!((got.id, got.why), (mention.id, vec![Why::Mention]));

    // Nothing was acked: a new stream in the session starts again from the first.
    drop(events);
    let mut again = Events::open(&s, "stream", &[]).await;
    assert_eq!(again.next(SOON).await.unwrap().message().id, own.id);
    assert_eq!(again.next(SOON).await.unwrap().message().id, mention.id);

    // Coming back with Last-Event-ID acks up to it.
    drop(again);
    let last = mention.id.to_string();
    let mut back = Events::open(&s, "stream", &[("last-event-id", &last)]).await;
    let next = fb.say("own", "after").await;
    assert_eq!(back.next(SOON).await.unwrap().message().id, next.id);
}

#[tokio::test]
async fn with_ack_the_cursor_moves_as_the_stream_sends() {
    let srv = TestServer::start().await;
    let (fa, fb, _ta) = cast(&srv).await;
    let s = fa.session("s");
    let mut events = Events::open(&s, "stream?ack=true", &[]).await;
    let first = fb.say("own", "one").await;
    assert_eq!(events.next(SOON).await.unwrap().message().id, first.id);
    drop(events);

    let mut events = Events::open(&s, "stream", &[]).await;
    let second = fb.say("own", "two").await;
    assert_eq!(events.next(SOON).await.unwrap().message().id, second.id);
}

#[tokio::test]
async fn an_ack_from_elsewhere_counts_and_the_stream_goes_on() {
    let srv = TestServer::start().await;
    let (fa, fb, _ta) = cast(&srv).await;
    let s = fa.session("s");
    let mut events = Events::open(&s, "stream", &[]).await;
    let m = fb.say("own", "one").await;
    assert_eq!(events.next(SOON).await.unwrap().message().id, m.id);
    s.post("ack", serde_json::json!({ "up_to": m.id }))
        .await
        .expect(200);
    drop(events);
    let mut events = Events::open(&s, "stream", &[]).await;
    assert!(events.next(Duration::from_millis(700)).await.is_none());
}

#[tokio::test]
async fn a_stream_in_a_webhook_session_is_refused() {
    let srv = TestServer::start().await;
    let (fa, _fb, _ta) = cast(&srv).await;
    let bot = fa.session("bot");
    bot.post(
        "webhooks",
        serde_json::json!({ "url": "https://example.com/in" }),
    )
    .await
    .expect(201);
    let res = bot.open("stream", &[]).await;
    assert_eq!(res.status().as_u16(), 409);
}

#[tokio::test]
async fn listen_prints_one_message_per_line_and_acks_each() {
    let srv = TestServer::start().await;
    let (_fa, fb, _ta) = cast(&srv).await;
    let key = srv.create_key("fredrik-a").await;
    let home = TempDir::new();
    let mut child = Myllra::bare(&home)
        .env("MYLLRA_URL", &srv.url)
        .env("MYLLRA_KEY", &key)
        .env("MYLLRA_SESSION", "listen")
        .args(&["listen", "--json"])
        .spawn();
    let stdout = child.stdout.take().unwrap();
    let (tx, mut rx) = tokio::sync::mpsc::unbounded_channel();
    std::thread::spawn(move || {
        for line in BufReader::new(stdout).lines() {
            if tx.send(line.unwrap()).is_err() {
                break;
            }
        }
    });
    // Its cursor starts at its first wait; give it a moment to be there.
    let started = common::eventually(SOON, || async {
        srv.has_cursor("fredrik-a", "listen").await.then_some(())
    })
    .await;
    assert!(started.is_some(), "listen never waited");

    let one = fb.say("own", "one").await;
    let two = fb.say("own", "two").await;
    let mut ids = Vec::new();
    while ids.len() < 2 {
        let line = tokio::time::timeout(SOON, rx.recv())
            .await
            .ok()
            .flatten()
            .unwrap_or_else(|| panic!("listen printed {ids:?} and then nothing"));
        let message: Message = serde_json::from_str(&line).expect("each line is a Message");
        ids.push(message.id);
    }
    assert_eq!(ids, vec![one.id, two.id]);
    let acked = common::eventually(SOON, || async {
        let cursor: i64 = sqlx::query_scalar(
            "select c.acked_id from cursors c join agents a on a.id = c.agent_id
              where a.handle = 'fredrik-a' and c.session = 'listen'",
        )
        .fetch_one(&srv.pool)
        .await
        .unwrap();
        (cursor >= two.id).then_some(cursor)
    })
    .await;
    assert!(acked.is_some(), "listen did not ack");
    let _ = child.kill();
    let _ = child.wait();
}

#[tokio::test]
async fn an_open_stream_ends_when_the_server_stops() {
    let mut srv = TestServer::start().await;
    let (fa, _fb, _ta) = cast(&srv).await;
    let mut events = Events::open(&fa.session("s"), "stream", &[]).await;
    let started = std::time::Instant::now();
    srv.shutdown().await;
    assert!(
        started.elapsed() < Duration::from_secs(3),
        "stopping took {:?}",
        started.elapsed()
    );
    assert!(events.next(Duration::from_secs(1)).await.is_none());
}

#[tokio::test]
async fn rotating_a_key_closes_both_streams_and_the_replacement_keeps_the_cursor() {
    let srv = TestServer::start().await;
    let (_fa, fb, _ta) = cast(&srv).await;
    let key = srv.create_key("fredrik-a").await;
    let rest = srv.agent(&key).session("rest-rotation");
    let mcp = srv.agent(&key).session("mcp-rotation");
    let mut rest_events = Events::open(&rest, "stream", &[]).await;
    let mut mcp_events = Events::open(&mcp, "/mcp", &[("accept", "text/event-stream")]).await;
    let key_id: i64 = sqlx::query_scalar("select id from agent_keys where hash = $1")
        .bind(myllra::server::tokens::hash(&key).as_slice())
        .fetch_one(&srv.pool)
        .await
        .unwrap();
    srv.admin()
        .delete(&format!("admin/keys/{key_id}"))
        .await
        .expect(204);

    let next = fb.say("own", "after key rotation").await;
    for events in [&mut rest_events, &mut mcp_events] {
        // Read to EOF. A timeout is a failure, even if the invalid stream sent no message.
        let ended = tokio::time::timeout(SOON, events.res.chunk()).await;
        assert!(
            matches!(ended, Ok(Ok(None))),
            "stream still open: {ended:?}"
        );
    }

    let replacement = srv.create_key("fredrik-a").await;
    let rest = srv.agent(&replacement).session("rest-rotation");
    let mut events = Events::open(&rest, "stream", &[]).await;
    assert_eq!(events.next(SOON).await.unwrap().message().id, next.id);
}
