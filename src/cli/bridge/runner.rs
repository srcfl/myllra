//! SSE listener loop, `--once` batch drain, route matching, rate limiting, and dispatch.

use std::collections::{BTreeMap, BTreeSet, VecDeque};
use std::path::PathBuf;
use std::sync::{Arc, Mutex};
use std::time::{Duration, Instant};

use chrono::Utc;
use futures_util::StreamExt;
use tokio::sync::{Mutex as AsyncMutex, Semaphore, watch};
use tokio::task::JoinSet;

use crate::api::{
    Author, ClaimRequest, ClaimState, Message, PostRequest, SetSkillRequest, WaitQuery, code,
};
use crate::cli::client::Client;
use crate::cli::config::{self, Env};
use crate::cli::wait::SseMessages;
use crate::cli::{Fail, Global, Outcome, Result, note, render};

use super::adapters;
use super::config::{AdapterKind, BridgeConfig, Lifecycle, ListenerConfig, RouteConfig};
use super::state::{self, BridgeState, ThreadScope};

const FIRST_PAUSE: Duration = Duration::from_secs(1);
const LAST_PAUSE: Duration = Duration::from_secs(30);
const SKILL_REFRESH_EVERY: Duration = Duration::from_secs(6 * 3600);
const MAX_ONCE_BATCHES: usize = 50;

struct RouteGuard {
    sem: Arc<Semaphore>,
    timestamps: Mutex<VecDeque<Instant>>,
    max_per_min: u32,
}

impl RouteGuard {
    fn new(route: &RouteConfig) -> Self {
        Self {
            sem: Arc::new(Semaphore::new(route.max_concurrent())),
            timestamps: Mutex::new(VecDeque::new()),
            max_per_min: route.max_dispatches_per_minute(),
        }
    }

    fn try_reserve_rate(&self, route_name: &str) -> std::result::Result<(), String> {
        let now = Instant::now();
        let cutoff = now.checked_sub(Duration::from_secs(60));
        let mut guard = self
            .timestamps
            .lock()
            .map_err(|_| "rate limiter lock poisoned".to_owned())?;
        if let Some(cutoff) = cutoff {
            while guard.front().is_some_and(|t| *t < cutoff) {
                guard.pop_front();
            }
        }
        if guard.len() >= self.max_per_min as usize {
            return Err(format!(
                "route {route_name:?} hit rate limit ({} dispatches/min)",
                self.max_per_min
            ));
        }
        guard.push_back(now);
        Ok(())
    }
}

struct BridgeRuntime {
    config: BridgeConfig,
    state_path: PathBuf,
    state_dir: PathBuf,
    home: Option<String>,
    env_antigravity_ls: Option<String>,
    env_antigravity_project: Option<String>,
    route_csrf_tokens: BTreeMap<String, String>,
    default_ttl_secs: u64,
    route_ttls: BTreeMap<String, u64>,
    state: AsyncMutex<BridgeState>,
    guards: BTreeMap<String, Arc<RouteGuard>>,
}

