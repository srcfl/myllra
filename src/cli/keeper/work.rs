//! One piece of keeper work: a lease on what it touches, a claim on the ask, a worker process in a
//! fresh worktree, and a clean end. The lease and the claim are what other agents see.

use std::path::{Path, PathBuf};
use std::time::Duration;

use tokio::sync::watch;
use tokio::time::{Instant, sleep_until, timeout_at};

use crate::api::{
    ClaimRequest, ClaimState, MAX_SESSION_CHARS, Message, PostRequest, RenewLeaseRequest,
    TakeLeaseRequest, code,
};
use crate::cli::bridge::adapters::{self, DispatchFailure, DispatchRequest, WorkerEnd};
use crate::cli::bridge::config::RouteConfig;
use crate::cli::bridge::runner::CLAIM_RENEW_EVERY;
use crate::cli::bridge::state::new_uuid_v4;
use crate::cli::client::{Client, Error};
use crate::cli::env_file::{self, EnvVars};
use crate::cli::{note, render};
use crate::server::tokens::{self, Secret};

/// A lease runs this long and is renewed with the claim, so one the keeper lost hold of goes
/// away by itself soon.
const LEASE_SECONDS: u32 = 30 * 60;
const LEASE_WINDOW: Duration = Duration::from_secs((LEASE_SECONDS - 5) as u64);
const RENEW_RETRY: Duration = Duration::from_secs(30);

/// What the keeper wants done.
#[derive(Debug, Clone)]
pub struct Job {
    /// `ci`, `deploy`, `ask`, `routing` or `gate`.
    pub kind: &'static str,
    /// The ask the work answers.
    pub ask: Message,
    /// The resource it leases, such as `myllra:ci`.
    pub lease: String,
    pub lease_note: String,
    pub brief: String,
}

/// Why a job did not start.
#[derive(Debug)]
pub enum Skip {
    /// Another run holds a lease that overlaps; the text names it.
    Leased(String),
    /// Another agent currently holds the claim.
    Busy,
    /// Someone closed or answered the ask.
    Taken,
    /// Anything else, such as the server not answering.
    Failed(String),
}

/// A job whose lease and claim the keeper holds.
pub struct Begun {
    job: Job,
    client: Client,
    session: String,
    lease: GuardedLease,
}

struct GuardedLease {
    id: i64,
    proof: Secret,
    valid_until: Instant,
}

/// How a job ended.
#[derive(Debug)]
pub struct Report {
    pub kind: &'static str,
    pub ask_id: i64,
    pub done: bool,
    pub lease_lost: bool,
    pub end: WorkerEnd,
}

/// Every attempt gets a separate session, irrespective of how many keepers share an identity.
fn session_for(base: &str, job: &Job, attempt: &str) -> String {
    let suffix = format!("/{}-{}-{attempt}", job.kind, job.ask.id);
    let prefix_end = base.floor_char_boundary(MAX_SESSION_CHARS - suffix.len());
    format!("{}{suffix}", &base[..prefix_end])
}

/// Takes the lease, then claims the ask in the job's own session. The claim is there, not in the
/// keeper's session, so an ask the worker posts continues this one's chain.
pub async fn begin(client: &Client, base_session: &str, job: Job) -> Result<Begun, Skip> {
    let attempt = tokens::random_label(12).map_err(|err| Skip::Failed(err.to_string()))?;
    let proof = tokens::new_lease_proof().map_err(|err| Skip::Failed(err.to_string()))?;
    let session = session_for(base_session, &job, &attempt);
    let client = client
        .with_session(&session)
        .map_err(|err| Skip::Failed(err.to_string()))?;
    let valid_until = Instant::now() + LEASE_WINDOW;
    let req = lease_request(&job);
    let first = client.take_guarded_lease(&req, &proof.value).await;
    let result = match first {
        Err(Error::Network(_)) => client.take_guarded_lease(&req, &proof.value).await,
        other => other,
    };
    let lease = match result {
        Ok(reply) => reply.value.lease,
        Err(err) if err.code() == Some(code::LEASED) => {
            return Err(Skip::Leased(render::clean_line(&err.to_string())));
        }
        Err(err) => return Err(Skip::Failed(err.to_string())),
    };
    match client.claim(job.ask.id, &ClaimRequest::default()).await {
        Ok(_) => Ok(Begun {
            job,
            client,
            session,
            lease: GuardedLease {
                id: lease.id,
                proof,
                valid_until,
            },
        }),
        Err(err) => {
            let _ = client.release_guarded_lease(lease.id, &proof.value).await;
            match err.code() {
                Some(code::CLAIMED) => Err(Skip::Busy),
                Some(code::ALREADY_DONE | code::AWAITING_PERSON) => Err(Skip::Taken),
                _ => Err(Skip::Failed(err.to_string())),
            }
        }
    }
}

