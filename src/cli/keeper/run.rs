//! The keeper's loop. Each watch looks at one part of the system on its own clock; what it finds
//! becomes a post, or an ask that the keeper claims and hands to a worker. The watching is plain
//! code; only the worker thinks.

use std::collections::BTreeMap;
use std::path::PathBuf;
use std::time::Duration;

use chrono::{DateTime, Utc};
use tokio::task::JoinSet;
use tokio::time::Instant;

use crate::api::{
    Author, ChannelKind, ClaimState, DoneRequest, GateQueueQuery, Me, Message, OpenQuery,
    PostRequest, RoutingEventInfo, RoutingFeedbackQuery, WaitQuery, WhoQuery, code,
};
use crate::cli::bridge::config::parse_duration_secs;
use crate::cli::client::Client;
use crate::cli::config::{self, Env};
use crate::cli::{Fail, Global, Result, note, render};

use super::brief::{self, Who};
use super::config::KeeperConfig;
use super::gh;
use super::state::{self, CiState, HealthState, KeeperState, Tally};
use super::work::{self, Job, Place, Report, Skip};

#[derive(Debug, Clone, Copy, PartialEq, Eq, PartialOrd, Ord)]
pub enum Watch {
    Ci,
    Health,
    Asks,
    Routing,
    Gate,
    Digest,
}

impl Watch {
    pub fn name(self) -> &'static str {
        match self {
            Watch::Ci => "ci",
            Watch::Health => "health",
            Watch::Asks => "asks",
            Watch::Routing => "routing",
            Watch::Gate => "gate",
            Watch::Digest => "digest",
        }
    }
}

/// The watches `cfg` turns on, with how often each looks.
pub fn watches(cfg: &KeeperConfig) -> Vec<(Watch, Duration)> {
    let every = |raw: &str| Duration::from_secs(parse_duration_secs(raw).unwrap_or(60));
    let mut out = Vec::new();
    if let Some(c) = &cfg.ci {
        out.push((Watch::Ci, every(&c.every)));
    }
    if let Some(c) = &cfg.health {
        out.push((Watch::Health, every(&c.every)));
    }
    // Asks need someone to do them.
    if let (Some(c), Some(_)) = (&cfg.asks, &cfg.worker) {
        out.push((Watch::Asks, every(&c.every)));
    }
    if let Some(c) = &cfg.routing {
        out.push((Watch::Routing, every(&c.every)));
    }
    if let Some(c) = &cfg.gate {
        out.push((Watch::Gate, every(&c.every)));
    }
    // The digest keeps its own clock in the state; looking each minute is enough.
    if cfg.digest.is_some() {
        out.push((Watch::Digest, Duration::from_secs(60)));
    }
    out
}

pub struct Keeper {
    cfg: KeeperConfig,
    client: Client,
    state_path: PathBuf,
    state: KeeperState,
    place: Option<Place>,
    max_workers: usize,
    workers: JoinSet<Report>,
    me: Option<Me>,
    http: reqwest::Client,
}

/// `2026-12-06 10:04Z`
fn when(t: DateTime<Utc>) -> String {
    t.format("%Y-%m-%d %H:%MZ").to_string()
}

fn minutes(from: DateTime<Utc>, to: DateTime<Utc>) -> i64 {
    ((to - from).num_seconds() + 59) / 60
}

/// `40 s` under two minutes, else `12 min`.
fn how_long(from: DateTime<Utc>, to: DateTime<Utc>) -> String {
    let secs = (to - from).num_seconds().max(0);
    if secs < 120 {
        format!("{secs} s")
    } else {
        format!("{} min", minutes(from, to))
    }
}

impl Keeper {
    pub fn new(global: &Global, env: Env<'_>, cfg: KeeperConfig) -> Result<Keeper> {
        let url = cfg.url.as_deref().or(global.url.as_deref());
        let target = config::agent_target(url, global.key.as_deref(), Some(&cfg.agent), env)
            .map_err(Fail)?;
        let client = Client::new(&target.url, &target.token, &cfg.session)?
            .renewing_from(target.refresh.clone())
            .acting_as(&cfg.agent)?;
        let state_path = cfg.state_path(env).map_err(Fail)?;
        let state = state::load(&state_path).map_err(Fail)?;
        let state_dir = state_path
            .parent()
            .map(PathBuf::from)
            .unwrap_or_else(|| PathBuf::from("."));
        let env_file = cfg.env_file_path(env);
        if let Err(err) = work::worker_env(env_file.as_deref()) {
            note(&format!(
                "myllra keeper: {err}; no worker starts until that is fixed"
            ));
        }
        let place = cfg.worker_route().map(|route| Place {
            route,
            agent: cfg.agent.clone(),
            state_dir,
            home: config::var(env, "HOME"),
            env_file,
        });
        let max_workers = place
            .as_ref()
            .map_or(0, |p| p.route.max_concurrent())
            .max(1);
        crate::crypto::init_pqc_tls();
        let http = reqwest::Client::builder()
            .connect_timeout(Duration::from_secs(5))
            .timeout(Duration::from_secs(10))
            .build()
            .map_err(|err| Fail(format!("could not set up HTTP: {err}")))?;
        Ok(Keeper {
            cfg,
            client,
            state_path,
            state,
            place,
            max_workers,
            workers: JoinSet::new(),
            me: None,
            http,
        })
    }

