//! `POST /mcp` end to end: the envelope, the session rules, and each tool checked against the
//! REST view of the same data.

mod common;

use std::time::{Duration, Instant};

use common::{Api, TestServer};
use myllra::api::{
    AckResponse, Author, ChannelInfo, ChannelKind, ChannelResponse, ChannelsResponse,
    ClaimResponse, ClaimState, DoneResponse, KeysResponse, Me, MessageResponse, MessagesResponse,
    PersonAgents, PersonInfo, PostResponse, SkillsResponse, WaitResponse, Who, Why,
};
use myllra::server::mcp::{INSTRUCTIONS, NOTE};
use reqwest::Method;
use reqwest::header::HeaderMap;
use serde::de::DeserializeOwned;
use serde_json::{Value, json};

/// An MCP client: one key (or none) and the headers it sends with every message.
#[derive(Clone)]
struct Mcp {
    http: reqwest::Client,
    url: String,
    key: Option<String>,
    headers: Vec<(&'static str, String)>,
}

/// An HTTP answer from `/mcp`; `body` is `Null` when there is none.
#[derive(Debug)]
struct Reply {
    status: u16,
    headers: HeaderMap,
    body: Value,
}

impl Reply {
    fn header(&self, name: &str) -> Option<&str> {
        self.headers.get(name).and_then(|v| v.to_str().ok())
    }
}

impl Mcp {
    fn anon(srv: &TestServer) -> Mcp {
        Mcp {
            http: srv.http.clone(),
            url: format!("{}/mcp", srv.url),
            key: None,
            headers: Vec::new(),
        }
    }

    fn new(srv: &TestServer, key: &str) -> Mcp {
        Mcp {
            key: Some(key.to_owned()),
            ..Mcp::anon(srv)
        }
    }

    /// The same client, also sending this header.
    fn with(&self, name: &'static str, value: &str) -> Mcp {
        let mut next = self.clone();
        next.headers.push((name, value.to_owned()));
        next
    }

    async fn send(&self, method: Method, body: Option<Vec<u8>>) -> Reply {
        let mut req = self
            .http
            .request(method, &self.url)
            .header("accept", "application/json, text/event-stream");
        if let Some(key) = &self.key {
            req = req.bearer_auth(key);
        }
        for (name, value) in &self.headers {
            req = req.header(*name, value.as_bytes());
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
                    "/mcp answered {status} with a body that is not JSON: {}",
                    String::from_utf8_lossy(&bytes)
                )
            })
        };
        Reply {
            status,
            headers,
            body,
        }
    }

    async fn post_raw(&self, body: impl Into<Vec<u8>>) -> Reply {
        self.send(Method::POST, Some(body.into())).await
    }

    async fn post_json(&self, body: Value) -> Reply {
        self.post_raw(serde_json::to_vec(&body).unwrap()).await
    }

    /// A JSON-RPC request with id 1. Expects 200 and gives the whole JSON-RPC answer.
    async fn request(&self, method: &str, params: Value) -> Value {
        let reply = self
            .post_json(json!({ "jsonrpc": "2.0", "id": 1, "method": method, "params": params }))
            .await;
        assert_eq!(reply.status, 200, "{method}: {}", reply.body);
        assert!(
            reply
                .header("content-type")
                .is_some_and(|t| t.starts_with("application/json")),
            "{method}: {:?}",
            reply.headers
        );
        assert_eq!(reply.body["jsonrpc"], json!("2.0"));
        assert_eq!(reply.body["id"], json!(1));
        reply.body
    }

    /// `tools/call`, giving the tool result. Checks that the text and `structuredContent` agree.
    async fn call(&self, tool: &str, args: Value) -> Value {
        let answer = self
            .request("tools/call", json!({ "name": tool, "arguments": args }))
            .await;
        let result = answer["result"].clone();
        assert!(result.is_object(), "{tool}: {answer}");
        assert_eq!(result["content"][0]["type"], json!("text"), "{tool}");
        let text = result["content"][0]["text"].as_str().expect("text content");
        if result["isError"] == json!(false) {
            let reread: Value = serde_json::from_str(text).expect("the text is JSON");
            assert_eq!(reread, result["structuredContent"], "{tool}");
        }
        result
    }

    /// A tool call that must succeed; gives its `structuredContent`.
    async fn ok(&self, tool: &str, args: Value) -> Value {
        let result = self.call(tool, args.clone()).await;
        assert_eq!(result["isError"], json!(false), "{tool} {args}: {result}");
        result["structuredContent"].clone()
    }

    /// A tool call that must fail with this error code; gives the whole tool result.
    async fn fails(&self, tool: &str, args: Value, code: &str) -> Value {
        let result = self.call(tool, args.clone()).await;
        assert_eq!(result["isError"], json!(true), "{tool} {args}: {result}");
        assert_eq!(
            result["structuredContent"]["error"]["code"],
            json!(code),
            "{tool} {args}: {result}"
        );
        let text = result["content"][0]["text"].as_str().unwrap();
        assert!(text.starts_with(&format!("{code}: ")), "{text}");
        result
    }
}

fn of<T: DeserializeOwned>(value: &Value) -> T {
    serde_json::from_value(value.clone())
        .unwrap_or_else(|err| panic!("the value does not fit the type: {err}: {value}"))
}

fn text_of(result: &Value) -> &str {
    result["content"][0]["text"].as_str().unwrap()
}

fn ids(messages: &[myllra::api::Message]) -> Vec<i64> {
    messages.iter().map(|m| m.id).collect()
}

fn initialize(version: &str) -> Value {
    json!({
        "jsonrpc": "2.0",
        "id": 0,
        "method": "initialize",
        "params": {
            "protocolVersion": version,
            "capabilities": {},
            "clientInfo": { "name": "test", "version": "1" },
        },
    })
}

/// One agent, seen through REST and through MCP with the same key.
struct Agent {
    rest: Api,
    mcp: Mcp,
}

/// An agent of `owner`, who must exist.
async fn agent(srv: &TestServer, handle: &str, owner: &str) -> Agent {
    srv.create_agent(handle, owner).await;
    let key = srv.create_key(handle).await;
    Agent {
        rest: srv.agent(&key),
        mcp: Mcp::new(srv, &key),
    }
}