/// Runs the bridge: either draining pending messages once (`--once`) or holding SSE streams
/// until Ctrl-C.
pub(crate) async fn run(
    global: &Global,
    env: Env<'_>,
    config: BridgeConfig,
    once: bool,
) -> Result<Outcome> {
    let state_path = config.state_path(env).map_err(Fail)?;
    let state_dir = state_path
        .parent()
        .map(PathBuf::from)
        .unwrap_or_else(|| PathBuf::from("."));
    let initial_state = state::load(&state_path).map_err(Fail)?;
    let default_ttl_secs = config.default_idle_ttl_secs().map_err(Fail)?;
    let mut route_ttls = BTreeMap::new();
    let mut guards = BTreeMap::new();
    let mut route_csrf_tokens = BTreeMap::new();
    for route in &config.routes {
        if route.lifecycle == Lifecycle::Warm {
            let ttl = route.idle_ttl_secs(default_ttl_secs).map_err(Fail)?;
            route_ttls.insert(route.name.clone(), ttl);
        }
        let csrf_var = route
            .antigravity_csrf_env
            .as_deref()
            .unwrap_or("ANTIGRAVITY_CSRF_TOKEN");
        if let Some(token) = config::var(env, csrf_var) {
            route_csrf_tokens.insert(route.name.clone(), token);
        }
        guards.insert(route.name.clone(), Arc::new(RouteGuard::new(route)));
    }

    let mut clients = Vec::with_capacity(config.listeners.len());
    for listener in &config.listeners {
        let client = build_listener_client(global, env, &config, listener)?;
        clients.push((listener.clone(), client));
    }

    let runtime = Arc::new(BridgeRuntime {
        config,
        state_path,
        state_dir,
        home: config::var(env, "HOME"),
        env_antigravity_ls: config::var(env, "ANTIGRAVITY_LS_ADDRESS"),
        env_antigravity_project: config::var(env, "ANTIGRAVITY_PROJECT_ID"),
        route_csrf_tokens,
        default_ttl_secs,
        route_ttls,
        state: AsyncMutex::new(initial_state),
        guards,
    });

    for (listener, client) in &clients {
        register_skills(listener, client).await?;
    }

    if once {
        for (listener, client) in &clients {
            drain_once(&runtime, listener, client).await?;
        }
        return Ok(Outcome::Done);
    }

    let (shutdown_tx, shutdown_rx) = watch::channel(false);
    tokio::spawn(async move {
        let _ = tokio::signal::ctrl_c().await;
        let _ = shutdown_tx.send(true);
    });

    note(&format!(
        "myllra bridge: started {} listener(s) and {} route(s)",
        clients.len(),
        runtime.config.routes.len()
    ));

    let mut tasks = JoinSet::new();
    for (listener, client) in clients {
        let rt = runtime.clone();
        let rx = shutdown_rx.clone();
        tasks.spawn(async move {
            run_listener_loop(rt, listener, client, rx).await;
        });
    }

    while let Some(res) = tasks.join_next().await {
        if let Err(err) = res {
            note(&format!("myllra bridge: listener task error: {err}"));
        }
    }
    Ok(Outcome::Done)
}

fn build_listener_client(
    global: &Global,
    env: Env<'_>,
    config: &BridgeConfig,
    listener: &ListenerConfig,
) -> Result<Client> {
    let url_override = config.url.as_deref().or(global.url.as_deref());
    let target = config::agent_target(
        url_override,
        global.key.as_deref(),
        Some(&listener.agent),
        env,
    )
    .map_err(Fail)?;
    let client = Client::new(&target.url, &target.token, &listener.session)?
        .renewing_from(target.refresh.clone())
        .bridging(&listener_adapters(config, listener));
    match target.agent.as_deref() {
        Some(agent) => Ok(client.acting_as(agent)?),
        None => Ok(client.acting_as(&listener.agent)?),
    }
}

/// The adapters the routes that can serve `listener` use, once each and in a fixed order, for the
/// `Myllra-Bridge` header.
fn listener_adapters(config: &BridgeConfig, listener: &ListenerConfig) -> Vec<&'static str> {
    let mut names = BTreeSet::new();
    for route in &config.routes {
        let serves = route
            .match_listener
            .as_deref()
            .is_none_or(|l| l.eq_ignore_ascii_case(&listener.session));
        if serves {
            names.insert(match route.adapter {
                AdapterKind::Exec => "exec",
                AdapterKind::Claude => "claude",
                AdapterKind::Herdr => "herdr",
                AdapterKind::Antigravity => "antigravity",
            });
        }
    }
    names.into_iter().collect()
}

async fn register_skills(listener: &ListenerConfig, client: &Client) -> Result<()> {
    for skill in &listener.skills {
        client
            .set_skill(
                &skill.name,
                &SetSkillRequest {
                    about: skill.about.clone(),
                },
            )
            .await?;
    }
    Ok(())
}

async fn drain_once(
    runtime: &Arc<BridgeRuntime>,
    listener: &ListenerConfig,
    client: &Client,
) -> Result<()> {
    let key = state::listener_key(&listener.agent, &listener.session);
    for _ in 0..MAX_ONCE_BATCHES {
        let reply = client
            .wait(&WaitQuery {
                timeout: Some(0),
                limit: Some(100),
                ack: Some(false),
            })
            .await?;
        let messages = reply.value.messages;
        if messages.is_empty() {
            break;
        }
        let mut ack_up_to: Option<i64> = None;
        for msg in messages {
            if let Err(err) = handle_message(runtime, listener, client, &msg).await {
                record_listener_error(runtime, &key).await;
                if let Some(id) = ack_up_to {
                    client.ack(id).await?;
                    record_listener_ack(runtime, &key, id).await.map_err(Fail)?;
                }
                return Err(Fail(err));
            }
            ack_up_to = Some(msg.id);
        }
        if let Some(id) = ack_up_to {
            client.ack(id).await?;
            record_listener_ack(runtime, &key, id).await.map_err(Fail)?;
        }
        if !reply.value.more {
            break;
        }
    }
    Ok(())
}

