package keeper

// GitHub Actions through the gh command line, so that GitHub's token stays with gh and never
// passes through the keeper.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/srcfl/myllra/internal/jsonx"
	"github.com/srcfl/myllra/internal/rustcompat"
)

// GhRun is one GitHub Actions run, as gh run list shows it.
type GhRun struct {
	ID  int64  `json:"databaseId"`
	SHA string `json:"headSha"`
	// Status is queued, in_progress, completed, ...
	Status string `json:"status"`
	// Conclusion is success, failure, cancelled, ...; empty while the run goes on.
	Conclusion string `json:"conclusion" serde:"default"`
	// Event is push, workflow_dispatch, pull_request, ...
	Event string `json:"event" serde:"default"`
	URL   string `json:"url" serde:"default"`
	Title string `json:"displayTitle" serde:"default"`
}

// ShortSHA is the first seven characters of the commit.
func (r *GhRun) ShortSHA() string {
	// Rust's sha.get(..7): the whole of it when it is shorter, or when byte 7 falls inside a
	// character.
	if len(r.SHA) < 7 || len(r.SHA) > 7 && !utf8.RuneStart(r.SHA[7]) {
		return r.SHA
	}
	return r.SHA[:7]
}

// Finished reports whether the run has ended.
func (r *GhRun) Finished() bool { return r.Status == "completed" }

// Failed reports whether the run ended red.
func (r *GhRun) Failed() bool {
	switch r.Conclusion {
	case "failure", "timed_out", "startup_failure":
		return true
	}
	return false
}

type ghJobs struct {
	Jobs []ghJob `json:"jobs" serde:"default"`
}

type ghJob struct {
	Name       string `json:"name"`
	Conclusion string `json:"conclusion" serde:"default"`
}

// ghTimeout is how long one gh call may take. GitHub answers gh run list and gh run view in
// seconds; a gh that takes longer hangs, on the network or on a keychain prompt no one answers.
// It is killed then and its watch says so, and the keeper goes on with the other watches, the
// /healthz alarm among them, and stops on Ctrl-C within that time.
const ghTimeout = 60 * time.Second

// ghWaitDelay is how long gh's output may stay open after gh has ended or been killed: a
// process that gh started and that outlives it holds it.
const ghWaitDelay = time.Second

// gh runs the gh command line with args and gives what it printed. GitHub's answer can take a
// while; ctx stops it, and so does ghTimeout.
func gh(ctx context.Context, ci *CIConfig, args ...string) (string, error) {
	bin := "gh"
	if ci.GhBin != nil {
		bin = *ci.GhBin
	}
	limit := ghTimeout
	if ci.timeout > 0 {
		limit = ci.timeout
	}
	call, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	cmd := exec.CommandContext(call, bin, args...)
	if errors.Is(cmd.Err, exec.ErrDot) {
		// Rust's Command runs a gh it finds through a relative PATH entry; so does this.
		cmd.Err = nil
	}
	cmd.WaitDelay = ghWaitDelay
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	if err != nil && call.Err() != nil {
		within := limit.String()
		if limit%time.Second == 0 {
			within = fmt.Sprintf("%d s", limit/time.Second)
		}
		return "", fmt.Errorf("%s %s gave no answer within %s and was stopped", bin, strings.Join(args[:min(len(args), 2)], " "), within)
	}
	if errors.Is(err, exec.ErrWaitDelay) {
		// gh exited 0, and a process it left holds its output: what gh printed is all there.
		err = nil
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		first := "no message"
		if text := rustcompat.Lossy(stderr.Bytes()); text != "" {
			line, _, _ := strings.Cut(text, "\n")
			first = strings.TrimSpace(strings.TrimSuffix(line, "\r"))
		}
		return "", fmt.Errorf("%s %s failed: %s", bin, args[0], first)
	}
	if err != nil {
		return "", fmt.Errorf("could not run %s: %s", bin, rustcompat.IOError(err))
	}
	return rustcompat.Lossy(stdout.Bytes()), nil
}

// GhRuns are the newest runs of the workflow on the branch, newest first.
func GhRuns(ctx context.Context, ci *CIConfig) ([]GhRun, error) {
	out, err := gh(ctx, ci,
		"run", "list",
		"--repo", ci.Repo,
		"--branch", ci.Branch,
		"--workflow", ci.Workflow,
		"--limit", "10",
		"--json", "databaseId,headSha,status,conclusion,event,url,displayTitle",
	)
	if err != nil {
		return nil, err
	}
	var runs []GhRun
	if err := jsonx.DecodeStrict([]byte(out), &runs, jsonx.DecodeOptions{}); err != nil {
		return nil, fmt.Errorf("gh run list gave no runs: %s", err)
	}
	return runs, nil
}

// GhFailedJobs are the names of the jobs of a run that failed.
func GhFailedJobs(ctx context.Context, ci *CIConfig, run int64) ([]string, error) {
	out, err := gh(ctx, ci, "run", "view", fmt.Sprint(run), "--repo", ci.Repo, "--json", "jobs")
	if err != nil {
		return nil, err
	}
	var jobs ghJobs
	if err := jsonx.DecodeStrict([]byte(out), &jobs, jsonx.DecodeOptions{}); err != nil {
		return nil, fmt.Errorf("gh run view gave no jobs: %s", err)
	}
	var failed []string
	for _, j := range jobs.Jobs {
		if j.Conclusion == "failure" || j.Conclusion == "timed_out" {
			failed = append(failed, j.Name)
		}
	}
	return failed, nil
}

// GhNewest is the newest run that a push or a run by hand started: those are the ones that
// deploy. false when there is none.
func GhNewest(runs []GhRun) (*GhRun, bool) {
	for i := range runs {
		if runs[i].Event == "push" || runs[i].Event == "workflow_dispatch" {
			return &runs[i], true
		}
	}
	return nil, false
}
