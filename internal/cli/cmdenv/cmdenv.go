// Package cmdenv is what every command of the command line runs with: the global flags, the
// environment, the standard streams, and how a command ends. It is the Global, Env, Outcome,
// Fail, emit, emit_json and note of src/cli/mod.rs and src/cli/config.rs, made into values so a
// command can run in a test without a process (refactor: the Rust build could test them only by
// running the binary).
package cmdenv

import (
	"fmt"
	"io"
	"strings"

	"github.com/srcfl/myllra/internal/api"
)

// Global is the options every client command takes.
type Global struct {
	// URL is --url: the server [else MYLLRA_URL, else the config file].
	URL *string
	// Key is --key: the agent's key [else MYLLRA_KEY, else the config file].
	Key *string
	// ActingAs is --agent: the agent this run acts as [else MYLLRA_AGENT].
	ActingAs *string
	// Session is --session: this session's label [else MYLLRA_SESSION, else <host>/<folder>].
	Session *string
	// JSON is --json: print the server's JSON answer, one document, instead of text.
	JSON bool
}

// Env reads one environment variable; os.LookupEnv fits. It is the Rust build's
// `&dyn Fn(&str) -> Option<String>`.
type Env = api.Lookup

// Var reads name, and when it is unset or empty the same variable under the old name, as
// config::var does: an empty value counts as unset.
func Var(env Env, name string) (string, bool) {
	v, ok := api.EnvWithLegacy(env, name)
	if !ok || v == "" {
		return "", false
	}
	return v, true
}

// Outcome is how a command that did not fail ended.
type Outcome int

const (
	// Done exits 0.
	Done Outcome = iota
	// TimedOut exits 2: wait --timeout ran out with nothing.
	TimedOut
)

// Fail is a failure, printed as one line, `myllra: <message>`, with exit code 1.
type Fail struct{ Message string }

func (f *Fail) Error() string { return f.Message }

// Failf makes a Fail.
func Failf(format string, args ...any) error { return &Fail{Message: fmt.Sprintf(format, args...)} }

// Run is one run of the command line.
type Run struct {
	Global
	Env    Env
	Stdin  io.Reader
	Stdout io.Writer
	Stderr io.Writer
}

// Emit writes text to standard output; a closed pipe is a Fail, not a crash.
func (r *Run) Emit(text string) error {
	if _, err := io.WriteString(r.Stdout, text); err != nil {
		return Failf("could not write to standard output: %v", err)
	}
	if f, ok := r.Stdout.(interface{ Sync() error }); ok {
		_ = f.Sync()
	}
	return nil
}

// EmitJSON prints a body as the server sent it, as one line-terminated document.
func (r *Run) EmitJSON(body string) error {
	return r.Emit(strings.TrimRight(body, " \t\r\n") + "\n")
}

// ShowDone is for routes that answer 204: with --json an empty object, so the output is still
// one document.
func (r *Run) ShowDone(plain string) (Outcome, error) {
	if r.JSON {
		return Done, r.Emit("{}\n")
	}
	return Done, r.Emit(plain)
}

// Note writes a line for the reader on standard error. Nothing to do if that fails.
func (r *Run) Note(text string) { _, _ = fmt.Fprintln(r.Stderr, text) }
