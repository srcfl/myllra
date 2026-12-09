//go:build unix

package bridge

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/srcfl/myllra/internal/jsonx"
)

// script writes an executable shell script and returns its path.
func script(t *testing.T, dir, name, body string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body), 0o700); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestAnExecWorkerGetsTheMessageAndItsEnvironment(t *testing.T) {
	out, work := t.TempDir(), t.TempDir()
	req := testRequest(t, Route{Adapter: AdapterExec, Command: []string{"/bin/sh", "-c",
		`cat > "$OUT/stdin"; env > "$OUT/env"; pwd > "$OUT/pwd"; echo "  first line  "; echo second`}})
	req.Env = envVars(t, "OUT="+out+"\nMYLLRA_AGENT=spoofed\n")
	req.Workdir = &work
	req.Brief = ptr("Do it well.")

	got, fail := Dispatch(context.Background(), req)
	if fail != nil {
		t.Fatal(fail)
	}
	if got.StdoutSummary != "first line" || !got.End.Succeeded() || got.SessionIDOverride != nil || got.KeptWorktree != nil {
		t.Fatalf("%+v", got)
	}
	msg := testMessage()
	if want := string(jsonx.MustMarshal(&msg)); readFile(t, filepath.Join(out, "stdin")) != want {
		t.Fatalf("stdin: %s", readFile(t, filepath.Join(out, "stdin")))
	}
	env := "\n" + readFile(t, filepath.Join(out, "env"))
	for _, want := range []string{
		"MYLLRA_MESSAGE_ID=42", "MYLLER_MESSAGE_ID=42", "MYLLRA_CHANNEL=ops", "MYLLRA_AUTHOR=johan-agent",
		"MYLLRA_AGENT=fredrik-claude", "MYLLER_AGENT=fredrik-claude", "MYLLRA_SESSION=macmini-bridge",
		"MYLLRA_THREAD_ID=tid-1", "MYLLRA_UNTRUSTED_EXTERNAL=1", "MYLLRA_BRIEF=Do it well.", "MYLLER_BRIEF=Do it well.",
		"OUT=" + out,
	} {
		if !strings.Contains(env, "\n"+want+"\n") {
			t.Errorf("env lacks %s", want)
		}
	}
	if strings.Contains(env, "spoofed") {
		t.Error("the env file's MYLLRA_AGENT won over the bridge's")
	}
	if pwd := strings.TrimSpace(readFile(t, filepath.Join(out, "pwd"))); pwd != work {
		if real, _ := filepath.EvalSymlinks(work); pwd != real {
			t.Errorf("pwd %s, want %s", pwd, work)
		}
	}
}

func TestAWorkerThatFailsSaysWhy(t *testing.T) {
	for _, c := range []struct{ body, want string }{
		{"echo oops >&2; echo out; exit 3", `route "r" (/bin/sh) exit code 3: oops`},
		{`printf '{"is_error":true,"result":"Failed to authenticate\\nmore"}\n'; exit 1`, `route "r" (/bin/sh) exit code 1: Failed to authenticate`},
		{"exit 2", `route "r" (/bin/sh) exit code 2: no stderr output`},
		{"kill -9 $$", `route "r" (/bin/sh) killed by a signal: no stderr output`},
	} {
		req := testRequest(t, Route{Adapter: AdapterExec, Command: []string{"/bin/sh", "-c", c.body}})
		_, fail := Dispatch(context.Background(), req)
		if fail == nil || fail.Message != c.want || fail.Error() != c.want {
			t.Errorf("%s: %v", c.body, fail)
			continue
		}
		if fail.End.Kind != EndExited {
			t.Errorf("%s: end %+v", c.body, fail.End)
		}
	}

	req := testRequest(t, Route{Adapter: AdapterExec, Command: []string{"/bin/sh", "-c", "sleep 30"},
		TimeoutSeconds: ptr(uint64(1))})
	started := time.Now()
	_, fail := Dispatch(context.Background(), req)
	if fail == nil || fail.Message != `route "r" (/bin/sh) timed out after 1 s: no stderr output` ||
		fail.End != (WorkerEnd{Kind: EndTimedOut, Secs: 1}) {
		t.Fatalf("%+v", fail)
	}
	if time.Since(started) > 10*time.Second {
		t.Fatal("the timeout did not stop the worker")
	}

	_, fail = Dispatch(context.Background(), testRequest(t, Route{Adapter: AdapterExec}))
	if fail == nil || fail.Message != `route "r" has empty exec command` || fail.End.Kind != EndNotRun {
		t.Fatalf("%+v", fail)
	}
}

