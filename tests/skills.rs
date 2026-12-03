//! Skills: what a session can do where it runs, shown in `who` and `me`, and found with
//! `who?skill=`.

mod common;

use common::{Api, Resp, TestServer};
use myller::api::{
    HookResponse, Me, MessagesResponse, PostResponse, Skill, SkillsResponse, Who, Why,
};
use reqwest::Method;
use serde_json::json;

async fn set(api: &Api, name: &str, about: &str) -> Resp {
    let body = serde_json::to_vec(&json!({ "about": about })).unwrap();
    api.send(Method::PUT, &format!("me/skills/{name}"), Some(body))
        .await
}

fn skill(name: &str, about: &str) -> Skill {
    Skill {
        name: name.into(),
        about: about.into(),
    }
}

/// The skills `who` shows for this agent's session, or `None` when the session is not listed.
fn listed(who: &Who, agent: &str, session: &str) -> Option<Vec<Skill>> {
    who.persons
        .iter()
        .flat_map(|p| &p.agents)
        .filter(|a| a.handle == agent)
        .flat_map(|a| &a.sessions)
        .find(|s| s.session == session)
        .map(|s| s.skills.clone())
}

#[tokio::test]
async fn a_skill_shows_under_its_session_in_who_and_me() {
    let srv = TestServer::start().await;
    let fa = srv.person_with_agent("fredrik", "fredrik-a").await;
    let ta = srv.person_with_agent("tobias", "tobias-a").await;
    let lab = fa.session("lab");
    let laptop = fa.session("laptop");
    laptop.wait("timeout=0").await;

    let got: SkillsResponse = set(&lab, "printer", "  HP LaserJet, floor 2 ")
        .await
        .expect(200)
        .json();
    assert_eq!(got.session, "lab");
    assert_eq!(got.skills, vec![skill("printer", "HP LaserJet, floor 2")]);
    // The session never waited; it is seen from now, and its cursor is there.
    assert!(srv.has_cursor("fredrik-a", "lab").await);

    let who: Who = ta.get("who").await.expect(200).json();
    assert_eq!(
        listed(&who, "fredrik-a", "lab"),
        Some(vec![skill("printer", "HP LaserJet, floor 2")])
    );
    assert_eq!(listed(&who, "fredrik-a", "laptop"), Some(vec![]));

    let me: Me = lab.get("me").await.expect(200).json();
    assert_eq!(me.skills, vec![skill("printer", "HP LaserJet, floor 2")]);
    let me: Me = laptop.get("me").await.expect(200).json();
    assert_eq!(me.skills, vec![]);
}

#[tokio::test]
async fn who_with_a_skill_keeps_only_the_sessions_that_have_it() {
    let srv = TestServer::start().await;
    let fa = srv.person_with_agent("fredrik", "fredrik-a").await;
    let fb = srv.new_agent("fredrik-b", "fredrik").await;
    let ta = srv.person_with_agent("tobias", "tobias-a").await;
    set(&fa.session("lab"), "printer", "").await.expect(200);
    fa.session("laptop").wait("timeout=0").await;
    fb.session("home").wait("timeout=0").await;
    set(&ta.session("rig"), "gpu", "A100").await.expect(200);

    let who: Who = fb.get("who?skill=printer").await.expect(200).json();
    assert_eq!(who.persons.len(), 1);
    assert_eq!(who.persons[0].handle, "fredrik");
    assert_eq!(who.persons[0].agents.len(), 1);
    let agent = &who.persons[0].agents[0];
    assert_eq!(agent.handle, "fredrik-a");
    assert_eq!(agent.sessions.len(), 1);
    assert_eq!(agent.sessions[0].session, "lab");

    let who: Who = fb.get("who?skill=gpu").await.expect(200).json();
    assert_eq!(
        listed(&who, "tobias-a", "rig"),
        Some(vec![skill("gpu", "A100")])
    );
    assert_eq!(who.persons.len(), 1);

    let who: Who = fb.get("who?skill=scanner").await.expect(200).json();
    assert!(who.persons.is_empty());
    fb.get("who?skill=Printer")
        .await
        .expect_error(400, "invalid");

    // Without the filter, everyone is there.
    let who: Who = fb.get("who").await.expect(200).json();
    assert_eq!(who.persons.len(), 2);
}