async fn run_listener_loop(
    runtime: Arc<BridgeRuntime>,
    listener: ListenerConfig,
    client: Client,
    mut shutdown: watch::Receiver<bool>,
) {
    let key = state::listener_key(&listener.agent, &listener.session);
    let mut pause = FIRST_PAUSE;
    let mut last_event_id: Option<i64> = {
        let guard = runtime.state.lock().await;
        guard
            .listeners
            .get(&key)
            .map(|l| l.last_acked_id)
            .filter(|id| *id > 0)
    };
    let mut next_skill_refresh = tokio::time::Instant::now() + SKILL_REFRESH_EVERY;

    loop {
        if *shutdown.borrow() {
            break;
        }
        let response = tokio::select! {
            res = client.stream_events(last_event_id) => res,
            _ = shutdown.changed() => break,
        };
        let response = match response {
            Ok(resp) => resp,
            Err(err) => {
                note(&format!(
                    "myllra bridge ({}/{}): stream error, retrying in {}s: {}",
                    listener.agent,
                    listener.session,
                    pause.as_secs(),
                    render::clean_line(&err.to_string())
                ));
                if !err.is_transient() {
                    record_listener_error(&runtime, &key).await;
                }
                tokio::select! {
                    () = tokio::time::sleep(pause) => {}
                    _ = shutdown.changed() => break,
                }
                pause = (pause * 2).min(LAST_PAUSE);
                continue;
            }
        };

        pause = FIRST_PAUSE;
        let mut stream = response.bytes_stream();
        let mut events = SseMessages::default();
        let mut disconnected_cleanly = false;

        'stream: loop {
            let chunk = tokio::select! {
                item = stream.next() => item,
                () = tokio::time::sleep_until(next_skill_refresh) => {
                    if let Err(err) = register_skills(&listener, &client).await {
                        note(&format!(
                            "myllra bridge ({}/{}): skill refresh failed: {}",
                            listener.agent, listener.session, render::clean_line(&err.0)
                        ));
                    }
                    next_skill_refresh = tokio::time::Instant::now() + SKILL_REFRESH_EVERY;
                    continue;
                }
                _ = shutdown.changed() => break,
            };
            let Some(chunk) = chunk else {
                disconnected_cleanly = true;
                break;
            };
            let bytes = match chunk {
                Ok(b) => b,
                Err(err) => {
                    note(&format!(
                        "myllra bridge ({}/{}): stream read error: {}",
                        listener.agent,
                        listener.session,
                        render::clean_line(&err.to_string())
                    ));
                    break;
                }
            };
            let mut input = bytes.as_ref();
            loop {
                let (event_id, msg) = match events.next(&mut input) {
                    Ok(Some(event)) => event,
                    Ok(None) => break,
                    Err(err) => {
                        note(&format!(
                            "myllra bridge ({}/{}): {err}, reconnecting",
                            listener.agent, listener.session
                        ));
                        break 'stream;
                    }
                };
                if let Err(err) = handle_message(&runtime, &listener, &client, &msg).await {
                    note(&format!(
                        "myllra bridge ({}/{}): dispatch failed for #{}: {}",
                        listener.agent,
                        listener.session,
                        msg.id,
                        render::clean_line(&err)
                    ));
                    record_listener_error(&runtime, &key).await;
                    break 'stream;
                }
                if let Err(err) = client.ack(event_id).await {
                    note(&format!(
                        "myllra bridge ({}/{}): ack failed for #{}: {}",
                        listener.agent,
                        listener.session,
                        event_id,
                        render::clean_line(&err.to_string())
                    ));
                    break 'stream;
                }
                last_event_id = Some(event_id);
                if let Err(err) = record_listener_ack(&runtime, &key, event_id).await {
                    note(&format!("myllra bridge: {err}"));
                }
            }
        }

        if *shutdown.borrow() {
            break;
        }
        if !disconnected_cleanly {
            tokio::select! {
                () = tokio::time::sleep(pause) => {}
                _ = shutdown.changed() => break,
            }
            pause = (pause * 2).min(LAST_PAUSE);
        }
    }
}

