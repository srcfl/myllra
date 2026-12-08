package keeper

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/srcfl/myllra/internal/jsonx"
)

const ghRunsJSON = `[
  {"databaseId": 3, "headSha": "abcdef1234", "status": "in_progress", "conclusion": "",
   "event": "pull_request", "url": "u3", "displayTitle": "PR"},
  {"databaseId": 2, "headSha": "1234567890", "status": "completed", "conclusion": "failure",
   "event": "push", "url": "u2", "displayTitle": "Break it"}
]`

// gh.rs runs_parse_from_what_gh_prints
func TestRunsParseFromWhatGhPrints(t *testing.T) {
	ported(t, func() {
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
	})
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
	ported(t, func() {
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
	})
}

func TestGhThatFailsSaysWhy(t *testing.T) {
	bin, _ := fakeGh(t, "not json", "{}")
	ci := &CIConfig{Repo: "srcfl/myllra", Branch: "main", Workflow: "ci.yml", GhBin: &bin}
	ported(t, func() {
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
	})
	silent := filepath.Join(t.TempDir(), "gh")
	if err := os.WriteFile(silent, []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	ci.GhBin = &silent
	ported(t, func() {
		if _, err := gh(context.Background(), ci, "run"); err == nil || err.Error() != silent+" run failed: no message" {
			t.Fatalf("%v", err)
		}
	})
}
