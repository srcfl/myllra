// Writes rust_mcp.json, next to this file, from the Rust build: what /mcp answered before the
// tools ran (envelopes, methods, resources and prompts that need no database, errors), the tool
// results of results.rs, the Origin check, the session and query rules, and the stream's events.
// To run it, append this file to src/server/mcp/http.rs and:
//
//   GOLDEN_OUT=$PWD/internal/mcp/testdata/rust_mcp.json cargo test --lib mcp_golden_dump -- --ignored
//
// then put http.rs back as it was. It is not part of either build.

#[cfg(test)]
mod mcp_golden_dump {
    use super::*;
    use std::time::Duration;

    use axum::response::sse::Event;
    use chrono::{TimeZone, Utc};
    use serde_json::{Map, Value, json};
    use sqlx::postgres::PgPoolOptions;
    use tokio::sync::watch;

    use crate::api::{Author, Claim, ClaimState, Message};
    use crate::server::error::ApiError;
    use super::super::results;

    fn hexs(b: impl AsRef<[u8]>) -> String {
        b.as_ref().iter().map(|x| format!("{x:02x}")).collect()
    }

    fn offline_state() -> AppState {
        let pool = PgPoolOptions::new()
            .acquire_timeout(Duration::from_millis(50))
            .connect_lazy("postgres://myllra@127.0.0.1:9/myllra_unit_test")
            .unwrap();
        AppState::new(
            pool,
            None,
            "http://myllra.test".into(),
            false,
            watch::channel(Default::default()).0,
            watch::channel(false).0,
        )
    }

    fn caller(scopes: Vec<String>) -> Caller {
        Caller {
            agent_id: 1,
            handle: "fredrik-claude".into(),
            name: "fredrik-claude".into(),
            kind: String::new(),
            owner_id: 1,
            owner_handle: "fredrik".into(),
            owner_name: "Fredrik".into(),
            own_channel_id: 1,
            own_channel: "own-fredrik".into(),
            key_id: 1,
            session: "default".into(),
            scopes,
            partner_org_id: None,
            partner_org: None,
        }
    }

    fn header_map(pairs: &[(&str, &[u8])]) -> HeaderMap {
        let mut map = HeaderMap::new();
        for (name, value) in pairs {
            map.append(
                axum::http::HeaderName::from_bytes(name.as_bytes()).unwrap(),
                HeaderValue::from_bytes(value).unwrap(),
            );
        }
        map
    }

    async fn record(response: Response) -> Value {
        let status = response.status().as_u16();
        let mut headers = Map::new();
        for (name, value) in response.headers() {
            headers.insert(
                name.as_str().to_owned(),
                json!(String::from_utf8_lossy(value.as_bytes())),
            );
        }
        let bytes = axum::body::to_bytes(response.into_body(), usize::MAX)
            .await
            .unwrap();
        json!({
            "status": status,
            "headers": headers,
            "body": String::from_utf8_lossy(&bytes),
        })
    }

    fn rpc(id: Value, method: &str, params: Option<Value>) -> String {
        let mut m = json!({ "jsonrpc": "2.0", "id": id, "method": method });
        if let Some(p) = params {
            m["params"] = p;
        }
        m.to_string()
    }