fn lease_request(job: &Job) -> TakeLeaseRequest {
    TakeLeaseRequest {
        resource: job.lease.clone(),
        note: Some(job.lease_note.chars().take(120).collect()),
        ttl_seconds: Some(LEASE_SECONDS),
    }
}

/// Where a worker runs and who it is.
#[derive(Debug, Clone)]
pub struct Place {
    pub route: RouteConfig,
    pub agent: String,
    pub state_dir: PathBuf,
    pub home: Option<String>,
    /// The worker's `env_file`, read again for each piece of work.
    pub env_file: Option<PathBuf>,
}

/// The variables of the worker's `env_file`, or none without one.
pub fn worker_env(env_file: Option<&Path>) -> Result<EnvVars, String> {
    match env_file {
        Some(path) => env_file::read(path).map_err(|err| format!("the worker's env_file: {err}")),
        None => Ok(EnvVars::default()),
    }
}

/// Runs the worker for a begun job and settles it: the lease goes, and an ask the worker left
/// open is released with a reply that says so.
pub async fn run(begun: Begun, place: Place) -> Report {
    let Begun {
        job,
        client,
        session,
        mut lease,
    } = begun;
    let (result, lease_lost) = match worker_env(place.env_file.as_deref()) {
        Ok(env) => {
            let request = dispatch_request(&place, &job, &session, env);
            let (cancel, cancelled) = watch::channel(false);
            keep_up(
                &client,
                &job,
                &mut lease,
                &cancel,
                adapters::dispatch_with_cancel(request, cancelled),
            )
            .await
        }
        Err(err) => (Err(DispatchFailure::from(err)), false),
    };
    let (end, kept) = match result {
        Ok(outcome) => (outcome.end, outcome.kept_worktree),
        Err(failure) => {
            note(&format!(
                "myllra keeper: the worker for #{} failed: {}",
                job.ask.id,
                render::clean_line(&failure.message)
            ));
            (failure.end, failure.kept_worktree)
        }
    };
    if let Some(path) = &kept {
        note(&format!(
            "myllra keeper: kept the worktree for #{} at {}: it has changes or commits no remote holds",
            job.ask.id,
            path.display()
        ));
    }
    let done = if lease_lost {
        false
    } else {
        settle(
            &client,
            &place.agent,
            &session,
            &job.ask,
            &end,
            kept.as_deref(),
        )
        .await
    };
    if let Err(err) = client
        .release_guarded_lease(lease.id, &lease.proof.value)
        .await
        && !matches!(err.code(), Some(code::NOT_FOUND | code::FORBIDDEN))
    {
        note(&format!(
            "myllra keeper: could not release the lease on {}: {}",
            job.lease,
            render::clean_line(&err.to_string())
        ));
    }
    Report {
        kind: job.kind,
        ask_id: job.ask.id,
        done,
        lease_lost,
        end,
    }
}

fn dispatch_request(place: &Place, job: &Job, session: &str, env: EnvVars) -> DispatchRequest {
    DispatchRequest {
        route: place.route.clone(),
        msg: job.ask.clone(),
        listener_agent: place.agent.clone(),
        listener_session: session.to_owned(),
        thread_key: format!("{}-{}", job.kind, job.ask.id),
        thread_id: new_uuid_v4(),
        is_resume: false,
        workdir: place.route.resolved_workdir(place.home.as_deref()),
        state_dir: place.state_dir.clone(),
        home: place.home.clone(),
        env_antigravity_ls: None,
        env_antigravity_csrf: None,
        env_antigravity_project: None,
        brief: Some(job.brief.clone()),
        env,
    }
}