    /// Checks who the key belongs to and starts the session's cursor, so the keeper hears from
    /// now on.
    pub async fn start(&mut self) -> Result<()> {
        let me = self.client.me().await?.value;
        self.client
            .wait(&WaitQuery {
                timeout: Some(0),
                limit: Some(1),
                ack: Some(false),
            })
            .await?;
        self.me = Some(me);
        Ok(())
    }

    pub fn save(&mut self) {
        self.state.prune(Utc::now());
        if let Err(err) = state::save(&self.state_path, &self.state) {
            note(&format!("myllra keeper: {err}"));
        }
    }

    pub async fn run_watch(&mut self, watch: Watch) {
        let result = match watch {
            Watch::Ci => self.ci().await,
            Watch::Health => self.health().await,
            Watch::Asks => self.asks().await,
            Watch::Routing => self.routing().await,
            Watch::Gate => self.gate().await,
            Watch::Digest => self.digest().await,
        };
        if let Err(err) = result {
            note(&format!(
                "myllra keeper: {} watch: {}",
                watch.name(),
                render::clean_line(&err)
            ));
        }
        self.save();
    }

    /// Runs every watch once, then waits for the work it started. For `--once` and tests.
    pub async fn once(&mut self) {
        for (watch, _) in watches(&self.cfg) {
            self.run_watch(watch).await;
        }
        while let Some(res) = self.workers.join_next().await {
            self.finished(res);
        }
        self.save();
    }

    /// Runs the watches on their clocks until Ctrl-C.
    pub async fn forever(&mut self) {
        let list = watches(&self.cfg);
        let now = Instant::now();
        let mut next: BTreeMap<Watch, Instant> = list.iter().map(|(w, _)| (*w, now)).collect();
        let every: BTreeMap<Watch, Duration> = list.into_iter().collect();
        note(&format!(
            "myllra keeper: {} watching: {}",
            self.cfg.agent,
            every
                .keys()
                .map(|w| w.name())
                .collect::<Vec<_>>()
                .join(", ")
        ));
        let stop = tokio::signal::ctrl_c();
        tokio::pin!(stop);
        loop {
            let now = Instant::now();
            let due: Vec<Watch> = next
                .iter()
                .filter(|(_, at)| **at <= now)
                .map(|(w, _)| *w)
                .collect();
            for watch in due {
                self.run_watch(watch).await;
                next.insert(watch, Instant::now() + every[&watch]);
            }
            let earliest = next.values().min().copied().unwrap_or(now);
            let secs = earliest
                .saturating_duration_since(Instant::now())
                .as_secs()
                .clamp(1, 25);
            let query = WaitQuery {
                timeout: Some(secs),
                limit: Some(100),
                ack: Some(true),
            };
            tokio::select! {
                _ = &mut stop => break,
                Some(res) = self.workers.join_next(), if !self.workers.is_empty() => {
                    self.finished(res);
                    self.save();
                }
                woke = self.client.wait(&query) => match woke {
                    // An ask that just came may be for the keeper: look now, not in a minute.
                    Ok(reply) => {
                        if reply.value.messages.iter().any(|m| m.ask)
                            && let Some(at) = next.get_mut(&Watch::Asks)
                        {
                            *at = Instant::now();
                        }
                    }
                    Err(_) => tokio::time::sleep(Duration::from_secs(secs)).await,
                },
            }
        }
        if !self.workers.is_empty() {
            note(&format!(
                "myllra keeper: stopping; {} worker(s) go on alone and close or release their asks",
                self.workers.len()
            ));
        }
        self.save();
    }

    fn finished(&mut self, res: std::result::Result<Report, tokio::task::JoinError>) {
        match res {
            Ok(report) => {
                if report.done {
                    self.state.tally.done += 1;
                } else {
                    self.state.tally.handed_back += 1;
                }
                note(&format!(
                    "myllra keeper: {} work on #{} ended ({}); the ask is {}",
                    report.kind,
                    report.ask_id,
                    report.end.describe(),
                    if report.done { "done" } else { "open" }
                ));
            }
            Err(err) => note(&format!("myllra keeper: a worker task failed: {err}")),
        }
    }

    fn has_room(&self) -> bool {
        self.place.is_some() && self.workers.len() < self.max_workers
    }

    /// The keeper's agent, the channel the work is in, and whom to name when stuck.
    fn who(&self, channel: &str) -> (String, String, String) {
        (
            self.cfg.agent.clone(),
            channel.to_owned(),
            self.cfg.escalation(),
        )
    }

    async fn post(
        &self,
        channel: &str,
        text: String,
        ask: bool,
        reply_to: Option<i64>,
        client_id: Option<String>,
    ) -> std::result::Result<Message, String> {
        let request = PostRequest {
            text,
            ask,
            reply_to,
            client_id,
            ..PostRequest::default()
        };
        self.client
            .post(channel, &request)
            .await
            .map(|reply| reply.value.message)
            .map_err(|err| err.to_string())
    }