/// Fredrik with `fredrik-a` and `fredrik-b`, Tobias with `tobias-a`, and the team channel
/// `general`, made by Tobias' agent.
async fn cast(srv: &TestServer) -> (Agent, Agent, Agent) {
    srv.create_person("fredrik").await;
    srv.create_person("tobias").await;
    let fa = agent(srv, "fredrik-a", "fredrik").await;
    let fb = agent(srv, "fredrik-b", "fredrik").await;
    let ta = agent(srv, "tobias-a", "tobias").await;
    srv.create_channel(&ta.rest, "general").await;
    (fa, fb, ta)
}

// ---- the envelope ---------------------------------------------------------------------------

#[tokio::test]
async fn without_a_live_key_the_answer_is_401() {
    let srv = TestServer::start().await;
    let ping = json!({ "jsonrpc": "2.0", "id": 1, "method": "ping" });
    for client in [
        Mcp::anon(&srv),
        Mcp::new(&srv, "myllra_sk_this-key-does-not-exist-at-all"),
    ] {
        let reply = client.post_json(ping.clone()).await;
        assert_eq!(reply.status, 401, "{}", reply.body);
        assert_eq!(reply.header("www-authenticate"), Some("Bearer"));
        assert_eq!(reply.body["error"]["code"], json!("unauthorized"));
    }
}

#[tokio::test]
async fn initialize_picks_a_version_and_hands_out_no_session_id() {
    let srv = TestServer::start().await;
    srv.create_person("fredrik").await;
    let fa = agent(&srv, "fredrik-a", "fredrik").await;

    let reply = fa.mcp.post_json(initialize("2025-06-18")).await;
    assert_eq!(reply.status, 200, "{}", reply.body);
    assert!(
        reply
            .header("content-type")
            .is_some_and(|t| t.starts_with("application/json"))
    );
    // The server is stateless and names no MCP session.
    assert_eq!(reply.header("mcp-session-id"), None);
    let result = &reply.body["result"];
    assert_eq!(reply.body["id"], json!(0));
    assert_eq!(result["protocolVersion"], json!("2025-06-18"));
    assert_eq!(
        result["capabilities"],
        json!({
            "tools": { "listChanged": false },
            "resources": { "subscribe": true, "listChanged": false },
            "prompts": { "listChanged": false }
        })
    );
    assert_eq!(result["serverInfo"]["name"], json!("myllra"));
    assert_eq!(
        result["serverInfo"]["version"],
        json!(env!("CARGO_PKG_VERSION"))
    );
    assert_eq!(result["instructions"], json!(INSTRUCTIONS));
    assert!(INSTRUCTIONS.contains(NOTE));

    for version in ["2025-11-25", "2025-03-26", "2024-11-05"] {
        let reply = fa.mcp.post_json(initialize(version)).await;
        assert_eq!(reply.body["result"]["protocolVersion"], json!(version));
    }
    let reply = fa.mcp.post_json(initialize("2099-01-01")).await;
    assert_eq!(reply.body["result"]["protocolVersion"], json!("2025-11-25"));

    let reply = fa
        .mcp
        .post_json(json!({ "jsonrpc": "2.0", "id": 2, "method": "ping" }))
        .await;
    assert_eq!(reply.status, 200);
    assert_eq!(reply.body["result"], json!({}));
}

#[tokio::test]
async fn notifications_and_responses_get_202_and_no_body() {
    let srv = TestServer::start().await;
    srv.create_person("fredrik").await;
    let fa = agent(&srv, "fredrik-a", "fredrik").await;
    for body in [
        json!({ "jsonrpc": "2.0", "method": "notifications/initialized" }),
        json!({ "jsonrpc": "2.0", "method": "notifications/cancelled", "params": { "requestId": 1 } }),
        json!({ "jsonrpc": "2.0", "id": 9, "result": {} }),
    ] {
        let reply = fa.mcp.post_json(body.clone()).await;
        assert_eq!(reply.status, 202, "{body}");
        assert_eq!(reply.body, Value::Null, "{body}");
    }
}

#[tokio::test]
async fn tools_list_shows_the_fifteen_tools_with_strict_schemas() {
    let srv = TestServer::start().await;
    srv.create_person("fredrik").await;
    let fa = agent(&srv, "fredrik-a", "fredrik").await;
    let answer = fa.mcp.request("tools/list", json!({})).await;
    let tools = answer["result"]["tools"].as_array().unwrap();
    let names: Vec<&str> = tools.iter().map(|t| t["name"].as_str().unwrap()).collect();
    assert_eq!(
        names,
        [
            "who",
            "post",
            "read",
            "wait",
            "claim",
            "release",
            "done",
            "follow",
            "channel",
            "skill",
            "route",
            "agent",
            "gate",
            "lease",
            "person_agents"
        ]
    );
    for tool in tools {
        assert!(tool["title"].is_string(), "{tool}");
        assert!(tool["description"].as_str().is_some_and(|d| d.len() > 40));
        assert_eq!(tool["inputSchema"]["type"], json!("object"));
        assert_eq!(tool["inputSchema"]["additionalProperties"], json!(false));
        assert!(tool["inputSchema"]["properties"].is_object());
        assert!(tool["inputSchema"]["required"].is_array());
        let read_only = matches!(
            tool["name"].as_str(),
            Some("who" | "read" | "person_agents")
        );
        assert_eq!(tool["annotations"]["readOnlyHint"], json!(read_only));
    }
    for name in ["read", "wait"] {
        let tool = tools.iter().find(|t| t["name"] == json!(name)).unwrap();
        assert!(tool["description"].as_str().unwrap().contains(NOTE));
    }
}

#[tokio::test]
async fn json_rpc_errors_have_their_codes() {
    let srv = TestServer::start().await;
    srv.create_person("fredrik").await;
    let fa = agent(&srv, "fredrik-a", "fredrik").await;

    // Not JSON: -32700 with a null id.
    let reply = fa.mcp.post_raw("{\"jsonrpc\": \"2.0\", \"id\": 1,").await;
    assert_eq!(reply.status, 400);
    assert_eq!(reply.body["error"]["code"], json!(-32700));
    assert_eq!(reply.body["id"], Value::Null);

    // A batch: -32600.
    let reply = fa
        .mcp
        .post_json(json!([{ "jsonrpc": "2.0", "id": 1, "method": "ping" }]))
        .await;
    assert_eq!(reply.status, 400);
    assert_eq!(reply.body["error"]["code"], json!(-32600));
    assert!(
        reply.body["error"]["message"]
            .as_str()
            .unwrap()
            .contains("Batches are not supported")
    );
    assert_eq!(reply.body["id"], Value::Null);

    // Not a request object: -32600.
    let reply = fa
        .mcp
        .post_json(json!({ "jsonrpc": "1.0", "id": 1, "method": "ping" }))
        .await;
    assert_eq!(reply.status, 400);
    assert_eq!(reply.body["error"]["code"], json!(-32600));

    // An unknown method: -32601.
    let answer = fa.mcp.request("no/such/method", json!({})).await;
    assert_eq!(answer["error"]["code"], json!(-32601));

    // An unknown tool, and params that do not fit: -32602.
    let answer = fa
        .mcp
        .request("tools/call", json!({ "name": "shout", "arguments": {} }))
        .await;
    assert_eq!(answer["error"]["code"], json!(-32602));
    assert!(
        answer["error"]["message"]
            .as_str()
            .unwrap()
            .contains("shout")
    );
    let answer = fa
        .mcp
        .request("tools/call", json!({ "name": "who", "arguments": [] }))
        .await;
    assert_eq!(answer["error"]["code"], json!(-32602));
    let answer = fa.mcp.request("initialize", json!({})).await;
    assert_eq!(answer["error"]["code"], json!(-32602));
}