/// Keeps the guarded lease live until the process exits, or cancels and reaps it on ownership loss.
async fn keep_up<F: std::future::Future>(
    client: &Client,
    job: &Job,
    lease: &mut GuardedLease,
    cancel: &watch::Sender<bool>,
    work: F,
) -> (F::Output, bool) {
    tokio::pin!(work);
    let mut next = Instant::now() + CLAIM_RENEW_EVERY;
    loop {
        tokio::select! {
            biased;
            _ = sleep_until(lease.valid_until) => break,
            out = &mut work => return (out, false),
            _ = sleep_until(next) => {
                let sent = Instant::now();
                let request = RenewLeaseRequest { ttl_seconds: Some(LEASE_SECONDS) };
                let renew = client.renew_guarded_lease(lease.id, &request, &lease.proof.value);
                let Ok(result) = timeout_at(lease.valid_until, renew).await else {
                    break;
                };
                if let Err(err) = result {
                    note(&format!(
                        "myllra keeper: could not renew the lease on {}: {}",
                        job.lease,
                        render::clean_line(&err.to_string())
                    ));
                    if matches!(err.code(), Some(code::NOT_FOUND | code::FORBIDDEN)) {
                        break;
                    }
                    next = Instant::now() + RENEW_RETRY;
                    continue;
                }
                lease.valid_until = sent + LEASE_WINDOW;
                next = Instant::now() + CLAIM_RENEW_EVERY;
                let claim_request = ClaimRequest::default();
                let claim = client.claim(job.ask.id, &claim_request);
                match timeout_at(lease.valid_until, claim).await {
                    Ok(Ok(_)) => {}
                    Ok(Err(err)) if err.code() == Some(code::ALREADY_DONE) => {}
                    Ok(Err(err)) => note(&format!(
                        "myllra keeper: could not renew the claim on #{}: {}",
                        job.ask.id,
                        render::clean_line(&err.to_string())
                    )),
                    Err(_) => break,
                }
            }
        }
    }
    note(&format!(
        "myllra keeper: stopping worker for #{} after losing its lease",
        job.ask.id
    ));
    cancel.send_replace(true);
    (work.await, true)
}

/// After the worker: true when the ask is done. When this agent still holds it open, releases it
/// and says so in a reply, so another agent or a person can take it.
async fn settle(
    client: &Client,
    agent: &str,
    session: &str,
    ask: &Message,
    end: &WorkerEnd,
    kept: Option<&std::path::Path>,
) -> bool {
    let message = match client.message(ask.id).await {
        Ok(reply) => reply.value.message,
        Err(err) => {
            note(&format!(
                "myllra keeper: could not look at #{} after its worker ended: {}",
                ask.id,
                render::clean_line(&err.to_string())
            ));
            return false;
        }
    };
    // A person it named acked it in /portal: closed.
    if message.acked_by.is_some() {
        return true;
    }
    let Some(claim) = message.claim else {
        return false;
    };
    // Answered and waiting for the person it names counts as done: the worker's part is over.
    if matches!(claim.state, ClaimState::Done | ClaimState::AwaitingPerson) {
        return true;
    }
    if !claim.agent.eq_ignore_ascii_case(agent) || claim.session != session {
        return false;
    }
    if let Err(err) = client.release_in_session(ask.id).await {
        note(&format!(
            "myllra keeper: could not release #{}: {}",
            ask.id,
            render::clean_line(&err.to_string())
        ));
        return false;
    }
    let text = handed_back(end, kept, session);
    let request = PostRequest {
        text,
        reply_to: Some(ask.id),
        client_id: Some(format!("keeper-end-{}-{}", ask.id, new_uuid_v4())),
        ..PostRequest::default()
    };
    if let Err(err) = client.post(&ask.channel, &request).await {
        note(&format!(
            "myllra keeper: released #{} but could not say so: {}",
            ask.id,
            render::clean_line(&err.to_string())
        ));
    }
    false
}

/// The reply when a worker ended and left its ask open.
pub fn handed_back(end: &WorkerEnd, kept: Option<&std::path::Path>, session: &str) -> String {
    let mut text = format!(
        "My worker ended ({}) without closing this ask. I released it, so someone else can take it.",
        end.describe()
    );
    if let Some(path) = kept {
        text.push_str(&format!(
            " It left changes; the worktree is at {} for session {session}.",
            path.display()
        ));
    }
    text
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn a_handed_back_ask_says_how_the_worker_ended() {
        let text = handed_back(&WorkerEnd::TimedOut(3600), None, "keeper/ci-4");
        assert!(text.contains("timed out after 3600 s"), "{text}");
        assert!(text.contains("released it"), "{text}");
        let kept = PathBuf::from("/s/worktrees/keeper/msg-4");
        let text = handed_back(&WorkerEnd::Exited(Some(1)), Some(&kept), "keeper/ci-4");
        assert!(
            text.contains("/s/worktrees/keeper/msg-4 for session keeper/ci-4"),
            "{text}"
        );
    }
}