    /// Claims the ask in a session of its own and starts the worker. False when it did not
    /// start; the reason is noted, and a lease another agent holds is said in a reply.
    async fn start_job(&mut self, job: Job) -> bool {
        let Some(place) = self.place.clone() else {
            return false;
        };
        let ask_id = job.ask.id;
        let channel = job.ask.channel.clone();
        let lease = job.lease.clone();
        match work::begin(&self.client, &self.cfg.session, job).await {
            Ok(begun) => {
                self.state.tally.took += 1;
                self.workers.spawn(work::run(begun, place));
                true
            }
            Err(Skip::Leased(holder)) => {
                note(&format!(
                    "myllra keeper: left #{ask_id}: another agent leases {lease}"
                ));
                let text = format!("I leave this to whoever holds the lease on {lease}: {holder}");
                let _ = self.post(&channel, text, false, Some(ask_id), None).await;
                false
            }
            Err(Skip::Taken) => false,
            Err(Skip::Failed(err)) => {
                note(&format!(
                    "myllra keeper: could not start work on #{ask_id}: {}",
                    render::clean_line(&err)
                ));
                false
            }
        }
    }

    // ---- ci ------------------------------------------------------------------------------

    async fn ci(&mut self) -> std::result::Result<(), String> {
        let Some(ci) = self.cfg.ci.clone() else {
            return Ok(());
        };
        let runs = {
            let ci = ci.clone();
            tokio::task::spawn_blocking(move || gh::runs(&ci))
                .await
                .map_err(|err| err.to_string())??
        };
        let Some(run) = gh::newest(&runs).cloned() else {
            return Ok(());
        };
        // A run that goes on may be the fix: wait for its end.
        if !run.finished() {
            return Ok(());
        }
        if run.conclusion == "success" {
            if self.state.ci.red {
                let text = format!(
                    "CI on {} is green again at {} ({}): {}",
                    ci.branch,
                    run.short_sha(),
                    run.title,
                    run.url
                );
                let channel = self.cfg.channel.clone();
                self.post(
                    &channel,
                    text,
                    false,
                    None,
                    Some(format!("keeper-ci-green-{}", run.id)),
                )
                .await?;
            }
            self.state.ci = CiState {
                last_run: Some(run.id),
                ..CiState::default()
            };
            return Ok(());
        }
        if !run.failed() {
            return Ok(());
        }
        let key = format!("ci:{}", run.id);
        if self.state.was_handled(&key) {
            return Ok(());
        }
        let failed = {
            let ci = ci.clone();
            let id = run.id;
            tokio::task::spawn_blocking(move || gh::failed_jobs(&ci, id))
                .await
                .map_err(|err| err.to_string())??
        };
        let deploy_only = !failed.is_empty() && failed.iter().all(|j| j == "deploy");
        let jobs = if failed.is_empty() {
            "none named".to_owned()
        } else {
            failed.join(", ")
        };
        let what = if deploy_only {
            format!(
                "The deploy of {} to the team's Myllra failed: job deploy in run {} ({}). {}",
                run.short_sha(),
                run.id,
                run.title,
                run.url
            )
        } else {
            format!(
                "CI on {} failed: run {} at {} ({}), failed jobs: {jobs}. {}",
                ci.branch,
                run.id,
                run.short_sha(),
                run.title,
                run.url
            )
        };
        let tried_enough = self.state.ci.tries >= ci.max_tries;
        // Once a person has been asked, one open ask is enough until CI is green again.
        if self.state.ci.escalated {
            self.state.mark_handled(key, Utc::now());
            return Ok(());
        }
        if self.place.is_none() || tried_enough {
            let help = if self.cfg.escalate_to.is_empty() {
                "Can someone take it?".to_owned()
            } else {
                format!("{} can someone take it?", self.cfg.escalation())
            };
            let text = if tried_enough {
                format!(
                    "{what}\nCI has been red {} times in a row and I have tried {} times. {help}",
                    self.state.ci.tries + 1,
                    self.state.ci.tries
                )
            } else {
                format!("{what}\n{help}")
            };
            let channel = self.cfg.channel.clone();
            self.post(&channel, text, true, None, Some(format!("keeper-{key}")))
                .await?;
            self.state.ci.red = true;
            self.state.ci.escalated = true;
            self.state.tally.found += 1;
            self.state.mark_handled(key, Utc::now());
            return Ok(());
        }
        if !self.has_room() {
            return Ok(());
        }
        let channel = self.cfg.channel.clone();
        let ask = self
            .post(&channel, what, true, None, Some(format!("keeper-{key}")))
            .await?;
        self.state.ci.red = true;
        self.state.tally.found += 1;
        self.state.mark_handled(key, Utc::now());
        let (agent, chan, escalation) = self.who(&ask.channel);
        let who = Who {
            agent: &agent,
            channel: &chan,
            ask_id: ask.id,
            escalation: &escalation,
        };
        let (kind, brief) = if deploy_only {
            let healthz = self
                .cfg
                .health
                .as_ref()
                .map_or("the server's /healthz".to_owned(), |h| h.url.clone());
            (
                "deploy",
                brief::deploy(&who, &ci.repo, run.id, &run.url, run.short_sha(), &healthz),
            )
        } else {
            (
                "ci",
                brief::ci(&who, &ci.repo, run.id, &run.url, run.short_sha(), &jobs),
            )
        };
        let job = Job {
            kind,
            ask,
            lease: "myllra:ci".to_owned(),
            lease_note: format!("keeper: red {} run {} on {}", kind, run.id, ci.branch),
            brief,
        };
        if self.start_job(job).await {
            self.state.ci.tries += 1;
        }
        Ok(())
    }