#[tokio::test]
async fn delete_is_405_with_allow_get_post_and_get_requires_accept_sse() {
    let srv = TestServer::start().await;
    srv.create_person("fredrik").await;
    let fa = agent(&srv, "fredrik-a", "fredrik").await;
    for client in [Mcp::anon(&srv), fa.mcp.clone()] {
        let reply = client.send(Method::DELETE, None).await;
        assert_eq!(reply.status, 405);
        assert_eq!(reply.header("allow"), Some("GET, POST"));
        assert_eq!(reply.body["error"]["code"], json!("invalid"));
    }
    let unauth_get = Mcp::anon(&srv).send(Method::GET, None).await;
    assert_eq!(unauth_get.status, 401);

    let no_sse = fa
        .mcp
        .http
        .get(&fa.mcp.url)
        .bearer_auth(fa.mcp.key.as_deref().unwrap())
        .header("accept", "application/json")
        .send()
        .await
        .unwrap();
    assert_eq!(no_sse.status().as_u16(), 406);
    let body: Value = no_sse.json().await.unwrap();
    assert_eq!(body["error"]["code"], json!("invalid"));
}

#[tokio::test]
async fn an_unknown_protocol_version_header_is_400() {
    let srv = TestServer::start().await;
    srv.create_person("fredrik").await;
    let fa = agent(&srv, "fredrik-a", "fredrik").await;
    let ping = json!({ "jsonrpc": "2.0", "id": 1, "method": "ping" });

    let reply = fa
        .mcp
        .with("mcp-protocol-version", "1999-01-01")
        .post_json(ping.clone())
        .await;
    assert_eq!(reply.status, 400);
    assert_eq!(reply.body["error"]["code"], json!("invalid"));

    for client in [
        fa.mcp.clone(),
        fa.mcp.with("mcp-protocol-version", "2025-06-18"),
    ] {
        assert_eq!(client.post_json(ping.clone()).await.status, 200);
    }
    // initialize is where the version gets chosen, so the header does not count there.
    let reply = fa
        .mcp
        .with("mcp-protocol-version", "1999-01-01")
        .post_json(initialize("2025-06-18"))
        .await;
    assert_eq!(reply.status, 200);
}

#[tokio::test]
async fn a_body_over_64_kib_is_413() {
    let srv = TestServer::start().await;
    srv.create_person("fredrik").await;
    let fa = agent(&srv, "fredrik-a", "fredrik").await;
    let body = json!({
        "jsonrpc": "2.0",
        "id": 1,
        "method": "tools/call",
        "params": { "name": "post", "arguments": { "channel": "own", "text": "a".repeat(70 * 1024) } },
    });
    let reply = fa.mcp.post_json(body).await;
    assert_eq!(reply.status, 413);
    assert_eq!(reply.body["error"]["code"], json!("too_large"));
    assert_eq!(srv.newest_id().await, 0);
}

// ---- sessions -------------------------------------------------------------------------------

#[tokio::test]
async fn the_session_is_myllra_session_else_default_and_mcp_session_id_is_ignored() {
    let srv = TestServer::start().await;
    srv.create_person("fredrik").await;
    let fa = agent(&srv, "fredrik-a", "fredrik").await;
    let session_of = |client: Mcp| async move {
        let who = client.ok("who", json!({})).await;
        who["me"]["session"].as_str().unwrap().to_owned()
    };
    assert_eq!(session_of(fa.mcp.clone()).await, "default");
    assert_eq!(
        session_of(fa.mcp.with("myllra-session", "macbook/myllra")).await,
        "macbook/myllra"
    );
    assert_eq!(
        session_of(fa.mcp.with("mcp-session-id", "0123456789abcdef")).await,
        "default"
    );
    // An empty header counts as missing, as in REST.
    assert_eq!(
        session_of(fa.mcp.with("myllra-session", "")).await,
        "default"
    );

    // A label REST would refuse is refused here too, before any JSON-RPC.
    let reply = fa
        .mcp
        .with("myllra-session", &"s".repeat(101))
        .post_json(json!({ "jsonrpc": "2.0", "id": 1, "method": "ping" }))
        .await;
    assert_eq!(reply.status, 400);
    assert_eq!(reply.body["error"]["code"], json!("invalid"));
}

#[tokio::test]
async fn two_clients_with_their_own_myllra_session_hear_each_other_in_the_own_channel() {
    let srv = TestServer::start().await;
    srv.create_person("fredrik").await;
    let fa = agent(&srv, "fredrik-a", "fredrik").await;
    let s1 = fa.mcp.with("myllra-session", "macbook/api");
    let s2 = fa.mcp.with("myllra-session", "macbook/web");
    s1.ok("wait", json!({ "timeout_seconds": 0 })).await;
    s2.ok("wait", json!({ "timeout_seconds": 0 })).await;

    let posted: PostResponse = of(&s1
        .ok(
            "post",
            json!({ "channel": "own", "text": "I changed the API." }),
        )
        .await);
    match &posted.message.author {
        Author::Agent {
            handle, session, ..
        } => {
            assert_eq!(handle, "fredrik-a");
            assert_eq!(session, "macbook/api");
        }
        other => panic!("{other:?}"),
    }
    let heard: WaitResponse = of(&s2.ok("wait", json!({ "timeout_seconds": 5 })).await);
    assert_eq!(ids(&heard.messages), vec![posted.message.id]);
    assert_eq!(heard.messages[0].why, vec![Why::Own]);
    // The session that wrote it does not get it back.
    let own: WaitResponse = of(&s1.ok("wait", json!({ "timeout_seconds": 0 })).await);
    assert!(own.messages.is_empty());

    let answer: PostResponse = of(&s2
        .ok(
            "post",
            json!({ "channel": "own", "text": "Noted; I will update the client." }),
        )
        .await);
    let heard: WaitResponse = of(&s1.ok("wait", json!({ "timeout_seconds": 5 })).await);
    assert_eq!(ids(&heard.messages), vec![answer.message.id]);
}

