mod common;

use common::{Api, TestServer};
use myllra::api::{
    AgentInfo, AgentResponse, PersonResponse, PostResponse, RouteResponse, RouteStatus,
    RoutingFeedbackResponse, WaitResponse, Who,
};
use serde_json::{Value, json};

async fn mcp_call(api: &Api, name: &str, arguments: Value) -> Value {
    let body = api
        .post(
            "/mcp",
            json!({
                "jsonrpc": "2.0",
                "id": 1,
                "method": "tools/call",
                "params": {
                    "name": name,
                    "arguments": arguments,
                }
            }),
        )
        .await
        .expect(200)
        .json::<Value>();
    body["result"].clone()
}

#[tokio::test]
async fn smart_routing_specialist_match_fallback_and_ambiguity() {
    let srv = TestServer::start().await;
    srv.create_person("fredrik").await;
    srv.create_person("viktor").await;

    let caller = srv.new_agent("fredrik-bot", "fredrik").await;

    // 1. Viktor's first agent automatically becomes Viktor's default agent.
    let v_default_info: AgentInfo = srv
        .admin()
        .post(
            "admin/agents",
            json!({
                "handle": "viktor-default",
                "owner": "viktor",
                "description": "General inbox for Viktor; routes internally when no specialist matches"
            }),
        )
        .await
        .expect(201)
        .json::<AgentResponse>()
        .agent;
    assert!(v_default_info.is_default);

    // Add specialist bots with domain descriptions.
    let v_testby = srv
        .admin()
        .post(
            "admin/agents",
            json!({
                "handle": "viktor-testby",
                "owner": "viktor",
                "description": "Hanterar Testby solparksprojekt, växelriktare och drift"
            }),
        )
        .await
        .expect(201)
        .json::<AgentResponse>()
        .agent;
    assert!(!v_testby.is_default);

    srv.admin()
        .post(
            "admin/agents",
            json!({
                "handle": "viktor-kupol",
                "owner": "viktor",
                "description": "Kupol energiportal och smart laddning"
            }),
        )
        .await
        .expect(201);

    // 2. Specialist match (Swedish compound phrase).
    let matched: RouteResponse = caller
        .get("route?to=viktor&intent=skicka+till+viktors+bot+som+hanterar+testby-projektet")
        .await
        .expect(200)
        .json();
    assert_eq!(matched.outcome, RouteStatus::Matched);
    assert_eq!(matched.person.as_deref(), Some("viktor"));
    assert_eq!(matched.target_agent.as_deref(), Some("viktor-testby"));
    assert!(matched.suggestion.is_none());

    // 3. Unknown topic falls back cleanly to Viktor's default bot with explicit feedback.
    let fallback: RouteResponse = caller
        .get("route?to=viktor&intent=okänd+hyrkontrakt+lager")
        .await
        .expect(200)
        .json();
    assert_eq!(fallback.outcome, RouteStatus::FallbackDefault);
    assert_eq!(fallback.target_agent.as_deref(), Some("viktor-default"));
    assert!(fallback.suggestion.is_some());

    // 4. Ambiguous match between two equally matching specialists falls back to default bot.
    srv.admin()
        .post(
            "admin/agents",
            json!({
                "handle": "viktor-sol-nord",
                "owner": "viktor",
                "description": "Batteristyrning och analys"
            }),
        )
        .await
        .expect(201);
    srv.admin()
        .post(
            "admin/agents",
            json!({
                "handle": "viktor-sol-syd",
                "owner": "viktor",
                "description": "Batteristyrning och analys"
            }),
        )
        .await
        .expect(201);

    let ambiguous: RouteResponse = caller
        .get("route?to=viktor&intent=batteristyrning")
        .await
        .expect(200)
        .json();
    assert_eq!(ambiguous.outcome, RouteStatus::AmbiguousFallback);
    assert_eq!(ambiguous.target_agent.as_deref(), Some("viktor-default"));
    assert!(ambiguous.candidates.len() >= 2);

    // 5. Unknown person returns unroutable and records a feedback event.
    let unroutable: RouteResponse = caller
        .get("route?to=nobody-here&intent=status")
        .await
        .expect(200)
        .json();
    assert_eq!(unroutable.outcome, RouteStatus::Unroutable);
    assert!(unroutable.target_agent.is_none());

    // 6. Routing feedback defaults to issues (`outcome <> 'matched'`) and supports filters.
    let issues: RoutingFeedbackResponse = caller.get("routing/feedback").await.expect(200).json();
    assert_eq!(issues.events.len(), 3);
    assert!(
        issues
            .events
            .iter()
            .all(|e| e.outcome != RouteStatus::Matched)
    );
    assert_eq!(issues.events[0].outcome, RouteStatus::Unroutable);

    let all: RoutingFeedbackResponse = caller
        .get("routing/feedback?outcome=all&limit=10")
        .await
        .expect(200)
        .json();
    assert_eq!(all.events.len(), 4);
}