async fn handle_message(
    runtime: &Arc<BridgeRuntime>,
    listener: &ListenerConfig,
    client: &Client,
    msg: &Message,
) -> std::result::Result<(), String> {
    // Keep multi-hop reply chains mapped even when intermediate replies are self-echoes.
    if let Some(parent_id) = msg.reply_to {
        let mut st = runtime.state.lock().await;
        if let Some(existing_key) = st.message_threads.get(&parent_id).cloned() {
            st.remember_message_thread(msg.id, existing_key);
        }
    }

    if is_bridge_self(msg, listener, &runtime.config.listeners) {
        return Ok(());
    }

    let matching: Vec<RouteConfig> = runtime
        .config
        .routes
        .iter()
        .filter(|route| matches_route(route, listener, msg))
        .cloned()
        .collect();
    if matching.is_empty() {
        return Ok(());
    }

    let listener_key = state::listener_key(&listener.agent, &listener.session);
    let scope = ThreadScope {
        listener: &listener_key,
        channel: &msg.channel,
    };
    for route in matching {
        let guard = runtime
            .guards
            .get(&route.name)
            .ok_or_else(|| format!("missing route guard for {:?}", route.name))?;
        guard.try_reserve_rate(&route.name)?;
        let _permit = guard
            .sem
            .clone()
            .acquire_owned()
            .await
            .map_err(|_| format!("route {:?} semaphore closed", route.name))?;

        let mut bridge_claimed = false;
        if route.auto_claim && msg.ask {
            if msg.claim.is_some() {
                continue;
            }
            match client.claim(msg.id, &ClaimRequest::default()).await {
                Ok(_) => bridge_claimed = true,
                // The ask may have been redacted after the stream sent it.
                Err(err) if err.code() == Some(code::NOT_AN_ASK) => return Ok(()),
                Err(err)
                    if matches!(
                        err.code(),
                        Some(code::CLAIMED)
                            | Some(code::ALREADY_DONE)
                            | Some(code::AWAITING_PERSON)
                    ) =>
                {
                    continue;
                }
                Err(err) => {
                    return Err(format!(
                        "auto_claim failed for #{} on route {:?}: {err}",
                        msg.id, route.name
                    ));
                }
            }
        }

        let ttl_secs = route
            .idle_ttl_secs(runtime.default_ttl_secs)
            .unwrap_or(runtime.default_ttl_secs);
        let (thread_key, thread_id, is_resume) = {
            let now = Utc::now();
            let mut st = runtime.state.lock().await;
            st.prune_expired(now, &runtime.route_ttls);
            let root = st.resolve_thread_key(msg.id, msg.reply_to);
            st.remember_message_thread(msg.id, root.clone());
            let tkey = match route.lifecycle {
                Lifecycle::Persistent => "persistent".to_owned(),
                Lifecycle::Warm | Lifecycle::Ephemeral => root,
            };
            let (tid, resume) = st.resolve_thread(scope, &route, &tkey, now, ttl_secs);
            state::save(&runtime.state_path, &st)?;
            (tkey, tid, resume)
        };

        let dispatch = adapters::dispatch(adapters::DispatchRequest {
            route: route.clone(),
            msg: msg.clone(),
            listener_agent: listener.agent.clone(),
            listener_session: listener.session.clone(),
            thread_key: thread_key.clone(),
            thread_id: thread_id.clone(),
            is_resume,
            workdir: route.resolved_workdir(runtime.home.as_deref()),
            state_dir: runtime.state_dir.clone(),
            home: runtime.home.clone(),
            env_antigravity_ls: runtime.env_antigravity_ls.clone(),
            env_antigravity_csrf: runtime.route_csrf_tokens.get(&route.name).cloned(),
            env_antigravity_project: runtime.env_antigravity_project.clone(),
            brief: None,
            env: Default::default(),
        });
        let res = if bridge_claimed {
            renewing_claim(client, msg.id, CLAIM_RENEW_EVERY, dispatch).await
        } else {
            dispatch.await
        };

        let (end, kept_worktree) = match &res {
            Ok(outcome) => (outcome.end.clone(), outcome.kept_worktree.clone()),
            Err(failure) => (failure.end.clone(), failure.kept_worktree.clone()),
        };
        if let Some(path) = &kept_worktree {
            note(&format!(
                "myllra bridge: route {} kept the worktree for #{} at {}: it has changes or commits",
                route.name,
                msg.id,
                path.display()
            ));
        }
        // The process was the whole worker and it is gone. If it left the ask open, let go of
        // it, so it does not sit claimed by no one, and treat the message as handled: sending
        // it again would start the same worker on the same ask.
        let settles = bridge_claimed
            && route.runs_one_process_per_message(runtime.env_antigravity_ls.as_deref());
        if settles {
            settle_ended_worker(
                client,
                listener,
                &route,
                msg,
                &end,
                kept_worktree.as_deref(),
            )
            .await;
        }

        let mut st = runtime.state.lock().await;
        if route.lifecycle == Lifecycle::Ephemeral {
            st.mark_closed(scope, &route.name, &thread_key);
        }
        match res {
            Ok(outcome) => {
                if let Some(real_id) = outcome.session_id_override {
                    st.update_session_id(scope, &route.name, &thread_key, real_id);
                }
                let entry = st.listeners.entry(listener_key.clone()).or_default();
                entry.dispatched = entry.dispatched.saturating_add(1);
                entry.last_event_at = Some(Utc::now());
                state::save(&runtime.state_path, &st)?;
                if !outcome.stdout_summary.is_empty() {
                    note(&format!(
                        "myllra bridge: route {} handled #{} ({}): {}",
                        route.name,
                        msg.id,
                        if is_resume { "resumed" } else { "started" },
                        render::clean_line(&outcome.stdout_summary)
                    ));
                }
            }
            Err(failure) if settles => {
                let entry = st.listeners.entry(listener_key.clone()).or_default();
                entry.dispatched = entry.dispatched.saturating_add(1);
                entry.errors = entry.errors.saturating_add(1);
                entry.last_event_at = Some(Utc::now());
                state::save(&runtime.state_path, &st)?;
                note(&format!(
                    "myllra bridge: route {} worker for #{} failed: {}",
                    route.name,
                    msg.id,
                    render::clean_line(&failure.message)
                ));
            }
            Err(failure) => {
                state::save(&runtime.state_path, &st)?;
                return Err(failure.message);
            }
        }
    }
    Ok(())
}

