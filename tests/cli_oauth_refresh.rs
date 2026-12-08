//! A sign-in through the browser (`myllra login --oauth`) keeps its refresh token, and the command
//! line renews the hour-long access token by itself when the server refuses it, writing the new
//! pair back to the config file. Against the fake server; no database.

mod cli_support;

use std::fs;
use std::path::PathBuf;

use cli_support::*;
use myllra::api::*;
use serde_json::json;

fn me_value() -> Me {
    Me {
        agent: AgentInfo {
            handle: "fredrik-cli".into(),
            name: "fredrik-cli".into(),
            kind: "cli".into(),
            description: String::new(),
            is_default: false,
            owner: "fredrik".into(),
            last_seen_at: None,
            sessions: vec![],
            scopes: vec![],
            expires_at: None,
        },
        owner: PersonInfo {
            handle: "fredrik".into(),
            name: "Fredrik".into(),
            default_agent: None,
            partner_org: None,
            agents: vec![],
            awaiting_asks: 0,
        },
        gate_approval: false,
        session: SESSION.into(),
        own_channel: "own-fredrik".into(),
        follows: vec![],
        follows_all: false,
        open_asks: 0,
        skills: vec![],
    }
}

/// Writes a config file as `myllra login --oauth` leaves it, and returns its path.
fn signed_in(home: &TempDir, fake: &Fake, refresh: bool) -> PathBuf {
    let path = home.path().join(".config/myllra/config.toml");
    fs::create_dir_all(path.parent().unwrap()).unwrap();
    let mut text = format!(
        "url = \"{}\"\n\n[agents.fredrik-cli]\nkey = \"myllra_oa_old\"\n",
        fake.url
    );
    if refresh {
        text.push_str(&format!(
            "refresh_token = \"myllra_or_one\"\nclient_id = \"cli-client\"\n\
             token_endpoint = \"{}/oauth/token\"\n",
            fake.url
        ));
    }
    fs::write(&path, text).unwrap();
    path
}

fn myllra(home: &TempDir) -> Myllra {
    Myllra::bare(home).env("MYLLRA_SESSION", SESSION)
}

#[test]
fn a_refused_token_is_renewed_once_and_written_back() {
    let fake = Fake::start();
    let home = TempDir::new();
    let path = signed_in(&home, &fake, true);
    fake.reply_error(
        "GET",
        "/api/v1/me",
        401,
        "unauthorized",
        "This OAuth access token is unknown, expired or revoked.",
    );
    fake.reply(
        "POST",
        "/oauth/token",
        200,
        &json!({
            "access_token": "myllra_oa_new",
            "refresh_token": "myllra_or_two",
            "token_type": "Bearer",
            "expires_in": 3600,
        }),
    );
    fake.reply("GET", "/api/v1/me", 200, &me_value());

    let run = myllra(&home).args(&["me"]).run();
    run.ok();

    let seen = fake.seen();
    assert_eq!(seen.len(), 3, "{seen:#?}");
    assert!(seen[0].is("GET", "/api/v1/me"));
    assert_eq!(
        seen[0].header("authorization"),
        Some("Bearer myllra_oa_old")
    );
    assert!(seen[1].is("POST", "/oauth/token"));
    let form: Vec<(String, String)> = reqwest::Url::parse(&format!("http://x/?{}", seen[1].body))
        .unwrap()
        .query_pairs()
        .map(|(k, v)| (k.into_owned(), v.into_owned()))
        .collect();
    assert!(
        form.contains(&("grant_type".into(), "refresh_token".into())),
        "{form:?}"
    );
    assert!(
        form.contains(&("refresh_token".into(), "myllra_or_one".into())),
        "{form:?}"
    );
    assert!(
        form.contains(&("client_id".into(), "cli-client".into())),
        "{form:?}"
    );
    assert!(seen[2].is("GET", "/api/v1/me"));
    assert_eq!(
        seen[2].header("authorization"),
        Some("Bearer myllra_oa_new")
    );

    let text = fs::read_to_string(&path).unwrap();
    assert!(text.contains("key = \"myllra_oa_new\""), "{text}");
    assert!(text.contains("refresh_token = \"myllra_or_two\""), "{text}");
    assert!(!text.contains("myllra_or_one"), "{text}");
    #[cfg(unix)]
    {
        use std::os::unix::fs::PermissionsExt;
        let mode = fs::metadata(&path).unwrap().permissions().mode() & 0o777;
        assert_eq!(mode, 0o600);
    }
}

