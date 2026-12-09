//go:build unix

package bridge

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func alive(pid int) bool { return syscall.Kill(pid, 0) == nil }

func goneSoon(pid int) bool {
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if !alive(pid) {
			return true
		}
		time.Sleep(50 * time.Millisecond)
	}
	return false
}

func pidIn(t *testing.T, stdout []byte) int {
	t.Helper()
	var pid int
	if _, err := fmt.Sscan(strings.TrimSpace(string(stdout)), &pid); err != nil || pid <= 0 {
		t.Fatalf("no pid in %q", stdout)
	}
	return pid
}

func TestAWorkerPastItsTimeDiesWithItsWholeGroup(t *testing.T) {
	cmd := exec.Command("/bin/sh", "-c", "sleep 60 & echo $!; wait")
	started := time.Now()
	run, err := runChild(cmd, nil, time.Second, nil)
	if err != nil {
		t.Fatal(err)
	}
	if run.end != (WorkerEnd{Kind: EndTimedOut, Secs: 1}) {
		t.Fatalf("%+v", run.end)
	}
	if time.Since(started) > 10*time.Second {
		t.Fatal("too slow")
	}
	if pid := pidIn(t, run.stdout); !goneSoon(pid) {
		t.Fatalf("the background sleep %d outlived the timeout", pid)
	}
}

func TestWhatAWorkerLeavesRunningDiesWhenItExits(t *testing.T) {
	cmd := exec.Command("/bin/sh", "-c", "sleep 60 & echo $!; exit 4")
	started := time.Now()
	run, err := runChild(cmd, []byte("ignored"), 30*time.Second, nil)
	if err != nil {
		t.Fatal(err)
	}
	if run.end.Kind != EndExited || run.end.Code == nil || *run.end.Code != 4 {
		t.Fatalf("%+v", run.end)
	}
	if time.Since(started) > 10*time.Second {
		t.Fatal("the pipe the sleep held kept the bridge waiting")
	}
	if pid := pidIn(t, run.stdout); !goneSoon(pid) {
		t.Fatalf("the background sleep %d outlived its worker", pid)
	}
}

// A process that leaves the group keeps the pipe open; its output is dropped after the grace,
// and the bridge does not wait for it to end.
func TestAPipeHeldOutsideTheGroupIsDroppedAfterTheGrace(t *testing.T) {
	if _, err := exec.LookPath("setsid"); err != nil {
		t.Skip("no setsid")
	}
	pidFile := filepath.Join(t.TempDir(), "pid")
	// The sleep leaves the group (setsid) before its parent exits, and holds both pipes.
	cmd := exec.Command("/bin/sh", "-c", `echo early; setsid sleep 30 & echo $! > "$0"; sleep 1; exit 0`, pidFile)
	started := time.Now()
	run, err := runChild(cmd, nil, 30*time.Second, nil)
	if err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(pidFile); err == nil {
		pid := pidIn(t, b)
		t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })
	}
	if !run.end.Succeeded() || run.stdout != nil || run.stderr != nil {
		t.Fatalf("%+v %q %q", run.end, run.stdout, run.stderr)
	}
	// Each pipe gets its own grace, one after the other, as in the Rust bridge.
	if elapsed := time.Since(started); elapsed < 2*pipeGrace || elapsed > 2*pipeGrace+5*time.Second {
		t.Fatalf("took %s", elapsed)
	}
}

// stopWhenReady runs script in sh as a worker, and closes its stop once the script has written
// to the file it gets as $0. It gives how the worker ended, what it printed, and how long after
// the stop it took.
func stopWhenReady(t *testing.T, script string) (childRun, time.Duration) {
	t.Helper()
	ready := filepath.Join(t.TempDir(), "ready")
	stop := make(chan struct{})
	var stoppedAt time.Time
	go func() {
		deadline := time.Now().Add(10 * time.Second)
		for !exists(ready) && time.Now().Before(deadline) {
			time.Sleep(10 * time.Millisecond)
		}
		stoppedAt = time.Now()
		close(stop)
	}()
	run, err := runChild(exec.Command("/bin/sh", "-c", script, ready), nil, time.Minute, stop)
	if err != nil {
		t.Fatal(err)
	}
	<-stop
	return run, time.Since(stoppedAt)
}

