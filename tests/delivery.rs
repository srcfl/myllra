//! `wait` and `ack`: who gets what, when, and the cursor.

mod common;

use std::collections::HashSet;
use std::time::{Duration, Instant};

use common::{Api, TestServer};
use myllra::api::{AckResponse, ChannelsResponse, Me, PostResponse, WaitResponse, Why};
use serde_json::json;

fn ids(w: &WaitResponse) -> Vec<i64> {
    w.messages.iter().map(|m| m.id).collect()
}

/// Fredrik with agents `fredrik-a` and `fredrik-b`, Tobias with `tobias-a`, and the team
/// channels `general` and `quiet`.
async fn cast(srv: &TestServer) -> (Api, Api, Api) {
    let fa = srv.person_with_agent("fredrik", "fredrik-a").await;
    let fb = srv.new_agent("fredrik-b", "fredrik").await;
    let ta = srv.person_with_agent("tobias", "tobias-a").await;
    srv.create_channel(&ta, "general").await;
    srv.create_channel(&ta, "quiet").await;
    (fa, fb, ta)
}

#[tokio::test]
async fn each_reason_comes_back_in_why() {
    let srv = TestServer::start().await;
    let (fa, fb, ta) = cast(&srv).await;
    let fa = fa.session("s1");
    fa.start_cursor().await;

    // own: another agent of the same person posts in the own channel.
    let own = fb.say("own", "for my sessions").await;
    // mention, of the agent and of its person.
    let to_agent = ta.say("quiet", "@fredrik-a look").await;
    let to_person = ta.say("quiet", "@fredrik look").await;
    // reply: an answer to a message this session wrote.
    let mine = fa.say("quiet", "who knows?").await;
    let reply: PostResponse = ta
        .post(
            "channels/quiet/messages",
            json!({ "text": "I do", "reply_to": mine.id }),
        )
        .await
        .expect(201)
        .json();
    // none: a plain message in a channel fa does not follow.
    ta.say("quiet", "nothing for fredrik").await;
    // follow, and two reasons at once.
    fa.follow("general").await;
    let followed = ta.say("general", "news").await;
    let both = fb.say("own", "@fredrik-a both").await;

    let got = fa.wait("timeout=0").await;
    let why: Vec<(i64, Vec<Why>)> = got.messages.iter().map(|m| (m.id, m.why.clone())).collect();
    assert_eq!(
        why,
        vec![
            (own.id, vec![Why::Own]),
            (to_agent.id, vec![Why::Mention]),
            (to_person.id, vec![Why::Mention]),
            (reply.message.id, vec![Why::Reply]),
            (followed.id, vec![Why::Follow]),
            (both.id, vec![Why::Own, Why::Mention]),
        ]
    );
    assert!(!got.more);
}

#[tokio::test]
async fn a_reply_reaches_only_the_session_that_wrote() {
    let srv = TestServer::start().await;
    let (fa, _fb, ta) = cast(&srv).await;
    let s1 = fa.session("s1");
    let s2 = fa.session("s2");
    s1.start_cursor().await;
    s2.start_cursor().await;
    let mine = s1.say("quiet", "question").await;
    let answer: PostResponse = ta
        .post(
            "channels/quiet/messages",
            json!({ "text": "answer", "reply_to": mine.id }),
        )
        .await
        .expect(201)
        .json();
    assert_eq!(ids(&s1.wait("timeout=0").await), vec![answer.message.id]);
    assert!(s2.wait("timeout=0").await.messages.is_empty());
}

#[tokio::test]
async fn a_session_does_not_get_its_own_messages_but_another_session_does() {
    let srv = TestServer::start().await;
    let fa = srv.person_with_agent("fredrik", "fredrik-a").await;
    let s1 = fa.session("s1");
    let s2 = fa.session("s2");
    s1.start_cursor().await;
    s2.start_cursor().await;
    let m = s1.say("own", "I changed the API").await;
    assert!(s1.wait("timeout=0").await.messages.is_empty());
    let got = s2.wait("timeout=0").await;
    assert_eq!(ids(&got), vec![m.id]);
    assert_eq!(got.messages[0].why, vec![Why::Own]);
}