// A worker that writes megabytes runs to its end, and the bridge keeps only the head and the
// tail of what it wrote: the summary still comes from the first line, the failure from the end
// of standard error, and both say that output was cut.
func TestANoisyWorkerIsReadToItsEndAndKeptShort(t *testing.T) {
	const noise = 5_000_000
	noisy := fmt.Sprintf(`echo first; yes 0123456789abcdef | head -c %[1]d; echo; echo last
yes fedcba9876543210 | head -c %[1]d >&2; echo >&2; echo the real error >&2`, noise)
	cutOf := func(kept int) string {
		return fmt.Sprintf("[myllra bridge: cut %d bytes of output here]", kept-keepHead-keepTail)
	}

	req := testRequest(t, Route{Adapter: AdapterExec, Command: []string{"/bin/sh", "-c", noisy + "\nexit 3"}})
	started := time.Now()
	_, fail := Dispatch(context.Background(), req)
	if fail == nil || fail.End.Kind != EndExited || fail.End.Code == nil || *fail.End.Code != 3 {
		t.Fatalf("%+v", fail)
	}
	if time.Since(started) > 20*time.Second {
		t.Fatal("too slow")
	}
	// standard error: noise, a newline, and "the real error\n", trimmed.
	if !strings.HasPrefix(fail.Message, `route "r" (/bin/sh) exit code 3: fedcba9876543210`) ||
		!strings.HasSuffix(fail.Message, "\nthe real error") ||
		!strings.Contains(fail.Message, cutOf(noise+1+len("the real error\n"))) {
		t.Fatalf("%d bytes: %.200q ... %.200q", len(fail.Message), fail.Message, fail.Message[max(0, len(fail.Message)-200):])
	}
	if len(fail.Message) > keepHead+keepTail+200 {
		t.Fatalf("the failure keeps %d bytes", len(fail.Message))
	}

	req = testRequest(t, Route{Adapter: AdapterExec, Command: []string{"/bin/sh", "-c", noisy}})
	out, fail := Dispatch(context.Background(), req)
	if fail != nil || out.StdoutSummary != "first" {
		t.Fatalf("%+v %v", out, fail)
	}

	// What runChild keeps of standard output, the cut in its place.
	run, err := runChild(exec.Command("/bin/sh", "-c", noisy), nil, time.Minute, nil)
	if err != nil {
		t.Fatal(err)
	}
	stdout := string(run.stdout)
	if !strings.HasPrefix(stdout, "first\n0123456789abcdef\n") || !strings.HasSuffix(stdout, "\nlast\n") ||
		!strings.Contains(stdout, "\n"+cutOf(len("first\n")+noise+len("\nlast\n"))+"\n") || len(stdout) > keepHead+keepTail+100 {
		t.Fatalf("%d bytes", len(stdout))
	}
}