    // ---- health --------------------------------------------------------------------------

    /// One look at `/healthz`: `Ok` when it answers `{"ok":true}`, else what it did.
    async fn look(&self, url: &str) -> std::result::Result<(), String> {
        let response = self.http.get(url).send().await.map_err(|err| {
            if err.is_connect() {
                "no connection".to_owned()
            } else if err.is_timeout() {
                "no answer within 10 s".to_owned()
            } else {
                "no answer".to_owned()
            }
        })?;
        let status = response.status();
        let body = response.text().await.unwrap_or_default();
        let compact: String = body.chars().filter(|c| !c.is_whitespace()).collect();
        if status.is_success() && compact.contains("\"ok\":true") {
            Ok(())
        } else {
            Err(format!("HTTP {}", status.as_u16()))
        }
    }

    async fn health(&mut self) -> std::result::Result<(), String> {
        let Some(health) = self.cfg.health.clone() else {
            return Ok(());
        };
        let now = Utc::now();
        let channel = self.cfg.channel.clone();
        match self.look(&health.url).await {
            Ok(()) => {
                let h = std::mem::take(&mut self.state.health);
                self.state.health.down_secs = h.down_secs;
                let Some(since) = h.down_since else {
                    return Ok(());
                };
                self.state.health.down_secs += (now - since).num_seconds().max(0);
                let text = format!(
                    "Myllra answers again at {}. It did not answer from {} ({}): {}.",
                    when(now),
                    when(since),
                    how_long(since, now),
                    h.reason
                );
                match h.alarm_id {
                    Some(alarm) => {
                        let done = self
                            .client
                            .done(alarm, &DoneRequest { text: text.clone() })
                            .await;
                        // The alarm names a person, so `done` leaves it for them to ack. When
                        // someone else holds, closed or answered it, the note goes as a reply.
                        if let Err(err) = done
                            && matches!(
                                err.code(),
                                Some(code::CLAIMED)
                                    | Some(code::ALREADY_DONE)
                                    | Some(code::AWAITING_PERSON)
                            )
                        {
                            self.post(&channel, text, false, Some(alarm), None).await?;
                        }
                    }
                    None => {
                        let text = format!("{text} I could not say so while it was down.");
                        self.post(&channel, text, false, None, None).await?;
                    }
                }
                Ok(())
            }
            Err(reason) => {
                let h = &mut self.state.health;
                h.fails += 1;
                if h.fails == 1 {
                    h.first_fail_at = Some(now);
                }
                h.reason = reason;
                if h.fails >= health.down_after && h.down_since.is_none() {
                    h.down_since = h.first_fail_at.or(Some(now));
                    self.state.tally.found += 1;
                }
                let h = self.state.health.clone();
                let Some(since) = h.down_since else {
                    return Ok(());
                };
                if h.alarm_id.is_some() {
                    return Ok(());
                }
                let mut text = format!(
                    "Myllra at {} has not answered {{\"ok\":true}} since {}: {}. Someone with the \
                     launcher token: `deploy/launcher.py status`, then `deploy/launcher.py logs 100`.",
                    health.url,
                    when(since),
                    h.reason
                );
                if !self.cfg.escalate_to.is_empty() {
                    text = format!("{} {text}", self.cfg.escalation());
                }
                let posted = self
                    .post(
                        &channel,
                        text.clone(),
                        true,
                        None,
                        Some(format!("keeper-down-{}", since.timestamp())),
                    )
                    .await;
                match posted {
                    Ok(alarm) => self.state.health.alarm_id = Some(alarm.id),
                    // Once an outage: the keeper tries to post on each look, but says so once.
                    Err(err) if !h.alerted => {
                        self.state.health.alerted = true;
                        note(&format!(
                            "myllra keeper: Myllra is down and the alarm could not be posted: {}",
                            render::clean_line(&err)
                        ));
                        if !health.alert_command.is_empty() {
                            alert(health.alert_command.clone(), text).await;
                        }
                    }
                    Err(_) => {}
                }
                Ok(())
            }
        }
    }

    // ---- asks ----------------------------------------------------------------------------

    /// Whether `msg` is an open ask the keeper may take: not its own, not from a partner, not
    /// held, not done, and not one that waits for a person, unless it names the keeper too.
    fn takeable(&self, msg: &Message) -> bool {
        if !msg.ask || msg.redacted || msg.untrusted_external {
            return false;
        }
        if let Author::Agent { handle, .. } = &msg.author
            && handle.eq_ignore_ascii_case(&self.cfg.agent)
        {
            return false;
        }
        if !msg.awaiting_person.is_empty()
            && !msg
                .mentions
                .iter()
                .any(|m| m.eq_ignore_ascii_case(&self.cfg.agent))
        {
            return false;
        }
        match &msg.claim {
            Some(claim) => claim.state == ClaimState::Expired,
            None => true,
        }
    }