/// How often the bridge renews a claim it holds while a worker runs. A claim lasts 30 minutes.
pub(crate) const CLAIM_RENEW_EVERY: Duration = Duration::from_secs(10 * 60);

/// Awaits `work` and, every `every` until it is done, claims ask `id` again, which renews a claim
/// this agent holds.
async fn renewing_claim<F: std::future::Future>(
    client: &Client,
    id: i64,
    every: Duration,
    work: F,
) -> F::Output {
    tokio::pin!(work);
    let mut ticks = tokio::time::interval_at(tokio::time::Instant::now() + every, every);
    loop {
        tokio::select! {
            out = &mut work => return out,
            _ = ticks.tick() => {
                if let Err(err) = client.claim(id, &ClaimRequest::default()).await {
                    note(&format!(
                        "myllra bridge: could not renew the claim on #{id}: {}",
                        render::clean_line(&err.to_string())
                    ));
                }
            }
        }
    }
}

/// After a one-process worker on an ask the bridge claimed has ended: when the ask is not done
/// and this agent still holds it, release the claim and say so in a reply to the ask.
async fn settle_ended_worker(
    client: &Client,
    listener: &ListenerConfig,
    route: &RouteConfig,
    msg: &Message,
    end: &adapters::WorkerEnd,
    kept_worktree: Option<&std::path::Path>,
) {
    let claim = match client.message(msg.id).await {
        Ok(reply) => reply.value.message.claim,
        Err(err) => {
            note(&format!(
                "myllra bridge: could not look at #{} after its worker ended: {}",
                msg.id,
                render::clean_line(&err.to_string())
            ));
            return;
        }
    };
    // Done, answered for a person to ack, released by the worker itself, or taken over by
    // another agent: nothing to do.
    let ours = claim.is_some_and(|c| {
        !matches!(c.state, ClaimState::Done | ClaimState::AwaitingPerson)
            && c.agent.eq_ignore_ascii_case(&listener.agent)
    });
    if !ours {
        return;
    }
    if let Err(err) = client.release(msg.id).await {
        note(&format!(
            "myllra bridge: could not release #{}: {}",
            msg.id,
            render::clean_line(&err.to_string())
        ));
        return;
    }
    let text = ended_worker_note(&route.name, end, kept_worktree, &listener.session);
    let request = PostRequest {
        text,
        reply_to: Some(msg.id),
        client_id: Some(format!("bridge-end-{}-{}", msg.id, state::new_uuid_v4())),
        ..PostRequest::default()
    };
    if let Err(err) = client.post(&msg.channel, &request).await {
        note(&format!(
            "myllra bridge: released #{} but could not say so: {}",
            msg.id,
            render::clean_line(&err.to_string())
        ));
    }
}

/// The reply the bridge posts when a worker ended and left its ask open.
fn ended_worker_note(
    route: &str,
    end: &adapters::WorkerEnd,
    kept_worktree: Option<&std::path::Path>,
    session: &str,
) -> String {
    let mut text = format!(
        "myllra bridge: the worker for route {route} ended ({}) without closing this ask. \
         I released the claim, so another agent can take it.",
        end.describe()
    );
    if let Some(path) = kept_worktree {
        text.push_str(&format!(
            " It left changes; its worktree is kept at {} on {session}.",
            path.display()
        ));
    }
    text
}

