package bridge

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/srcfl/myllra/internal/cli/cmdenv"
	"github.com/srcfl/myllra/internal/tomlx"
)

// ported skips a test that reached code another unit has not ported yet (a "not ported" stub).
// Use it as defer ported(t).
func ported(t *testing.T) {
	t.Helper()
	if p := recover(); p != nil {
		if s, ok := p.(string); ok && strings.HasPrefix(s, "not ported:") {
			t.Skip(s)
		}
		panic(p)
	}
}

// golden reads testdata/name: pairs of input and what the Rust build made of it.
func golden(t *testing.T, name string) [][2]string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	var cases [][2]string
	if err := json.Unmarshal(data, &cases); err != nil {
		t.Fatal(err)
	}
	return cases
}

func starter(t *testing.T) Config {
	t.Helper()
	var cfg Config
	if err := tomlx.Decode(StarterTOML(), &cfg, tomlx.Options{}); err != nil {
		t.Fatalf("starter TOML: %v", err)
	}
	return cfg
}

func ptr[T any](v T) *T { return &v }

func mapEnv(vars map[string]string) cmdenv.Env {
	return func(name string) (string, bool) {
		v, ok := vars[name]
		return v, ok
	}
}

func TestStarterTemplateParsesAndValidates(t *testing.T) {
	cfg := starter(t)
	if err := cfg.Validate(); err != nil {
		t.Fatalf("starter config validates: %v", err)
	}
	if len(cfg.Listeners) != 1 || len(cfg.Routes) != 1 {
		t.Fatalf("listeners %d, routes %d", len(cfg.Listeners), len(cfg.Routes))
	}
	if cfg.Routes[0].Adapter != AdapterClaude || cfg.Routes[0].Lifecycle != LifecycleWarm {
		t.Fatalf("route %+v", cfg.Routes[0])
	}
}

// The starter is the Rust build's text, byte for byte. The check runs where the Rust source is.
func TestStarterIsTheRustText(t *testing.T) {
	src, err := os.ReadFile("../../src/cli/bridge/config.rs")
	if errors.Is(err, os.ErrNotExist) {
		t.Skip("no Rust source here")
	}
	if err != nil {
		t.Fatal(err)
	}
	text := string(src)
	start := strings.Index(text, "pub fn starter_toml()")
	if start < 0 {
		t.Fatal("no starter_toml in config.rs")
	}
	text = text[start:]
	open := strings.Index(text, `r#"`)
	if open < 0 {
		t.Fatal("no raw string in starter_toml")
	}
	text = text[open+3:]
	end := strings.Index(text, "\"#\n")
	if end < 0 {
		t.Fatal("no end to the raw string in starter_toml")
	}
	if want := text[:end]; StarterTOML() != want {
		t.Fatalf("starter differs from the Rust text:\n%s", StarterTOML())
	}
}

func TestConfigPathPrecedenceAndTildeExpansion(t *testing.T) {
	vars := map[string]string{
		"HOME":                 "/Users/fredde",
		"XDG_CONFIG_HOME":      "/tmp/xdg",
		"MYLLRA_BRIDGE_CONFIG": "/tmp/explicit-bridge.toml",
	}
	if got, err := ConfigPath(ptr("/tmp/flag.toml"), mapEnv(vars)); err != nil || got != "/tmp/flag.toml" {
		t.Fatalf("flag: %q %v", got, err)
	}
	if got, err := ConfigPath(nil, mapEnv(vars)); err != nil || got != "/tmp/explicit-bridge.toml" {
		t.Fatalf("MYLLRA_BRIDGE_CONFIG: %q %v", got, err)
	}
	// An empty value counts as unset, as config::var has it.
	if _, err := ConfigPath(nil, mapEnv(map[string]string{"MYLLRA_BRIDGE_CONFIG": "", "HOME": ""})); err == nil ||
		err.Error() != "cannot tell where bridge.toml goes: pass --config or set MYLLRA_BRIDGE_CONFIG or HOME" {
		t.Fatalf("no home: %v", err)
	}
	if got := ExpandTilde("~/repositories/myllra", ptr("/Users/fredde")); got != "/Users/fredde/repositories/myllra" {
		t.Fatal(got)
	}
	if got := ExpandTilde("~", ptr("/Users/fredde")); got != "/Users/fredde" {
		t.Fatal(got)
	}
	if got := ExpandTilde(" ~/x ", nil); got != "~/x" {
		t.Fatal(got)
	}
	if got := ExpandTilde("~fredde/x", ptr("/h")); got != "~fredde/x" {
		t.Fatal(got)
	}

	defer ported(t)
	delete(vars, "MYLLRA_BRIDGE_CONFIG")
	if got, err := ConfigPath(nil, mapEnv(vars)); err != nil || got != "/tmp/xdg/myllra/bridge.toml" {
		t.Fatalf("XDG_CONFIG_HOME: %q %v", got, err)
	}
}

