//! One piece of keeper work: a lease on what it touches, a claim on the ask, a worker process in a
//! fresh worktree, and a clean end. The lease and the claim are what other agents see.

use std::path::{Path, PathBuf};
use std::time::Duration;

use crate::api::{ClaimRequest, ClaimState, Message, PostRequest, TakeLeaseRequest, code};
use crate::cli::bridge::adapters::{self, DispatchFailure, DispatchRequest, WorkerEnd};
use crate::cli::bridge::config::RouteConfig;
use crate::cli::bridge::runner::CLAIM_RENEW_EVERY;
use crate::cli::bridge::state::new_uuid_v4;
use crate::cli::client::Client;
use crate::cli::env_file::{self, EnvVars};
use crate::cli::{note, render};

/// A lease runs this long and is renewed with the claim, so one the keeper lost hold of goes
/// away by itself soon.
const LEASE_SECONDS: u32 = 30 * 60;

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
    /// Another agent holds a lease that overlaps; the text names it.
    Leased(String),
    /// Another agent holds the ask, or it is done.
    Taken,
    /// Anything else, such as the server not answering.
    Failed(String),
}

/// A job whose lease and claim the keeper holds.
pub struct Begun {
    job: Job,
    client: Client,
    session: String,
    lease_id: i64,
}

/// How a job ended.
#[derive(Debug)]
pub struct Report {
    pub kind: &'static str,
    pub ask_id: i64,
    pub done: bool,
    pub end: WorkerEnd,
}

/// The session a job's worker speaks for: below the keeper's own, one per job.
pub fn session_for(base: &str, job: &Job) -> String {
    format!("{base}/{}-{}", job.kind, job.ask.id)
}

/// Takes the lease, then claims the ask in the job's own session. The claim is there, not in the
/// keeper's session, so an ask the worker posts continues this one's chain.
pub async fn begin(client: &Client, base_session: &str, job: Job) -> Result<Begun, Skip> {
    let session = session_for(base_session, &job);
    let client = client
        .with_session(&session)
        .map_err(|err| Skip::Failed(err.to_string()))?;
    let lease = match client.take_lease(&lease_request(&job)).await {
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
            lease_id: lease.id,
        }),
        Err(err) => {
            let _ = client.release_lease(lease.id).await;
            // Someone holds it, closed it, or answered it for the person it names.
            if matches!(
                err.code(),
                Some(code::CLAIMED) | Some(code::ALREADY_DONE) | Some(code::AWAITING_PERSON)
            ) {
                Err(Skip::Taken)
            } else {
                Err(Skip::Failed(err.to_string()))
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
        lease_id,
    } = begun;
    let result = match worker_env(place.env_file.as_deref()) {
        Ok(env) => {
            let request = dispatch_request(&place, &job, &session, env);
            keep_up(
                &client,
                &job,
                CLAIM_RENEW_EVERY,
                adapters::dispatch(request),
            )
            .await
        }
        Err(err) => Err(DispatchFailure::from(err)),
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
    let done = settle(
        &client,
        &place.agent,
        &session,
        &job.ask,
        &end,
        kept.as_deref(),
    )
    .await;
    if let Err(err) = client.release_lease(lease_id).await {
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

/// Awaits `work` and, every `every` until it is done, renews the claim and the lease.
async fn keep_up<F: std::future::Future>(
    client: &Client,
    job: &Job,
    every: Duration,
    work: F,
) -> F::Output {
    tokio::pin!(work);
    let mut ticks = tokio::time::interval_at(tokio::time::Instant::now() + every, every);
    loop {
        tokio::select! {
            out = &mut work => return out,
            _ = ticks.tick() => {
                if let Err(err) = client.claim(job.ask.id, &ClaimRequest::default()).await {
                    note(&format!(
                        "myllra keeper: could not renew the claim on #{}: {}",
                        job.ask.id,
                        render::clean_line(&err.to_string())
                    ));
                }
                if let Err(err) = client.take_lease(&lease_request(job)).await {
                    note(&format!(
                        "myllra keeper: could not renew the lease on {}: {}",
                        job.lease,
                        render::clean_line(&err.to_string())
                    ));
                }
            }
        }
    }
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
    if !claim.agent.eq_ignore_ascii_case(agent) {
        return false;
    }
    if let Err(err) = client.release(ask.id).await {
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