// A worker that is stopped gets SIGTERM, with everything in its group, and may end cleanly; it
// counts as stopped however it exits.
func TestAStoppedWorkerGetsSIGTERMWithItsGroup(t *testing.T) {
	run, took := stopWhenReady(t, `trap 'echo term; exit 0' TERM; sleep 60 & echo $!; echo > "$0"; wait`)
	if run.end != (WorkerEnd{Kind: EndStopped}) || run.end.Succeeded() {
		t.Fatalf("%+v", run.end)
	}
	if took >= stopGrace {
		t.Fatalf("took %s: SIGTERM did not end it", took)
	}
	if !strings.Contains(string(run.stdout), "term") {
		t.Fatalf("the worker's trap did not run: %q", run.stdout)
	}
	if pid := pidIn(t, []byte(strings.Fields(string(run.stdout))[0])); !goneSoon(pid) {
		t.Fatalf("the background sleep %d outlived the stop", pid)
	}
}

// A worker that ignores SIGTERM is killed with its whole group stopGrace later.
func TestAStoppedWorkerThatIgnoresSIGTERMIsKilled(t *testing.T) {
	run, took := stopWhenReady(t, `trap '' TERM; sleep 60 & echo $!; echo > "$0"; wait`)
	if run.end != (WorkerEnd{Kind: EndStopped}) {
		t.Fatalf("%+v", run.end)
	}
	if took < stopGrace || took > stopGrace+5*time.Second {
		t.Fatalf("took %s", took)
	}
	if pid := pidIn(t, run.stdout); !goneSoon(pid) {
		t.Fatalf("the background sleep %d, which ignored SIGTERM too, outlived the stop", pid)
	}
}