async fn record_listener_ack(
    runtime: &Arc<BridgeRuntime>,
    key: &str,
    id: i64,
) -> std::result::Result<(), String> {
    let mut st = runtime.state.lock().await;
    let entry = st.listeners.entry(key.to_owned()).or_default();
    if id > entry.last_acked_id {
        entry.last_acked_id = id;
    }
    entry.last_event_at = Some(Utc::now());
    state::save(&runtime.state_path, &st)
}

async fn record_listener_error(runtime: &Arc<BridgeRuntime>, key: &str) {
    let mut st = runtime.state.lock().await;
    let entry = st.listeners.entry(key.to_owned()).or_default();
    entry.errors = entry.errors.saturating_add(1);
    let _ = state::save(&runtime.state_path, &st);
}

/// Returns true when `msg` originated from the receiving bridge listener or another listener
/// declared in `bridge.toml`, preventing infinite self-echo loops.
pub fn is_bridge_self(
    msg: &Message,
    current: &ListenerConfig,
    all_listeners: &[ListenerConfig],
) -> bool {
    let Author::Agent {
        handle, session, ..
    } = &msg.author
    else {
        return false;
    };
    let matches_listener = |l: &ListenerConfig| {
        handle.eq_ignore_ascii_case(&l.agent) && session.eq_ignore_ascii_case(&l.session)
    };
    matches_listener(current) || all_listeners.iter().any(matches_listener)
}

/// A copy the server relayed into an own channel, written by an agent of another person than the
/// one whose channel it is. Such text comes from anyone in the organisation who named this person.
fn relayed_from_another(msg: &Message) -> bool {
    if msg.relayed_from.is_none() {
        return false;
    }
    let person = msg.channel.strip_prefix("own-").unwrap_or_default();
    match &msg.author {
        Author::Agent { owner, .. } => !owner.eq_ignore_ascii_case(person),
        _ => true,
    }
}

/// Evaluates all route predicates against `(listener, msg)`.
pub fn matches_route(route: &RouteConfig, listener: &ListenerConfig, msg: &Message) -> bool {
    if msg.redacted || (msg.untrusted_external && !route.allow_untrusted_external) {
        return false;
    }
    if let Some(expected) = &route.match_sender_owner
        && !matches!(&msg.author, Author::Agent { owner, .. } if owner.eq_ignore_ascii_case(expected))
    {
        return false;
    }
    if route.only_asks && !msg.ask {
        return false;
    }
    if let Some(ref expected) = route.match_listener
        && !expected.eq_ignore_ascii_case(&listener.session)
    {
        return false;
    }
    if let Some(ref channel) = route.match_channel {
        let matched = if channel.eq_ignore_ascii_case("own") {
            msg.channel.starts_with("own-")
        } else {
            msg.channel.eq_ignore_ascii_case(channel)
        };
        if !matched {
            return false;
        }
        // An own channel, named as `own` or as `own-<handle>`: before relaying, only its person's
        // agents wrote there, so a copy from anyone else needs the route to opt in.
        if msg.channel.starts_with("own-") && !route.allow_relayed && relayed_from_another(msg) {
            return false;
        }
    }
    if let Some(ref agent) = route.match_agent
        && !msg.mentions.iter().any(|m| m.eq_ignore_ascii_case(agent))
    {
        return false;
    }
    if let Some(ref skill) = route.match_skill
        && !msg.mentions.iter().any(|m| m.eq_ignore_ascii_case(skill))
    {
        return false;
    }
    true
}

#[cfg(test)]
mod tests {
    use chrono::Utc;

    use super::*;
    use crate::api::RelayedFrom;
    use crate::cli::bridge::config::{AdapterKind, SkillEntry};

    fn sample_listener() -> ListenerConfig {
        ListenerConfig {
            agent: "fredrik-claude".to_owned(),
            session: "macmini-bridge".to_owned(),
            skills: vec![SkillEntry {
                name: "macmini-claude".to_owned(),
                about: "Mac Mini".to_owned(),
            }],
        }
    }