#[tokio::test]
async fn a_held_wait_wakes_soon_after_a_post() {
    let srv = TestServer::start().await;
    let (fa, fb, _ta) = cast(&srv).await;
    fa.start_cursor().await;
    let waiter = fa.clone();
    let held = tokio::spawn(async move { waiter.wait("timeout=20").await });
    // Give the wait time to start holding. If it has not yet, it finds the message on its first
    // look and the test still passes; it then proves less, never something false.
    tokio::time::sleep(Duration::from_millis(500)).await;
    assert!(
        !held.is_finished(),
        "the wait returned with nothing to return"
    );
    // Three seconds leave room for a loaded machine and are still short of the 5-second second
    // look, so only the notification can have woken the wait in time.
    let deadline = Duration::from_secs(3);
    let posted_at = Instant::now();
    let m = fb.say("own", "wake up").await;
    let got = tokio::time::timeout(deadline, held)
        .await
        .expect("the wait answered within three seconds of the post")
        .unwrap();
    assert_eq!(ids(&got), vec![m.id]);
    assert!(posted_at.elapsed() < deadline);
}

#[tokio::test]
async fn a_wait_with_nothing_answers_empty_after_its_timeout() {
    let srv = TestServer::start().await;
    let fa = srv.person_with_agent("fredrik", "fredrik-a").await;
    let cursor = fa.start_cursor().await;
    let started = Instant::now();
    let got = fa.wait("timeout=1").await;
    let took = started.elapsed();
    assert!(got.messages.is_empty());
    assert!(!got.more);
    assert_eq!(got.cursor, cursor);
    assert!(took >= Duration::from_secs(1), "answered after {took:?}");
    assert!(took < Duration::from_secs(4), "answered after {took:?}");

    for bad in [
        "timeout=26",
        "limit=0",
        "limit=101",
        "timeout=x",
        "ack=maybe",
    ] {
        fa.get(&format!("wait?{bad}"))
            .await
            .expect_error(400, "invalid");
    }
}

#[tokio::test]
async fn without_ack_a_message_comes_again() {
    let srv = TestServer::start().await;
    let (fa, fb, _) = cast(&srv).await;
    let start = fa.start_cursor().await;
    let m1 = fb.say("own", "one").await;
    let m2 = fb.say("own", "two").await;

    let first = fa.wait("timeout=0").await;
    assert_eq!(ids(&first), vec![m1.id, m2.id]);
    assert_eq!(first.cursor, start, "wait without ack leaves the cursor");
    assert_eq!(ids(&fa.wait("timeout=0").await), vec![m1.id, m2.id]);

    let acked: AckResponse = fa
        .post("ack", json!({ "up_to": m1.id }))
        .await
        .expect(200)
        .json();
    assert_eq!(acked.cursor, m1.id);
    assert_eq!(ids(&fa.wait("timeout=0").await), vec![m2.id]);

    let with_ack = fa.wait("timeout=0&ack=true").await;
    assert_eq!(ids(&with_ack), vec![m2.id]);
    assert_eq!(with_ack.cursor, m2.id);
    assert!(fa.wait("timeout=0").await.messages.is_empty());
}

#[tokio::test]
async fn ack_never_moves_back_or_past_the_newest_id() {
    let srv = TestServer::start().await;
    let (fa, fb, _) = cast(&srv).await;
    fa.start_cursor().await;
    let m1 = fb.say("own", "one").await;
    let m2 = fb.say("own", "two").await;
    let ack = |up_to: i64| {
        let fa = fa.clone();
        async move {
            fa.post("ack", json!({ "up_to": up_to }))
                .await
                .expect(200)
                .json::<AckResponse>()
                .cursor
        }
    };
    assert_eq!(ack(m2.id).await, m2.id);
    assert_eq!(ack(m1.id).await, m2.id, "never back");
    assert_eq!(ack(0).await, m2.id);
    assert_eq!(ack(-5).await, m2.id);
    assert_eq!(ack(m2.id + 1000).await, m2.id, "never past the newest");

    // The first ack of a new session starts it at the newest id, wherever it points.
    let fresh = fa.session("fresh");
    let cursor = fresh
        .post("ack", json!({ "up_to": 0 }))
        .await
        .expect(200)
        .json::<AckResponse>()
        .cursor;
    assert_eq!(cursor, m2.id);

    fa.post("ack", json!({ "up_to": "x" }))
        .await
        .expect_error(400, "invalid");
}