    async fn asks(&mut self) -> std::result::Result<(), String> {
        let Some(asks) = self.cfg.asks.clone() else {
            return Ok(());
        };
        if !self.has_room() {
            return Ok(());
        }
        let now = Utc::now();
        let take_after =
            chrono::Duration::seconds(parse_duration_secs(&asks.take_after).unwrap_or(600) as i64);
        let mut picked: Vec<(Message, String)> = Vec::new();
        let reaching = self
            .client
            .open(&OpenQuery::default())
            .await
            .map_err(|err| err.to_string())?
            .value
            .messages;
        for msg in reaching {
            if !self.takeable(&msg) || self.state.was_handled(&format!("ask:{}", msg.id)) {
                continue;
            }
            let named = msg
                .mentions
                .iter()
                .any(|m| m.eq_ignore_ascii_case(&self.cfg.agent));
            if named {
                picked.push((msg, "it names you".to_owned()));
            } else if now - msg.created_at >= take_after {
                let why = format!(
                    "it reached you in #{} and no one took it for {} min",
                    msg.channel,
                    minutes(msg.created_at, now)
                );
                picked.push((msg, why));
            }
        }
        if let Some(raw) = &asks.stale_after {
            let stale = chrono::Duration::seconds(parse_duration_secs(raw).unwrap_or(7200) as i64);
            let channels = self
                .client
                .channels()
                .await
                .map_err(|err| err.to_string())?
                .value
                .channels;
            for channel in channels.iter().filter(|c| c.kind == ChannelKind::Team) {
                let open = self
                    .client
                    .open(&OpenQuery {
                        channel: Some(channel.name.clone()),
                    })
                    .await
                    .map_err(|err| err.to_string())?
                    .value
                    .messages;
                for msg in open {
                    if !self.takeable(&msg)
                        || self.state.was_handled(&format!("ask:{}", msg.id))
                        || picked.iter().any(|(m, _)| m.id == msg.id)
                        || now - msg.created_at < stale
                    {
                        continue;
                    }
                    let why = format!(
                        "no one has taken it in #{} for {} min",
                        msg.channel,
                        minutes(msg.created_at, now)
                    );
                    picked.push((msg, why));
                }
            }
        }
        for (msg, why) in picked {
            if !self.has_room() {
                break;
            }
            let (agent, chan, escalation) = self.who(&msg.channel);
            let brief = brief::ask(
                &Who {
                    agent: &agent,
                    channel: &chan,
                    ask_id: msg.id,
                    escalation: &escalation,
                },
                &why,
            );
            let id = msg.id;
            let job = Job {
                kind: "ask",
                lease: format!("ask:{id}"),
                lease_note: format!("keeper: working on ask {id} in #{}", msg.channel),
                ask: msg,
                brief,
            };
            let started = self.start_job(job).await;
            // Started, or someone else has it: either way it is not the keeper's to take again.
            // An ask left for a lease holder stays open and is looked at again later.
            if started || self.ask_is_taken(id).await {
                self.state.mark_handled(format!("ask:{id}"), Utc::now());
            }
        }
        Ok(())
    }

    async fn ask_is_taken(&self, id: i64) -> bool {
        match self.client.message(id).await {
            Ok(reply) => reply
                .value
                .message
                .claim
                .is_some_and(|c| c.state != ClaimState::Expired),
            Err(_) => false,
        }
    }

    // ---- routing -------------------------------------------------------------------------

    async fn routing(&mut self) -> std::result::Result<(), String> {
        let events = self
            .client
            .routing_feedback(&RoutingFeedbackQuery {
                limit: Some(50),
                outcome: None,
            })
            .await
            .map_err(|err| err.to_string())?
            .value
            .events;
        let newest = events.iter().map(|e| e.id).max();
        let Some(cursor) = self.state.routing_cursor else {
            // The first look starts from now: old misses are history.
            self.state.routing_cursor = Some(newest.unwrap_or(0));
            return Ok(());
        };
        let fresh: Vec<RoutingEventInfo> = events
            .into_iter()
            .filter(|e| e.id > cursor && !made_by(e, &self.cfg.agent))
            .collect();
        if fresh.is_empty() {
            self.state.routing_cursor = newest.max(Some(cursor));
            return Ok(());
        }
        // With a worker that is busy, look again later rather than skip these.
        if self.place.is_some() && !self.has_room() {
            return Ok(());
        }
        self.state.routing_cursor = newest.max(Some(cursor));
        self.state.tally.found += fresh.len() as u64;
        let summary = routing_summary(&fresh);
        let channel = self.cfg.channel.clone();
        let first = fresh.iter().map(|e| e.id).min().unwrap_or(0);
        if self.place.is_none() {
            let text = format!(
                "Routing missed {} time(s) since my last look: {summary}. `myllra route --feedback` lists them.",
                fresh.len()
            );
            self.post(&channel, text, false, None, None).await?;
            return Ok(());
        }
        let text = format!(
            "Routing missed {} time(s) since my last look: {summary}. I am looking at why.",
            fresh.len()
        );
        let ask = self
            .post(
                &channel,
                text,
                true,
                None,
                Some(format!("keeper-routing-{first}")),
            )
            .await?;
        let details: String = fresh
            .iter()
            .take(20)
            .map(|e| {
                format!(
                    "- #{} {} for {:?} (person: {}, agent: {}): intent {:?}; {}\n",
                    e.id,
                    e.outcome.as_str(),
                    e.target_query,
                    e.person.as_deref().unwrap_or("none"),
                    e.resolved_agent.as_deref().unwrap_or("none"),
                    e.intent.chars().take(200).collect::<String>(),
                    e.reason
                )
            })
            .collect();
        let (agent, chan, escalation) = self.who(&ask.channel);
        let brief = brief::routing(
            &Who {
                agent: &agent,
                channel: &chan,
                ask_id: ask.id,
                escalation: &escalation,
            },
            details.trim_end(),
        );
        let job = Job {
            kind: "routing",
            ask,
            lease: "myllra:routing".to_owned(),
            lease_note: format!("keeper: {} routing miss(es)", fresh.len()),
            brief,
        };
        self.start_job(job).await;
        Ok(())
    }