func TestAWorkerThatCannotStartSaysWhy(t *testing.T) {
	bin := t.TempDir()
	script(t, bin, "my-worker", "echo found\n")
	if err := os.WriteFile(filepath.Join(bin, "not-runnable"), []byte("#!/bin/sh\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ cmd, path, want string }{
		{"/nonexistent/worker", "", `could not run "/nonexistent/worker" for route "r": No such file or directory (os error 2)`},
		{"no-such-worker-here", bin, `could not run "no-such-worker-here" for route "r": No such file or directory (os error 2)`},
		{"not-runnable", bin, `could not run "not-runnable" for route "r": Permission denied (os error 13)`},
		{"my-worker", bin, ""},
	} {
		req := testRequest(t, Route{Adapter: AdapterExec, Command: []string{c.cmd}})
		if c.path != "" {
			// The worker's PATH, here from the env file, is where its program is found.
			req.Env = envVars(t, "PATH="+c.path)
		}
		out, fail := Dispatch(context.Background(), req)
		switch {
		case c.want == "" && (fail != nil || out.StdoutSummary != "found"):
			t.Errorf("%s: %+v %v", c.cmd, out, fail)
		case c.want != "" && (fail == nil || fail.Message != c.want || fail.End.Kind != EndNotRun):
			t.Errorf("%s: %+v", c.cmd, fail)
		}
	}
}

func TestClaudeAndAgyGetTheirArguments(t *testing.T) {
	out, bin := t.TempDir(), t.TempDir()
	worker := script(t, bin, "worker", `printf '%s\n' "$@" > "$OUT/args"; cat > "$OUT/stdin"; echo 'log line'; echo '{"session_id":"conv-9"}'`)

	req := testRequest(t, Route{Adapter: AdapterClaude, ClaudeBin: &worker, AllowedTools: []string{"Read", "Bash(git:*)"},
		ExtraArgs: []string{"--model", "opus"}})
	req.Env = envVars(t, "OUT="+out)
	got, fail := Dispatch(context.Background(), req)
	if fail != nil {
		t.Fatal(fail)
	}
	if got.StdoutSummary != "log line" || got.SessionIDOverride != nil {
		t.Fatalf("%+v", got)
	}
	if args := readFile(t, filepath.Join(out, "args")); args != "-p\n--session-id\ntid-1\n--output-format\njson\n--allowedTools\nRead\n--allowedTools\nBash(git:*)\n--model\nopus\n" {
		t.Fatalf("claude args:\n%s", args)
	}
	if stdin := readFile(t, filepath.Join(out, "stdin")); stdin != wantEnvelope {
		t.Fatalf("claude stdin:\n%s", stdin)
	}
	req.IsResume = true
	req.Brief = ptr("Brief.")
	if _, fail := Dispatch(context.Background(), req); fail != nil {
		t.Fatal(fail)
	}
	if args := readFile(t, filepath.Join(out, "args")); !strings.HasPrefix(args, "--resume\ntid-1\n-p\n--output-format\njson\n--allowedTools\n") {
		t.Fatalf("claude resume args:\n%s", args)
	}
	if stdin := readFile(t, filepath.Join(out, "stdin")); stdin != "Brief.\n\n"+wantEnvelope {
		t.Fatalf("claude stdin with a brief:\n%s", stdin)
	}

	req = testRequest(t, Route{Adapter: AdapterAntigravity, AgyBin: &worker, AntigravityModel: ptr("gemini"),
		ExtraArgs: []string{"--yes"}})
	req.Env = envVars(t, "OUT="+out)
	req.EnvAntigravityProject = ptr("env-project")
	// agy_bin set: the CLI runs even with a language server in the environment.
	req.EnvAntigravityLS = ptr("127.0.0.1:1")
	got, fail = Dispatch(context.Background(), req)
	if fail != nil {
		t.Fatal(fail)
	}
	if got.SessionIDOverride == nil || *got.SessionIDOverride != "conv-9" || got.StdoutSummary != "log line" {
		t.Fatalf("%+v", got)
	}
	if args := readFile(t, filepath.Join(out, "args")); args != "-p\n--output-format\njson\n--project\nenv-project\n--model\ngemini\n--yes\n" {
		t.Fatalf("agy args:\n%s", args)
	}
	req.IsResume = true
	req.Route.AntigravityProjectID = ptr("route-project")
	if _, fail := Dispatch(context.Background(), req); fail != nil {
		t.Fatal(fail)
	}
	if args := readFile(t, filepath.Join(out, "args")); args != "--resume\ntid-1\n-p\n--output-format\njson\n--project\nroute-project\n--model\ngemini\n--yes\n" {
		t.Fatalf("agy resume args:\n%s", args)
	}
}

// When its context ends, Dispatch stops the worker, whose whole group goes with it, and says so.
func TestDispatchStopsTheWorkerWhenItsContextEnds(t *testing.T) {
	out := t.TempDir()
	req := testRequest(t, Route{Adapter: AdapterExec, Command: []string{"/bin/sh", "-c",
		`sleep 60 & echo $! > "$OUT/child"; echo $$ > "$OUT/pid"; wait`}})
	req.Env = envVars(t, "OUT="+out)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		for !exists(filepath.Join(out, "pid")) {
			time.Sleep(10 * time.Millisecond)
		}
		cancel()
	}()
	started := time.Now()
	_, fail := Dispatch(ctx, req)
	if fail == nil || fail.Message != `route "r" (/bin/sh) stopped at shutdown: no stderr output` ||
		fail.End != (WorkerEnd{Kind: EndStopped}) {
		t.Fatalf("%+v", fail)
	}
	if time.Since(started) > stopGrace {
		t.Fatal("SIGTERM did not stop the worker")
	}
	for _, name := range []string{"pid", "child"} {
		if pid := pidIn(t, []byte(readFile(t, filepath.Join(out, name)))); !goneSoon(pid) {
			t.Fatalf("the worker's %s %d outlived the stop", name, pid)
		}
	}

	// A context that has ended starts no worker.
	_, fail = Dispatch(ctx, req)
	if fail == nil || fail.Message != `route "r" started no worker for message #42: context canceled` || fail.End.Kind != EndNotRun {
		t.Fatalf("%+v", fail)
	}
}
