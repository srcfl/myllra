package cli

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/srcfl/myllra/internal/cli/argv"
	"github.com/srcfl/myllra/internal/cli/cmdenv"
	"github.com/srcfl/myllra/internal/testkit/golden"
	"github.com/srcfl/myllra/internal/version"
)

// The help, version and usage errors of the command line are checked byte for byte against what
// the Rust build printed, recorded in testdata/clap.golden. To record them again from a Rust
// build (cargo build --locked at the tag go-port-rust-oracle, the last commit with one):
//
//	MYLLRA_RUST_BIN=/path/to/target/debug/myllra go test ./internal/cli -run TestRecordClapGolden
//
// Only command lines that end in help, a version or a usage error are recorded: the recorder
// refuses one that this parser would run, and runs the Rust binary with an empty environment
// whose server is 127.0.0.1:9, so nothing can reach a real server.

const goldenPath = "testdata/clap.golden"

// errorCases are command lines that end in a usage error, or in help, beyond the --help, -h and
// help of every command that clapCases adds.
var errorCases = [][]string{
	// conflicts, requirements and required arguments
	{"follow", "x", "--all"}, {"follow", "--all", "x"}, {"follow"}, {"unfollow", "--all", "x"},
	{"route", "alice", "--feedback"}, {"route", "--feedback", "alice"}, {"route", "--feedback", "alice", "bob"},
	{"route", "--outcome", "x"}, {"route", "--limit", "0", "--feedback"}, {"route", "--limit", "201", "--feedback"},
	{"route", "--limit", "abc", "--feedback"}, {"route", "--limit=", "--feedback"}, {"route", "--limit", "-5", "--feedback"},
	{"route", "--limit=-5", "--feedback"}, {"route", "--limit=+5x", "--feedback"},
	{"login", "--oauth", "--key", "k"}, {"login", "--key", "k", "--oauth"}, {"login", "--local"},
	{"login", "--local", "--no-browser", "--oauth"}, {"login", "--remote"}, {"login", "--no-browser", "--local"},
	{"login", "--remote=1"}, {"login", "--oauth", "--oauth"},
	{"who", "bob", "--skill", "x"}, {"who", "--skill", "x", "bob"},
	{"status", "x", "--clear"}, {"status", "--clear", "--for", "2h"}, {"status", "--for", "2h"},
	{"status", "x", "--for", "30s"}, {"status", "x", "--for", "25h"}, {"status", "x", "y"},
	{"post"}, {"post", "ch", "--intent", "x"}, {"post", "ch", "--json", "--json"}, {"post", "ch", "--reply", "abc"},
	{"post", "ch", "--reply", "9223372036854775808"}, {"post", "ch", "--reply=-9223372036854775809"},
	{"post", "ch", "text", "extra"}, {"post", "ch", "--to"}, {"post", "ch", "--ask", "--ask"},
	{"profile"}, {"channel", "topic", "x"}, {"hook", "add", "ch"}, {"webhook", "add"}, {"skill", "add"},
	{"agent", "describe", "bob"}, {"agent", "key", "revoke", "a"}, {"agent", "key", "revoke", "a", "b"},
	{"admin", "person", "add", "bob"}, {"admin", "agent", "add", "bob"},
	{"agent", "add", "bob", "--scope", "read", "--scope", "write", "--scope"},
	// values
	{"show", "abc"}, {"show", "-5"}, {"show", "99999999999999999999"}, {"show", "99999999999999999999x"},
	{"show", ""}, {"show", "-"}, {"show", "+"}, {"show", "--"}, {"show", "1", "2"}, {"release", "1", "2"},
	{"show", "1x99999999999999999999"}, {"show", "\xff"},
	{"admin", "sessions", "--limit", "4294967296"}, {"admin", "sessions", "--limit", "-1"},
	{"admin", "sessions", "--limit=-1"},
	{"export", "ch", "--format", "xml"}, {"export", "ch", "--format="}, {"export", "ch", "--format", "MD"},
	{"export", "ch", "--format", "\xffmd"}, {"export", "ch", "--limit", "0"}, {"export", "ch", "--limit", "201"},
	{"bridge", "init", "--config", ""}, {"bridge", "init", "--config="}, {"keeper", "run", "--config="},
	{"wait", "--timeout", "-1"}, {"wait", "--timeout", "abc"}, {"wait", "--timeout", "18446744073709551616"},
	{"wait", "--timeout=-1"}, {"wait", "--timeout=+"}, {"wait", "--limit", "101"}, {"wait", "--no-ack=yes"},
	{"claim", "abc"}, {"claim", "1", "--ttl"}, {"me", "--url=\xff"},
	// words and flags no command takes
	{"bridge", "--json"}, {"--json", "bridge"}, {"lease", "--json"}, {"lease", "foo"}, {"lease", "tak"},
	{"lease", "ls", "extra", "extra2"}, {"me", "extra"}, {"me", "--bogus"}, {"me", "--bogus=1"}, {"me", "-x"},
	{"me", "-hx"}, {"me", "-xh"}, {"me", "--json=1"}, {"me", "--json="}, {"me", "--help=1"}, {"--=x"}, {"-"},
	{"--"}, {"--", "me"}, {"me", "--", "extra"}, {"me", "--url"}, {"me", "--url", "--json"}, {"me", "--url", "--", "x"},
	{"me", "--url=x", "--url", "y"}, {"--url", "x", "me", "--url"}, {"me", "\xff"}, {"me", "--\xff"},
	{"me", "-a\xffb"}, {"me", "--a\xe2\x82"}, {"nope"}, {"\xff"}, {"--url"}, {"me", "-V"}, {"me", "--version"},
	{"update", "--version"}, {"-Vh"}, {"-hV"}, {"-V"}, {"--version"}, {"--version=1"},
	{"admin", "audit", "verify", "--actor", "x"}, {"admin", "audit", "--actor", "x", "verify"},
	{"admin", "audit", "--json", "verify"}, {"admin", "audit", "--actor", "x", "foo"}, {"admin", "audit", "foo"},
	{"admin", "audit", "--actor"},
	// the help command
	{"help"}, {"help", "help"}, {"help", "nope"}, {"help", "lease", "nope"}, {"help", "--json"},
	{"help", "me", "extra"}, {"help", "lease", "ls"}, {"help", "lease", "help"}, {"lease", "help"},
	{"lease", "help", "help"}, {"lease", "help", "take"}, {"lease", "ls", "--help"}, {"lease", "rm", "-h"},
	{"--json", "help", "post"}, {"--url", "help"}, {"help", "help", "lease"}, {"lease", "--json", "help"},
	{"admin", "audit", "help"}, {"admin", "audit", "help", "verify"}, {"admin", "audit", "--actor", "x", "help"},
	// more of the same, in other places
	{"me", "-"}, {"me", "--", "-x"}, {"--json", "--json", "me"}, {"me", "--json", "--json"}, {"--agent"},
	{"agent", "key", "list"}, {"login", "--no-browser"}, {"-hh"}, {"lease", "take"}, {"lease", "take", "r", "--ttl"},
	{"post", "ch", "--intent", "x", "--to"}, {"post", "--to", "p"}, {"route", "x", "y", "z"},
	{"follow", "--all", "--all"}, {"read"}, {"read", "ch", "--after", "x"}, {"read", "ch", "--limit", "0"},
	// the duration parsers of the commands
	{"claim", "1", "--ttl", "5x"}, {"claim", "1", "--ttl", "0"}, {"lease", "take", "r", "--ttl", "25h"},
	{"agent", "add", "bob", "--expires-in", "5x"}, {"admin", "key", "add", "a", "--expires-in=abc"},
	{"agent", "key", "add", "a", "--expires-in", ""},
	// attachments
	{"attach"}, {"attach", "ch"}, {"attach", "ch", "a.txt", "extra"}, {"attach", "ch", "a.txt", "--name"},
	{"files"}, {"files", "ch", "--limit", "0"}, {"files", "ch", "--before", "x"},
	{"file", "get"}, {"file", "get", "abc"}, {"file", "get", "1", "-o"}, {"file", "rm", "1", "2"},
	{"post", "ch", "--attach", "x"}, {"post", "ch", "--attach"}, {"admin", "file", "rm"},
}