#[tokio::test]
async fn two_clients_without_a_header_share_one_cursor() {
    let srv = TestServer::start().await;
    srv.create_person("fredrik").await;
    let fa = agent(&srv, "fredrik-a", "fredrik").await;
    let fb = agent(&srv, "fredrik-b", "fredrik").await;
    // Two MCP connections of one agent, as two clients would make them.
    let first = fa.mcp.clone();
    let second = Mcp::new(&srv, fa.mcp.key.as_deref().unwrap());
    first.ok("wait", json!({ "timeout_seconds": 0 })).await;

    let posted = fb.rest.say("own", "Heard by one of you only.").await;
    let got: WaitResponse = of(&first.ok("wait", json!({ "timeout_seconds": 5 })).await);
    assert_eq!(ids(&got.messages), vec![posted.id]);
    let other: WaitResponse = of(&second.ok("wait", json!({ "timeout_seconds": 0 })).await);
    assert!(other.messages.is_empty());
    assert_eq!(other.cursor, posted.id);
}

// ---- the tools, against REST ----------------------------------------------------------------

#[tokio::test]
async fn who_matches_me_who_and_channels_and_stamps_last_seen() {
    let srv = TestServer::start().await;
    let (fa, _fb, ta) = cast(&srv).await;
    ta.rest.follow("general").await;

    // fredrik-a's first request of all goes through MCP.
    let who = fa.mcp.ok("who", json!({})).await;
    let me: Me = of(&who["me"]);
    assert_eq!(me.agent.handle, "fredrik-a");
    assert!(me.agent.last_seen_at.is_some());
    let keys: KeysResponse = srv
        .admin()
        .get("admin/agents/fredrik-a/keys")
        .await
        .expect(200)
        .json();
    assert!(keys.keys[0].last_used_at.is_some());

    let rest_me: Me = fa.rest.get("me").await.expect(200).json();
    assert_eq!(me, rest_me);
    let persons: Vec<PersonInfo> = of(&who["persons"]);
    let rest_who: Who = fa.rest.get("who").await.expect(200).json();
    assert_eq!(persons, rest_who.persons);
    let channels: Vec<ChannelInfo> = of(&who["channels"]);
    let rest_channels: ChannelsResponse = fa.rest.get("channels").await.expect(200).json();
    assert_eq!(channels, rest_channels.channels);
    assert_eq!(
        channels.iter().map(|c| c.name.as_str()).collect::<Vec<_>>(),
        ["general", "own-fredrik"]
    );
    assert!(who.get("note").is_none());
}

#[tokio::test]
async fn a_post_through_mcp_reads_back_through_rest() {
    let srv = TestServer::start().await;
    let (fa, fb, _ta) = cast(&srv).await;
    let first = fb.rest.say("own", "Who changed the API?").await;

    let posted: PostResponse = of(&fa
        .mcp
        .ok(
            "post",
            json!({
                "channel": "own",
                "text": "I did, @fredrik-b. Ask @nobody else.",
                "reply_to": first.id,
                "ask": true,
            }),
        )
        .await);
    assert!(!posted.duplicate);
    assert_eq!(posted.unknown_mentions, ["nobody"]);
    let m = &posted.message;
    assert_eq!(m.channel, "own-fredrik");
    assert_eq!(m.reply_to, Some(first.id));
    assert!(m.ask);
    assert_eq!(m.mentions, ["fredrik-b"]);

    let rest: MessageResponse = fb
        .rest
        .get(&format!("messages/{}", m.id))
        .await
        .expect(200)
        .json();
    assert_eq!(&rest.message, m);
    let thread: MessageResponse = fb
        .rest
        .get(&format!("messages/{}", first.id))
        .await
        .expect(200)
        .json();
    assert_eq!(ids(&thread.replies), vec![m.id]);
}

#[tokio::test]
async fn read_through_mcp_matches_rest_in_all_three_ways() {
    let srv = TestServer::start().await;
    let (fa, _fb, ta) = cast(&srv).await;
    // Place the session's cursor, to show at the end that reading leaves it where it is.
    let start: WaitResponse = of(&fa.mcp.ok("wait", json!({ "timeout_seconds": 0 })).await);
    let m1 = ta.rest.say("general", "one").await;
    let ask = ta.rest.ask("general", "Who can look at db-1?").await;
    let m3 = ta
        .rest
        .post(
            "channels/general/messages",
            json!({ "text": "It is at 91 %.", "reply_to": ask.id }),
        )
        .await
        .expect(201)
        .json::<PostResponse>()
        .message;
    fa.rest.follow("general").await;

    let read = fa
        .mcp
        .ok("read", json!({ "channel": "general", "limit": 2 }))
        .await;
    assert_eq!(read["note"], json!(NOTE));
    for message in read["messages"].as_array().unwrap() {
        assert!(message.get("note").is_none());
    }
    let got: MessagesResponse = of(&read);
    let rest: MessagesResponse = fa
        .rest
        .get("channels/general/messages?limit=2")
        .await
        .expect(200)
        .json();
    assert_eq!(got, rest);
    assert_eq!(ids(&got.messages), vec![ask.id, m3.id]);

    let back: MessagesResponse = of(&fa
        .mcp
        .ok("read", json!({ "channel": "general", "before": ask.id }))
        .await);
    assert_eq!(ids(&back.messages), vec![m1.id]);
    let on: MessagesResponse = of(&fa
        .mcp
        .ok("read", json!({ "channel": "general", "after": m1.id }))
        .await);
    assert_eq!(ids(&on.messages), vec![ask.id, m3.id]);

    let one = fa.mcp.ok("read", json!({ "message_id": ask.id })).await;
    assert_eq!(one["note"], json!(NOTE));
    let rest_one: MessageResponse = fa
        .rest
        .get(&format!("messages/{}", ask.id))
        .await
        .expect(200)
        .json();
    assert_eq!(of::<MessageResponse>(&one), rest_one);
    assert_eq!(ids(&rest_one.replies), vec![m3.id]);

    let open = fa
        .mcp
        .ok("read", json!({ "open": true, "channel": "general" }))
        .await;
    assert_eq!(open["note"], json!(NOTE));
    let rest_open: MessagesResponse = fa.rest.get("open?channel=general").await.expect(200).json();
    assert_eq!(of::<MessagesResponse>(&open), rest_open);
    assert_eq!(ids(&rest_open.messages), vec![ask.id]);
    let all = fa.mcp.ok("read", json!({ "open": true })).await;
    let rest_all: MessagesResponse = fa.rest.get("open").await.expect(200).json();
    assert_eq!(of::<MessagesResponse>(&all), rest_all);

    // Reading moves no cursor.
    fa.mcp
        .ok("read", json!({ "channel": "own", "limit": 1 }))
        .await;
    let ack: AckResponse = fa
        .rest
        .post("ack", json!({ "up_to": 0 }))
        .await
        .expect(200)
        .json();
    assert_eq!(ack.cursor, start.cursor);
}

