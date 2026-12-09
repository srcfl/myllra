package keeper

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/srcfl/myllra/internal/jsonx"
)

// hangingGh writes a gh that hangs, as on a keychain prompt no one answers, and leaves a
// process that holds its output. It gives the gh and the files gh writes its own pid and that
// process's pid to.
func hangingGh(t *testing.T) (bin, pidFile, childFile string) {
	t.Helper()
	dir := t.TempDir()
	bin, pidFile, childFile = filepath.Join(dir, "gh"), filepath.Join(dir, "pid"), filepath.Join(dir, "child")
	script := "#!/bin/sh\n/bin/sleep 30 &\necho $! > \"" + childFile + "\"\necho $$ > \"" + pidFile + "\"\nexec /bin/sleep 30\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if b, err := os.ReadFile(childFile); err == nil {
			_ = exec.Command("kill", strings.TrimSpace(string(b))).Run()
		}
	})
	return bin, pidFile, childFile
}

// alive reports whether the process whose pid is in pidFile runs. None does when the file is
// not there: gh was killed before it wrote it.
func alive(pidFile string) bool {
	b, err := os.ReadFile(pidFile)
	if err != nil {
		return false
	}
	return exec.Command("kill", "-0", strings.TrimSpace(string(b))).Run() == nil
}

// A gh that hangs is killed at its timeout and the call says so, even when a process it left
// holds its output.
func TestAGhThatHangsIsStoppedAtItsTimeout(t *testing.T) {
	bin, pidFile, _ := hangingGh(t)
	ci := &CIConfig{Repo: "srcfl/myllra", Branch: "main", Workflow: "ci.yml", GhBin: &bin, timeout: 300 * time.Millisecond}
	started := time.Now()
	_, err := GhRuns(context.Background(), ci)
	if err == nil || err.Error() != bin+" run list gave no answer within 300ms and was stopped" {
		t.Fatalf("%v", err)
	}
	if took := time.Since(started); took > ci.timeout+ghWaitDelay+5*time.Second {
		t.Fatalf("took %s", took)
	}
	if alive(pidFile) {
		t.Fatal("gh outlived its timeout")
	}

	// Whole seconds read as such.
	bin, _, _ = hangingGh(t)
	ci = &CIConfig{GhBin: &bin, timeout: time.Second}
	if _, err := gh(context.Background(), ci, "run", "view", "2"); err == nil || err.Error() != bin+" run view gave no answer within 1 s and was stopped" {
		t.Fatalf("%v", err)
	}
	if ghTimeout != time.Minute {
		t.Fatalf("ghTimeout is %s", ghTimeout)
	}
}