#[test]
fn a_refresh_the_server_refuses_says_to_sign_in_again_and_keeps_the_file() {
    let fake = Fake::start();
    let home = TempDir::new();
    let path = signed_in(&home, &fake, true);
    let before = fs::read_to_string(&path).unwrap();
    fake.reply_error("GET", "/api/v1/me", 401, "unauthorized", "expired");
    fake.reply(
        "POST",
        "/oauth/token",
        400,
        &json!({ "error": "invalid_grant", "error_description": "Refresh token has expired." }),
    );

    let run = myllra(&home).args(&["me"]).run();
    run.failed();
    assert!(
        run.stderr
            .contains("sign in again: myllra login --agent fredrik-cli --oauth"),
        "{}",
        run.stderr
    );
    assert!(!run.stderr.contains("myllra_or_one"), "{}", run.stderr);
    assert_eq!(fs::read_to_string(&path).unwrap(), before);
    assert_eq!(fake.seen().len(), 2);
}

#[test]
fn a_key_without_a_refresh_token_is_not_renewed() {
    let fake = Fake::start();
    let home = TempDir::new();
    signed_in(&home, &fake, false);
    fake.reply_error("GET", "/api/v1/me", 401, "unauthorized", "expired");

    let run = myllra(&home).args(&["me"]).run();
    run.failed();
    let seen = fake.seen();
    assert_eq!(seen.len(), 1, "{seen:#?}");
}

#[test]
fn a_key_from_the_environment_is_not_renewed() {
    let fake = Fake::start();
    let home = TempDir::new();
    signed_in(&home, &fake, true);
    fake.reply_error("GET", "/api/v1/me", 401, "unauthorized", "expired");

    let run = myllra(&home)
        .env("MYLLRA_KEY", "myllra_oa_from_env")
        .args(&["me"])
        .run();
    run.failed();
    assert_eq!(fake.seen().len(), 1);
}

/// Writes a config whose access token runs out in_secs from now (negative: it already has).
fn signed_in_expiring(home: &TempDir, fake: &Fake, in_secs: i64) -> PathBuf {
    let path = signed_in(home, fake, true);
    let mut text = fs::read_to_string(&path).unwrap();
    text.push_str(&format!(
        "expires_at = {}\n",
        std::time::SystemTime::now()
            .duration_since(std::time::UNIX_EPOCH)
            .unwrap()
            .as_secs() as i64
            + in_secs
    ));
    fs::write(&path, text).unwrap();
    path
}

fn new_tokens(access: &str, refresh: &str) -> serde_json::Value {
    json!({
        "access_token": access,
        "refresh_token": refresh,
        "token_type": "Bearer",
        "expires_in": 3600,
    })
}

#[test]
fn a_token_about_to_run_out_is_renewed_before_it_is_sent() {
    let fake = Fake::start();
    let home = TempDir::new();
    let path = signed_in_expiring(&home, &fake, -5);
    fake.reply(
        "POST",
        "/oauth/token",
        200,
        &new_tokens("myllra_oa_new", "myllra_or_two"),
    );
    fake.reply("GET", "/api/v1/me", 200, &me_value());

    myllra(&home).args(&["me"]).run().ok();

    let seen = fake.seen();
    assert_eq!(seen.len(), 2, "{seen:#?}");
    assert!(seen[0].is("POST", "/oauth/token"), "{seen:#?}");
    assert!(seen[1].is("GET", "/api/v1/me"));
    assert_eq!(
        seen[1].header("authorization"),
        Some("Bearer myllra_oa_new")
    );
    let text = fs::read_to_string(&path).unwrap();
    assert!(text.contains("refresh_token = \"myllra_or_two\""), "{text}");
    // The new expiry is an hour on, not the old one.
    let expires: i64 = text
        .lines()
        .find_map(|l| l.strip_prefix("expires_at = "))
        .expect("the file keeps when the new token runs out")
        .parse()
        .unwrap();
    let now = std::time::SystemTime::now()
        .duration_since(std::time::UNIX_EPOCH)
        .unwrap()
        .as_secs() as i64;
    assert!((now + 3500..=now + 3700).contains(&expires), "{expires}");
}

