//! `myllra wait`: long-poll until messages come, print them, then ack. `myllra listen`: the same,
//! again and again.
//!
//! The order matters. The messages are written and flushed to standard output before the ack, so
//! a session that never got the output (a closed pipe, a crash) gets the same messages again.

use std::time::Duration;

use futures_util::StreamExt;
use tokio::time::Instant;

use crate::api::{MAX_WAIT_SECONDS, Message, WaitQuery, WaitResponse};
use crate::cli::client::{self, Client, Reply};
use crate::cli::commands::agent_client;
use crate::cli::config::Env;
use crate::cli::{Fail, Global, Outcome, Result, WaitArgs, emit, note, render};

const FIRST_PAUSE: Duration = Duration::from_secs(1);
const LAST_PAUSE: Duration = Duration::from_secs(30);
/// An event includes JSON escapes and metadata, so its limit is larger than a message's text.
const MAX_SSE_EVENT_BYTES: usize = 1024 * 1024;

pub(crate) async fn run(global: &Global, env: Env<'_>, args: &WaitArgs) -> Result<Outcome> {
    let client = agent_client(global, env)?;
    let deadline = args
        .timeout
        .map(|seconds| Instant::now() + Duration::from_secs(seconds));
    let mut pause = FIRST_PAUSE;
    loop {
        let query = WaitQuery {
            timeout: Some(hold_seconds(deadline, Instant::now())),
            limit: args.limit,
            ack: None,
        };
        let batch = match client.wait(&query).await {
            Ok(reply) => batch(&reply, global.json),
            // A newer server may send what this client cannot fully read. With --json the body
            // still goes out as it came; the ids are all the ack needs.
            Err(client::Error::Answer {
                json: Some(body), ..
            }) if global.json => raw_batch(&body),
            Err(err) if err.is_transient() => {
                let wake = Instant::now() + pause;
                match deadline {
                    Some(d) if wake >= d => {
                        tokio::time::sleep_until(d).await;
                        // Still exit 2, but say why nothing came: the server was not there.
                        note(&format!(
                            "myllra: gave up waiting; the last try failed: {}",
                            render::clean_line(&err.to_string())
                        ));
                        return Ok(Outcome::TimedOut);
                    }
                    _ => tokio::time::sleep_until(wake).await,
                }
                pause = (pause * 2).min(LAST_PAUSE);
                continue;
            }
            Err(err) => return Err(err.into()),
        };
        if let Some((text, up_to)) = batch {
            return deliver(&client, &text, up_to, args.no_ack).await;
        }
        pause = FIRST_PAUSE;
        if deadline.is_some_and(|d| Instant::now() >= d) {
            return Ok(Outcome::TimedOut);
        }
    }
}

/// `myllra listen`: streams messages over Server-Sent Events (`GET /api/v1/stream`), prints
/// each message, and acks it, reconnecting with `Last-Event-ID` if the connection drops.
pub(crate) async fn listen(global: &Global, env: Env<'_>) -> Result<Outcome> {
    let client = agent_client(global, env)?;
    let mut pause = FIRST_PAUSE;
    let mut last_event_id: Option<i64> = None;
    loop {
        let response = match client.stream_events(last_event_id).await {
            Ok(resp) => resp,
            Err(err) if err.is_transient() => {
                note(&format!(
                    "myllra: trying again in {} s: {}",
                    pause.as_secs(),
                    render::clean_line(&err.to_string())
                ));
                tokio::time::sleep(pause).await;
                pause = (pause * 2).min(LAST_PAUSE);
                continue;
            }
            Err(err) => return Err(err.into()),
        };
        pause = FIRST_PAUSE;
        let mut stream = response.bytes_stream();
        let mut events = SseMessages::default();
        'stream: while let Some(chunk) = stream.next().await {
            let bytes = match chunk {
                Ok(b) => b,
                Err(err) => {
                    note(&format!(
                        "myllra: stream closed, reconnecting: {}",
                        render::clean_line(&err.to_string())
                    ));
                    break;
                }
            };
            let mut input = bytes.as_ref();
            loop {
                let (id, message) = match events.next(&mut input) {
                    Ok(Some(event)) => event,
                    Ok(None) => break,
                    Err(err) => {
                        note(&format!("myllra: {err}, reconnecting"));
                        break 'stream;
                    }
                };
                let out = if global.json {
                    let raw = serde_json::to_string(&message)
                        .map_err(|err| Fail(format!("could not write a message as JSON: {err}")))?;
                    format!("{raw}\n")
                } else {
                    let mut out = render::wait_header(1, false);
                    out.push_str(&render::message(&message));
                    out
                };
                deliver(&client, &out, id, false).await?;
                last_event_id = Some(id);
            }
        }
        tokio::time::sleep(pause).await;
        pause = (pause * 2).min(LAST_PAUSE);
    }
}