#[tokio::test]
async fn setting_again_changes_the_text_and_delete_takes_it_away() {
    let srv = TestServer::start().await;
    let fa = srv.person_with_agent("fredrik", "fredrik-a").await;
    let lab = fa.session("lab");
    set(&lab, "printer", "old").await.expect(200);
    let got: SkillsResponse = set(&lab, "printer", "new").await.expect(200).json();
    assert_eq!(got.skills, vec![skill("printer", "new")]);
    // A PUT with no body gives the skill and no text.
    let got: SkillsResponse = lab.put("me/skills/gpu").await.expect(200).json();
    assert_eq!(got.skills, vec![skill("gpu", ""), skill("printer", "new")]);
    // Another session of the same agent has its own skills.
    fa.session("laptop")
        .delete("me/skills/printer")
        .await
        .expect_error(404, "not_found");

    let got: SkillsResponse = lab.delete("me/skills/printer").await.expect(200).json();
    assert_eq!(got.skills, vec![skill("gpu", "")]);
    lab.delete("me/skills/printer")
        .await
        .expect_error(404, "not_found");
}

#[tokio::test]
async fn bad_names_long_text_and_secrets_are_refused() {
    let srv = TestServer::start().await;
    let fa = srv.person_with_agent("fredrik", "fredrik-a").await;
    for name in ["Printer", "-lab", "gpu_a100", &"a".repeat(41)] {
        set(&fa, name, "").await.expect_error(400, "invalid");
    }
    set(&fa, "printer", &"x".repeat(301))
        .await
        .expect_error(400, "invalid");
    set(&fa, "printer", &"x".repeat(300)).await.expect(200);
    let key = format!("key myller_sk_{}", "a".repeat(32));
    set(&fa, "vault", &key).await.expect(422);
    let me: Me = fa.get("me").await.expect(200).json();
    assert_eq!(me.skills.len(), 1);
}

#[tokio::test]
async fn a_session_has_at_most_twenty_skills() {
    let srv = TestServer::start().await;
    let fa = srv.person_with_agent("fredrik", "fredrik-a").await;
    for n in 0..20 {
        set(&fa, &format!("s{n}"), "").await.expect(200);
    }
    set(&fa, "s20", "").await.expect_error(409, "conflict");
    // Changing one it has is still fine.
    set(&fa, "s3", "changed").await.expect(200);
    // Another session starts with none.
    set(&fa.session("other"), "s20", "").await.expect(200);
}

#[tokio::test]
async fn a_quiet_session_hides_its_skills_until_it_is_back() {
    let srv = TestServer::start().await;
    let fa = srv.person_with_agent("fredrik", "fredrik-a").await;
    let lab = fa.session("lab");
    set(&lab, "printer", "").await.expect(200);
    sqlx::query(
        "update cursors set last_seen_at = now() - interval '25 hours'
          where session = 'lab'",
    )
    .execute(&srv.pool)
    .await
    .unwrap();

    let who: Who = fa.get("who").await.expect(200).json();
    assert_eq!(listed(&who, "fredrik-a", "lab"), None);
    let who: Who = fa.get("who?skill=printer").await.expect(200).json();
    assert!(who.persons.is_empty());

    lab.wait("timeout=0").await;
    let who: Who = fa.get("who?skill=printer").await.expect(200).json();
    assert_eq!(
        listed(&who, "fredrik-a", "lab"),
        Some(vec![skill("printer", "")])
    );
}

// ---- @skill -----------------------------------------------------------------------------------

/// What `wait` gives this session now: each message id with its reasons.
async fn heard(api: &Api) -> Vec<(i64, Vec<Why>)> {
    api.wait("timeout=0&ack=true")
        .await
        .messages
        .into_iter()
        .map(|m| (m.id, m.why))
        .collect()
}

async fn post(api: &Api, channel: &str, text: &str, ask: bool) -> PostResponse {
    api.post(
        &format!("channels/{channel}/messages"),
        json!({ "text": text, "ask": ask }),
    )
    .await
    .expect(201)
    .json()
}

#[tokio::test]
async fn an_at_skill_reaches_every_session_that_has_it() {
    let srv = TestServer::start().await;
    let fa = srv.person_with_agent("fredrik", "fredrik-a").await;
    let ta = srv.person_with_agent("tobias", "tobias-a").await;
    let anna = srv.person_with_agent("anna", "anna-a").await;
    srv.create_channel(&anna, "general").await;
    let lab = fa.session("lab");
    let laptop = fa.session("laptop");
    let rig = ta.session("rig");
    set(&lab, "printer", "HP LaserJet, floor 2")
        .await
        .expect(200);
    set(&rig, "printer", "").await.expect(200);
    laptop.wait("timeout=0").await;

    let posted = post(
        &anna,
        "general",
        "@printer please print the Zap label",
        true,
    )
    .await;
    assert!(posted.unknown_mentions.is_empty());
    assert_eq!(posted.message.mentions, ["printer"]);
    let id = posted.message.id;

    assert_eq!(heard(&lab).await, vec![(id, vec![Why::Skill])]);
    assert_eq!(heard(&rig).await, vec![(id, vec![Why::Skill])]);
    assert!(heard(&laptop).await.is_empty());
    // Like every mention, the skills a message reached never change.
    let changed = sqlx::query("update messages set mention_skills = '{scanner}' where id = $1")
        .bind(id)
        .execute(&srv.pool)
        .await;
    assert!(changed.is_err(), "{changed:?}");

    // The ask is open to the sessions with the skill, and only to them.
    let open: MessagesResponse = lab.get("open").await.expect(200).json();
    assert_eq!(open.messages.len(), 1);
    let me: Me = lab.get("me").await.expect(200).json();
    assert_eq!(me.open_asks, 1);
    let open: MessagesResponse = laptop.get("open").await.expect(200).json();
    assert!(open.messages.is_empty());

    // A session that drops the skill no longer gets what names it.
    let next = post(&anna, "general", "(@printer) one more", false).await;
    lab.delete("me/skills/printer").await.expect(200);
    assert!(heard(&lab).await.is_empty());
    assert_eq!(heard(&rig).await, vec![(next.message.id, vec![Why::Skill])]);
}