#[test]
fn a_token_with_time_left_is_sent_as_it_is() {
    let fake = Fake::start();
    let home = TempDir::new();
    signed_in_expiring(&home, &fake, 1800);
    fake.reply("GET", "/api/v1/me", 200, &me_value());

    myllra(&home).args(&["me"]).run().ok();

    let seen = fake.only();
    assert!(seen.is("GET", "/api/v1/me"));
    assert_eq!(seen.header("authorization"), Some("Bearer myllra_oa_old"));
}

#[test]
fn a_renewal_that_fails_for_other_reasons_does_not_tell_to_sign_in_again() {
    let fake = Fake::start();
    let home = TempDir::new();
    let path = signed_in(&home, &fake, true);
    let before = fs::read_to_string(&path).unwrap();
    fake.reply_error("GET", "/api/v1/me", 401, "unauthorized", "expired");
    fake.reply_text("POST", "/oauth/token", 503, "busy", "text/plain");

    let run = myllra(&home).args(&["me"]).run();
    run.failed();
    assert!(run.stderr.contains("try again"), "{}", run.stderr);
    assert!(!run.stderr.contains("sign in again"), "{}", run.stderr);
    // The refresh token was not spent, so it is still there for the next try.
    assert_eq!(fs::read_to_string(&path).unwrap(), before);
}

#[tokio::test]
async fn commands_that_run_at_once_spend_the_refresh_token_once() {
    let fake = Fake::start();
    let home = TempDir::new();
    let path = signed_in_expiring(&home, &fake, -5);
    // The server takes a second use of a refresh token as theft, so only one answer is queued.
    let gate = fake.reply_gated(
        "POST",
        "/oauth/token",
        200,
        &new_tokens("myllra_oa_new", "myllra_or_two"),
    );
    fake.reply("GET", "/api/v1/me", 200, &me_value());
    fake.reply("GET", "/api/v1/me", 200, &me_value());

    let first = myllra(&home).args(&["me"]).start();
    let second = myllra(&home).args(&["me"]).start();
    // Both are up and one is waiting on the token endpoint before it answers.
    let started = std::time::Instant::now();
    while !fake.seen().iter().any(|s| s.is("POST", "/oauth/token")) {
        assert!(started.elapsed() < std::time::Duration::from_secs(20));
        tokio::time::sleep(std::time::Duration::from_millis(20)).await;
    }
    tokio::time::sleep(std::time::Duration::from_millis(500)).await;
    gate.open();

    let limit = std::time::Duration::from_secs(30);
    first.finish_within(limit).await.ok();
    second.finish_within(limit).await.ok();

    let seen = fake.seen();
    let renewals = seen.iter().filter(|s| s.is("POST", "/oauth/token")).count();
    assert_eq!(renewals, 1, "{seen:#?}");
    for call in seen.iter().filter(|s| s.is("GET", "/api/v1/me")) {
        assert_eq!(call.header("authorization"), Some("Bearer myllra_oa_new"));
    }
    let text = fs::read_to_string(&path).unwrap();
    assert!(text.contains("refresh_token = \"myllra_or_two\""), "{text}");
}

#[test]
fn a_request_is_retried_once_after_a_renewal_not_in_a_loop() {
    let fake = Fake::start();
    let home = TempDir::new();
    let path = signed_in(&home, &fake, true);
    fake.reply_error("GET", "/api/v1/me", 401, "unauthorized", "expired");
    fake.reply(
        "POST",
        "/oauth/token",
        200,
        &new_tokens("myllra_oa_new", "myllra_or_two"),
    );
    // The retry is refused too: the renewal is tried once, not in a loop.
    fake.reply_error("GET", "/api/v1/me", 401, "unauthorized", "still no");

    let run = myllra(&home).args(&["me"]).run();
    run.failed();
    let seen = fake.seen();
    assert_eq!(seen.len(), 3, "{seen:#?}");
    let text = fs::read_to_string(&path).unwrap();
    assert!(text.contains("myllra_or_two"), "{text}");
}