/// An SSE connection's partial event. HTTP chunks may split either a newline or a UTF-8 character.
#[derive(Default)]
pub(crate) struct SseMessages {
    pending: Vec<u8>,
    skip_lf: bool,
}

impl SseMessages {
    /// Consumes bytes through the next message, or through the end of `input` when none is ready.
    /// On an invalid message the caller reconnects before acking any later id.
    pub(crate) fn next(
        &mut self,
        input: &mut &[u8],
    ) -> std::result::Result<Option<(i64, Message)>, &'static str> {
        while let Some((&byte, rest)) = input.split_first() {
            *input = rest;
            if std::mem::replace(&mut self.skip_lf, byte == b'\r') && byte == b'\n' {
                continue;
            }
            if self.pending.len() == MAX_SSE_EVENT_BYTES {
                return Err("message stream event exceeds its size limit");
            }
            self.pending.push(if byte == b'\r' { b'\n' } else { byte });
            if self.pending.ends_with(b"\n\n") {
                let block = std::str::from_utf8(&self.pending)
                    .map_err(|_| "message stream event is not UTF-8")?;
                let event = parse_sse_message(block)?;
                self.pending.clear();
                if event.is_some() {
                    return Ok(event);
                }
            }
        }
        Ok(None)
    }
}

fn parse_sse_message(block: &str) -> std::result::Result<Option<(i64, Message)>, &'static str> {
    let mut id: Option<i64> = None;
    let mut event_kind = String::new();
    let mut data = String::new();
    for line in block.lines() {
        if line.starts_with(':') {
            continue;
        }
        if let Some(v) = line.strip_prefix("id:") {
            id = v.trim().parse::<i64>().ok();
        } else if let Some(v) = line.strip_prefix("event:") {
            event_kind = v.trim().to_owned();
        } else if let Some(v) = line.strip_prefix("data:") {
            if !data.is_empty() {
                data.push('\n');
            }
            data.push_str(v.strip_prefix(' ').unwrap_or(v));
        }
    }
    if (!event_kind.is_empty() && event_kind != "message")
        || (event_kind.is_empty() && data.is_empty())
    {
        return Ok(None);
    }
    let message: Message =
        serde_json::from_str(&data).map_err(|_| "invalid message stream event")?;
    if id.is_some_and(|id| id != message.id) {
        return Err("message stream has inconsistent event and message ids");
    }
    Ok(Some((message.id, message)))
}

/// How long to ask the server to hold: 25 seconds, or less when the deadline is nearer. Rounded
/// up, so that a fraction of a second left does not turn into a burst of calls that return at
/// once.
fn hold_seconds(deadline: Option<Instant>, now: Instant) -> u64 {
    match deadline {
        None => MAX_WAIT_SECONDS,
        Some(deadline) => {
            let left = deadline.saturating_duration_since(now);
            let whole = left.as_secs() + u64::from(left.subsec_nanos() > 0);
            whole.min(MAX_WAIT_SECONDS)
        }
    }
}