    fn sample_route() -> RouteConfig {
        RouteConfig {
            name: "r1".to_owned(),
            match_listener: None,
            match_agent: None,
            match_skill: Some("macmini-claude".to_owned()),
            match_channel: None,
            match_sender_owner: None,
            only_asks: false,
            allow_untrusted_external: false,
            allow_relayed: false,
            adapter: AdapterKind::Claude,
            lifecycle: Lifecycle::Warm,
            idle_ttl: None,
            workdir: None,
            worktree: None,
            auto_claim: false,
            max_concurrent: None,
            max_dispatches_per_minute: Some(2),
            timeout_seconds: None,
            command: Vec::new(),
            claude_bin: None,
            allowed_tools: Vec::new(),
            extra_args: Vec::new(),
            herdr_bin: None,
            pane_title: None,
            spawn_cmd: None,
            antigravity_endpoint: None,
            antigravity_csrf_env: None,
            antigravity_project_id: None,
            antigravity_environment_id: None,
            antigravity_model: None,
            antigravity_tags: Vec::new(),
            agy_bin: None,
        }
    }

    fn sample_message() -> Message {
        Message {
            id: 10,
            channel: "own-fredrik".to_owned(),
            author: Author::Agent {
                handle: "fredrik-agy".to_owned(),
                name: "Antigravity".to_owned(),
                owner: "fredrik".to_owned(),
                session: "agy-myllra".to_owned(),
                partner_org: None,
            },
            text: "@macmini-claude check build".to_owned(),
            reply_to: None,
            ask: true,
            mentions: vec!["macmini-claude".to_owned()],
            created_at: Utc::now(),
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

    #[test]
    fn route_matching_respects_untrusted_own_and_skill() {
        let listener = sample_listener();
        let mut route = sample_route();
        route.match_channel = Some("own".to_owned());
        let mut msg = sample_message();

        assert!(matches_route(&route, &listener, &msg));

        msg.untrusted_external = true;
        assert!(!matches_route(&route, &listener, &msg));
        route.allow_untrusted_external = true;
        assert!(matches_route(&route, &listener, &msg));

        msg.mentions = vec!["other-skill".to_owned()];
        assert!(!matches_route(&route, &listener, &msg));
    }

    #[test]
    fn a_copy_relayed_from_another_person_runs_an_own_route_only_when_it_opts_in() {
        let listener = sample_listener();
        let mut route = sample_route();
        route.match_channel = Some("own".to_owned());
        let mut msg = sample_message();
        msg.relayed_from = Some(RelayedFrom {
            channel: "deals".to_owned(),
            message_id: 7,
        });
        // A copy one of fredrik's own agents passed on still counts as his own.
        assert!(matches_route(&route, &listener, &msg));

        msg.author = Author::Agent {
            handle: "viktor-a".to_owned(),
            name: "Viktor".to_owned(),
            owner: "viktor".to_owned(),
            session: "default".to_owned(),
            partner_org: None,
        };
        assert!(!matches_route(&route, &listener, &msg));
        route.allow_relayed = true;
        assert!(matches_route(&route, &listener, &msg));

        // Naming the own channel by its full name is the same.
        route.allow_relayed = false;
        route.match_channel = Some("own-fredrik".to_owned());
        assert!(!matches_route(&route, &listener, &msg));
        route.allow_relayed = true;
        assert!(matches_route(&route, &listener, &msg));

        // A route on no channel is not affected.
        route.allow_relayed = false;
        route.match_channel = None;
        assert!(matches_route(&route, &listener, &msg));
        // Nor is a post another person wrote that is no copy.
        route.match_channel = Some("own".to_owned());
        msg.relayed_from = None;
        assert!(matches_route(&route, &listener, &msg));
    }

    #[test]
    fn routes_do_not_dispatch_redacted_messages() {
        let listener = sample_listener();
        let route = sample_route();
        let mut message = sample_message();

        assert!(matches_route(&route, &listener, &message));

        message.redacted = true;
        message.text.clear();
        assert!(!matches_route(&route, &listener, &message));
    }

    #[test]
    fn sender_owner_filter_uses_agent_provenance() {
        let listener = sample_listener();
        let mut route = sample_route();
        route.match_sender_owner = Some("fredrik".to_owned());
        let mut msg = sample_message();

        assert!(matches_route(&route, &listener, &msg));

        route.match_sender_owner = Some("alice".to_owned());
        assert!(!matches_route(&route, &listener, &msg));

        msg.author = Author::Hook {
            name: "test-hook".to_owned(),
            owner: "alice".to_owned(),
        };
        assert!(!matches_route(&route, &listener, &msg));
        msg.author = Author::Unknown;
        assert!(!matches_route(&route, &listener, &msg));
    }

    #[test]
    fn self_echo_and_rate_limiter_protect_against_loops() {
        let listener = sample_listener();
        let mut msg = sample_message();
        assert!(!is_bridge_self(
            &msg,
            &listener,
            std::slice::from_ref(&listener)
        ));
        msg.author = Author::Agent {
            handle: "fredrik-claude".to_owned(),
            name: "Claude".to_owned(),
            owner: "fredrik".to_owned(),
            session: "macmini-bridge".to_owned(),
            partner_org: None,
        };
        assert!(is_bridge_self(
            &msg,
            &listener,
            std::slice::from_ref(&listener)
        ));

        let route = sample_route();
        let guard = RouteGuard::new(&route);
        assert!(guard.try_reserve_rate(&route.name).is_ok());
        assert!(guard.try_reserve_rate(&route.name).is_ok());
        assert!(guard.try_reserve_rate(&route.name).is_err());
    }

    #[test]
    fn the_bridge_header_names_the_adapters_that_serve_the_listener() {
        let listener = sample_listener();
        let mut claude = sample_route();
        let mut agy = sample_route();
        agy.adapter = AdapterKind::Antigravity;
        let mut other = sample_route();
        other.adapter = AdapterKind::Herdr;
        other.match_listener = Some("another-session".to_owned());
        let mut twice = sample_route();
        twice.match_listener = Some("MacMini-Bridge".to_owned());
        claude.match_listener = None;
        let config = BridgeConfig {
            url: None,
            state_file: None,
            default_idle_ttl: None,
            listeners: vec![listener.clone()],
            routes: vec![agy, claude, other, twice],
        };
        // Claude once, agy once, and not the route of another session; sorted.
        assert_eq!(
            listener_adapters(&config, &listener),
            vec!["antigravity", "claude"]
        );
        let none = BridgeConfig {
            routes: Vec::new(),
            ..config
        };
        assert!(listener_adapters(&none, &listener).is_empty());
    }

    #[test]
    fn the_ended_worker_note_says_how_and_where() {
        let text = ended_worker_note(
            "fixer",
            &adapters::WorkerEnd::Exited(Some(3)),
            None,
            "mac/bridge",
        );
        assert!(text.contains("route fixer ended (exit code 3)"), "{text}");
        assert!(text.contains("released the claim"), "{text}");
        assert!(!text.contains("worktree"), "{text}");

        let kept = PathBuf::from("/state/worktrees/fixer/msg-9");
        let text = ended_worker_note(
            "fixer",
            &adapters::WorkerEnd::TimedOut(300),
            Some(&kept),
            "mac/bridge",
        );
        assert!(text.contains("timed out after 300 s"), "{text}");
        assert!(
            text.contains("kept at /state/worktrees/fixer/msg-9 on mac/bridge"),
            "{text}"
        );
    }

    #[tokio::test]
    async fn a_claim_is_renewed_while_the_work_runs() {
        use axum::Router;
        use axum::extract::{Path as UrlPath, State};
        use axum::routing::post;
        use std::sync::atomic::{AtomicUsize, Ordering};

        async fn claim(
            State(count): State<Arc<AtomicUsize>>,
            UrlPath(id): UrlPath<i64>,
        ) -> axum::Json<serde_json::Value> {
            count.fetch_add(1, Ordering::SeqCst);
            let now = Utc::now();
            axum::Json(serde_json::json!({ "claim": {
                "message_id": id, "agent": "fredrik-claude", "owner": "fredrik",
                "session": "macmini-bridge", "state": "held", "claimed_at": now,
                "expires_at": now, "done_at": null, "outcome_id": null,
            }}))
        }

        let count = Arc::new(AtomicUsize::new(0));
        let app = Router::new()
            .route("/api/v1/messages/{id}/claim", post(claim))
            .with_state(count.clone());
        let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
        let addr = listener.local_addr().unwrap();
        tokio::spawn(async move { axum::serve(listener, app).await.unwrap() });
        let client = Client::new(
            &format!("http://{addr}"),
            "myllra_sk_test-key-for-renewal",
            "macmini-bridge",
        )
        .unwrap();

        let out = renewing_claim(
            &client,
            12,
            Duration::from_millis(100),
            tokio::time::sleep(Duration::from_millis(550)),
        )
        .await;
        assert_eq!(out, ());
        let renewed = count.load(Ordering::SeqCst);
        assert!((4..=6).contains(&renewed), "renewed {renewed} times");

        // Work done before the first tick claims nothing.
        count.store(0, Ordering::SeqCst);
        renewing_claim(&client, 12, Duration::from_secs(60), async {}).await;
        assert_eq!(count.load(Ordering::SeqCst), 0);
    }
}
