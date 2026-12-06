//! GitHub Actions through the `gh` command line, so that GitHub's token stays with `gh` and never
//! passes through the keeper.

use std::process::{Command, Stdio};

use serde::Deserialize;

use super::config::CiConfig;

/// One run of the workflow, as `gh run list --json` gives it.
#[derive(Debug, Clone, PartialEq, Eq, Deserialize)]
pub struct Run {
    #[serde(rename = "databaseId")]
    pub id: i64,
    #[serde(rename = "headSha")]
    pub sha: String,
    /// `queued`, `in_progress`, `completed`, ...
    pub status: String,
    /// `success`, `failure`, `cancelled`, ...; empty while the run goes on.
    #[serde(default)]
    pub conclusion: String,
    /// `push`, `workflow_dispatch`, `pull_request`, ...
    #[serde(default)]
    pub event: String,
    #[serde(default)]
    pub url: String,
    #[serde(rename = "displayTitle", default)]
    pub title: String,
}

impl Run {
    pub fn short_sha(&self) -> &str {
        self.sha.get(..7).unwrap_or(&self.sha)
    }

    pub fn finished(&self) -> bool {
        self.status == "completed"
    }

    pub fn failed(&self) -> bool {
        matches!(
            self.conclusion.as_str(),
            "failure" | "timed_out" | "startup_failure"
        )
    }
}

#[derive(Debug, Deserialize)]
struct Jobs {
    #[serde(default)]
    jobs: Vec<Job>,
}

#[derive(Debug, Deserialize)]
struct Job {
    name: String,
    #[serde(default)]
    conclusion: String,
}

fn gh(ci: &CiConfig, args: &[&str]) -> Result<String, String> {
    let bin = ci.gh_bin.as_deref().unwrap_or("gh");
    let output = Command::new(bin)
        .args(args)
        .stdin(Stdio::null())
        .output()
        .map_err(|err| format!("could not run {bin}: {err}"))?;
    if !output.status.success() {
        let stderr = String::from_utf8_lossy(&output.stderr);
        return Err(format!(
            "{bin} {} failed: {}",
            args.first().copied().unwrap_or_default(),
            stderr.lines().next().unwrap_or("no message").trim()
        ));
    }
    Ok(String::from_utf8_lossy(&output.stdout).into_owned())
}

/// The newest runs of the workflow on the branch, newest first.
pub fn runs(ci: &CiConfig) -> Result<Vec<Run>, String> {
    let out = gh(
        ci,
        &[
            "run",
            "list",
            "--repo",
            &ci.repo,
            "--branch",
            &ci.branch,
            "--workflow",
            &ci.workflow,
            "--limit",
            "10",
            "--json",
            "databaseId,headSha,status,conclusion,event,url,displayTitle",
        ],
    )?;
    serde_json::from_str(&out).map_err(|err| format!("gh run list gave no runs: {err}"))
}

/// The jobs of a run that failed, by name.
pub fn failed_jobs(ci: &CiConfig, run: i64) -> Result<Vec<String>, String> {
    let out = gh(
        ci,
        &[
            "run",
            "view",
            &run.to_string(),
            "--repo",
            &ci.repo,
            "--json",
            "jobs",
        ],
    )?;
    let jobs: Jobs =
        serde_json::from_str(&out).map_err(|err| format!("gh run view gave no jobs: {err}"))?;
    Ok(jobs
        .jobs
        .into_iter()
        .filter(|j| matches!(j.conclusion.as_str(), "failure" | "timed_out"))
        .map(|j| j.name)
        .collect())
}

/// The newest run that a push or a run by hand started: those are the ones that deploy.
pub fn newest(runs: &[Run]) -> Option<&Run> {
    runs.iter()
        .find(|r| matches!(r.event.as_str(), "push" | "workflow_dispatch"))
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn runs_parse_from_what_gh_prints() {
        let out = r#"[
          {"databaseId": 3, "headSha": "abcdef1234", "status": "in_progress", "conclusion": "",
           "event": "pull_request", "url": "u3", "displayTitle": "PR"},
          {"databaseId": 2, "headSha": "1234567890", "status": "completed", "conclusion": "failure",
           "event": "push", "url": "u2", "displayTitle": "Break it"}
        ]"#;
        let runs: Vec<Run> = serde_json::from_str(out).unwrap();
        let run = newest(&runs).unwrap();
        assert_eq!(run.id, 2);
        assert_eq!(run.short_sha(), "1234567");
        assert!(run.finished() && run.failed());
        assert!(!runs[0].finished());
    }
}