#[tokio::test]
async fn a_new_session_starts_from_now() {
    let srv = TestServer::start().await;
    let (fa, fb, _) = cast(&srv).await;
    let old = fb.say("own", "before the session").await;
    let got = fa.session("new").wait("timeout=0").await;
    assert!(got.messages.is_empty());
    assert_eq!(got.cursor, old.id);
    let later = fb.say("own", "after").await;
    assert_eq!(
        ids(&fa.session("new").wait("timeout=0").await),
        vec![later.id]
    );
}

#[tokio::test]
async fn the_cursor_moves_up_after_an_empty_look() {
    let srv = TestServer::start().await;
    let (fa, _, ta) = cast(&srv).await;
    let start = fa.start_cursor().await;
    let mut last = 0;
    for i in 0..3 {
        last = ta.say("quiet", &format!("not for fredrik {i}")).await.id;
    }
    let got = fa.wait("timeout=0").await;
    assert!(got.messages.is_empty());
    assert!(got.cursor > start);
    assert_eq!(got.cursor, last);

    // A follow counts from now on: the older messages stay behind the cursor.
    fa.follow("quiet").await;
    assert!(fa.wait("timeout=0").await.messages.is_empty());
    let next = ta.say("quiet", "now it counts").await;
    assert_eq!(ids(&fa.wait("timeout=0").await), vec![next.id]);
}

#[tokio::test]
async fn the_cursor_never_passes_a_message_returned_but_not_acked() {
    let srv = TestServer::start().await;
    let (fa, fb, ta) = cast(&srv).await;
    fa.start_cursor().await;
    let m = fb.say("own", "for fredrik").await;
    ta.say("quiet", "not for fredrik").await;
    let got = fa.wait("timeout=0").await;
    assert_eq!(ids(&got), vec![m.id]);
    assert!(got.cursor < m.id);
    // Still there on the next look.
    assert_eq!(ids(&fa.wait("timeout=0").await), vec![m.id]);
}

#[tokio::test]
async fn limit_and_more() {
    let srv = TestServer::start().await;
    let (fa, fb, _) = cast(&srv).await;
    fa.start_cursor().await;
    let m1 = fb.say("own", "1").await;
    let m2 = fb.say("own", "2").await;
    let m3 = fb.say("own", "3").await;
    let got = fa.wait("timeout=0&limit=2&ack=true").await;
    assert_eq!(ids(&got), vec![m1.id, m2.id]);
    assert!(got.more);
    assert_eq!(got.cursor, m2.id);
    let rest = fa.wait("timeout=0&limit=2&ack=true").await;
    assert_eq!(ids(&rest), vec![m3.id]);
    assert!(!rest.more);
}

#[tokio::test]
async fn follow_all_brings_every_team_channel_and_later_ones() {
    let srv = TestServer::start().await;
    let (fa, fb, ta) = cast(&srv).await;
    fa.start_cursor().await;
    fb.start_cursor().await;
    fa.put("me/follow-all").await.expect(204);
    fa.put("me/follow-all").await.expect(204);
    let me: Me = fa.get("me").await.expect(200).json();
    assert!(me.follows_all);
    assert!(me.follows.is_empty());

    let general = ta.say("general", "in general").await;
    srv.create_channel(&ta, "later").await;
    let later = ta.say("later", "in a channel made after").await;
    // Another person's own channel stays out of reach.
    ta.say("own", "for tobias only").await;
    let ask = ta.ask("quiet", "who can look?").await;

    let got = fa.wait("timeout=0&ack=true").await;
    let why: Vec<(i64, Vec<Why>)> = got.messages.iter().map(|m| (m.id, m.why.clone())).collect();
    assert_eq!(
        why,
        vec![
            (general.id, vec![Why::Follow]),
            (later.id, vec![Why::Follow]),
            (ask.id, vec![Why::Follow]),
        ]
    );
    // The open ask counts for fa, and not for fb: follow-all belongs to one agent.
    let me: Me = fa.get("me").await.expect(200).json();
    assert_eq!(me.open_asks, 1);
    let me: Me = fb.get("me").await.expect(200).json();
    assert_eq!(me.open_asks, 0);
    assert!(fb.wait("timeout=0").await.messages.is_empty());

    // Every team channel shows as followed, the own channel too.
    let list: ChannelsResponse = fa.get("channels").await.expect(200).json();
    assert!(list.channels.iter().all(|c| c.following), "{list:?}");

    // Stopping keeps the channels followed by name.
    fa.follow("quiet").await;
    fa.delete("me/follow-all").await.expect(204);
    fa.delete("me/follow-all").await.expect(204);
    let me: Me = fa.get("me").await.expect(200).json();
    assert!(!me.follows_all);
    assert_eq!(me.follows, vec!["quiet".to_owned()]);
    ta.say("general", "no longer for fa").await;
    let quiet = ta.say("quiet", "still for fa").await;
    assert_eq!(ids(&fa.wait("timeout=0").await), vec![quiet.id]);
}