func TestStatePath(t *testing.T) {
	cfg := Config{StateFile: ptr("~/state/bridge.json")}
	got, err := cfg.StatePath(mapEnv(map[string]string{"HOME": "/h"}))
	if err != nil || got != "/h/state/bridge.json" {
		t.Fatalf("%q %v", got, err)
	}
	_, err = (&Config{}).StatePath(mapEnv(nil))
	if err == nil || err.Error() != "cannot tell where bridge state goes: set state_file, XDG_STATE_HOME, or HOME" {
		t.Fatalf("%v", err)
	}
	defer ported(t)
	got, err = (&Config{}).StatePath(mapEnv(map[string]string{"XDG_STATE_HOME": "/s", "HOME": "/h"}))
	if err != nil || got != "/s/myllra/bridge.json" {
		t.Fatalf("%q %v", got, err)
	}
}

func TestDurationParsingAndValidationErrors(t *testing.T) {
	for raw, want := range map[string]uint64{"45s": 45, "30m": 1800, "2h": 7200, "1d": 86_400} {
		if got, err := ParseDurationSecs(raw); err != nil || got != want {
			t.Fatalf("%s: %d %v", raw, got, err)
		}
	}
	for _, raw := range []string{"0s", "abc"} {
		if _, err := ParseDurationSecs(raw); err == nil {
			t.Fatalf("%s parsed", raw)
		}
	}

	cfg := starter(t)
	cfg.Routes[0].Adapter = AdapterExec
	cfg.Routes[0].Command = nil
	if cfg.Validate() == nil {
		t.Fatal("exec without a command validated")
	}

	agy := starter(t)
	agy.Routes[0].Adapter = AdapterAntigravity
	agy.Routes[0].AntigravityEnvironmentID = ptr("env-1")
	if agy.Validate() == nil {
		t.Fatal("environment without project validated")
	}
	agy.Routes[0].AntigravityProjectID = ptr("proj-1")
	agy.Routes[0].AntigravityEndpoint = ptr("not a valid url")
	if agy.Validate() == nil {
		t.Fatal("bad endpoint validated")
	}
	agy.Routes[0].AntigravityEndpoint = ptr("127.0.0.1:4242")
	if err := agy.Validate(); err != nil {
		t.Fatal(err)
	}
	if got, err := NormalizeAntigravityEndpoint("127.0.0.1:4242/"); err != nil || got != "http://127.0.0.1:4242" {
		t.Fatalf("%q %v", got, err)
	}
}

// Every duration reads, or fails with the text, that the Rust build's parse_duration_secs gave.
func TestDurationsReadAsRustReadThem(t *testing.T) {
	for _, c := range golden(t, "durations.json") {
		got := "ERR "
		if n, err := ParseDurationSecs(c[0]); err != nil {
			got += err.Error()
		} else {
			got = "OK " + uintText(n)
		}
		if got != c[1] {
			t.Errorf("%q:\n got %s\nwant %s", c[0], got, c[1])
		}
	}
}

func uintText(n uint64) string {
	b, _ := json.Marshal(n)
	return string(b)
}

func TestWorktreeNeedsAnEphemeralOneProcessRoute(t *testing.T) {
	base := starter(t)
	with := func(edit func(*Route)) error {
		cfg := base
		cfg.Routes = append([]Route(nil), base.Routes...)
		route := &cfg.Routes[0]
		route.Lifecycle = LifecycleEphemeral
		route.Workdir = nil
		route.Worktree = ptr("~/repositories/myllra")
		edit(route)
		return cfg.Validate()
	}

	if err := with(func(*Route) {}); err != nil {
		t.Fatalf("ephemeral claude with a worktree is fine: %v", err)
	}
	if err := with(func(r *Route) { r.Adapter, r.Command = AdapterExec, []string{"/bin/true"} }); err != nil {
		t.Fatalf("exec is fine: %v", err)
	}
	if err := with(func(r *Route) { r.Adapter = AdapterAntigravity }); err != nil {
		t.Fatalf("agy CLI is fine: %v", err)
	}
	for want, edit := range map[string]func(*Route){
		"ephemeral":      func(r *Route) { r.Lifecycle = LifecycleWarm },
		"workdir":        func(r *Route) { r.Workdir = ptr("/tmp") },
		"herdr":          func(r *Route) { r.Adapter = AdapterHerdr },
		"agy CLI":        func(r *Route) { r.Adapter, r.AntigravityEndpoint = AdapterAntigravity, ptr("127.0.0.1:4242") },
		"git repository": func(r *Route) { r.Worktree = ptr("  ") },
	} {
		if err := with(edit); err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("want %q: %v", want, err)
		}
	}

	route := base.Routes[0]
	if route.RunsOneProcessPerMessage() {
		t.Fatal("warm is not one process")
	}
	route.Lifecycle = LifecycleEphemeral
	if !route.RunsOneProcessPerMessage() {
		t.Fatal("ephemeral claude is one process")
	}
	route.Adapter = AdapterHerdr
	if route.RunsOneProcessPerMessage() {
		t.Fatal("herdr is not one process")
	}
	route.Worktree = ptr("~/src/repo")
	if got, ok := route.ResolvedWorktreeRepo(ptr("/Users/fredde")); !ok || got != "/Users/fredde/src/repo" {
		t.Fatalf("%q %v", got, ok)
	}
	// A route built in code with no lifecycle is ephemeral, as one read from a file is.
	if !(&Route{Name: "r", Adapter: AdapterClaude}).RunsOneProcessPerMessage() {
		t.Fatal("zero lifecycle is ephemeral")
	}
}

