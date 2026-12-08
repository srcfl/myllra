package keeper

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/srcfl/myllra/internal/bridge"
	"github.com/srcfl/myllra/internal/cli/cmdenv"
)

// ported runs f and skips the test while something f calls is still a stub of another unit
// (its body panics with "not ported: ..."). Once every unit is in, nothing skips.
func ported(t *testing.T, f func()) {
	t.Helper()
	defer func() {
		if p := recover(); p != nil {
			if text, ok := p.(string); ok && strings.HasPrefix(text, "not ported") {
				t.Skip("waits for another unit:", text)
			}
			panic(p)
		}
	}()
	f()
}

// envOf is an environment of only these variables.
func envOf(vars map[string]string) cmdenv.Env {
	return func(name string) (string, bool) {
		v, ok := vars[name]
		return v, ok
	}
}

// testRun is a run of the command line with its output in buffers.
func testRun(vars map[string]string, json bool) (*cmdenv.Run, *bytes.Buffer, *bytes.Buffer) {
	var out, errOut bytes.Buffer
	return &cmdenv.Run{
		Global: cmdenv.Global{JSON: json},
		Env:    envOf(vars),
		Stdin:  strings.NewReader(""),
		Stdout: &out,
		Stderr: &errOut,
	}, &out, &errOut
}

func readTestdata(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestInitWritesAPrivateStarterAndKeepsAnExistingOne(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "conf", "keeper.toml")
	vars := map[string]string{"HOME": dir}
	ported(t, func() {
		r, out, _ := testRun(vars, false)
		if _, err := RunCommand(context.Background(), r, bridge.Command{Name: "init", Config: &path}); err != nil {
			t.Fatal(err)
		}
		if got := out.String(); got != "wrote a starter keeper config to "+path+"\n" {
			t.Fatalf("%q", got)
		}
	})
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if mode := info.Mode().Perm(); mode != 0o600 {
		t.Fatalf("keeper.toml must be private: %o", mode)
	}
	if b, _ := os.ReadFile(path); string(b) != readTestdata(t, "starter.toml") {
		t.Fatal("init did not write the starter")
	}

	r, _, _ := testRun(vars, false)
	_, err = RunCommand(context.Background(), r, bridge.Command{Name: "init", Config: &path})
	if err == nil || err.Error() != path+" already exists (pass --force to overwrite)" {
		t.Fatalf("%v", err)
	}
	if _, ok := err.(*cmdenv.Fail); !ok {
		t.Fatalf("%T", err)
	}

	r, out, _ := testRun(vars, true)
	if _, err := RunCommand(context.Background(), r, bridge.Command{Name: "init", Config: &path, Force: true}); err != nil {
		t.Fatal(err)
	}
	if got := out.String(); got != `{"config_path":"`+path+`"}`+"\n" {
		t.Fatalf("%q", got)
	}
}

func TestInitFindsItsPathInTheEnvironment(t *testing.T) {
	dir := t.TempDir()
	ported(t, func() {
		r, out, _ := testRun(map[string]string{"MYLLER_KEEPER_CONFIG": filepath.Join(dir, "old.toml")}, false)
		if _, err := RunCommand(context.Background(), r, bridge.Command{Name: "init"}); err != nil {
			t.Fatal(err)
		}
		if !strings.HasSuffix(out.String(), "/old.toml\n") {
			t.Fatalf("%q", out.String())
		}
	})
	r, _, _ := testRun(map[string]string{}, false)
	_, err := RunCommand(context.Background(), r, bridge.Command{Name: "init"})
	if err == nil || err.Error() != "cannot tell where keeper.toml goes: pass --config or set MYLLRA_KEEPER_CONFIG or HOME" {
		t.Fatalf("%v", err)
	}
}

// What the Rust build printed for myllra --json keeper status, with the state below (the path
// of the scratch folder as S).
const rustStatusJSON = `{"config_path":"S/conf/keeper.toml","state":{"ci":{"escalated":false,"last_run":9,"red":true,"tries":1},"handled":{"ask:2":"2026-12-07T10:04:00Z","ci:9":"2026-12-06T10:04:00.123Z"},"health":{"alerted":false,"down_secs":5,"fails":0,"first_fail_at":"2026-12-06T09:04:00.123456Z","reason":"HTTP 503"},"routing_cursor":9,"tally":{"done":3,"found":1,"handed_back":4,"took":2}},"state_path":"S/.local/state/myllra/keeper.json","watches":["ci","health","asks","routing","gate","digest"]}`

func TestStatusShowsTheStateAsTheRustBuildDid(t *testing.T) {
	dir := t.TempDir()
	config := filepath.Join(dir, "conf", "keeper.toml")
	if err := os.MkdirAll(filepath.Dir(config), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(config, []byte(starterTOML), 0o600); err != nil {
		t.Fatal(err)
	}
	statePath := filepath.Join(dir, ".local", "state", "myllra", "keeper.json")
	if err := os.MkdirAll(filepath.Dir(statePath), 0o700); err != nil {
		t.Fatal(err)
	}
	state := `{"handled":{"ci:9":"2026-12-06T10:04:00.123Z","ask:2":"2026-12-07T10:04:00Z"},` +
		`"ci":{"red":true,"tries":1,"escalated":false,"last_run":9},` +
		`"health":{"fails":0,"reason":"HTTP 503","alerted":false,"down_secs":5,"first_fail_at":"2026-12-06T10:04:00.123456+01:00"},` +
		`"routing_cursor":9,"tally":{"found":1,"took":2,"done":3,"handed_back":4},"extra":1}`
	if err := os.WriteFile(statePath, []byte(state), 0o600); err != nil {
		t.Fatal(err)
	}
	ported(t, func() {
		r, out, _ := testRun(map[string]string{"HOME": dir}, true)
		if _, err := RunCommand(context.Background(), r, bridge.Command{Name: "status", Config: &config}); err != nil {
			t.Fatal(err)
		}
		want := strings.ReplaceAll(rustStatusJSON, "S/", dir+"/") + "\n"
		if got := out.String(); got != want {
			t.Fatalf("\n got %s\nwant %s", got, want)
		}
	})
}

func TestAnUnknownCommandIsAnError(t *testing.T) {
	r, _, _ := testRun(nil, false)
	if _, err := RunCommand(context.Background(), r, bridge.Command{Name: "nap"}); err == nil {
		t.Fatal("no error")
	}
}
