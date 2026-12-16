package bridge

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/srcfl/myllra/internal/cli/cmdenv"
	"github.com/srcfl/myllra/internal/jsonx"
)

// bridgeRun is a run of the command line with its output kept, and the environment in vars.
func bridgeRun(vars map[string]string, json bool) (*cmdenv.Run, *bytes.Buffer, *bytes.Buffer) {
	var stdout, stderr bytes.Buffer
	r := &cmdenv.Run{
		Global: cmdenv.Global{JSON: json},
		Env: func(name string) (string, bool) {
			v, ok := vars[name]
			return v, ok
		},
		Stdin:  strings.NewReader(""),
		Stdout: &stdout,
		Stderr: &stderr,
	}
	return r, &stdout, &stderr
}

// goldenConfig is the bridge.toml of the Rust golden for myllra bridge status.
func goldenConfig() Config {
	return Config{
		Listeners: []Listener{
			{Agent: "Fredrik-Claude", Session: "MacMini-Bridge"},
			{Agent: "fredrik-agy", Session: "agy"},
			{Agent: "someone", Session: "new"},
		},
		Routes: []Route{
			{Name: "ops-exec", Adapter: AdapterExec, Command: []string{"/bin/true"}},
			{Name: "claude-warm", Adapter: AdapterClaude, Lifecycle: LifecycleWarm},
			{Name: "herdr-pane", Adapter: AdapterHerdr, Lifecycle: LifecyclePersistent},
			{Name: "agy", Adapter: AdapterAntigravity, Lifecycle: LifecycleWarm},
		},
	}
}

// goldenReport is what status makes of goldenState and goldenConfig: claude-warm:msg-5 has been
// idle for longer than its route's hour, so it shows closed.
func goldenReport(t *testing.T, statePath string) statusReport {
	s := goldenState(t)
	s.PruneExpired(time.Now(), map[string]uint64{"claude-warm": 3600, "agy": 1800})
	report := statusReport{ConfigPath: "bridge.toml", StatePath: statePath}
	for _, l := range goldenConfig().Listeners {
		st := s.Listeners[ListenerKey(l.Agent, l.Session)]
		report.Listeners = append(report.Listeners, listenerReport{l.Agent, l.Session, st.LastAckedID, st.LastEventAt, st.Dispatched, st.Errors})
	}
	for _, key := range []string{"claude-warm:msg-10", "claude-warm:msg-5", "herdr-pane:persistent", "ops-exec:msg-7"} {
		th := s.Threads[key]
		report.Threads = append(report.Threads, threadReport{th.Route, th.ThreadKey, th.SessionID, th.Status, th.Dispatches, th.LastUsedAt})
	}
	return report
}

// The Rust build's output for the same config and state, with the state path as STATE.
const goldenStatusText = `config: bridge.toml
state:  STATE (present)
listeners (3):
  Fredrik-Claude / MacMini-Bridge — last_acked_id: 42, dispatched: 4, errors: 1
  fredrik-agy / agy — last_acked_id: 0, dispatched: 0, errors: 0
  someone / new — last_acked_id: 0, dispatched: 0, errors: 0
routes (4):
  ops-exec — adapter: Exec, lifecycle: Ephemeral
  claude-warm — adapter: Claude, lifecycle: Warm
  herdr-pane — adapter: Herdr, lifecycle: Persistent
  agy — adapter: Antigravity, lifecycle: Warm
threads (4):
  claude-warm [msg-10] — session: conv-agy-789, status: Active, dispatches: 2
  claude-warm [msg-5] — session: aaaaaaaa-2222-4333-8444-555555555555, status: Closed, dispatches: 1
  herdr-pane [persistent] — session: 11111111-2222-4333-8444-555555555555, status: Active, dispatches: 7
  ops-exec [msg-7] — session: bbbbbbbb-2222-4333-8444-555555555555, status: Closed, dispatches: 1
`

const goldenStatusJSON = `{"config_path":"bridge.toml","state_path":"STATE","listeners":[{"agent":"Fredrik-Claude","session":"MacMini-Bridge","last_acked_id":42,"last_event_at":"2026-12-08T10:00:00.123456789Z","dispatched":4,"errors":1},{"agent":"fredrik-agy","session":"agy","last_acked_id":0,"last_event_at":null,"dispatched":0,"errors":0},{"agent":"someone","session":"new","last_acked_id":0,"last_event_at":null,"dispatched":0,"errors":0}],"threads":[{"route":"claude-warm","thread_key":"msg-10","session_id":"conv-agy-789","status":"active","dispatches":2,"last_used_at":"2999-01-01T00:00:00Z"},{"route":"claude-warm","thread_key":"msg-5","session_id":"aaaaaaaa-2222-4333-8444-555555555555","status":"closed","dispatches":1,"last_used_at":"2020-01-01T00:00:00Z"},{"route":"herdr-pane","thread_key":"persistent","session_id":"11111111-2222-4333-8444-555555555555","status":"active","dispatches":7,"last_used_at":"2020-01-01T00:00:00.500Z"},{"route":"ops-exec","thread_key":"msg-7","session_id":"bbbbbbbb-2222-4333-8444-555555555555","status":"closed","dispatches":1,"last_used_at":"2026-12-08T09:00:01.100Z"}]}`