// gitIn runs git in dir as a test user.
func gitIn(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@example.com"}, args...)...)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

// testRepo is a repository with one commit, a README and a .gitignore of *.log, in a scratch
// folder. Git reads no global or system config while the test runs, and looks for a repository
// no higher than the scratch folder: one that holds the temporary folder (GOTMPDIR inside a
// checkout) would otherwise take the place of "not a repository" and gain worktrees.
func testRepo(t *testing.T) (scratch, repo string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	scratch = t.TempDir()
	t.Setenv("GIT_CEILING_DIRECTORIES", scratch)
	repo = filepath.Join(scratch, "repo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	gitIn(t, repo, "init", "-q")
	if err := os.WriteFile(filepath.Join(repo, ".gitignore"), []byte("*.log\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "README"), []byte("hi\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitIn(t, repo, "add", ".")
	gitIn(t, repo, "commit", "-q", "-m", "start")
	return scratch, repo
}

func TestACleanWorktreeGoesAndADirtyOneStays(t *testing.T) {
	scratch, repo := testRepo(t)
	stateDir := filepath.Join(scratch, "state")
	create := func(id int64) *worktree {
		t.Helper()
		w, err := createWorktree(repo, stateDir, "fix it", id)
		if err != nil {
			t.Fatal(err)
		}
		return w
	}

	// Clean apart from an ignored file: removed.
	clean := create(7)
	if !strings.HasSuffix(clean.path, "worktrees/fix_it/msg-7") || !exists(filepath.Join(clean.path, "README")) {
		t.Fatal(clean.path)
	}
	if err := os.WriteFile(filepath.Join(clean.path, "build.log"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if kept := clean.finish(); kept != nil || exists(clean.path) {
		t.Fatalf("clean worktree kept: %v", kept)
	}

	// A new file: kept.
	dirty := create(8)
	if err := os.WriteFile(filepath.Join(dirty.path, "new.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if kept := dirty.finish(); kept == nil || *kept != dirty.path || !exists(filepath.Join(dirty.path, "new.txt")) {
		t.Fatalf("dirty worktree: %v", kept)
	}

	// A new commit and nothing else: kept.
	committed := create(9)
	gitIn(t, committed.path, "commit", "-q", "--allow-empty", "-m", "work")
	if kept := committed.finish(); kept == nil || *kept != committed.path {
		t.Fatalf("committed worktree: %v", kept)
	}

	// A new commit a remote branch holds was pushed: removed. One it does not hold: kept.
	remote := filepath.Join(scratch, "remote.git")
	gitIn(t, scratch, "init", "-q", "--bare", remote)
	gitIn(t, repo, "remote", "add", "origin", remote)
	pushed := create(11)
	gitIn(t, pushed.path, "commit", "-q", "--allow-empty", "-m", "fix")
	gitIn(t, pushed.path, "push", "-q", "origin", "HEAD:refs/heads/fix")
	if kept := pushed.finish(); kept != nil || exists(pushed.path) {
		t.Fatalf("pushed worktree kept: %v", kept)
	}
	unpushed := create(12)
	gitIn(t, unpushed.path, "commit", "-q", "--allow-empty", "-m", "wip")
	if kept := unpushed.finish(); kept == nil || *kept != unpushed.path {
		t.Fatalf("unpushed worktree: %v", kept)
	}

	// The same message again gets a folder of its own.
	again := create(8)
	if !strings.HasSuffix(again.path, "worktrees/fix_it/msg-8-2") {
		t.Fatal(again.path)
	}
	if kept := again.finish(); kept != nil {
		t.Fatalf("%v", kept)
	}

	// Not a repository: a clear error, no folder left behind.
	notRepo := filepath.Join(scratch, "plain")
	if err := os.MkdirAll(notRepo, 0o755); err != nil {
		t.Fatal(err)
	}
	_, err := createWorktree(notRepo, stateDir, "fix it", 10)
	if err == nil || !strings.HasPrefix(err.Error(), "could not add a worktree of "+notRepo+` for route "fix it": `) {
		t.Fatalf("%v", err)
	}
	if exists(filepath.Join(stateDir, "worktrees/fix_it/msg-10")) {
		t.Fatal("a folder was left behind")
	}

	// A file where the state folder should be: create_dir_all's text.
	blocked := filepath.Join(scratch, "blocked")
	if err := os.WriteFile(blocked, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	_, err = createWorktree(repo, blocked, "fix it", 1)
	if err == nil || err.Error() != "could not make "+blocked+"/worktrees/fix_it: Not a directory (os error 20)" {
		t.Fatalf("%v", err)
	}
}

// A worktree route runs its worker in a fresh worktree and keeps it when the worker leaves work.
func TestAWorktreeRouteRunsInAFreshWorktree(t *testing.T) {
	scratch, _ := testRepo(t)
	req := testRequest(t, Route{Adapter: AdapterExec, Worktree: ptr("~/repo"),
		Command: []string{"/bin/sh", "-c", `pwd; test -f README && echo work > out.txt`}})
	req.Home = &scratch
	got, fail := Dispatch(context.Background(), req)
	if fail != nil {
		t.Fatal(fail)
	}
	want := filepath.Join(req.StateDir, "worktrees", "r", "msg-42")
	if got.KeptWorktree == nil || *got.KeptWorktree != want || !exists(filepath.Join(want, "out.txt")) {
		t.Fatalf("%+v", got)
	}
	if real, _ := filepath.EvalSymlinks(want); got.StdoutSummary != want && got.StdoutSummary != real {
		t.Fatalf("ran in %s", got.StdoutSummary)
	}

	// A worker that fails in a clean worktree: the failure, and the worktree gone.
	req.Route.Command = []string{"/bin/sh", "-c", "exit 1"}
	_, fail = Dispatch(context.Background(), req)
	if fail == nil || fail.KeptWorktree != nil || exists(filepath.Join(req.StateDir, "worktrees", "r", "msg-42-2")) {
		t.Fatalf("%+v", fail)
	}

	// Not a repository: the worker does not run.
	req.Route.Worktree = ptr(filepath.Join(scratch, "nowhere"))
	_, fail = Dispatch(context.Background(), req)
	if fail == nil || !strings.HasPrefix(fail.Message, "could not add a worktree of ") || fail.End.Kind != EndNotRun {
		t.Fatalf("%+v", fail)
	}
}