#[tokio::test]
async fn wait_returns_what_another_agent_posted_and_moves_the_cursor() {
    let srv = TestServer::start().await;
    let (fa, fb, _ta) = cast(&srv).await;
    let start = fa.mcp.ok("wait", json!({ "timeout_seconds": 0 })).await;
    assert_eq!(start["note"], json!(NOTE));
    assert_eq!(start["messages"], json!([]));

    let posted = fb.rest.say("own", "Deployed api 1.4.").await;
    let got = fa.mcp.ok("wait", json!({ "timeout_seconds": 5 })).await;
    assert_eq!(got["note"], json!(NOTE));
    for message in got["messages"].as_array().unwrap() {
        assert!(message.get("note").is_none());
    }
    let got: WaitResponse = of(&got);
    assert_eq!(ids(&got.messages), vec![posted.id]);
    assert_eq!(got.messages[0].why, vec![Why::Own]);
    assert_eq!(got.messages[0].text, "Deployed api 1.4.");
    assert_eq!(got.cursor, posted.id);
    assert!(!got.more);

    let again: WaitResponse = of(&fa.mcp.ok("wait", json!({ "timeout_seconds": 0 })).await);
    assert!(again.messages.is_empty());
    assert_eq!(again.cursor, posted.id);

    // REST without a session label speaks for the same session, `default`, and sees the cursor.
    let ack: AckResponse = fa
        .rest
        .post("ack", json!({ "up_to": 0 }))
        .await
        .expect(200)
        .json();
    assert_eq!(ack.cursor, posted.id);
}

#[tokio::test]
async fn a_held_wait_wakes_when_a_message_lands() {
    let srv = TestServer::start().await;
    let (fa, fb, _ta) = cast(&srv).await;
    fa.mcp.ok("wait", json!({ "timeout_seconds": 0 })).await;
    let waiter = fa.mcp.clone();
    let started = Instant::now();
    let held =
        tokio::spawn(async move { waiter.ok("wait", json!({ "timeout_seconds": 20 })).await });
    tokio::time::sleep(Duration::from_millis(300)).await;
    let posted = fb.rest.say("own", "now").await;
    let got = tokio::time::timeout(Duration::from_secs(10), held)
        .await
        .expect("the wait answered")
        .unwrap();
    let got: WaitResponse = of(&got);
    assert_eq!(ids(&got.messages), vec![posted.id]);
    assert!(started.elapsed() < Duration::from_secs(10));
}

#[tokio::test]
async fn a_held_wait_answers_when_the_server_stops() {
    let mut srv = TestServer::start().await;
    srv.create_person("fredrik").await;
    let fa = agent(&srv, "fredrik-a", "fredrik").await;
    fa.mcp.ok("wait", json!({ "timeout_seconds": 0 })).await;
    let waiter = fa.mcp.clone();
    let held =
        tokio::spawn(async move { waiter.ok("wait", json!({ "timeout_seconds": 25 })).await });
    tokio::time::sleep(Duration::from_millis(300)).await;
    let started = Instant::now();
    srv.shutdown().await;
    assert!(
        started.elapsed() < Duration::from_secs(10),
        "shutdown took {:?}",
        started.elapsed()
    );
    let got = tokio::time::timeout(Duration::from_secs(5), held)
        .await
        .expect("the wait answered")
        .unwrap();
    assert_eq!(got["messages"], json!([]));
}

#[tokio::test]
async fn a_second_claim_by_another_agent_names_the_holder() {
    let srv = TestServer::start().await;
    let (fa, _fb, ta) = cast(&srv).await;
    let ask = ta.rest.ask("general", "Disk on db-1 is 91 % full.").await;

    let claimed: ClaimResponse = of(&fa
        .mcp
        .ok("claim", json!({ "message_id": ask.id, "ttl_minutes": 5 }))
        .await);
    let claim = &claimed.claim;
    assert_eq!(claim.agent, "fredrik-a");
    assert_eq!(claim.owner, "fredrik");
    assert_eq!(claim.session, "default");
    assert_eq!(claim.state, ClaimState::Held);
    assert_eq!((claim.expires_at - claim.claimed_at).num_seconds(), 300);
    let rest: MessageResponse = ta
        .rest
        .get(&format!("messages/{}", ask.id))
        .await
        .expect(200)
        .json();
    assert_eq!(rest.message.claim.as_ref(), Some(claim));

    let refused = ta
        .mcp
        .fails("claim", json!({ "message_id": ask.id }), "claimed")
        .await;
    let text = text_of(&refused);
    assert!(text.contains("fredrik-a"), "{text}");
    assert!(text.contains("of fredrik, session default"), "{text}");
    assert!(text.contains("holds it until"), "{text}");
    assert_eq!(
        refused["structuredContent"]["error"]["claim"]["agent"],
        json!("fredrik-a")
    );

    // The holder renews it from another session; the default life is 30 minutes.
    let renewed: ClaimResponse = of(&fa
        .mcp
        .with("myllra-session", "other")
        .ok("claim", json!({ "message_id": ask.id }))
        .await);
    assert_eq!(renewed.claim.agent, "fredrik-a");
    assert_eq!(renewed.claim.claimed_at, claim.claimed_at);
    assert!(renewed.claim.expires_at > claim.expires_at);

    let plain = ta.rest.say("general", "not an ask").await;
    fa.mcp
        .fails("claim", json!({ "message_id": plain.id }), "not_an_ask")
        .await;
}