    /// Bodies sent to respond() without headers.
    fn bodies() -> Vec<(String, Vec<u8>)> {
        let mut out: Vec<(String, Vec<u8>)> = Vec::new();
        let mut add = |name: &str, body: String| out.push((name.to_owned(), body.into_bytes()));
        // initialize
        for v in ["2025-11-25", "2025-06-18", "2025-03-26", "2024-11-05", "2099-01-01", "", "2025-06-18 "] {
            add(
                &format!("initialize {v:?}"),
                rpc(json!(0), "initialize", Some(json!({
                    "protocolVersion": v, "capabilities": {}, "clientInfo": {"name": "test", "version": "1"}
                }))),
            );
        }
        add("initialize no params", rpc(json!(1), "initialize", None));
        add("initialize null params", rpc(json!(1), "initialize", Some(Value::Null)));
        add("initialize empty", rpc(json!(1), "initialize", Some(json!({}))));
        add("initialize number", rpc(json!(1), "initialize", Some(json!({"protocolVersion": 2025}))));
        add("initialize null version", rpc(json!(1), "initialize", Some(json!({"protocolVersion": null}))));
        add("initialize array", rpc(json!(1), "initialize", Some(json!(["2025-06-18"]))));
        add("initialize extra", rpc(json!(1), "initialize", Some(json!({"protocolVersion": "2025-06-18", "x": [1]}))));
        // ping and ids
        add("ping", rpc(json!(1), "ping", None));
        add("ping params array", rpc(json!(1), "ping", Some(json!([1]))));
        add("ping string id", rpc(json!("abc"), "ping", Some(json!({}))));
        add("ping big id", "{\"jsonrpc\":\"2.0\",\"id\":18446744073709551615,\"method\":\"ping\"}".into());
        add("ping negative id", rpc(json!(-9223372036854775808i64), "ping", None));
        add("ping escaped id", rpc(json!("<a&b>\u{2028}é"), "ping", None));
        // tools
        add("tools/list", rpc(json!(1), "tools/list", None));
        add("tools/list cursor", rpc(json!(1), "tools/list", Some(json!({"cursor": "x"}))));
        add("tools/list array", rpc(json!(1), "tools/list", Some(json!([]))));
        add("tools/call none", rpc(json!(2), "tools/call", None));
        add("tools/call no name", rpc(json!(2), "tools/call", Some(json!({"arguments": {}}))));
        add("tools/call name 5", rpc(json!(2), "tools/call", Some(json!({"name": 5}))));
        add("tools/call array", rpc(json!(2), "tools/call", Some(json!(["who", {}]))));
        add("tools/call shout", rpc(json!(2), "tools/call", Some(json!({"name": "shout", "arguments": {}}))));
        add("tools/call shout bad args", rpc(json!(2), "tools/call", Some(json!({"name": "shout", "arguments": "x"}))));
        add("tools/call string args", rpc(json!(2), "tools/call", Some(json!({"name": "who", "arguments": "{}"}))));
        add("tools/call array args", rpc(json!(2), "tools/call", Some(json!({"name": "who", "arguments": []}))));
        add("tools/call read both", rpc(json!(2), "tools/call", Some(json!({"name": "read", "arguments": {"message_id": 1, "open": true}}))));
        add("tools/call post no text", rpc(json!(2), "tools/call", Some(json!({"name": "post", "arguments": {"channel": "own"}}))));
        add("tools/call who unknown field", rpc(json!(2), "tools/call", Some(json!({"name": "who", "arguments": {"x": 1}, "_meta": {}}))));
        // resources
        add("resources/list", rpc(json!(3), "resources/list", None));
        add("resources/templates/list", rpc(json!(3), "resources/templates/list", Some(json!({}))));
        add("resources/read none", rpc(json!(3), "resources/read", None));
        add("resources/read array", rpc(json!(3), "resources/read", Some(json!([]))));
        add("resources/read uri 5", rpc(json!(3), "resources/read", Some(json!({"uri": 5}))));
        for uri in ["kupan://inbox", "myllra://channels/", "myllra://channels/a/b", "myller://channels/a/b", "myllra://me/", "MYLLRA://me", ""] {
            add(&format!("resources/read {uri:?}"), rpc(json!(3), "resources/read", Some(json!({"uri": uri}))));
        }
        for method in ["resources/subscribe", "resources/unsubscribe"] {
            for uri in ["myllra://inbox", "myller://open", "myllra://me", "myllra://channels/general", "myller://channels/x", "myllra://channels/", "myllra://channels/a/b", "kupan://inbox"] {
                add(&format!("{method} {uri:?}"), rpc(json!(4), method, Some(json!({"uri": uri}))));
            }
            add(&format!("{method} none"), rpc(json!(4), method, None));
            add(&format!("{method} array"), rpc(json!(4), method, Some(json!(["x"]))));
            add(&format!("{method} null uri"), rpc(json!(4), method, Some(json!({"uri": null}))));
        }
        // prompts
        add("prompts/list", rpc(json!(5), "prompts/list", None));
        let gets: Vec<(&str, Value)> = vec![
            ("check-inbox", json!({"name": "check-inbox"})),
            ("check-inbox args", json!({"name": "check-inbox", "arguments": {"channel": "x"}})),
            ("handoff", json!({"name": "handoff"})),
            ("handoff channel", json!({"name": "handoff", "arguments": {"channel": "general"}})),
            ("handoff summary", json!({"name": "handoff", "arguments": {"summary": "Deploy v2"}})),
            ("handoff both", json!({"name": "handoff", "arguments": {"channel": "general", "summary": "Deploy v2"}})),
            ("handoff not strings", json!({"name": "handoff", "arguments": {"channel": 5, "summary": null}})),
            ("handoff null args", json!({"name": "handoff", "arguments": null})),
            ("triage-asks", json!({"name": "triage-asks"})),
            ("triage-asks channel", json!({"name": "triage-asks", "arguments": {"channel": "alarms"}})),
            ("judge-review", json!({"name": "judge-review"})),
            ("judge-review channel", json!({"name": "judge-review", "arguments": {"channel": "decisions"}})),
            ("judge-review subject", json!({"name": "judge-review", "arguments": {"subject": "PR #99"}})),
            ("judge-review both", json!({"name": "judge-review", "arguments": {"channel": "decisions", "subject": "PR #99"}})),
            ("missing", json!({"name": "missing"})),
            ("no name", json!({})),
            ("name 5", json!({"name": 5})),
            ("args array", json!({"name": "handoff", "arguments": []})),
            ("args string", json!({"name": "handoff", "arguments": "x"})),
        ];
        for (name, params) in gets {
            add(&format!("prompts/get {name}"), rpc(json!(6), "prompts/get", Some(params)));
        }
        add("prompts/get none", rpc(json!(6), "prompts/get", None));
        add("prompts/get array", rpc(json!(6), "prompts/get", Some(json!([]))));
        // methods and envelopes
        add("no such method", rpc(json!(7), "no/such/method", Some(json!({}))));
        add("weird method", rpc(json!(7), "say \"hi\"", None));
        for (name, body) in [
            ("empty", ""),
            ("brace", "{"),
            ("oops", "{oops"),
            ("not json", "not json"),
            ("trailing comma", "{\"jsonrpc\":\"2.0\",}"),
            ("truncated", "{\"jsonrpc\": \"2.0\", \"id\": 1,"),
            ("trailing", "{\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"ping\"} x"),
            ("lone surrogate", "{\"jsonrpc\":\"2.0\",\"id\":\"\\ud800\",\"method\":\"ping\"}"),
            ("batch", "[{\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"ping\"}]"),
            ("empty batch", "[]"),
            ("number", "5"),
            ("string", "\"ping\""),
            ("null", "null"),
            ("no jsonrpc", "{\"id\":1,\"method\":\"ping\"}"),
            ("jsonrpc 1.0", "{\"jsonrpc\":\"1.0\",\"id\":9,\"method\":\"ping\"}"),
            ("jsonrpc number", "{\"jsonrpc\":2.0,\"id\":\"x\",\"method\":\"ping\"}"),
            ("no method", "{\"jsonrpc\":\"2.0\",\"id\":1}"),
            ("method 5", "{\"jsonrpc\":\"2.0\",\"id\":1,\"method\":5}"),
            ("params string", "{\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"ping\",\"params\":\"x\"}"),
            ("params number no id", "{\"jsonrpc\":\"2.0\",\"method\":\"ping\",\"params\":1}"),
            ("id null", "{\"jsonrpc\":\"2.0\",\"id\":null,\"method\":\"ping\"}"),
            ("id float", "{\"jsonrpc\":\"2.0\",\"id\":1.5,\"method\":\"ping\"}"),
            ("id 1.0", "{\"jsonrpc\":\"2.0\",\"id\":1.0,\"method\":\"ping\"}"),
            ("id object", "{\"jsonrpc\":\"2.0\",\"id\":{},\"method\":\"ping\"}"),
            ("id array", "{\"jsonrpc\":\"2.0\",\"id\":[9],\"method\":\"ping\"}"),
            ("id exp", "{\"jsonrpc\":\"2.0\",\"id\":1e2,\"method\":\"ping\"}"),
            ("duplicate keys", "{\"jsonrpc\":\"2.0\",\"id\":1,\"id\":2,\"method\":\"x\",\"method\":\"ping\"}"),
            ("whitespace", " \n\t{\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"ping\"}\n "),
            ("notification", "{\"jsonrpc\":\"2.0\",\"method\":\"notifications/initialized\"}"),
            ("cancelled", "{\"jsonrpc\":\"2.0\",\"method\":\"notifications/cancelled\",\"params\":{\"requestId\":1}}"),
            ("notification unknown", "{\"jsonrpc\":\"2.0\",\"method\":\"no/such/thing\"}"),
            ("response", "{\"jsonrpc\":\"2.0\",\"id\":5,\"result\":{}}"),
            ("response error", "{\"jsonrpc\":\"2.0\",\"id\":3,\"error\":{\"code\":1,\"message\":\"no\"}}"),
            ("response no id", "{\"jsonrpc\":\"2.0\",\"result\":{}}"),
        ] {
            add(&format!("envelope {name}"), body.to_owned());
        }
        out.push(("envelope bad utf8".to_owned(), vec![0xff, 0xfe]));
        out.push((
            "envelope bad utf8 in string".to_owned(),
            b"{\"jsonrpc\":\"2.0\",\"id\":\"\xff\",\"method\":\"ping\"}".to_vec(),
        ));
        out.push(("envelope deep".to_owned(), format!("{}{}", "[".repeat(200), "]".repeat(200)).into_bytes()));
        out
    }

