package testkit

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/srcfl/myllra/internal/testkit/fake"
)

// RunLimit is how long Run lets the binary run before it kills it and fails the test.
const RunLimit = time.Minute

// outputLimit is how long a run's output may stay open after the binary exited: longer, and a
// process it started still holds standard output or error.
const outputLimit = 10 * time.Second

// Home is a fresh folder for a run's HOME and working folder, removed when t ends. Its symlinks
// are resolved, so it is the path the binary sees as its working folder.
func Home(t testing.TB) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("a home folder: %v", err)
	}
	return dir
}

// Command is a run of the myllra binary with an empty environment: HOME and the working folder
// are home, and nothing of the developer's own config can leak in (Myllra in
// tests/cli_support). It belongs to the test that made it; call its methods, and those of what
// it starts, from that test's goroutine.
type Command struct {
	t         testing.TB
	path      string
	args      []string
	env       []string
	dir       string
	stdin     *string
	openStdin bool
}

// Myllra is the binary (see Binary) run in home, with HOME=home and nothing else in its
// environment.
func Myllra(t testing.TB, home string) *Command {
	t.Helper()
	return &Command{t: t, path: Binary(t), env: []string{"HOME=" + home}, dir: home}
}

// Against points the run at the fake, through MYLLRA_URL, with fake.Key and fake.Session.
func (c *Command) Against(f *fake.Server) *Command {
	return c.Env("MYLLRA_URL", f.URL).Env("MYLLRA_KEY", fake.Key).Env("MYLLRA_SESSION", fake.Session)
}

// Args adds arguments.
func (c *Command) Args(args ...string) *Command {
	c.args = append(c.args, args...)
	return c
}

// Env sets a variable, in place of an earlier value of the same name.
func (c *Command) Env(name, value string) *Command {
	c.env = slices.DeleteFunc(c.env, func(kv string) bool { return strings.HasPrefix(kv, name+"=") })
	c.env = append(c.env, name+"="+value)
	return c
}

// Stdin is what the binary reads on standard input, which then ends. Without it, standard
// input is empty from the start.
func (c *Command) Stdin(text string) *Command {
	c.stdin = &text
	return c
}

// OpenStdin gives Spawn's standard input as a pipe the test writes to, and closes to end it.
func (c *Command) OpenStdin() *Command {
	c.openStdin = true
	return c
}

// Run runs the binary to its end. Past RunLimit it kills the binary and fails the test.
func (c *Command) Run() Result {
	c.t.Helper()
	return c.RunWithin(RunLimit)
}

// RunWithin is Run with another limit.
func (c *Command) RunWithin(limit time.Duration) Result {
	c.t.Helper()
	return c.Start().Finish(limit)
}

// Start starts the binary and leaves it running, while its output is read on goroutines of their
// own, so a full pipe cannot stall it. It is killed when the test ends, if it still runs.
func (c *Command) Start() *Started {
	c.t.Helper()
	sp := c.Spawn()
	return &Started{sp: sp, stdout: readAll(sp.Stdout), stderr: readAll(sp.Stderr)}
}

// Spawn starts the binary with its standard output and error as pipes the test reads, and
// leaves it running. It is killed when the test ends, if it still runs.
func (c *Command) Spawn() *Spawned {
	c.t.Helper()
	cmd := exec.Command(c.path, c.args...)
	cmd.Env = slices.Clone(c.env)
	cmd.Dir = c.dir
	s := &Spawned{t: c.t, cmd: cmd, exited: make(chan struct{})}
	stdout, stdoutW := pipe(c.t)
	stderr, stderrW := pipe(c.t)
	cmd.Stdout, cmd.Stderr = stdoutW, stderrW
	var stdinR, stdinW *os.File
	if c.stdin != nil || c.openStdin {
		stdinR, stdinW = pipe(c.t)
		cmd.Stdin = stdinR
	}
	err := cmd.Start()
	// The binary has its own copies now; the write ends left here would keep the reads open.
	for _, f := range []*os.File{stdoutW, stderrW, stdinR} {
		if f != nil {
			_ = f.Close()
		}
	}
	if err != nil {
		for _, f := range []*os.File{stdout, stderr, stdinW} {
			if f != nil {
				_ = f.Close()
			}
		}
		c.t.Fatalf("cannot start %s: %v", c.path, err)
	}
	s.Stdout, s.Stderr = stdout, stderr
	switch {
	case c.stdin != nil:
		// From a goroutine: a binary that does not read its input must not stall the test.
		text := *c.stdin
		go func() {
			_, _ = io.WriteString(stdinW, text)
			_ = stdinW.Close()
		}()
	case c.openStdin:
		s.Stdin = stdinW
	}
	go func() {
		_ = cmd.Wait()
		close(s.exited)
	}()
	c.t.Cleanup(func() {
		s.Kill()
		_ = stdout.Close()
		_ = stderr.Close()
		if stdinW != nil {
			_ = stdinW.Close()
		}
	})
	return s
}