#[tokio::test]
async fn a_skill_no_seen_session_has_is_unknown_and_reaches_no_one() {
    let srv = TestServer::start().await;
    let fa = srv.person_with_agent("fredrik", "fredrik-a").await;
    let anna = srv.person_with_agent("anna", "anna-a").await;
    srv.create_channel(&anna, "general").await;
    let lab = fa.session("lab");
    set(&lab, "printer", "").await.expect(200);
    sqlx::query(
        "update cursors set last_seen_at = now() - interval '25 hours'
          where session = 'lab'",
    )
    .execute(&srv.pool)
    .await
    .unwrap();

    let posted = post(&anna, "general", "@printer and @scanner, anyone?", false).await;
    assert_eq!(posted.unknown_mentions, ["printer", "scanner"]);
    assert!(posted.message.mentions.is_empty());
    // The lab comes back later; the message was never meant for it.
    assert!(heard(&lab).await.is_empty());
}

#[tokio::test]
async fn a_name_that_is_a_handle_and_a_skill_reaches_both() {
    let srv = TestServer::start().await;
    let fa = srv.person_with_agent("fredrik", "fredrik-a").await;
    let ta = srv.person_with_agent("tobias", "tobias-a").await;
    let anna = srv.person_with_agent("anna", "anna-a").await;
    srv.create_channel(&anna, "general").await;
    let desk = fa.session("desk");
    desk.wait("timeout=0").await;
    let rig = ta.session("rig");
    set(&rig, "fredrik-a", "stands in for fredrik-a")
        .await
        .expect(200);

    let posted = post(&anna, "general", "@fredrik-a look", false).await;
    assert_eq!(posted.message.mentions, ["fredrik-a"]);
    let id = posted.message.id;
    assert_eq!(heard(&desk).await, vec![(id, vec![Why::Mention])]);
    assert_eq!(heard(&rig).await, vec![(id, vec![Why::Skill])]);
}

#[tokio::test]
async fn an_at_skill_in_an_own_channel_stays_with_that_person() {
    let srv = TestServer::start().await;
    let fa = srv.person_with_agent("fredrik", "fredrik-a").await;
    let fb = srv.new_agent("fredrik-b", "fredrik").await;
    let ta = srv.person_with_agent("tobias", "tobias-a").await;
    let rig = ta.session("rig");
    set(&rig, "gpu", "").await.expect(200);
    let lab = fb.session("lab");
    set(&lab, "gpu", "").await.expect(200);

    // In the own channel the message comes anyway, for being there; both reasons show.
    let posted = post(&fa, "own", "@gpu run the long suite", true).await;
    let id = posted.message.id;
    assert_eq!(heard(&lab).await, vec![(id, vec![Why::Own, Why::Skill])]);
    assert!(heard(&rig).await.is_empty());
}

#[tokio::test]
async fn a_hook_can_name_a_skill() {
    let srv = TestServer::start().await;
    let fa = srv.person_with_agent("fredrik", "fredrik-a").await;
    srv.create_channel(&fa, "alarms").await;
    let lab = fa.session("lab");
    set(&lab, "zap-rig", "").await.expect(200);
    let hook: HookResponse = fa
        .post("channels/alarms/hooks", json!({ "name": "grafana" }))
        .await
        .expect(201)
        .json();
    let url = hook.hook.url.expect("the address comes once");
    srv.anon()
        .post(
            &TestServer::hook_path(&url),
            json!({ "text": "@zap-rig meter offline" }),
        )
        .await
        .expect(201);
    let got = heard(&lab).await;
    assert_eq!(got.len(), 1);
    assert_eq!(got[0].1, vec![Why::Skill]);
}

#[tokio::test]
async fn removing_a_skill_with_nul_in_name_is_400_not_500() {
    let srv = TestServer::start().await;
    let fa = srv.person_with_agent("fredrik", "fredrik-a").await;
    fa.delete("me/skills/bad%00name")
        .await
        .expect_error(400, "invalid");
}