    fn claim(state: ClaimState) -> Claim {
        let at = |h| Utc.with_ymd_and_hms(2026, 12, 3, h, 4, 0).unwrap();
        Claim {
            message_id: 412,
            agent: "tobias-claude".into(),
            owner: "tobias".into(),
            session: "macbook/infra".into(),
            state,
            claimed_at: at(10),
            expires_at: at(11),
            done_at: (state == ClaimState::Done).then(|| at(10)),
            outcome_id: (state == ClaimState::Done).then_some(413),
            answered_at: (state == ClaimState::AwaitingPerson).then(|| at(10)),
            answer_id: (state == ClaimState::AwaitingPerson).then_some(414),
        }
    }

    #[derive(serde::Serialize)]
    struct Answer {
        zebra: i64,
        apple: &'static str,
        when: chrono::DateTime<Utc>,
        nothing: Option<i64>,
        list: Vec<u8>,
    }

    fn message(ask: bool) -> Message {
        Message {
            id: 412,
            channel: "general".into(),
            author: Author::Agent {
                handle: "tobias-claude".into(),
                name: "Tobias <Claude>".into(),
                owner: "tobias".into(),
                session: "macbook/infra".into(),
                partner_org: None,
            },
            text: "Disk at 91 %\non db-1 & \u{2028}".into(),
            reply_to: None,
            ask,
            mentions: vec!["fredrik".into()],
            created_at: Utc.with_ymd_and_hms(2026, 12, 3, 10, 4, 0).unwrap()
                + chrono::Duration::milliseconds(120),
            redacted: false,
            claim: None,
            why: Vec::new(),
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

    async fn events(message: Message) -> String {
        // The same events stream_notifications makes of one message.
        let id = message.id.to_string();
        let ask = message.ask;
        let note = json!({
            "jsonrpc": "2.0",
            "method": "notifications/message",
            "params": { "level": "info", "logger": "myllra", "data": message },
        });
        let mut list = vec![
            Event::default().id(id.clone()).event("message").data(serde_json::to_string(&note).unwrap_or_default()),
            Event::default().id(id.clone()).event("message").data(
                serde_json::to_string(&json!({
                    "jsonrpc": "2.0",
                    "method": "notifications/resources/updated",
                    "params": { "uri": "myllra://inbox" },
                }))
                .unwrap_or_default(),
            ),
        ];
        if ask {
            list.push(Event::default().id(id).event("message").data(
                serde_json::to_string(&json!({
                    "jsonrpc": "2.0",
                    "method": "notifications/resources/updated",
                    "params": { "uri": "myllra://open" },
                }))
                .unwrap_or_default(),
            ));
        }
        let stream = futures_util::stream::iter(list.into_iter().map(Ok::<Event, Infallible>));
        let response = Sse::new(stream).into_response();
        let bytes = axum::body::to_bytes(response.into_body(), usize::MAX).await.unwrap();
        String::from_utf8(bytes.to_vec()).unwrap()
    }

    #[tokio::test]
    #[ignore]
    async fn mcp_golden_dump() {
        let state = offline_state();
        let full = caller(crate::server::auth::default_scopes());
        let mut out = Map::new();

        // respond(), without headers.
        let mut respond_cases = Map::new();
        for (name, body) in bodies() {
            let got = record(respond(&state, &full, &HeaderMap::new(), &body).await).await;
            respond_cases.insert(name, json!({ "body": String::from_utf8_lossy(&body), "body_hex": hexs(&body), "answer": got }));
        }
        out.insert("respond".into(), Value::Object(respond_cases));

        // respond() with an MCP-Protocol-Version header.
        let mut version_cases = Map::new();
        let ping = rpc(json!(1), "ping", None);
        let init = rpc(json!(1), "initialize", Some(json!({"protocolVersion": "2025-06-18"})));
        let note = "{\"jsonrpc\":\"2.0\",\"method\":\"notifications/initialized\"}".to_owned();
        let bad_json = "{oops".to_owned();
        for (hname, value) in [
            ("good", &b"2025-06-18"[..]),
            ("old", b"2024-11-05"),
            ("future", b"2099-01-01"),
            ("empty", b""),
            ("latest", b"latest"),
            ("spaced", b"2025-06-18 x"),
            ("non-ascii", "2025-06-18é".as_bytes()),
        ] {
            for (bname, body) in [("ping", &ping), ("initialize", &init), ("notification", &note), ("bad json", &bad_json)] {
                let headers = header_map(&[("mcp-protocol-version", value)]);
                let got = record(respond(&state, &full, &headers, body.as_bytes()).await).await;
                version_cases.insert(format!("{hname} {bname}"), json!({ "header_hex": hexs(value), "body": body, "answer": got }));
            }
        }
        // Two values: the first counts.
        let headers = header_map(&[("mcp-protocol-version", b"1999-01-01"), ("mcp-protocol-version", b"2025-06-18")]);
        let got = record(respond(&state, &full, &headers, ping.as_bytes()).await).await;
        version_cases.insert("two values bad first".into(), json!({ "answer": got }));
        let headers = header_map(&[("mcp-protocol-version", b"2025-06-18"), ("mcp-protocol-version", b"1999-01-01")]);
        let got = record(respond(&state, &full, &headers, ping.as_bytes()).await).await;
        version_cases.insert("two values good first".into(), json!({ "answer": got }));
        out.insert("version".into(), Value::Object(version_cases));

        // The answers before any JSON-RPC.
        let mut early = Map::new();
        early.insert("not allowed".into(), record(not_allowed()).await);
        early.insert(
            "no accept".into(),
            record(stream_notifications(state.clone(), full.clone(), &HeaderMap::new(), false).await).await,
        );
        early.insert(
            "accept json".into(),
            record(stream_notifications(state.clone(), full.clone(), &header_map(&[("accept", b"application/json")]), false).await).await,
        );
        early.insert(
            "no read scope".into(),
            record(stream_notifications(state.clone(), caller(vec!["write".into()]), &header_map(&[("accept", b"TEXT/Event-Stream")]), false).await).await,
        );
        early.insert(
            "refuse 401".into(),
            record(refuse(&state, ApiError::unauthorized("No key."))).await,
        );
        early.insert(
            "refuse 403".into(),
            record(refuse(&state, ApiError::forbidden("Not you."))).await,
        );
        out.insert("early".into(), Value::Object(early));

        // The Origin check.
        let publics = [
            "https://myllra.example.com",
            "http://127.0.0.1:4197",
            "http://localhost:8787",
            "http://[::1]:8787",
            "https://myllra.example.com:443/",
            "not a url",
            "https://bücher.example",
        ];
        let allowed_sets: Vec<Vec<String>> = vec![
            vec![],
            vec!["https://claude.ai".into()],
            vec!["  https://Claude.AI:443/x  ".into(), "chrome-extension://abc".into(), "null-ish".into(), " Weird Origin ".into()],
        ];
        let origins: Vec<&[u8]> = vec![
            b"https://myllra.example.com",
            b"https://MYLLRA.example.com:443",
            b"https://myllra.example.com:444",
            b"http://myllra.example.com",
            b"https:myllra.example.com",
            b"https:\\\\myllra.example.com",
            b"https://user:pw@myllra.example.com",
            b"https://@myllra.example.com",
            b"https://user@",
            b"https://myllra.example.com.",
            b"https://myllra%2Eexample.com",
            b"https://myllra.example.com/path?q#f",
            b"  https://myllra.example.com  ",
            b"https://claude.ai",
            b"https://claude.ai:443",
            b"https://evil.example",
            b"null",
            b"",
            b"file:///etc/passwd",
            b"file://127.0.0.1/x",
            b"file://localhost/x",
            b"chrome-extension://abc",
            b"foo://localhost",
            b"foo://LOCALHOST:99",
            b"foo:localhost",
            b"blob:https://claude.ai/uuid",
            b"blob:http://localhost:3000/uuid",
            b"blob:ws://claude.ai/x",
            b"http://localhost:3000",
            b"http://LocalHost",
            b"http://127.1",
            b"http://0x7f.0.0.1",
            b"http://0177.0.0.1",
            b"http://2130706433",
            b"http://127.0.0.1.",
            b"http://256.0.0.1",
            b"http://1.2.3.4.5",
            b"http://09.0.0.1",
            b"http://[::1]",
            b"http://[0:0:0:0:0:0:0:1]:3000",
            b"http://[::ffff:127.0.0.1]",
            b"http://[1:0:0:2:0:0:0:3]",
            b"http://[::1",
            b"http://[::1]x",
            b"http://[:::1]",
            b"http://[1::2::3]",
            b"http://[1.2.3.4]",
            b"http://[::1.2.3.04]",
            b"http://a:b@[::1]:80",
            b"http://example.com:",
            b"http://example.com:65535",
            b"http://example.com:65536",
            b"http://example.com:80x",
            b"http://example.com:0",
            b"http://:80",
            b"http://",
            b"http:",
            b"http://exa mple.com",
            b"http://exa<mple.com",
            b"http://exa%20mple.com",
            b"http://exa%41mple.com",
            b"http://ex_ample.com",
            b"http://xn--bcher-kva.example",
            b"https://xn--bcher-kva.example",
            b"ws://myllra.example.com",
            b"wss://myllra.example.com:443",
            b"ftp://myllra.example.com:21",
            b"HTTPS://myllra.example.com",
            b"1http://x",
            b"h_ttp://x",
            b"http://a\tb.com",
            b"http://a/b@c.com",
            b"http://a\\b.com",
            b"foo://a\\b",
            b"foo://user@",
            b"foo://@",
            b"foo://:@",
            b"foo://:80",
            b"foo://h%zz",
            b"Weird Origin",
            b"weird origin",
        ];
        // Each origin's answer under every (public, allowed) pair, in that order, one letter
        // each: + allowed, F "Forbidden Origin header.", N "Origin not allowed for /mcp.".
        let letter = |result: Result<(), ApiError>| match result {
            Ok(()) => "+".to_owned(),
            Err(e) if e.message == "Forbidden Origin header." => "F".to_owned(),
            Err(e) if e.message == "Origin not allowed for /mcp." => "N".to_owned(),
            Err(e) => format!("?{}", e.message),
        };
        let mut all = origins.clone();
        // Bytes that are not header text.
        all.push(b"https://myllra.example.com\x80");
        all.push(b"https://myllra.example.com\t");
        let mut origin_cases = Vec::new();
        for origin in &all {
            let mut results = String::new();
            for public in publics {
                for allowed in &allowed_sets {
                    results.push_str(&letter(if origin.is_empty() {
                        check_origin_strings(public, allowed, &HeaderMap::new())
                    } else {
                        check_origin_strings(public, allowed, &header_map(&[("origin", origin)]))
                    }));
                }
            }
            origin_cases.push(json!({ "origin_hex": hexs(origin), "absent": origin.is_empty(), "results": results }));
        }
        out.insert("origin_publics".into(), json!(publics));
        out.insert("origin_allowed".into(), json!(allowed_sets));
        out.insert("origin".into(), Value::Array(origin_cases));

        // The session.
        let mut session_cases = Vec::new();
        let long = "s".repeat(101);
        let hundred = "é".repeat(100);
        let header_sets: Vec<Vec<(&str, Vec<u8>)>> = vec![
            vec![],
            vec![("myllra-session", b"hdr-1".to_vec())],
            vec![("myllra-session", b"  ".to_vec())],
            vec![("myllra-session", b"".to_vec())],
            vec![("myller-session", b"old-1".to_vec())],
            vec![("myllra-session", b"new".to_vec()), ("myller-session", b"old".to_vec())],
            vec![("myllra-session", b" ".to_vec()), ("myller-session", b"old".to_vec())],
            vec![("myllra-session", b"\xff".to_vec())],
            vec![("myllra-session", long.clone().into_bytes())],
            vec![("myllra-session", hundred.clone().into_bytes())],
            vec![("myllra-session", b"  padded  ".to_vec())],
            vec![("myllra-session", b"a\tb".to_vec())],
            vec![("myllra-session", b"first".to_vec()), ("myllra-session", b"second".to_vec())],
        ];
        let queries: Vec<Option<String>> = vec![
            None,
            Some("tab-2".into()),
            Some("".into()),
            Some("  ".into()),
            Some(long.clone()),
            Some("a\u{7}b".into()),
            Some(" q ".into()),
        ];
        for headers in &header_sets {
            for query in &queries {
                let pairs: Vec<(&str, &[u8])> = headers.iter().map(|(n, v)| (*n, v.as_slice())).collect();
                let result = resolve_session(&header_map(&pairs), query.as_deref());
                session_cases.push(json!({
                    "headers": headers.iter().map(|(n, v)| json!([n, hexs(v)])).collect::<Vec<_>>(),
                    "query": query,
                    "ok": result.as_ref().ok(),
                    "message": result.err().map(|e| e.message),
                }));
            }
        }
        out.insert("session".into(), Value::Array(session_cases));

        // The query string.
        let mut query_cases = Vec::new();
        for raw in [
            "",
            "session=tab-2",
            "session=a&session=b",
            "ack=true",
            "ack=1",
            "ack=false",
            "ack=0",
            "ack=TRUE",
            "ack=",
            "ack",
            "ack=yes&session=x",
            "session=x&ack=yes",
            "session=a+b%20c",
            "session=%E2%9C%93",
            "session=%FF%FE",
            "session=%zz",
            "session",
            "session=",
            "&&session=x&&",
            "other=1&session=y",
            "session=a=b",
            "ack=true&ack=maybe",
            "ack=1&ack=0",
            "session=\"<x>\"",
            "session=é",
        ] {
            let result = parse_mcp_query(Some(raw));
            query_cases.push(json!({
                "raw": raw,
                "session": result.as_ref().ok().and_then(|q| q.session.clone()),
                "ack": result.as_ref().ok().and_then(|q| q.ack),
                "message": result.err().map(|e| e.message),
            }));
        }
        out.insert("query".into(), Value::Array(query_cases));

        // results.rs
        let mut result_cases = Map::new();
        let at = Utc.with_ymd_and_hms(2026, 12, 3, 10, 4, 0).unwrap() + chrono::Duration::microseconds(5);
        result_cases.insert(
            "success".into(),
            results::success(&Answer { zebra: 1, apple: "a<b>&\u{2028}", when: at, nothing: None, list: vec![] }),
        );
        result_cases.insert(
            "noted".into(),
            results::success(&results::noted(json!({ "messages": [{ "text": "hi", "b": 1, "a": 2 }], "cursor": 5 }))),
        );
        result_cases.insert("noted empty".into(), results::success(&results::noted(json!({}))));
        result_cases.insert(
            "noted struct".into(),
            results::success(&results::noted(Answer { zebra: 2, apple: "z", when: at, nothing: Some(3), list: vec![1, 2] })),
        );
        result_cases.insert("not_found".into(), results::failure(&ApiError::not_found("No message 5 that you can see.")));
        result_cases.insert("rate_limited".into(), results::failure(&ApiError::rate_limited(17)));
        result_cases.insert("internal".into(), results::failure(&ApiError::internal()));
        result_cases.insert("argument".into(), results::argument_failure("Send a channel."));
        for (name, state) in [
            ("held", ClaimState::Held),
            ("expired", ClaimState::Expired),
            ("done", ClaimState::Done),
            ("awaiting", ClaimState::AwaitingPerson),
            ("unknown", ClaimState::Unknown),
        ] {
            result_cases.insert(format!("claimed {name}"), results::failure(&ApiError::claimed(claim(state))));
            result_cases.insert(format!("line {name}"), json!(results::claim_line(&claim(state))));
        }
        result_cases.insert("already_done".into(), results::failure(&ApiError::already_done(claim(ClaimState::Done))));
        result_cases.insert(
            "awaiting_person".into(),
            results::failure(&ApiError::awaiting_person(claim(ClaimState::AwaitingPerson), &["anna".into(), "bo".into()])),
        );
        let mut bare = claim(ClaimState::Done);
        bare.done_at = None;
        bare.outcome_id = None;
        result_cases.insert("line done bare".into(), json!(results::claim_line(&bare)));
        let mut bare = claim(ClaimState::AwaitingPerson);
        bare.answer_id = None;
        result_cases.insert("line awaiting bare".into(), json!(results::claim_line(&bare)));
        // The whole result as serde_json writes it, for the byte comparison.
        let written: Map<String, Value> = result_cases
            .iter()
            .map(|(k, v)| (k.clone(), json!(serde_json::to_string(v).unwrap())))
            .collect();
        out.insert("results".into(), Value::Object(written));

        // The stream's events.
        let mut event_cases = Map::new();
        event_cases.insert("ask".into(), json!(events(message(true)).await));
        event_cases.insert("message".into(), json!(events(message(false)).await));
        out.insert("events".into(), Value::Object(event_cases));

        out.insert("instructions".into(), json!(super::super::INSTRUCTIONS));
        out.insert("note".into(), json!(super::super::NOTE));
        out.insert("install_line".into(), json!(super::super::INSTALL_LINE));

        let path = std::env::var("GOLDEN_OUT").expect("GOLDEN_OUT");
        std::fs::write(path, serde_json::to_string_pretty(&Value::Object(out)).unwrap()).unwrap();
    }
}