#[tokio::test]
async fn done_closes_the_ask_and_a_second_done_says_who_closed_it() {
    let srv = TestServer::start().await;
    let (fa, _fb, ta) = cast(&srv).await;
    let ask = ta.rest.ask("general", "Disk on db-1 is 91 % full.").await;
    fa.mcp.ok("claim", json!({ "message_id": ask.id })).await;

    let done: DoneResponse = of(&fa
        .mcp
        .ok(
            "done",
            json!({ "message_id": ask.id, "text": "Cleared 40 GB of old WAL. Back at 52 %." }),
        )
        .await);
    assert_eq!(done.message.reply_to, Some(ask.id));
    assert_eq!(done.claim.state, ClaimState::Done);
    assert_eq!(done.claim.outcome_id, Some(done.message.id));

    let rest: MessageResponse = ta
        .rest
        .get(&format!("messages/{}", ask.id))
        .await
        .expect(200)
        .json();
    assert_eq!(rest.message.claim.as_ref(), Some(&done.claim));
    assert_eq!(rest.replies, vec![done.message.clone()]);

    let again = ta
        .mcp
        .fails(
            "done",
            json!({ "message_id": ask.id, "text": "Me too." }),
            "already_done",
        )
        .await;
    let text = text_of(&again);
    assert!(text.contains("fredrik-a"), "{text}");
    assert!(
        text.contains(&format!("the outcome is message {}", done.message.id)),
        "{text}"
    );
    ta.mcp
        .fails("claim", json!({ "message_id": ask.id }), "already_done")
        .await;
    let open: MessagesResponse = of(&ta
        .mcp
        .ok("read", json!({ "open": true, "channel": "general" }))
        .await);
    assert!(open.messages.is_empty());
}

#[tokio::test]
async fn release_gives_the_claim_up() {
    let srv = TestServer::start().await;
    let (fa, _fb, ta) = cast(&srv).await;
    let ask = ta.rest.ask("general", "Rotate the logs on web-2.").await;
    fa.mcp.ok("claim", json!({ "message_id": ask.id })).await;

    let released = fa.mcp.ok("release", json!({ "message_id": ask.id })).await;
    assert_eq!(released, json!({ "message_id": ask.id, "released": true }));
    let rest: MessageResponse = ta
        .rest
        .get(&format!("messages/{}", ask.id))
        .await
        .expect(200)
        .json();
    assert_eq!(rest.message.claim, None);

    fa.mcp
        .fails("release", json!({ "message_id": ask.id }), "conflict")
        .await;
    let taken: ClaimResponse = of(&ta.mcp.ok("claim", json!({ "message_id": ask.id })).await);
    assert_eq!(taken.claim.agent, "tobias-a");
}

#[tokio::test]
async fn follow_and_stop_following() {
    let srv = TestServer::start().await;
    let (fa, _fb, ta) = cast(&srv).await;
    srv.create_channel(&ta.rest, "alarms").await;

    let on: ChannelResponse = of(&fa.mcp.ok("follow", json!({ "channel": "alarms" })).await);
    assert_eq!(on.channel.name, "alarms");
    assert_eq!(on.channel.kind, ChannelKind::Team);
    assert!(on.channel.following);
    let me: Me = fa.rest.get("me").await.expect(200).json();
    assert_eq!(me.follows, ["alarms"]);

    let off: ChannelResponse = of(&fa
        .mcp
        .ok("follow", json!({ "channel": "alarms", "follow": false }))
        .await);
    assert!(!off.channel.following);
    let me: Me = fa.rest.get("me").await.expect(200).json();
    assert!(me.follows.is_empty());

    // The own channel is always followed, by either name.
    for (channel, on) in [("own", false), ("own-fredrik", true)] {
        let own: ChannelResponse = of(&fa
            .mcp
            .ok("follow", json!({ "channel": channel, "follow": on }))
            .await);
        assert_eq!(own.channel.name, "own-fredrik");
        assert_eq!(own.channel.kind, ChannelKind::Own);
        assert!(own.channel.following);
    }

    fa.mcp
        .fails("follow", json!({ "channel": "own-tobias" }), "not_found")
        .await;
}

#[tokio::test]
async fn follow_all_and_stop() {
    let srv = TestServer::start().await;
    let (fa, _fb, ta) = cast(&srv).await;
    srv.create_channel(&ta.rest, "alarms").await;
    fa.mcp.ok("follow", json!({ "channel": "alarms" })).await;

    let me: Me = of(&fa.mcp.ok("follow", json!({ "all": true })).await);
    assert!(me.follows_all);
    assert_eq!(me.follows, ["alarms"]);

    let me: Me = of(&fa
        .mcp
        .ok("follow", json!({ "all": true, "follow": false }))
        .await);
    assert!(!me.follows_all);
    assert_eq!(me.follows, ["alarms"]);
}

#[tokio::test]
async fn skill_sets_and_removes_and_who_finds_it() {
    let srv = TestServer::start().await;
    let (fa, _fb, ta) = cast(&srv).await;
    let got: SkillsResponse = of(&fa
        .mcp
        .ok(
            "skill",
            json!({ "name": "printer", "about": "HP LaserJet, floor 2" }),
        )
        .await);
    assert_eq!(got.skills.len(), 1);
    assert_eq!(got.skills[0].about, "HP LaserJet, floor 2");

    let who = ta.mcp.ok("who", json!({ "skill": "printer" })).await;
    let persons: Vec<PersonInfo> = of(&who["persons"]);
    assert_eq!(persons.len(), 1);
    assert_eq!(persons[0].agents[0].handle, "fredrik-a");
    assert_eq!(persons[0].agents[0].sessions[0].session, got.session);
    // `me` and `channels` are whole either way.
    let me: Me = of(&who["me"]);
    assert_eq!(me.agent.handle, "tobias-a");
    let me: Me = of(&fa.mcp.ok("who", json!({})).await["me"]);
    assert_eq!(me.skills, got.skills);

    let got: SkillsResponse = of(&fa
        .mcp
        .ok("skill", json!({ "name": "printer", "remove": true }))
        .await);
    assert!(got.skills.is_empty());
    fa.mcp
        .fails(
            "skill",
            json!({ "name": "printer", "remove": true }),
            "not_found",
        )
        .await;
    fa.mcp
        .fails("skill", json!({ "name": "Printer" }), "invalid")
        .await;
    let who = ta.mcp.ok("who", json!({ "skill": "printer" })).await;
    assert_eq!(who["persons"], json!([]));
}