func pipe(t testing.TB) (r, w *os.File) {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("a pipe: %v", err)
	}
	return r, w
}

// Spawned is a binary that runs while the test reads its output as it comes.
type Spawned struct {
	// Stdin is the write end of standard input when OpenStdin asked for it; close it to end the
	// input. Otherwise it is nil.
	Stdin io.WriteCloser
	// Stdout and Stderr are the read ends of standard output and error. Read them to their end,
	// or close one to see what the binary does when nobody reads.
	Stdout io.ReadCloser
	Stderr io.ReadCloser

	t      testing.TB
	cmd    *exec.Cmd
	exited chan struct{}
}

// Running reports whether the binary has not exited yet.
func (s *Spawned) Running() bool {
	select {
	case <-s.exited:
		return false
	default:
		return true
	}
}

// Wait waits for the binary to exit and gives its exit status, -1 when a signal ended it. Past
// limit it kills the binary and fails the test.
func (s *Spawned) Wait(limit time.Duration) int {
	s.t.Helper()
	if !s.wait(limit) {
		s.t.Fatalf("myllra %s ran longer than %v and was killed", strings.Join(s.cmd.Args[1:], " "), limit)
	}
	return s.cmd.ProcessState.ExitCode()
}

// wait waits for the exit, and past limit kills the binary and reports false.
func (s *Spawned) wait(limit time.Duration) bool {
	timer := time.NewTimer(limit)
	defer timer.Stop()
	select {
	case <-s.exited:
		return true
	case <-timer.C:
		s.Kill()
		return false
	}
}

// Kill kills the binary if it still runs, and waits until it has exited.
func (s *Spawned) Kill() {
	if s.Running() {
		_ = s.cmd.Process.Kill()
		<-s.exited
	}
}

// Started is a run of the binary that goes on while the test does other things.
type Started struct {
	sp             *Spawned
	stdout, stderr <-chan []byte
}

// Running reports whether the binary has not exited yet.
func (s *Started) Running() bool { return s.sp.Running() }

// Signal sends sig to the binary, as a service manager or Ctrl-C would.
func (s *Started) Signal(sig os.Signal) error { return s.sp.cmd.Process.Signal(sig) }

// Finish waits for the binary to exit, and gives what it left behind. Past limit it kills the
// binary and fails the test with what it printed so far.
func (s *Started) Finish(limit time.Duration) Result {
	t := s.sp.t
	t.Helper()
	exited := s.sp.wait(limit)
	r := Result{Code: s.sp.cmd.ProcessState.ExitCode()}
	for _, out := range []struct {
		from <-chan []byte
		to   *string
		name string
	}{{s.stdout, &r.Stdout, "standard output"}, {s.stderr, &r.Stderr, "standard error"}} {
		select {
		case b := <-out.from:
			if !utf8.Valid(b) {
				t.Errorf("myllra wrote bytes that are not UTF-8 to %s: %q", out.name, b)
			}
			*out.to = string(b)
		case <-time.After(outputLimit):
			t.Fatalf("myllra exited, but %s stayed open for %v: a process it started holds it", out.name, outputLimit)
		}
	}
	if !exited {
		t.Fatalf("myllra %s ran longer than %v and was killed: %s", strings.Join(s.sp.cmd.Args[1:], " "), limit, r)
	}
	return r
}

// readAll reads r to its end on a goroutine of its own, and then sends what it read.
func readAll(r io.Reader) <-chan []byte {
	done := make(chan []byte, 1)
	go func() {
		b, _ := io.ReadAll(r)
		done <- b
	}()
	return done
}

// Result is what a finished run of the binary left behind.
type Result struct {
	// Code is the exit status, or -1 when a signal ended the binary.
	Code   int
	Stdout string
	Stderr string
}

// String shows the run, for failure messages.
func (r Result) String() string {
	return fmt.Sprintf("exit %d\nstdout: %q\nstderr: %q", r.Code, r.Stdout, r.Stderr)
}

// OK fails t unless the binary exited 0 with nothing on standard error.
func (r Result) OK(t testing.TB) Result {
	t.Helper()
	if r.Code != 0 || r.Stderr != "" {
		t.Fatalf("expected exit 0 with nothing on standard error, got %s", r)
	}
	return r
}

// Failed fails t unless the binary exited 1 with one line on standard error that starts with
// "myllra: ".
func (r Result) Failed(t testing.TB) Result {
	t.Helper()
	if r.Code != 1 || !strings.HasPrefix(r.Stderr, "myllra: ") || lines(r.Stderr) != 1 {
		t.Fatalf("expected exit 1 with one line on standard error that starts with \"myllra: \", got %s", r)
	}
	return r
}

// lines counts lines as Rust's str::lines does: a last line may end without a newline.
func lines(s string) int {
	if s == "" {
		return 0
	}
	return strings.Count(strings.TrimSuffix(s, "\n"), "\n") + 1
}