// clapCases is every command's --help, -h and help, its help on a missing subcommand, and the
// errorCases.
func clapCases() [][]string {
	var cases [][]string
	var walk func(c *argv.Command, path []string)
	walk = func(c *argv.Command, path []string) {
		with := func(more ...string) []string { return append(slices.Clone(path), more...) }
		cases = append(cases, with("--help"), with("-h"))
		if len(path) > 0 {
			cases = append(cases, append([]string{"help"}, path...))
		}
		if c.SubRequired {
			cases = append(cases, with(), with("--json"))
		}
		for _, s := range c.Subs {
			walk(s, with(s.Name))
		}
	}
	walk(commandTree(), nil)
	return append(cases, errorCases...)
}

type goldenCase struct {
	args           []string
	code           int
	stdout, stderr string
}

func key(args []string) string {
	var q []string
	for _, a := range args {
		q = append(q, strconv.Quote(a))
	}
	return strings.Join(q, " ")
}

// The file: a case starts with "=== " and its arguments, each quoted as Go quotes them, then
// "exit: N", then "--- stdout" and "--- stderr", each followed by the text as it was printed.
func writeGolden(path string, cases []goldenCase) error {
	var b strings.Builder
	for _, c := range cases {
		fmt.Fprintf(&b, "=== %s\nexit: %d\n--- stdout\n%s--- stderr\n%s", key(c.args), c.code, c.stdout, c.stderr)
	}
	return os.WriteFile(path, []byte(b.String()), 0o644)
}