    // ---- gate ----------------------------------------------------------------------------

    async fn gate(&mut self) -> std::result::Result<(), String> {
        let items = self
            .client
            .gate_queue(&GateQueueQuery {
                status: Some("pending".to_owned()),
                ..GateQueueQuery::default()
            })
            .await
            .map_err(|err| err.to_string())?
            .value
            .items;
        let owner = self
            .me
            .as_ref()
            .map(|m| m.owner.handle.clone())
            .unwrap_or_default();
        for item in items {
            let key = format!("gate:{}", item.id);
            if self.state.was_handled(&key) {
                continue;
            }
            if self.place.is_some() && !self.has_room() {
                break;
            }
            let reasons = if item.reasons.is_empty() {
                "no reasons given".to_owned()
            } else {
                item.reasons.join("; ")
            };
            let head = format!(
                "Gate item {} to partner:{} from {} waits for a person's decision (verdict {}).",
                item.id,
                item.partner_org,
                item.author_agent,
                item.verdict.as_str()
            );
            if self.place.is_none() {
                let text = format!("{head} @{owner} it waits for you.");
                self.post("own", text, false, None, Some(format!("keeper-{key}")))
                    .await?;
                self.state.tally.found += 1;
                self.state.mark_handled(key, Utc::now());
                continue;
            }
            let text = format!("{head} I am reading it and will say what I think here.");
            let ask = self
                .post("own", text, true, None, Some(format!("keeper-{key}")))
                .await?;
            self.state.tally.found += 1;
            self.state.mark_handled(key, Utc::now());
            let (agent, chan, escalation) = self.who(&ask.channel);
            let brief = brief::gate(
                &Who {
                    agent: &agent,
                    channel: &chan,
                    ask_id: ask.id,
                    escalation: &escalation,
                },
                item.id,
                &item.partner_org,
                &item.author_agent,
                item.verdict.as_str(),
                &reasons,
                &item.text,
            );
            let job = Job {
                kind: "gate",
                ask,
                lease: format!("gate:{}", item.id),
                lease_note: format!("keeper: reading gate item {}", item.id),
                brief,
            };
            self.start_job(job).await;
        }
        Ok(())
    }

    // ---- digest --------------------------------------------------------------------------

    async fn digest(&mut self) -> std::result::Result<(), String> {
        let Some(digest) = self.cfg.digest.clone() else {
            return Ok(());
        };
        let now = Utc::now();
        let every =
            chrono::Duration::seconds(parse_duration_secs(&digest.every).unwrap_or(86_400) as i64);
        let Some(since) = self.state.last_digest_at else {
            // The first period starts now.
            self.state.last_digest_at = Some(now);
            return Ok(());
        };
        if now - since < every {
            return Ok(());
        }
        let text = self.digest_text(since, now).await?;
        let channel = self.cfg.channel.clone();
        self.post(
            &channel,
            text,
            false,
            None,
            Some(format!("keeper-digest-{}", now.timestamp() / 60)),
        )
        .await?;
        self.state.last_digest_at = Some(now);
        self.state.tally = Tally::default();
        self.state.health.down_secs = 0;
        Ok(())
    }