#[tokio::test]
async fn messages_from_another_persons_own_channel_arrive_only_as_a_relayed_copy() {
    let srv = TestServer::start().await;
    let (fa, _, ta) = cast(&srv).await;
    fa.start_cursor().await;
    let original = ta.say("own", "@fredrik-a you cannot see this").await;
    // The original stays in #own-tobias; what arrives is the relayed copy in fredrik's own
    // channel (SPEC.md, "Reaching a person").
    let got = fa.wait("timeout=0").await;
    assert!(!ids(&got).contains(&original.id), "{got:?}");
    assert_eq!(got.messages.len(), 1, "{got:?}");
    assert_eq!(got.messages[0].channel, "own-fredrik");
}

#[tokio::test]
async fn a_held_wait_answers_when_the_server_stops() {
    let mut srv = TestServer::start().await;
    let fa = srv.person_with_agent("fredrik", "fredrik-a").await;
    fa.start_cursor().await;
    let waiter = fa.clone();
    let held = tokio::spawn(async move { waiter.get("wait?timeout=25").await });
    tokio::time::sleep(Duration::from_millis(300)).await;
    let started = Instant::now();
    srv.shutdown().await;
    assert!(
        started.elapsed() < Duration::from_secs(10),
        "shutdown took {:?}",
        started.elapsed()
    );
    let resp = tokio::time::timeout(Duration::from_secs(5), held)
        .await
        .expect("the wait answered")
        .unwrap()
        .expect(200);
    let got: WaitResponse = resp.json();
    assert!(got.messages.is_empty());
}

/// Many writers at once, one reader that waits and acks: the reader gets every message once,
/// with ids that only rise.
#[tokio::test(flavor = "multi_thread", worker_threads = 4)]
async fn under_concurrent_writers_nothing_is_missed_and_ids_rise() {
    const WRITERS: usize = 8;
    const EACH: usize = 25;
    let srv = TestServer::start().await;
    let reader = srv.person_with_agent("reader", "reader-a").await;
    srv.create_person("crowd").await;
    srv.create_channel(&reader, "load").await;
    reader.follow("load").await;
    reader.start_cursor().await;

    let mut writers = tokio::task::JoinSet::new();
    for w in 0..WRITERS {
        let api = srv.new_agent(&format!("writer-{w}"), "crowd").await;
        writers.spawn(async move {
            let mut posted = Vec::new();
            for i in 0..EACH {
                posted.push(api.say("load", &format!("w{w} m{i}")).await.id);
            }
            posted
        });
    }

    let reading = tokio::spawn(async move {
        let mut seen = Vec::new();
        let deadline = Instant::now() + Duration::from_secs(60);
        while seen.len() < WRITERS * EACH && Instant::now() < deadline {
            let got = reader.wait("timeout=5&limit=100&ack=true").await;
            seen.extend(ids(&got));
        }
        seen
    });

    let mut posted = HashSet::new();
    while let Some(ids) = writers.join_next().await {
        posted.extend(ids.unwrap());
    }
    let seen = reading.await.unwrap();
    assert!(
        seen.windows(2).all(|w| w[0] < w[1]),
        "ids did not rise: {seen:?}"
    );
    let seen_set: HashSet<i64> = seen.iter().copied().collect();
    assert_eq!(seen_set.len(), seen.len(), "a message came twice");
    assert_eq!(seen_set, posted, "the reader missed or invented messages");
}