func readGolden(t *testing.T) []goldenCase {
	t.Helper()
	data, err := os.ReadFile(goldenPath)
	if err != nil {
		t.Fatal(err)
	}
	data = []byte(golden.AtVersion(string(data)))
	var cases []goldenCase
	var block *string
	var lines []string
	flush := func() {
		if block != nil && len(lines) > 0 {
			*block = strings.Join(lines, "\n") + "\n"
		}
		block, lines = nil, nil
	}
	sc := bufio.NewScanner(bytes.NewReader(data))
	sc.Buffer(nil, 1<<20)
	for sc.Scan() {
		line := sc.Text()
		switch {
		case strings.HasPrefix(line, "=== "):
			flush()
			var args []string
			rest := line[4:]
			for rest != "" {
				q, err := strconv.QuotedPrefix(rest)
				if err != nil {
					t.Fatalf("bad case line %q: %v", line, err)
				}
				a, _ := strconv.Unquote(q)
				args = append(args, a)
				rest = strings.TrimPrefix(rest[len(q):], " ")
			}
			cases = append(cases, goldenCase{args: args})
		case strings.HasPrefix(line, "exit: ") && block == nil:
			cases[len(cases)-1].code, _ = strconv.Atoi(line[6:])
		case line == "--- stdout":
			flush()
			block = &cases[len(cases)-1].stdout
		case line == "--- stderr":
			flush()
			block = &cases[len(cases)-1].stderr
		default:
			lines = append(lines, line)
		}
	}
	flush()
	return cases
}

// TestRecordClapGolden runs the Rust build on every case and writes the golden file.
func TestRecordClapGolden(t *testing.T) {
	bin := os.Getenv("MYLLRA_RUST_BIN")
	if bin == "" {
		t.Skip("MYLLRA_RUST_BIN is not set")
	}
	out, err := exec.Command(bin, "--version").Output()
	if err != nil || string(out) != "myllra "+version.Version+"\n" {
		t.Fatalf("%s --version said %q (%v); want version %s", bin, out, err, version.Version)
	}
	home := t.TempDir()
	var cases []goldenCase
	for _, args := range clapCases() {
		if parsesToACommand(args) {
			t.Errorf("%s runs a command; leave it out", key(args))
			continue
		}
		cmd := exec.Command(bin, args...)
		cmd.Dir = home
		cmd.Env = []string{"HOME=" + home, "XDG_CONFIG_HOME=" + filepath.Join(home, ".config"),
			"PATH=/usr/bin:/bin", "MYLLRA_URL=http://127.0.0.1:9"}
		var stdout, stderr bytes.Buffer
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		code := 0
		if err := cmd.Run(); err != nil {
			exit, ok := err.(*exec.ExitError)
			if !ok {
				t.Fatal(err)
			}
			code = exit.ExitCode()
		}
		c := goldenCase{args: args, code: code, stdout: stdout.String(), stderr: stderr.String()}
		for _, text := range []string{c.stdout, c.stderr} {
			if text != "" && !strings.HasSuffix(text, "\n") ||
				strings.Contains("\n"+text, "\n=== ") || strings.Contains("\n"+text, "\n--- ") {
				t.Fatalf("%s: output the golden file cannot hold: %q", key(args), text)
			}
		}
		cases = append(cases, c)
	}
	if err := writeGolden(goldenPath, cases); err != nil {
		t.Fatal(err)
	}
}

// parsesToACommand reports whether args would run a command rather than end in help or an
// error.
func parsesToACommand(args []string) bool {
	_, err := argv.Parse(commandTree(), version.Version, args)
	return err == nil
}

func TestHelpVersionAndUsageErrorsMatchTheRustBuild(t *testing.T) {
	cases := readGolden(t)
	recorded := map[string]bool{}
	for _, c := range cases {
		recorded[key(c.args)] = true
	}
	for _, args := range clapCases() {
		if !recorded[key(args)] {
			t.Errorf("%s is not in %s: record it again", key(args), goldenPath)
		}
	}
	for _, c := range cases {
		t.Run(key(c.args), func(t *testing.T) {
			code, stdout, stderr, panicked := runMain(c.args)
			if panicked != nil {
				t.Fatalf("panic: %v", panicked)
			}
			if code != c.code || stdout != c.stdout || stderr != c.stderr {
				t.Errorf("exit %d, want %d\n--- stdout\n%s--- want\n%s--- stderr\n%s--- want\n%s",
					code, c.code, stdout, c.stdout, stderr, c.stderr)
			}
		})
	}
}

func runMain(args []string) (code int, stdout, stderr string, panicked any) {
	var out, errOut bytes.Buffer
	r := &cmdenv.Run{
		Env:    func(string) (string, bool) { return "", false },
		Stdin:  strings.NewReader(""),
		Stdout: &out,
		Stderr: &errOut,
	}
	defer func() {
		if p := recover(); p != nil {
			panicked = p
		}
		stdout, stderr = out.String(), errOut.String()
	}()
	code = Main(context.Background(), args, r)
	return code, "", "", nil
}