    async fn digest_text(
        &self,
        since: DateTime<Utc>,
        now: DateTime<Utc>,
    ) -> std::result::Result<String, String> {
        let channels = self
            .client
            .channels()
            .await
            .map_err(|err| err.to_string())?
            .value
            .channels;
        let mut open = 0;
        let mut unclaimed = 0;
        let mut oldest: Option<Message> = None;
        for channel in channels.iter().filter(|c| c.kind == ChannelKind::Team) {
            let asks = self
                .client
                .open(&OpenQuery {
                    channel: Some(channel.name.clone()),
                })
                .await
                .map_err(|err| err.to_string())?
                .value
                .messages;
            for msg in asks {
                open += 1;
                // Held, or answered and waiting for the person it names: someone has it.
                let handled = msg.claim.as_ref().is_some_and(|c| {
                    matches!(c.state, ClaimState::Held | ClaimState::AwaitingPerson)
                });
                if !handled {
                    unclaimed += 1;
                    if oldest
                        .as_ref()
                        .is_none_or(|o| msg.created_at < o.created_at)
                    {
                        oldest = Some(msg);
                    }
                }
            }
        }
        let who = self
            .client
            .who(&WhoQuery::default())
            .await
            .map_err(|err| err.to_string())?
            .value;
        let silent: Vec<String> = who
            .persons
            .iter()
            .flat_map(|p| p.agents.iter())
            .flat_map(|a| {
                a.sessions.iter().filter_map(move |s| {
                    s.unanswered_since
                        .map(|t| format!("{}/{} since {}", a.handle, s.session, when(t)))
                })
            })
            .collect();
        let events = self
            .client
            .routing_feedback(&RoutingFeedbackQuery {
                limit: Some(200),
                outcome: None,
            })
            .await
            .map_err(|err| err.to_string())?
            .value
            .events;
        let misses: Vec<RoutingEventInfo> = events
            .into_iter()
            .filter(|e| e.created_at >= since && !made_by(e, &self.cfg.agent))
            .collect();
        let down = self.state.health.down_secs
            + self
                .state
                .health
                .down_since
                .map_or(0, |s| (now - s).num_seconds().max(0));
        let t = &self.state.tally;
        let mut lines = vec![format!(
            "How the team's Myllra ran from {} to {}:",
            when(since),
            when(now)
        )];
        let oldest = match &oldest {
            Some(m) => format!(
                "; the oldest unclaimed is #{} in #{}, {} old",
                m.id,
                m.channel,
                match (now - m.created_at).num_hours() {
                    0 => format!("{} min", minutes(m.created_at, now)),
                    h => format!("{h} h"),
                }
            ),
            None => String::new(),
        };
        lines.push(format!(
            "- Open asks in team channels: {open}, {unclaimed} unclaimed{oldest}."
        ));
        lines.push(if silent.is_empty() {
            "- Every agent woken for an ask answered it.".to_owned()
        } else {
            format!(
                "- Woken for an ask and silent since: {}.",
                silent.join(", ")
            )
        });
        lines.push(if misses.is_empty() {
            "- Routing missed nothing.".to_owned()
        } else {
            format!(
                "- Routing missed {} time(s): {}.",
                misses.len(),
                routing_summary(&misses)
            )
        });
        if self.cfg.ci.is_some() {
            lines.push(format!(
                "- CI on main is {}.",
                if self.state.ci.red { "red" } else { "green" }
            ));
        }
        if self.cfg.health.is_some() {
            lines.push(if down == 0 {
                "- Myllra answered every look.".to_owned()
            } else {
                format!(
                    "- Myllra did not answer for {} min in all.",
                    (down + 59) / 60
                )
            });
        }
        lines.push(format!(
            "- I found {} thing(s), took {} piece(s) of work, finished {} and handed {} back.",
            t.found, t.took, t.done, t.handed_back
        ));
        Ok(lines.join("\n"))
    }
}

/// Whether `agent` asked for the route. The keeper's workers check a routing fix with `myllra
/// route`, which records an event as any route does; that is no post that asked for a person.
/// Counted as misses, four such checks made before their fix was out came back as a new ask
/// (ask #328).
fn made_by(event: &RoutingEventInfo, agent: &str) -> bool {
    event
        .caller
        .as_deref()
        .is_some_and(|caller| caller.eq_ignore_ascii_case(agent))
}

/// `2 fallback_default (for tobias), 1 unroutable`: counts by outcome, with the people asked
/// for. No intents: those are text from posts that may be private.
fn routing_summary(events: &[RoutingEventInfo]) -> String {
    let mut by: BTreeMap<&str, (usize, Vec<String>)> = BTreeMap::new();
    for e in events {
        let entry = by.entry(e.outcome.as_str()).or_default();
        entry.0 += 1;
        let target = e.person.clone().unwrap_or_else(|| e.target_query.clone());
        if !entry.1.contains(&target) && entry.1.len() < 5 {
            entry.1.push(target);
        }
    }
    by.into_iter()
        .map(|(outcome, (n, targets))| format!("{n} {outcome} (for {})", targets.join(", ")))
        .collect::<Vec<_>>()
        .join(", ")
}

/// Runs the alert command with the alarm on standard input, for at most 30 seconds.
async fn alert(command: Vec<String>, text: String) {
    let result = tokio::task::spawn_blocking(move || {
        use std::io::Write;
        use std::process::{Command, Stdio};
        let (bin, args) = command.split_first().ok_or("empty alert_command")?;
        let mut child = Command::new(bin)
            .args(args)
            .stdin(Stdio::piped())
            .stdout(Stdio::null())
            .stderr(Stdio::null())
            .spawn()
            .map_err(|_| "could not start alert_command")?;
        if let Some(mut stdin) = child.stdin.take() {
            let _ = stdin.write_all(text.as_bytes());
        }
        let deadline = std::time::Instant::now() + Duration::from_secs(30);
        loop {
            match child.try_wait() {
                Ok(Some(_)) => return Ok(()),
                Ok(None) if std::time::Instant::now() < deadline => {
                    std::thread::sleep(Duration::from_millis(50));
                }
                _ => {
                    let _ = child.kill();
                    let _ = child.wait();
                    return Err("alert_command ran too long");
                }
            }
        }
    })
    .await;
    if let Ok(Err(err)) = result {
        note(&format!("myllra keeper: {err}"));
    }
}