#[tokio::test]
async fn post_to_person_routes_delivers_to_right_bot_or_default_fallback() {
    let srv = TestServer::start().await;
    srv.create_person("fredrik").await;
    srv.create_person("viktor").await;

    let sender = srv.new_agent("fredrik-sender", "fredrik").await;

    let v_default_key = {
        srv.admin()
            .post(
                "admin/agents",
                json!({ "handle": "viktor-default", "owner": "viktor", "is_default": true }),
            )
            .await
            .expect(201);
        srv.create_key("viktor-default").await
    };
    let v_default = srv.agent(&v_default_key);

    let v_kund_key = {
        srv.admin()
            .post(
                "admin/agents",
                json!({
                    "handle": "viktor-kundportal",
                    "owner": "viktor",
                    "description": "Kundportalen, inloggning och kundvyer"
                }),
            )
            .await
            .expect(201);
        srv.create_key("viktor-kundportal").await
    };
    let v_kund = srv.agent(&v_kund_key);

    // Initialize cursors on both of Viktor's bots (neither follows #eng; delivery relies on routing).
    sender
        .post("channels", json!({ "name": "eng" }))
        .await
        .expect(201);
    assert!(
        v_default
            .get("wait?timeout=0")
            .await
            .expect(200)
            .json::<WaitResponse>()
            .messages
            .is_empty()
    );
    assert!(
        v_kund
            .get("wait?timeout=0")
            .await
            .expect(200)
            .json::<WaitResponse>()
            .messages
            .is_empty()
    );

    // Case A: Matched post to Viktor's kundportal bot delivers ONLY to viktor-kundportal.
    let post_matched: PostResponse = sender
        .post(
            "channels/eng/messages",
            json!({
                "text": "Behöver en ny exportknapp i kundportalen.",
                "to_person": "viktor",
                "intent": "kundportalen",
                "ask": true,
            }),
        )
        .await
        .expect(201)
        .json();
    let r = post_matched.routing.expect("routing outcome returned");
    assert_eq!(r.outcome, RouteStatus::Matched);
    assert_eq!(r.target_agent.as_deref(), Some("viktor-kundportal"));

    let kund_wait: WaitResponse = v_kund
        .get("wait?timeout=0&ack=true")
        .await
        .expect(200)
        .json();
    assert_eq!(kund_wait.messages.len(), 1);
    assert!(
        kund_wait.messages[0]
            .text
            .starts_with("@viktor-kundportal ")
    );
    assert!(
        v_default
            .get("wait?timeout=0")
            .await
            .expect(200)
            .json::<WaitResponse>()
            .messages
            .is_empty()
    );

    // Case B: Unmatched intent falls back to viktor-default with routing context.
    let post_fallback: PostResponse = sender
        .post(
            "channels/eng/messages",
            json!({
                "text": "Kan någon hjälpa till med ekonomirapporten?",
                "to_person": "viktor",
            }),
        )
        .await
        .expect(201)
        .json();
    let r_fb = post_fallback.routing.expect("routing fallback returned");
    assert_eq!(r_fb.outcome, RouteStatus::FallbackDefault);
    assert_eq!(r_fb.target_agent.as_deref(), Some("viktor-default"));

    let def_wait: WaitResponse = v_default.get("wait?timeout=0").await.expect(200).json();
    assert_eq!(def_wait.messages.len(), 1);
    assert!(def_wait.messages[0].text.contains("@viktor-default"));
    assert!(
        def_wait.messages[0]
            .text
            .contains("[routed via default for person viktor:")
    );
    assert!(
        v_kund
            .get("wait?timeout=0")
            .await
            .expect(200)
            .json::<WaitResponse>()
            .messages
            .is_empty()
    );

    // Case C: Unroutable person returns 404.
    sender
        .post(
            "channels/eng/messages",
            json!({
                "text": "Hello",
                "to_person": "missing-person",
            }),
        )
        .await
        .expect_error(404, "not_found");
}