func TestStatusShowsWhatTheRustBuildShowed(t *testing.T) {
	const statePath = "/h/.local/state/myllra/bridge.json"
	report := goldenReport(t, statePath)
	cfg := goldenConfig()
	if got, want := statusText(&report, &cfg, true), strings.ReplaceAll(goldenStatusText, "STATE", statePath); got != want {
		t.Fatalf("text:\n%s\nwant:\n%s", got, want)
	}
	body, err := jsonx.Marshal(report)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := string(body), strings.ReplaceAll(goldenStatusJSON, "STATE", statePath); got != want {
		t.Fatalf("json:\n%s\nwant:\n%s", got, want)
	}

	empty := statusReport{ConfigPath: "/c/bridge.toml", StatePath: "/s/bridge.json"}
	none := Config{}
	want := "config: /c/bridge.toml\nstate:  /s/bridge.json (not created yet)\nlisteners (0):\nroutes (0):\nthreads (0):\n"
	if got := statusText(&empty, &none, false); got != want {
		t.Fatalf("empty:\n%s", got)
	}
	body, _ = jsonx.Marshal(empty)
	if want := `{"config_path":"/c/bridge.toml","state_path":"/s/bridge.json","listeners":[],"threads":[]}`; string(body) != want {
		t.Fatalf("empty json: %s", body)
	}
}

// The whole command, on the files the Rust golden used.
func TestStatusReadsTheConfigAndTheState(t *testing.T) {
	home := t.TempDir()
	statePath := filepath.Join(home, "state", "bridge.json")
	cfgPath := filepath.Join(home, "bridge.toml")
	if err := os.MkdirAll(filepath.Dir(statePath), 0o700); err != nil {
		t.Fatal(err)
	}
	s := goldenState(t)
	raw, _ := jsonx.MarshalPretty(&s)
	_ = os.WriteFile(statePath, raw, 0o600)
	_ = os.WriteFile(cfgPath, []byte(`state_file = "~/state/bridge.json"
default_idle_ttl = "30m"

[[listeners]]
agent = "Fredrik-Claude"
session = "MacMini-Bridge"

[[listeners]]
agent = "fredrik-agy"
session = "agy"

[[listeners]]
agent = "someone"
session = "new"

[[routes]]
name = "ops-exec"
match_channel = "ops"
adapter = "exec"
command = ["/bin/true"]

[[routes]]
name = "claude-warm"
adapter = "claude"
lifecycle = "warm"
idle_ttl = "1h"

[[routes]]
name = "herdr-pane"
adapter = "herdr"
lifecycle = "persistent"

[[routes]]
name = "agy"
adapter = "antigravity"
lifecycle = "warm"
`), 0o600)
	for _, asJSON := range []bool{false, true} {
		r, stdout, _ := bridgeRun(map[string]string{"HOME": home}, asJSON)
		flag := cfgPath
		if _, err := RunCommand(context.Background(), r, Command{Name: "status", Config: &flag}); err != nil {
			t.Fatal(err)
		}
		want := strings.ReplaceAll(goldenStatusText, "STATE", statePath)
		if asJSON {
			want = strings.ReplaceAll(goldenStatusJSON, "STATE", statePath) + "\n"
		}
		want = strings.ReplaceAll(want, `"config_path":"bridge.toml"`, `"config_path":"`+cfgPath+`"`)
		want = strings.ReplaceAll(want, "config: bridge.toml", "config: "+cfgPath)
		if stdout.String() != want {
			t.Fatalf("json %v:\n%s\nwant:\n%s", asJSON, stdout, want)
		}
	}
}

func TestInitWritesAPrivateStarterConfigOnce(t *testing.T) {
	path := filepath.Join(t.TempDir(), "custom", "bridge.toml")
	r, stdout, _ := bridgeRun(nil, false)
	if _, err := RunCommand(context.Background(), r, Command{Name: "init", Config: &path}); err != nil {
		t.Fatal(err)
	}
	if got := stdout.String(); got != "wrote starter bridge config to "+path+"\n" {
		t.Fatalf("stdout %q", got)
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("%v %v", info, err)
	}
	raw, _ := os.ReadFile(path)
	if string(raw) != StarterTOML() {
		t.Fatal("the file is not the starter config")
	}

	_, err = RunCommand(context.Background(), r, Command{Name: "init", Config: &path})
	var fail *cmdenv.Fail
	if !errors.As(err, &fail) || fail.Message != path+" already exists (pass --force to overwrite)" {
		t.Fatalf("second init: %v", err)
	}

	r, stdout, _ = bridgeRun(nil, true)
	if _, err := RunCommand(context.Background(), r, Command{Name: "init", Config: &path, Force: true}); err != nil {
		t.Fatal(err)
	}
	if got := stdout.String(); got != `{"config_path":"`+path+`"}`+"\n" {
		t.Fatalf("stdout %q", got)
	}
}