// A gh call that its caller ends is stopped at once, as before.
func TestAGhCallEndsWithItsContext(t *testing.T) {
	bin, pidFile, _ := hangingGh(t)
	ci := &CIConfig{Repo: "srcfl/myllra", Branch: "main", Workflow: "ci.yml", GhBin: &bin}
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		for {
			if _, err := os.Stat(pidFile); err == nil {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		cancel()
	}()
	started := time.Now()
	if _, err := GhRuns(ctx, ci); !errors.Is(err, context.Canceled) {
		t.Fatalf("%v", err)
	}
	if took := time.Since(started); took > ghWaitDelay+5*time.Second {
		t.Fatalf("took %s", took)
	}
	if alive(pidFile) {
		t.Fatal("gh outlived its caller")
	}
}

const ghRunsJSON = `[
  {"databaseId": 3, "headSha": "abcdef1234", "status": "in_progress", "conclusion": "",
   "event": "pull_request", "url": "u3", "displayTitle": "PR"},
  {"databaseId": 2, "headSha": "1234567890", "status": "completed", "conclusion": "failure",
   "event": "push", "url": "u2", "displayTitle": "Break it"}
]`

// gh.rs runs_parse_from_what_gh_prints
func TestRunsParseFromWhatGhPrints(t *testing.T) {
	var runs []GhRun
	if err := jsonx.DecodeStrict([]byte(ghRunsJSON), &runs, jsonx.DecodeOptions{}); err != nil {
		t.Fatal(err)
	}
	run, ok := GhNewest(runs)
	if !ok || run.ID != 2 || run.ShortSHA() != "1234567" || !run.Finished() || !run.Failed() {
		t.Fatalf("%+v", run)
	}
	if runs[0].Finished() {
		t.Fatal("an in_progress run finished")
	}
}

func TestTheNewestRunIsOneThatDeploys(t *testing.T) {
	runs := []GhRun{{ID: 5, Event: "pull_request"}, {ID: 4, Event: "workflow_dispatch"}, {ID: 3, Event: "push"}}
	if run, ok := GhNewest(runs); !ok || run.ID != 4 {
		t.Fatalf("%+v", run)
	}
	if _, ok := GhNewest(runs[:1]); ok {
		t.Fatal("a pull request deploys nothing")
	}
	for conclusion, failed := range map[string]bool{
		"failure": true, "timed_out": true, "startup_failure": true, "success": false, "cancelled": false, "": false,
	} {
		if (&GhRun{Conclusion: conclusion}).Failed() != failed {
			t.Errorf("%q", conclusion)
		}
	}
}

func TestShortSHAIsSevenCharactersWhereRustCutsThem(t *testing.T) {
	for sha, want := range map[string]string{
		"abc1234def": "abc1234",
		"abc1234":    "abc1234",
		"abc":        "abc",
		"":           "",
		// Byte 7 falls inside é: Rust gives the whole of it.
		"abcdefé":  "abcdefé",
		"abcdeféx": "abcdeféx",
		"abcdefgé": "abcdefg",
	} {
		if got := (&GhRun{SHA: sha}).ShortSHA(); got != want {
			t.Errorf("%q: %q, want %q", sha, got, want)
		}
	}
}

// fakeGh writes a gh that records its arguments, then prints runs.json for gh run list and
// jobs.json for gh run view, as tests/keeper.rs does.
func fakeGh(t *testing.T, runs, jobs string) (bin, dir string) {
	t.Helper()
	dir = t.TempDir()
	for name, text := range map[string]string{"runs.json": runs, "jobs.json": jobs} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	bin = filepath.Join(dir, "gh")
	script := "#!/bin/sh\nprintf '%s\\n' \"$@\" > \"" + dir + "/args\"\ncase \"$2\" in\n" +
		"  list) /bin/cat \"" + dir + "/runs.json\" ;;\n" +
		"  view) /bin/cat \"" + dir + "/jobs.json\" ;;\n" +
		"  *) echo \"unknown command $2\" >&2; echo more >&2; exit 2 ;;\nesac\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin, dir
}

func TestGhRunsAndJobsComeFromTheGhCommand(t *testing.T) {
	bin, dir := fakeGh(t, ghRunsJSON,
		`{"jobs": [{"name": "rust", "conclusion": "failure", "steps": []}, {"name": "image", "conclusion": "skipped"},
		  {"name": "slow", "conclusion": "timed_out"}, {"name": "running"}]}`)
	ci := &CIConfig{Repo: "srcfl/myllra", Branch: "main", Workflow: "ci.yml", GhBin: &bin}
	args := func() string {
		b, _ := os.ReadFile(filepath.Join(dir, "args"))
		return strings.ReplaceAll(strings.TrimSpace(string(b)), "\n", " ")
	}
	runs, err := GhRuns(context.Background(), ci)
	if err != nil || len(runs) != 2 || runs[1].Title != "Break it" {
		t.Fatalf("%+v %v", runs, err)
	}
	if got := args(); got != "run list --repo srcfl/myllra --branch main --workflow ci.yml --limit 10 --json databaseId,headSha,status,conclusion,event,url,displayTitle" {
		t.Fatal(got)
	}
	jobs, err := GhFailedJobs(context.Background(), ci, 2)
	if err != nil || strings.Join(jobs, ",") != "rust,slow" {
		t.Fatalf("%v %v", jobs, err)
	}
	if got := args(); got != "run view 2 --repo srcfl/myllra --json jobs" {
		t.Fatal(got)
	}
}

func TestGhThatFailsSaysWhy(t *testing.T) {
	bin, _ := fakeGh(t, "not json", "{}")
	ci := &CIConfig{Repo: "srcfl/myllra", Branch: "main", Workflow: "ci.yml", GhBin: &bin}
	_, err := gh(context.Background(), ci, "auth", "nope")
	if err == nil || err.Error() != bin+" auth failed: unknown command nope" {
		t.Fatalf("%v", err)
	}
	_, err = GhRuns(context.Background(), ci)
	if err == nil || !strings.HasPrefix(err.Error(), "gh run list gave no runs: ") {
		t.Fatalf("%v", err)
	}
	missing := filepath.Join(t.TempDir(), "gh")
	ci.GhBin = &missing
	_, err = GhRuns(context.Background(), ci)
	if err == nil || err.Error() != "could not run "+missing+": No such file or directory (os error 2)" {
		t.Fatalf("%v", err)
	}
	notExec := filepath.Join(t.TempDir(), "gh")
	if err := os.WriteFile(notExec, []byte("#!/bin/sh\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ci.GhBin = &notExec
	_, err = GhRuns(context.Background(), ci)
	if err == nil || err.Error() != "could not run "+notExec+": Permission denied (os error 13)" {
		t.Fatalf("%v", err)
	}
	silent := filepath.Join(t.TempDir(), "gh")
	if err := os.WriteFile(silent, []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	ci.GhBin = &silent
	if _, err := gh(context.Background(), ci, "run"); err == nil || err.Error() != silent+" run failed: no message" {
		t.Fatalf("%v", err)
	}
}