/// What to print and the id to ack up to, or `None` when no message came.
fn batch(reply: &Reply<WaitResponse>, json: bool) -> Option<(String, i64)> {
    let messages = &reply.value.messages;
    let up_to = messages.iter().map(|m| m.id).max()?;
    let text = if json {
        format!("{}\n", reply.body.trim_end())
    } else {
        let mut text = render::wait_header(messages.len(), reply.value.more);
        text.push_str(&render::messages(messages));
        text
    };
    Some((text, up_to))
}

/// [`batch`] for a body that only parses as JSON: the ids come from `messages[].id`.
fn raw_batch(body: &str) -> Option<(String, i64)> {
    let value: serde_json::Value = serde_json::from_str(body).ok()?;
    let up_to = value
        .get("messages")?
        .as_array()?
        .iter()
        .filter_map(|m| m.get("id")?.as_i64())
        .max()?;
    Some((format!("{}\n", body.trim_end()), up_to))
}

/// Prints, flushes, and only then acks.
async fn deliver(client: &Client, text: &str, up_to: i64, no_ack: bool) -> Result<Outcome> {
    emit(text).map_err(|Fail(why)| Fail(format!("{why}; nothing was acked")))?;
    if no_ack {
        return Ok(Outcome::Done);
    }
    client.ack(up_to).await.map_err(|err| {
        Fail(format!(
            "printed the messages but could not ack up to {up_to}, so they will come again: {err}"
        ))
    })?;
    Ok(Outcome::Done)
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn stream_frames_across_chunks_with_crlf_and_utf8() {
        let data = r#"{"id":7,"channel":"ops","author":{"kind":"hook","name":"status","owner":"alice"},"text":"Åtgärd klar","reply_to":null,"ask":false,"mentions":[],"created_at":"2026-12-07T10:00:00Z","redacted":false,"claim":null}"#;
        let wire = format!(
            ": keepalive\r\n\r\nevent: update\rdata: ignored\r\revent: message\r\nid: 7\r\ndata: {data}\r\n\r\n"
        );
        let mut decoder = SseMessages::default();
        let mut messages = Vec::new();
        for chunk in wire.as_bytes().chunks(1) {
            let mut input = chunk;
            if let Some(event) = decoder.next(&mut input).unwrap() {
                messages.push(event);
            }
            assert!(input.is_empty());
        }

        assert_eq!(messages.len(), 1);
        assert_eq!(messages[0].0, 7);
        assert_eq!(messages[0].1.text, "Åtgärd klar");
    }

    #[test]
    fn stream_limits_partial_frames() {
        let mut decoder = SseMessages::default();
        let frame = vec![b'a'; MAX_SSE_EVENT_BYTES + 1];
        assert!(decoder.next(&mut &frame[..]).is_err());
        assert_eq!(decoder.pending.len(), MAX_SSE_EVENT_BYTES);
    }

    #[test]
    fn raw_batch_takes_the_highest_id() {
        let body = r#"{"messages":[{"id":4,"new":true},{"id":9}],"cursor":9,"more":false}"#;
        assert_eq!(raw_batch(body), Some((format!("{body}\n"), 9)));
        assert_eq!(raw_batch(r#"{"messages":[],"cursor":0}"#), None);
        assert_eq!(raw_batch("<html>"), None);
    }

    #[test]
    fn hold_is_capped_and_rounded_up() {
        let now = Instant::now();
        assert_eq!(hold_seconds(None, now), 25);
        assert_eq!(hold_seconds(Some(now + Duration::from_secs(600)), now), 25);
        assert_eq!(hold_seconds(Some(now + Duration::from_secs(10)), now), 10);
        assert_eq!(
            hold_seconds(Some(now + Duration::from_millis(9200)), now),
            10
        );
        assert_eq!(hold_seconds(Some(now + Duration::from_millis(1)), now), 1);
        assert_eq!(hold_seconds(Some(now), now), 0);
        assert_eq!(hold_seconds(Some(now), now + Duration::from_secs(3)), 0);
    }
}