func TestVariantNamesAreRustDebug(t *testing.T) {
	cases := map[string]string{
		"exec": "Exec", "claude": "Claude", "herdr": "Herdr", "antigravity": "Antigravity",
		"ephemeral": "Ephemeral", "warm": "Warm", "persistent": "Persistent",
		"active": "Active", "closed": "Closed", "": "",
	}
	for word, want := range cases {
		if got := variantName(word); got != want {
			t.Errorf("%q: %q", word, got)
		}
	}
	none := Route{}
	if lifecycleOf(&none) != LifecycleEphemeral {
		t.Fatal("a route without a lifecycle is not ephemeral")
	}
}

func TestFailuresAreOneLine(t *testing.T) {
	if asFail(nil) != nil {
		t.Fatal("nil")
	}
	f := &cmdenv.Fail{Message: "as it was"}
	if asFail(f) != f {
		t.Fatal("a Fail is wrapped again")
	}
	var got *cmdenv.Fail
	if !errors.As(asFail(errors.New("plain")), &got) || got.Message != "plain" {
		t.Fatal(got)
	}
}

// lockedBridge is a bridge.toml for one listener on a server that has nothing for it. Each wait
// says so on waiting and is answered once answer is closed.
func lockedBridge(t *testing.T) (path string, start func() error, waiting chan struct{}, answer chan struct{}) {
	t.Helper()
	waiting, answer = make(chan struct{}, 10), make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/wait") {
			http.NotFound(w, r)
			return
		}
		waiting <- struct{}{}
		select {
		case <-answer:
		case <-r.Context().Done():
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"messages":[],"more":false}`))
	}))
	t.Cleanup(srv.Close)
	dir := t.TempDir()
	path = filepath.Join(dir, "bridge.toml")
	text := `url = "` + srv.URL + `"
state_file = "` + filepath.Join(dir, "state", "bridge.json") + `"

[[listeners]]
agent = "fredrik-claude"
session = "b"

[[routes]]
name = "r"
adapter = "exec"
command = ["/bin/true"]
`
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	start = func() error {
		r, _, _ := bridgeRun(map[string]string{"HOME": dir}, false)
		key := "a-test-key"
		r.Key = &key
		_, err := RunCommand(t.Context(), r, Command{Name: "run", Config: &path, Once: true})
		return err
	}
	return path, start, waiting, answer
}

func TestOnlyOneBridgeRunsOnAConfig(t *testing.T) {
	path, start, waiting, answer := lockedBridge(t)
	first := make(chan error, 1)
	go func() { first <- start() }()
	select {
	case <-waiting:
	case err := <-first:
		t.Fatalf("the first bridge ended: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("the first bridge asked for nothing")
	}

	second := make(chan error, 1)
	go func() { second <- start() }()
	select {
	case err := <-second:
		var fail *cmdenv.Fail
		if !errors.As(err, &fail) || !strings.Contains(fail.Message, "another myllra bridge already runs on "+path) {
			t.Fatalf("the second bridge: %v", err)
		}
	case <-waiting:
		t.Fatal("the second bridge asked the server for messages")
	}
	// Looking is still fine.
	r, _, _ := bridgeRun(map[string]string{"HOME": filepath.Dir(path)}, false)
	if _, err := RunCommand(t.Context(), r, Command{Name: "status", Config: &path}); err != nil {
		t.Fatalf("status while a bridge runs: %v", err)
	}

	close(answer)
	if err := <-first; err != nil {
		t.Fatalf("the first bridge: %v", err)
	}
	if err := start(); err != nil {
		t.Fatalf("a bridge after the first ended: %v", err)
	}
}

func TestABridgeThatCannotLockSaysSoAndRuns(t *testing.T) {
	path, _, _, _ := lockedBridge(t)
	// A folder where the lock file should be: it cannot be opened as a file.
	if err := os.Mkdir(path+".lock", 0o700); err != nil {
		t.Fatal(err)
	}
	r, _, stderr := bridgeRun(nil, false)
	unlock, err := onlyBridge(r, path)
	if err != nil {
		t.Fatal(err)
	}
	unlock()
	if !strings.Contains(stderr.String(), "could not lock "+path) {
		t.Fatalf("%q", stderr.String())
	}
}