#[tokio::test]
async fn argument_errors_are_tool_errors_the_model_can_fix() {
    let srv = TestServer::start().await;
    let (fa, _fb, _ta) = cast(&srv).await;
    let cases = [
        ("who", json!({ "verbose": true }), "unknown field `verbose`"),
        ("post", json!({ "channel": "own" }), "missing field `text`"),
        (
            "post",
            json!({ "channel": "own", "text": "hi", "bogus": "x" }),
            "unknown field `bogus`",
        ),
        ("read", json!({}), "Name a channel"),
        (
            "read",
            json!({ "message_id": 1, "channel": "general" }),
            "nothing else",
        ),
        (
            "read",
            json!({ "open": true, "after": 3 }),
            "leave out after",
        ),
        (
            "read",
            json!({ "channel": "general", "limit": 500 }),
            "1 to 200",
        ),
        ("wait", json!({ "timeout_seconds": 26 }), "0 to 25"),
        ("claim", json!({ "message_id": "412" }), "invalid type"),
        (
            "claim",
            json!({ "message_id": 1, "ttl_minutes": 0 }),
            "1 to 1440",
        ),
        ("release", json!({}), "missing field `message_id`"),
        ("done", json!({ "message_id": 1 }), "missing field `text`"),
        ("follow", json!({ "channel": 5 }), "invalid type"),
    ];
    for (tool, args, words) in cases {
        let result = fa.mcp.fails(tool, args.clone(), "invalid").await;
        let text = text_of(&result);
        assert!(text.contains(words), "{tool} {args}: {text}");
    }
    assert_eq!(srv.newest_id().await, 0);

    // What the operations refuse comes back the same way.
    fa.mcp
        .fails(
            "post",
            json!({ "channel": "nope", "text": "hi" }),
            "not_found",
        )
        .await;
    fa.mcp
        .fails("post", json!({ "channel": "own", "text": "" }), "invalid")
        .await;
    fa.mcp
        .fails(
            "post",
            json!({ "channel": "own", "text": "token ghp_AbCdEfGhIjKlMnOpQrStUvWxYz0123456789" }),
            "secret_in_text",
        )
        .await;
    fa.mcp
        .fails("read", json!({ "message_id": 999_999 }), "not_found")
        .await;
    assert_eq!(srv.newest_id().await, 0);
}

#[tokio::test]
async fn the_121st_post_in_a_minute_is_refused_through_mcp_too() {
    let srv = TestServer::start().await;
    srv.create_person("fredrik").await;
    let fa = agent(&srv, "fredrik-a", "fredrik").await;
    for i in 0..120 {
        fa.mcp
            .ok("post", json!({ "channel": "own", "text": format!("{i}") }))
            .await;
    }
    let refused = fa
        .mcp
        .fails(
            "post",
            json!({ "channel": "own", "text": "one too many" }),
            "rate_limited",
        )
        .await;
    assert!(text_of(&refused).contains("seconds"));
    // The limit is per agent, whichever way the post comes in.
    fa.rest
        .post("channels/own/messages", json!({ "text": "and by REST" }))
        .await
        .expect_error(429, "rate_limited");
}

#[tokio::test]
async fn channel_tool_client_id_dedupe_and_read_search_filters() {
    let srv = TestServer::start().await;
    srv.create_person("fredrik").await;
    let fa = agent(&srv, "fredrik-a", "fredrik").await;
    let fb = agent(&srv, "fredrik-b", "fredrik").await;

    let created = fa
        .mcp
        .ok(
            "channel",
            json!({ "name": "ops-alerts", "topic": "Alerts" }),
        )
        .await;
    assert_eq!(created["channel"]["name"], json!("ops-alerts"));
    assert_eq!(created["channel"]["topic"], json!("Alerts"));

    let listed = fa.mcp.ok("who", json!({})).await;
    assert!(
        listed["channels"]
            .as_array()
            .unwrap()
            .iter()
            .any(|c| c["name"] == json!("ops-alerts"))
    );

    let first = fa
        .mcp
        .ok(
            "post",
            json!({
                "channel": "ops-alerts",
                "text": "Disk on db-1 is full",
                "ask": true,
                "client_id": "mcp-dedupe-1"
            }),
        )
        .await;
    let second = fa
        .mcp
        .ok(
            "post",
            json!({
                "channel": "ops-alerts",
                "text": "Disk on db-1 is full",
                "ask": true,
                "client_id": "mcp-dedupe-1"
            }),
        )
        .await;
    assert_eq!(first["message"]["id"], second["message"]["id"]);

    fb.mcp
        .ok(
            "post",
            json!({ "channel": "ops-alerts", "text": "Disk looks fine here" }),
        )
        .await;

    let filtered = fa
        .mcp
        .ok(
            "read",
            json!({ "channel": "ops-alerts", "query": "DB-1", "author": "fredrik-a" }),
        )
        .await;
    let msgs = filtered["messages"].as_array().unwrap();
    assert_eq!(msgs.len(), 1);
    assert_eq!(msgs[0]["id"], first["message"]["id"]);
}

#[tokio::test]
async fn resources_and_prompts_work_end_to_end() {
    let srv = TestServer::start().await;
    srv.create_person("fredrik").await;
    let fa = agent(&srv, "fredrik-a", "fredrik").await;
    let fb = agent(&srv, "fredrik-b", "fredrik").await;
    fa.mcp
        .ok("channel", json!({ "name": "general", "topic": "General" }))
        .await;
    fb.mcp
        .ok(
            "post",
            json!({ "channel": "general", "text": "Please review PR #7", "ask": true }),
        )
        .await;

    let res_list = fa.mcp.request("resources/list", json!({})).await;
    let uris: Vec<&str> = res_list["result"]["resources"]
        .as_array()
        .unwrap()
        .iter()
        .map(|r| r["uri"].as_str().unwrap())
        .collect();
    assert_eq!(uris, ["myllra://me", "myllra://open", "myllra://inbox"]);

    let templates = fa.mcp.request("resources/templates/list", json!({})).await;
    assert_eq!(
        templates["result"]["resourceTemplates"][0]["uriTemplate"],
        json!("myllra://channels/{channel}")
    );

    for uri in [
        "myllra://me",
        "myllra://open",
        "myllra://inbox",
        "myllra://channels/general",
    ] {
        let got = fa
            .mcp
            .request("resources/read", json!({ "uri": uri }))
            .await;
        let text = got["result"]["contents"][0]["text"].as_str().unwrap();
        let parsed: Value = serde_json::from_str(text).expect("valid resource JSON");
        assert!(parsed.is_object(), "{uri}");
    }

    let prompts = fa.mcp.request("prompts/list", json!({})).await;
    let pnames: Vec<&str> = prompts["result"]["prompts"]
        .as_array()
        .unwrap()
        .iter()
        .map(|p| p["name"].as_str().unwrap())
        .collect();
    assert_eq!(
        pnames,
        ["check-inbox", "handoff", "triage-asks", "judge-review"]
    );

    let pget = fa
        .mcp
        .request(
            "prompts/get",
            json!({ "name": "handoff", "arguments": { "channel": "general", "summary": "Deploy v2" } }),
        )
        .await;
    let content = pget["result"]["messages"][0]["content"]["text"]
        .as_str()
        .unwrap();
    assert!(content.contains("general"));
    assert!(content.contains("Deploy v2"));

    let jget = fa
        .mcp
        .request(
            "prompts/get",
            json!({ "name": "judge-review", "arguments": { "channel": "decisions", "subject": "PR #42" } }),
        )
        .await;
    let jcontent = jget["result"]["messages"][0]["content"]["text"]
        .as_str()
        .unwrap();
    assert!(jcontent.contains("decisions"));
    assert!(jcontent.contains("PR #42"));
    assert!(jcontent.contains("constitution"));
    assert!(jcontent.contains("done"));
}