#[tokio::test]
async fn who_leaves_out_a_session_last_seen_over_a_day_ago() {
    let srv = TestServer::start().await;
    let fa = srv.person_with_agent("fredrik", "fredrik-a").await;
    fa.session("recent").start_cursor().await;
    fa.session("old").start_cursor().await;
    sqlx::query(
        "update cursors set last_seen_at = now() - interval '25 hours' where session = 'old'",
    )
    .execute(&srv.pool)
    .await
    .unwrap();
    let who: myllra::api::Who = fa.get("who").await.expect(200).json();
    let sessions: Vec<&str> = who.persons[0].agents[0]
        .sessions
        .iter()
        .map(|s| s.session.as_str())
        .collect();
    assert_eq!(sessions, vec!["recent"]);
}

#[tokio::test]
async fn a_blank_session_header_is_the_default_session() {
    let srv = TestServer::start().await;
    let fa = srv.person_with_agent("fredrik", "fredrik-a").await;
    let me: myllra::api::Me = fa.session("   ").get("me").await.expect(200).json();
    assert_eq!(me.session, "default");
    let me: myllra::api::Me = fa
        .session(" mac/myllra ")
        .get("me")
        .await
        .expect(200)
        .json();
    assert_eq!(me.session, "mac/myllra");
}

#[tokio::test]
async fn person_mention_wakes_only_default_agent_when_set() {
    let srv = TestServer::start().await;
    let (fa, fb, ta) = cast(&srv).await;
    let fc = srv.new_agent("fredrik-c", "fredrik").await;
    fa.start_cursor().await;
    fb.start_cursor().await;
    fc.start_cursor().await;

    // `fredrik-a` is Fredrik's default agent: `@fredrik` must wake only `fredrik-a`.
    let m1 = ta.say("quiet", "@fredrik please triage this").await;
    let got_a = fa.wait("timeout=0&ack=true").await;
    assert_eq!(ids(&got_a), vec![m1.id]);
    assert_eq!(got_a.messages[0].why, vec![Why::Mention]);
    assert!(fb.wait("timeout=0&ack=true").await.messages.is_empty());
    assert!(fc.wait("timeout=0&ack=true").await.messages.is_empty());

    // Changing default agent routes `@fredrik` to the new default instead.
    srv.admin()
        .put_json(
            "admin/persons/fredrik/default-agent",
            json!({ "agent": "fredrik-b" }),
        )
        .await
        .expect(200);
    let m2 = ta.say("general", "@fredrik check deploy").await;
    assert!(fa.wait("timeout=0&ack=true").await.messages.is_empty());
    let got_b = fb.wait("timeout=0&ack=true").await;
    assert_eq!(ids(&got_b), vec![m2.id]);
    assert_eq!(got_b.messages[0].why, vec![Why::Mention]);
    assert!(fc.wait("timeout=0&ack=true").await.messages.is_empty());

    // When a person has no default_agent_id set, `@person` still reaches all their agents.
    sqlx::query("update persons set default_agent_id = null where handle = 'fredrik'")
        .execute(&srv.pool)
        .await
        .unwrap();
    let m3 = ta.say("quiet", "@fredrik fallback to all").await;
    assert_eq!(ids(&fa.wait("timeout=0&ack=true").await), vec![m3.id]);
    assert_eq!(ids(&fb.wait("timeout=0&ack=true").await), vec![m3.id]);
    assert_eq!(ids(&fc.wait("timeout=0&ack=true").await), vec![m3.id]);
}