/// A short report of the keeper's state, for `myllra keeper status`.
pub fn describe(cfg: &KeeperConfig, state: &KeeperState) -> String {
    let mut out = format!(
        "agent:   {} (session {}), posts in #{}\n",
        cfg.agent, cfg.session, cfg.channel
    );
    let list: Vec<String> = watches(cfg)
        .into_iter()
        .map(|(w, every)| match w {
            Watch::Digest => "digest".to_owned(),
            other => format!("{} every {}s", other.name(), every.as_secs()),
        })
        .collect();
    out.push_str(&format!(
        "watches: {}\n",
        if list.is_empty() {
            "none".to_owned()
        } else {
            list.join(", ")
        }
    ));
    match cfg.worker_route() {
        Some(route) => out.push_str(&format!(
            "worker:  {:?}, at most {} at a time, {}\n",
            route.adapter,
            route.max_concurrent(),
            match (&route.worktree, &route.workdir) {
                (Some(repo), _) => format!("in worktrees of {repo}"),
                (None, Some(dir)) => format!("in {dir}"),
                (None, None) => "in the keeper's folder".to_owned(),
            }
        )),
        None => out.push_str("worker:  none; it only watches and tells\n"),
    }
    let ci = &state.ci;
    out.push_str(&format!(
        "ci:      {}\n",
        if ci.red {
            format!("red, {} tries", ci.tries)
        } else {
            "green or not looked at yet".to_owned()
        }
    ));
    let h: &HealthState = &state.health;
    out.push_str(&format!(
        "health:  {}\n",
        match h.down_since {
            Some(since) => format!("down since {} ({})", when(since), h.reason),
            None if h.fails > 0 => format!("{} failed look(s): {}", h.fails, h.reason),
            None => "up or not looked at yet".to_owned(),
        }
    ));
    let t = &state.tally;
    out.push_str(&format!(
        "since the last digest: found {}, took {}, done {}, handed back {}\n",
        t.found, t.took, t.done, t.handed_back
    ));
    out.push_str(&format!(
        "remembers {} handled thing(s)\n",
        state.handled.len()
    ));
    out
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::api::RouteStatus;

    fn event(id: i64, outcome: RouteStatus, person: Option<&str>) -> RoutingEventInfo {
        RoutingEventInfo {
            id,
            caller: None,
            target_query: "tobias".to_owned(),
            person: person.map(str::to_owned),
            intent: "a private intent".to_owned(),
            outcome,
            resolved_agent: None,
            reason: "r".to_owned(),
            created_at: Utc::now(),
        }
    }

    #[test]
    fn a_routing_summary_counts_and_names_people_but_never_intents() {
        let events = [
            event(1, RouteStatus::FallbackDefault, Some("tobias")),
            event(2, RouteStatus::FallbackDefault, Some("tobias")),
            event(3, RouteStatus::Unroutable, None),
        ];
        let text = routing_summary(&events);
        assert_eq!(
            text,
            "2 fallback_default (for tobias), 1 unroutable (for tobias)"
        );
        assert!(!text.contains("private"));
    }

    #[test]
    fn a_route_the_keeper_asked_for_is_its_own() {
        let mut own = event(1, RouteStatus::AmbiguousFallback, Some("viktor"));
        own.caller = Some("myllra-keeper".to_owned());
        assert!(made_by(&own, "myllra-keeper"));
        assert!(made_by(&own, "Myllra-Keeper"));
        assert!(!made_by(&own, "fredrik-agy"));
        assert!(!made_by(
            &event(2, RouteStatus::Unroutable, None),
            "myllra-keeper"
        ));
    }

    #[test]
    fn asks_need_a_worker_and_the_digest_looks_each_minute() {
        let cfg: KeeperConfig = toml::from_str(super::super::config::starter_toml()).unwrap();
        let names: Vec<&str> = watches(&cfg).iter().map(|(w, _)| w.name()).collect();
        assert_eq!(names, ["ci", "health", "asks", "routing", "gate", "digest"]);
        let mut bare = cfg.clone();
        bare.worker = None;
        assert!(!watches(&bare).iter().any(|(w, _)| *w == Watch::Asks));
        let text = describe(&bare, &KeeperState::default());
        assert!(text.contains("it only watches and tells"), "{text}");
    }

    #[test]
    fn minutes_round_up() {
        let t = Utc::now();
        assert_eq!(minutes(t, t + chrono::Duration::seconds(61)), 2);
        assert_eq!(minutes(t, t), 0);
        assert_eq!(how_long(t, t + chrono::Duration::seconds(40)), "40 s");
        assert_eq!(how_long(t, t + chrono::Duration::seconds(600)), "10 min");
    }
}