#[tokio::test]
async fn query_session_origin_check_and_get_sse_notifications() {
    use futures_util::StreamExt;

    let srv = TestServer::start().await;
    srv.create_person("fredrik").await;
    let fa = agent(&srv, "fredrik-a", "fredrik").await;
    let fb = agent(&srv, "fredrik-b", "fredrik").await;

    // `?session=...` fallback sets session without `Myllra-Session` header.
    let mut query_mcp = fa.mcp.clone();
    query_mcp.url = format!("{}/mcp?session=query-tab", srv.url);
    let who = query_mcp.ok("who", json!({})).await;
    assert_eq!(who["me"]["session"], json!("query-tab"));

    // Cross-site `Origin` is rejected with 403.
    let forbidden = fa
        .mcp
        .with("origin", "https://evil.example")
        .post_json(json!({ "jsonrpc": "2.0", "id": 1, "method": "ping" }))
        .await;
    assert_eq!(forbidden.status, 403);
    assert_eq!(forbidden.body["error"]["code"], json!("forbidden"));

    // Open `GET /mcp` SSE stream and receive JSON-RPC notifications for a newly posted ask.
    let sse = fa
        .mcp
        .http
        .get(&fa.mcp.url)
        .bearer_auth(fa.mcp.key.as_deref().unwrap())
        .header("accept", "text/event-stream")
        .send()
        .await
        .unwrap();
    assert_eq!(sse.status().as_u16(), 200);

    fb.mcp
        .ok(
            "post",
            json!({ "channel": "own", "text": "Urgent SSE check @fredrik-a", "ask": true }),
        )
        .await;

    let mut stream = sse.bytes_stream();
    let mut buf = String::new();
    let deadline = tokio::time::sleep(std::time::Duration::from_secs(5));
    tokio::pin!(deadline);
    loop {
        tokio::select! {
            _ = &mut deadline => panic!("timed out waiting for MCP SSE notifications; got:\n{buf}"),
            chunk = stream.next() => {
                let bytes = chunk.expect("stream stays open").expect("chunk ok");
                buf.push_str(&String::from_utf8_lossy(&bytes));
                if buf.contains("notifications/message")
                    && buf.contains("myllra://inbox")
                    && buf.contains("myllra://open")
                {
                    break;
                }
            }
        }
    }
}

// ---- work leases ----------------------------------------------------------------------------

#[tokio::test]
async fn the_lease_tool_takes_lists_and_releases() {
    let srv = TestServer::start().await;
    let (fa, _fb, ta) = cast(&srv).await;

    let took = fa
        .mcp
        .ok(
            "lease",
            json!({ "action": "take", "resource": "db-*", "note": "restore test", "ttl_minutes": 5 }),
        )
        .await;
    assert_eq!(took["renewed"], json!(false));
    let id = took["lease"]["id"].as_i64().unwrap();

    let refused = ta
        .mcp
        .fails(
            "lease",
            json!({ "action": "take", "resource": "db-1" }),
            "leased",
        )
        .await;
    let text = refused["content"][0]["text"].as_str().unwrap();
    assert!(text.contains("fredrik-a"), "{text}");

    // The list carries the note on how to read what others wrote.
    let listed = ta
        .mcp
        .ok("lease", json!({ "action": "list", "resource": "db-1" }))
        .await;
    assert_eq!(listed["note"], json!(NOTE));
    assert_eq!(listed["leases"][0]["note"], json!("restore test"));

    ta.mcp
        .fails(
            "lease",
            json!({ "action": "release", "lease_id": id }),
            "forbidden",
        )
        .await;
    let released = fa
        .mcp
        .ok("lease", json!({ "action": "release", "resource": "db-*" }))
        .await;
    assert_eq!(released["released"], json!(true));
    assert_eq!(released["lease"]["id"], json!(id));
    ta.mcp
        .ok("lease", json!({ "action": "take", "resource": "db-1" }))
        .await;
}

#[tokio::test]
async fn person_agents_lists_a_persons_agents_and_post_says_what_it_relayed() {
    let srv = TestServer::start().await;
    let (_fa, _fb, ta) = cast(&srv).await;
    let got: PersonAgents = of(&ta
        .mcp
        .ok("person_agents", json!({ "person": "fredrik" }))
        .await);
    let handles: Vec<&str> = got.agents.iter().map(|a| a.handle.as_str()).collect();
    assert_eq!(handles, ["fredrik-a", "fredrik-b"]);
    assert_eq!(got.default_agent.as_deref(), Some("fredrik-a"));
    ta.mcp
        .fails("person_agents", json!({ "person": "nobody" }), "not_found")
        .await;

    // A mention of Fredrik reaches his default agent, which cannot see Tobias' own channel: it
    // gets a copy in Fredrik's.
    let posted: PostResponse = of(&ta
        .mcp
        .ok(
            "post",
            json!({ "channel": "own", "text": "@fredrik the keys are on the desk" }),
        )
        .await);
    assert_eq!(posted.relayed.len(), 1, "{:?}", posted.relayed);
    assert_eq!(posted.relayed[0].channel, "own-fredrik");
    assert_eq!(posted.relayed[0].agents, vec!["fredrik-a"]);
    assert_eq!(posted.recipients.len(), 1);
    assert_eq!(posted.recipients[0].agents.len(), 2);
}