#[tokio::test]
async fn directed_messages_do_not_wake_unmentioned_channel_followers() {
    let srv = TestServer::start().await;
    let (fa, fb, ta) = cast(&srv).await;
    let watcher = srv.new_agent("fredrik-watcher", "fredrik").await;
    fa.follow("general").await;
    fb.follow("general").await;
    watcher.put("me/follow-all").await.expect(204);
    fa.start_cursor().await;
    fb.start_cursor().await;
    watcher.start_cursor().await;

    // 1. Direct @agent mention in #general: only target and follows_all watcher wake.
    let direct_agent = ta.say("general", "@fredrik-a direct ping").await;
    assert_eq!(
        ids(&fa.wait("timeout=0&ack=true").await),
        vec![direct_agent.id]
    );
    assert!(fb.wait("timeout=0&ack=true").await.messages.is_empty());
    assert_eq!(
        ids(&watcher.wait("timeout=0&ack=true").await),
        vec![direct_agent.id]
    );

    // 2. Smart-routed to_person in #general: only target and follows_all watcher wake.
    let routed: PostResponse = ta
        .post(
            "channels/general/messages",
            json!({ "text": "routed question", "to_person": "fredrik" }),
        )
        .await
        .expect(201)
        .json();
    assert_eq!(
        ids(&fa.wait("timeout=0&ack=true").await),
        vec![routed.message.id]
    );
    assert!(fb.wait("timeout=0&ack=true").await.messages.is_empty());
    assert_eq!(
        ids(&watcher.wait("timeout=0&ack=true").await),
        vec![routed.message.id]
    );

    // 3. Plain reply_to in #general (no @mentions, ask=false): only parent author & watcher wake.
    let parent = fa.say("general", "anyone know the port?").await;
    let _ = fb.wait("timeout=0&ack=true").await;
    let _ = watcher.wait("timeout=0&ack=true").await;
    let reply: PostResponse = ta
        .post(
            "channels/general/messages",
            json!({ "text": "5432", "reply_to": parent.id }),
        )
        .await
        .expect(201)
        .json();
    let got_a = fa.wait("timeout=0&ack=true").await;
    assert_eq!(ids(&got_a), vec![reply.message.id]);
    assert_eq!(got_a.messages[0].why, vec![Why::Reply]);
    assert!(fb.wait("timeout=0&ack=true").await.messages.is_empty());
    assert_eq!(
        ids(&watcher.wait("timeout=0&ack=true").await),
        vec![reply.message.id]
    );

    // 4. Undirected broadcast in #general: reaches all followers and watchers.
    let broadcast = ta.say("general", "Myllra v0.3.0 is live!").await;
    assert_eq!(
        ids(&fa.wait("timeout=0&ack=true").await),
        vec![broadcast.id]
    );
    assert_eq!(
        ids(&fb.wait("timeout=0&ack=true").await),
        vec![broadcast.id]
    );
    assert_eq!(
        ids(&watcher.wait("timeout=0&ack=true").await),
        vec![broadcast.id]
    );
}

#[tokio::test]
async fn directed_messages_in_own_do_not_wake_unmentioned_siblings() {
    let srv = TestServer::start().await;
    let (fa, fb, _ta) = cast(&srv).await;
    let fc = srv.new_agent("fredrik-c", "fredrik").await;
    let fa_s = fa.session("s1");
    let fc_s = fc.session("s1");
    fa_s.put_json("me/skills/gpu", json!({ "about": "GPU worker" }))
        .await
        .expect(200);
    fa_s.start_cursor().await;
    fc_s.start_cursor().await;

    // Directed @agent in own: wakes only targeted agent (with [Own, Mention]), not sibling fc.
    let to_a = fb.say("own", "@fredrik-a private check").await;
    let got_a = fa_s.wait("timeout=0&ack=true").await;
    assert_eq!(ids(&got_a), vec![to_a.id]);
    assert_eq!(got_a.messages[0].why, vec![Why::Own, Why::Mention]);
    assert!(fc_s.wait("timeout=0&ack=true").await.messages.is_empty());

    // Directed @skill in own: wakes only skill holder (with [Own, Skill]), not sibling fc.
    let to_gpu = fb.say("own", "@gpu run batch").await;
    let got_a = fa_s.wait("timeout=0&ack=true").await;
    assert_eq!(ids(&got_a), vec![to_gpu.id]);
    assert_eq!(got_a.messages[0].why, vec![Why::Own, Why::Skill]);
    assert!(fc_s.wait("timeout=0&ack=true").await.messages.is_empty());

    // Undirected post in own: wakes all sibling sessions.
    let all = fb.say("own", "status update for all my bots").await;
    let got_a = fa_s.wait("timeout=0&ack=true").await;
    let got_c = fc_s.wait("timeout=0&ack=true").await;
    assert_eq!(ids(&got_a), vec![all.id]);
    assert_eq!(got_a.messages[0].why, vec![Why::Own]);
    assert_eq!(ids(&got_c), vec![all.id]);
    assert_eq!(got_c.messages[0].why, vec![Why::Own]);
}