// Configs read, or fail with the text, as toml and serde read them in the Rust build. A syntax
// error is BurntSushi's text, not toml_edit's; there only the failure itself has to agree.
func TestConfigsReadAsSerdeReadThem(t *testing.T) {
	for _, c := range golden(t, "toml_errors.json") {
		var cfg Config
		err := tomlx.Decode(c[0], &cfg, tomlx.Options{})
		var terr *tomlx.Error
		switch {
		case c[1] == "OK" && err != nil:
			t.Errorf("%q: want OK, got %v", c[0], err)
		case c[1] == "OK":
		case err == nil:
			t.Errorf("%q: want %s, got OK", c[0], c[1])
		case errors.As(err, &terr) && terr.Syntax:
		case "ERR "+err.Error() != c[1]:
			t.Errorf("%q:\n got ERR %v\nwant %s", c[0], err, c[1])
		}
	}
}

// Configs that read are checked with the Rust build's texts.
func TestValidateSaysWhatRustSaid(t *testing.T) {
	for _, c := range golden(t, "validate.json") {
		var cfg Config
		got := "OK"
		if err := tomlx.Decode(c[0], &cfg, tomlx.Options{}); err != nil {
			got = "ERR " + err.Error()
		} else if err := cfg.Validate(); err != nil {
			got = "INVALID " + err.Error()
		}
		if got != c[1] {
			t.Errorf("%q:\n got %s\nwant %s", c[0], got, c[1])
		}
	}
}

// Endpoints pass or fail where url::Url::parse let them, with its texts.
func TestEndpointsNormalizeAsTheURLCrateDid(t *testing.T) {
	for _, c := range golden(t, "endpoints.json") {
		got, err := NormalizeAntigravityEndpoint(c[0])
		text := "OK " + got
		if err != nil {
			text = "ERR " + err.Error()
		}
		if text != c[1] {
			t.Errorf("%q:\n got %s\nwant %s", c[0], text, c[1])
		}
	}
}

func TestLoadConfigSaysWhatIsWrong(t *testing.T) {
	dir := t.TempDir()
	missing := filepath.Join(dir, "bridge.toml")
	_, err := LoadConfig(missing)
	if err == nil || err.Error() != "could not read "+missing+": No such file or directory (os error 2) (run `myllra bridge init` to create a starter config)" {
		t.Fatalf("%v", err)
	}
	var fail *cmdenv.Fail
	if !errors.As(err, &fail) {
		t.Fatalf("%T is not a cmdenv.Fail", err)
	}

	bad := filepath.Join(dir, "bad.toml")
	if err := os.WriteFile(bad, []byte("[[routes]]\nname = \"r\"\nadapter = \"foo\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err = LoadConfig(bad)
	if err == nil || err.Error() != bad+" is not valid TOML: unknown variant `foo`, expected one of `exec`, `claude`, `herdr`, `antigravity`" {
		t.Fatalf("%v", err)
	}

	good := filepath.Join(dir, "good.toml")
	if err := os.WriteFile(good, []byte(StarterTOML()), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig(good)
	if err != nil || cfg.Routes[0].Name == "" {
		t.Fatalf("%+v %v", cfg, err)
	}

	empty := filepath.Join(dir, "empty.toml")
	if err := os.WriteFile(empty, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadConfig(empty); err == nil || err.Error() != "bridge config needs at least one [[listeners]] entry" {
		t.Fatalf("%v", err)
	}
}

func TestRouteDefaultsAndBounds(t *testing.T) {
	r := Route{Name: "r", Adapter: AdapterClaude}
	if r.MaxConcurrentOrDefault() != 1 || r.MaxDispatchesPerMinuteOrDefault() != 20 || r.TimeoutSecondsOrDefault() != 300 {
		t.Fatal("defaults")
	}
	if n, err := r.IdleTTLSecs(42); err != nil || n != 42 {
		t.Fatal(n, err)
	}
	r.IdleTTL = ptr("5m")
	if n, err := r.IdleTTLSecs(42); err != nil || n != 300 {
		t.Fatal(n, err)
	}
	if _, ok := r.ResolvedWorkdir(nil); ok {
		t.Fatal("no workdir")
	}
	r.Workdir = ptr("~/w")
	if got, ok := r.ResolvedWorkdir(ptr("/h")); !ok || got != "/h/w" {
		t.Fatal(got)
	}
	if got, err := (&Config{}).DefaultIdleTTLSecs(); err != nil || got != 1800 {
		t.Fatal(got, err)
	}
}