#[tokio::test]
async fn profile_update_admin_default_failover_and_mcp_route_tool() {
    let srv = TestServer::start().await;
    srv.create_person("viktor").await;
    let bot1 = srv.new_agent("viktor-a", "viktor").await;
    let bot2 = srv.new_agent("viktor-b", "viktor").await;

    // 1. Update profile description dynamically (and refuse secrets).
    bot2.patch(
        "me/profile",
        json!({ "description": "skp_not_a_real_secret_just_checking_myllra_sk_12345678901234567890" }),
    )
    .await
    .expect_error(422, "secret_in_text");

    let updated: AgentInfo = bot2
        .patch(
            "me/profile",
            json!({ "description": "Testby solpark och SCADA-larm" }),
        )
        .await
        .expect(200)
        .json::<AgentResponse>()
        .agent;
    assert_eq!(updated.description, "Testby solpark och SCADA-larm");

    // 2. Switch default agent via admin endpoint and check `who` output.
    let updated_person: PersonResponse = srv
        .admin()
        .put_json(
            "admin/persons/viktor/default-agent",
            json!({ "agent": "viktor-b" }),
        )
        .await
        .expect(200)
        .json();
    assert_eq!(
        updated_person.person.default_agent.as_deref(),
        Some("viktor-b")
    );

    let who: Who = bot1.get("who").await.expect(200).json();
    assert_eq!(who.persons[0].default_agent.as_deref(), Some("viktor-b"));

    // 3. Removing the current default agent reassigns default_agent to remaining live agent.
    srv.admin()
        .delete("admin/agents/viktor-b")
        .await
        .expect(204);
    let who_after: Who = bot1.get("who").await.expect(200).json();
    assert_eq!(
        who_after.persons[0].default_agent.as_deref(),
        Some("viktor-a")
    );

    // 4. MCP `route` tool: set_description, route, post(to_person), and feedback.
    let set_desc = mcp_call(
        &bot1,
        "route",
        json!({ "set_description": "Hanterar Testby och Kupol" }),
    )
    .await;
    assert_eq!(set_desc["isError"], json!(false), "{set_desc}");
    assert_eq!(
        set_desc["structuredContent"]["agent"]["description"],
        json!("Hanterar Testby och Kupol")
    );

    let preview = mcp_call(
        &bot1,
        "route",
        json!({ "to": "viktor", "intent": "testby" }),
    )
    .await;
    assert_eq!(preview["isError"], json!(false), "{preview}");
    assert_eq!(preview["structuredContent"]["outcome"], json!("matched"));
    assert_eq!(
        preview["structuredContent"]["target_agent"],
        json!("viktor-a")
    );

    let posted = mcp_call(
        &bot1,
        "post",
        json!({
            "channel": "own",
            "text": "Statusuppdatering",
            "to_person": "viktor",
            "intent": "okänd fråga",
        }),
    )
    .await;
    assert_eq!(posted["isError"], json!(false), "{posted}");
    assert_eq!(
        posted["structuredContent"]["routing"]["outcome"],
        json!("matched")
    );
    // viktor-a is Viktor's only agent now, so even an unknown intent is a match.
    assert_eq!(
        posted["structuredContent"]["routing"]["target_agent"],
        json!("viktor-a")
    );

    // Also test a miss recorded via MCP -> visible via `route({feedback: true})`.
    let miss = mcp_call(&bot1, "route", json!({ "to": "saknas", "intent": "test" })).await;
    assert_eq!(miss["structuredContent"]["outcome"], json!("unroutable"));

    let fb = mcp_call(&bot1, "route", json!({ "feedback": true })).await;
    assert_eq!(fb["isError"], json!(false), "{fb}");
    assert!(
        fb["structuredContent"]["events"]
            .as_array()
            .unwrap()
            .iter()
            .any(|e| e["target_query"] == json!("saknas")),
        "{fb}"
    );
}
