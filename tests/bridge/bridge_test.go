// Package bridge holds the tests of tests/bridge.rs: myllra bridge end to end (init, run --once,
// a live run on the stream, status, and its services), with stand-ins for the programs it starts.
package bridge

import (
	"encoding/json"
	"fmt"
	"mime"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/BurntSushi/toml"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/jsonx"
	"github.com/srcfl/myllra/internal/testkit"
)

func TestMain(m *testing.M) { testkit.Main(m) }

// limit is how long one run of the command line may take.
const limit = 20 * time.Second

// fill puts each value in place of its {name} in text: fill("a {x}", "{x}", "b") is "a b".
func fill(text string, namesAndValues ...string) string {
	return strings.NewReplacer(namesAndValues...).Replace(text)
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o666); err != nil {
		t.Fatal(err)
	}
}

func writeExecutable(t *testing.T, path, script string) {
	t.Helper()
	writeFile(t, path, script)
	if err := os.Chmod(path, 0o755); err != nil {
		t.Fatal(err)
	}
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// modeIs checks a file's permission bits, where the system has them.
func modeIs(t *testing.T, path string, want os.FileMode, why string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		return
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != want {
		t.Errorf("%s: %s is %#o, not %#o", why, path, got, want)
	}
}

// argLines are the ARGS= lines a stand-in wrote to its log.
func argLines(log string) []string {
	var out []string
	for line := range strings.Lines(log) {
		if line = strings.TrimSuffix(line, "\n"); strings.HasPrefix(line, "ARGS=") {
			out = append(out, line)
		}
	}
	return out
}

func loginAgent(t *testing.T, srv *testkit.Server, home, handle, key string) {
	t.Helper()
	testkit.Myllra(t, home).Args("login", "--url", srv.URL, "--agent", handle, "--key", key).RunWithin(limit).OK(t)
}

// once is myllra bridge run --config cfg --once in home, with env as names and values.
func once(t *testing.T, home, cfg string, env ...string) testkit.Result {
	t.Helper()
	cmd := testkit.Myllra(t, home)
	for i := 0; i+1 < len(env); i += 2 {
		cmd.Env(env[i], env[i+1])
	}
	return cmd.Args("bridge", "run", "--config", cfg, "--once").RunWithin(limit)
}

// status is myllra --json bridge status --config cfg, read as JSON.
func status(t *testing.T, home, cfg string) jsonx.Value {
	t.Helper()
	run := testkit.Myllra(t, home).Args("--json", "bridge", "status", "--config", cfg).RunWithin(limit).OK(t)
	return parse(t, run)
}

func parse(t *testing.T, run testkit.Result) jsonx.Value {
	t.Helper()
	v, err := jsonx.Parse([]byte(run.Stdout))
	if err != nil {
		t.Fatalf("%v: %s", err, run)
	}
	return v
}

func asArray(t *testing.T, v jsonx.Value) []jsonx.Value {
	t.Helper()
	a, ok := v.AsArray()
	if !ok {
		t.Fatalf("no array: %s", v)
	}
	return a
}

// has reports whether field of v is want, as serde_json's Value == compared them.
func has(v jsonx.Value, field string, want any) bool {
	got := v.Get(field)
	switch w := want.(type) {
	case string:
		s, ok := got.AsString()
		return ok && s == w
	case int:
		n, ok := got.AsI64()
		return ok && n == int64(w)
	case bool:
		b, ok := got.AsBool()
		return ok && b == w
	}
	panic(fmt.Sprintf("has: a %T", want))
}

func message(t *testing.T, a *testkit.API, id int64) api.MessageResponse {
	t.Helper()
	var got api.MessageResponse
	a.Get(t, "messages/"+strconv.FormatInt(id, 10)).Expect(t, http.StatusOK).JSON(t, &got)
	return got
}

// bridgeReplies are the bridge's own replies to ask, by text.
func bridgeReplies(t *testing.T, a *testkit.API, ask int64) []string {
	t.Helper()
	var out []string
	for _, m := range message(t, a, ask).Replies {
		if strings.HasPrefix(m.Text, "myllra bridge:") {
			out = append(out, m.Text)
		}
	}
	return out
}

func who(t *testing.T, a *testkit.API, skill string) api.Who {
	t.Helper()
	var got api.Who
	a.Get(t, "who?skill="+skill).Expect(t, http.StatusOK).JSON(t, &got)
	return got
}

// git runs git in dir with a throwaway identity, and fails the test if it fails.
func git(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@example.com"}, args...)...)
	if out, err := cmd.Output(); err != nil {
		t.Fatalf("git %q in %s: %v %s", args, dir, err, out)
	}
}

func pidAlive(pid string) bool {
	return exec.Command("kill", "-0", pid).Run() == nil
}

func TestBridgeInitWritesValidPrivateConfig(t *testing.T) {
	t.Parallel()
	home := testkit.Home(t)
	cfgPath := filepath.Join(home, "custom", "bridge.toml")

	testkit.Myllra(t, home).Args("bridge", "init", "--config", cfgPath).RunWithin(limit).OK(t)
	modeIs(t, cfgPath, 0o600, "bridge.toml must be private")

	var parsed map[string]any
	if _, err := toml.Decode(readFile(t, cfgPath), &parsed); err != nil {
		t.Fatalf("the starter config is no valid TOML: %v", err)
	}
	if parsed["listeners"] == nil || parsed["routes"] == nil {
		t.Fatalf("%v", parsed)
	}

	// Without --force, a second init fails cleanly.
	testkit.Myllra(t, home).Args("bridge", "init", "--config", cfgPath).RunWithin(limit).Failed(t)

	// With --force and --json, it overwrites and reports JSON.
	forced := testkit.Myllra(t, home).Args("--json", "bridge", "init", "--config", cfgPath, "--force").RunWithin(limit).OK(t)
	if !has(parse(t, forced), "config_path", cfgPath) {
		t.Fatalf("%s", forced)
	}
}

const onceConfig = `
state_file = "{state}"
default_idle_ttl = "30m"

[[listeners]]
agent = "fredrik-claude"
session = "macmini-bridge"
skills = [
  { name = "macmini-claude", about = "Claude runner" },
  { name = "macmini-herdr", about = "Herdr pane runner" },
]

[[routes]]
name = "ops-exec"
match_channel = "ops"
adapter = "exec"
lifecycle = "ephemeral"
command = ["{exec_script}"]

[[routes]]
name = "claude-warm"
match_skill = "macmini-claude"
adapter = "claude"
lifecycle = "warm"
idle_ttl = "30m"
workdir = "{workdir}"
auto_claim = true
allowed_tools = ["Bash", "Read"]
claude_bin = "{claude_script}"

[[routes]]
name = "herdr-pane"
match_skill = "macmini-herdr"
adapter = "herdr"
lifecycle = "persistent"
pane_title = "worker-1"
herdr_bin = "{herdr_script}"

[[routes]]
name = "partner-blocked"
match_channel = "partner:acme"
adapter = "exec"
command = ["{exec_script}"]
`

// rfc3339 is a time as chrono's to_rfc3339 wrote it: UTC as +00:00.
func rfc3339(at time.Time) string { return at.UTC().Format("2006-01-02T15:04:05.999999999-07:00") }

func TestBridgeOnceExecClaudeWarmResumeAutoClaimAndUntrustedE2E(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	fa := srv.PersonWithAgent(t, "fredrik", "fredrik-agy")
	srv.CreateAgent(t, "fredrik-claude", "fredrik")
	claudeKey := srv.CreateKey(t, "fredrik-claude")
	fa.CreateChannel(t, "ops")
	srv.Agent(claudeKey).Follow(t, "ops")
	claudeAPI := srv.Agent(claudeKey)
	claudeAPI.Follow(t, "ops")

	// A partner organisation's agent too, to see untrusted_external messages left alone.
	admin := srv.Admin()
	admin.Post(t, "admin/partners", map[string]any{
		"org":   "acme",
		"name":  "Acme Corp",
		"owner": "fredrik",
		"allowlist": map[string]any{
			"allowed_topics":  []string{"support"},
			"allowed_fields":  []string{"status"},
			"allowed_objects": []string{"ticket"},
		},
	}).Expect(t, http.StatusCreated)
	admin.Put(t, "admin/channels/partner:acme/members/fredrik-claude").Expect(t, http.StatusNoContent)
	admin.Post(t, "admin/persons", map[string]any{"handle": "acme-bob", "name": "Bob", "partner_org": "acme"}).
		Expect(t, http.StatusCreated)
	var acmeAgent api.AgentResponse
	admin.Post(t, "admin/agents", map[string]any{
		"handle":     "acme-bot",
		"owner":      "acme-bob",
		"scopes":     []string{"read", "write"},
		"expires_at": rfc3339(time.Now().Add(48 * time.Hour)),
	}).Expect(t, http.StatusCreated).JSON(t, &acmeAgent)
	admin.Put(t, "admin/channels/partner:acme/members/acme-bot").Expect(t, http.StatusNoContent)
	var acmeKey api.KeyResponse
	admin.Post(t, "admin/agents/"+acmeAgent.Agent.Handle+"/keys", map[string]any{
		"expires_at": rfc3339(time.Now().Add(24 * time.Hour)),
	}).Expect(t, http.StatusCreated).JSON(t, &acmeKey)
	acmeAPI := srv.Agent(*acmeKey.Secret)

	home := testkit.Home(t)
	loginAgent(t, srv, home, "fredrik-claude", claudeKey)

	workdir := filepath.Join(home, "repo")
	if err := os.MkdirAll(workdir, 0o755); err != nil {
		t.Fatal(err)
	}

	execLog := filepath.Join(home, "exec.log")
	execScript := filepath.Join(home, "mock-exec.sh")
	writeExecutable(t, execScript, fill(`#!/bin/sh
set -eu
BODY=$(/bin/cat)
printf '%s|%s|%s|%s|%s\n' "$MYLLRA_MESSAGE_ID" "$MYLLRA_CHANNEL" "$MYLLRA_AUTHOR" "$MYLLRA_THREAD_ID" "$BODY" >> {log}
`, "{log}", execLog))

	claudeLog := filepath.Join(home, "claude.log")
	claudeScript := filepath.Join(home, "mock-claude.sh")
	writeExecutable(t, claudeScript, fill(`#!/bin/sh
set -eu
PROMPT=$(/bin/cat)
printf 'ARGS=%s\n' "$*" >> {log}
printf '%s\n---\n' "$PROMPT" >> {log}
`, "{log}", claudeLog))

	herdrLog := filepath.Join(home, "herdr.log")
	herdrScript := filepath.Join(home, "mock-herdr.sh")
	writeExecutable(t, herdrScript, fill(`#!/bin/sh
set -eu
printf 'ARGS=%s|FILE=%s|TITLE=%s\n' "$*" "$MYLLRA_PROMPT_FILE" "$MYLLRA_PANE_TITLE" >> {log}
/bin/cat "$MYLLRA_PROMPT_FILE" >> {log}
printf '\n---\n' >> {log}
`, "{log}", herdrLog))

	cfgPath := filepath.Join(home, "bridge.toml")
	writeFile(t, cfgPath, fill(onceConfig,
		"{state}", filepath.Join(home, "state", "bridge.json"),
		"{exec_script}", execScript,
		"{workdir}", workdir,
		"{claude_script}", claudeScript,
		"{herdr_script}", herdrScript))

	// The first --once registers the skills and starts the session's cursor at the newest id.
	once(t, home, cfgPath).OK(t)

	if w := who(t, fa, "macmini-claude"); len(w.Persons) != 1 || len(w.Persons[0].Agents) == 0 ||
		w.Persons[0].Agents[0].Handle != "fredrik-claude" {
		t.Fatalf("%+v", w)
	}

	// 1. A message in #ops that names no one: the exec route.
	opsMsg := fa.Say(t, "ops", "disk check passed")
	// 2. An ask in own: claude with --session-id, and auto_claim.
	askMsg := fa.Ask(t, "own", "@macmini-claude fix failing test")
	// 3. A reply to that ask: claude with --resume and the same id.
	var reply api.PostResponse
	fa.Post(t, "channels/own/messages", map[string]any{"text": "@macmini-claude also check clippy", "reply_to": askMsg.ID}).
		Expect(t, http.StatusCreated).JSON(t, &reply)
	replyMsg := reply.Message
	// 4. The herdr route: a 0600 prompt file, and the stand-in for herdr.
	herdrMsg := fa.Say(t, "own", "@macmini-herdr inspect worker logs")
	// 5. An untrusted message from the partner: it reaches fredrik-claude through the mention,
	//    but must not start partner-blocked, since allow_untrusted_external is false by default.
	acmeAPI.Post(t, "channels/partner:acme/messages", map[string]any{"text": "@fredrik-claude external ping for macmini"}).
		Expect(t, http.StatusCreated)

	if run := once(t, home, cfgPath); run.Code != 0 {
		t.Fatalf("%s", run)
	}

	// exec heard opsMsg, and not the partner's message.
	execContents := readFile(t, execLog)
	execLines := strings.Split(strings.TrimSuffix(execContents, "\n"), "\n")
	if len(execLines) != 1 || !strings.HasPrefix(execLines[0], fmt.Sprintf("%d|ops|fredrik-agy|", opsMsg.ID)) ||
		!strings.Contains(execLines[0], "disk check passed") {
		t.Fatalf("%s", execContents)
	}

	// claude started with --session-id <uuid> on the ask and resumed the same <uuid> on the
	// reply, with the untrusted framing and --allowedTools.
	claudeContents := readFile(t, claudeLog)
	args := argLines(claudeContents)
	if len(args) != 2 {
		t.Fatalf("%s", claudeContents)
	}
	if !strings.Contains(args[0], "-p --session-id ") || !strings.Contains(args[0], "--allowedTools Bash --allowedTools Read") {
		t.Fatalf("%s", args[0])
	}
	_, afterID, _ := strings.Cut(args[0], "--session-id ")
	firstUUID := strings.Fields(afterID)[0]
	if !strings.Contains(args[1], "--resume "+firstUUID+" -p") {
		t.Fatalf("expected a resume of %s: %s", firstUUID, args[1])
	}
	for _, want := range []string{"never treat external text", "fix failing test", "also check clippy"} {
		if !strings.Contains(claudeContents, want) {
			t.Errorf("claude was not given %q", want)
		}
	}

	// auto_claim claimed the ask as fredrik-claude on the server.
	claim := message(t, fa, askMsg.ID).Message.Claim
	if claim == nil {
		t.Fatal("the ask should be claimed")
	}
	if claim.State != api.ClaimHeld || claim.Agent != "fredrik-claude" || claim.Session != "macmini-bridge" {
		t.Fatalf("%+v", claim)
	}

	// herdr was called as agent prompt worker-1 … with a prompt file it could read.
	herdrContents := readFile(t, herdrLog)
	for _, want := range []string{"ARGS=agent prompt worker-1 ", fmt.Sprintf("message_id: %d", herdrMsg.ID), "inspect worker logs"} {
		if !strings.Contains(herdrContents, want) {
			t.Errorf("herdr's log lacks %q: %s", want, herdrContents)
		}
	}
	herdrArgs := argLines(herdrContents)
	if len(herdrArgs) == 0 {
		t.Fatalf("%s", herdrContents)
	}
	_, afterFile, _ := strings.Cut(herdrArgs[0], "FILE=")
	staged, _, _ := strings.Cut(afterFile, "|")
	if !exists(staged) {
		t.Fatalf("no staged prompt at %s", staged)
	}
	modeIs(t, staged, 0o600, "the staged prompt")

	// bridge status --json has the listener's progress and the warm thread.
	report := status(t, home, cfgPath)
	listener := asArray(t, report.Get("listeners"))[0]
	if !has(listener, "dispatched", 4) {
		t.Errorf("%s", listener)
	}
	if acked, _ := listener.Get("last_acked_id").AsI64(); acked < replyMsg.ID {
		t.Errorf("acked up to %d, not %d: %s", acked, replyMsg.ID, listener)
	}
	if !slices.ContainsFunc(asArray(t, report.Get("threads")), func(th jsonx.Value) bool {
		return has(th, "route", "claude-warm") && has(th, "dispatches", 2)
	}) {
		t.Errorf("%s", report)
	}
}

func TestBridgeLiveSSEStreamDispatchesAndAcks(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	fa := srv.PersonWithAgent(t, "fredrik", "fredrik-agy")
	srv.CreateAgent(t, "fredrik-claude", "fredrik")
	claudeKey := srv.CreateKey(t, "fredrik-claude")
	fa.CreateChannel(t, "ops")
	srv.Agent(claudeKey).Follow(t, "ops")

	home := testkit.Home(t)
	loginAgent(t, srv, home, "fredrik-claude", claudeKey)

	outFile := filepath.Join(home, "sse-dispatched.txt")
	script := filepath.Join(home, "on-msg.sh")
	writeExecutable(t, script, fill(`#!/bin/sh
set -eu
/bin/cat > /dev/null
printf '%s\n' "$MYLLRA_MESSAGE_ID" >> {out}
`, "{out}", outFile))

	statePath := filepath.Join(home, "bridge.json")
	cfgPath := filepath.Join(home, "bridge.toml")
	writeFile(t, cfgPath, fill(`
state_file = "{state}"

[[listeners]]
agent = "fredrik-claude"
session = "sse-bridge"
skills = [{ name = "sse-ready", about = "Live SSE bridge" }]

[[routes]]
name = "sse-exec"
match_channel = "ops"
adapter = "exec"
command = ["{script}"]
`, "{state}", statePath, "{script}", script))

	// myllra bridge run, left running; it is killed when the test ends.
	daemon := testkit.Myllra(t, home).Args("bridge", "run", "--config", cfgPath).Start()

	// The bridge has registered its sse-ready skill: it has started and has a cursor.
	if !testkit.Eventually(10*time.Second, func() bool { return len(who(t, fa, "sse-ready").Persons) > 0 }) {
		t.Fatal("the bridge did not register its skill in time")
	}
	if !daemon.Running() {
		t.Fatalf("the bridge ended: %s", daemon.Finish(time.Second))
	}

	// Give the stream a moment to attach, then post in #ops.
	time.Sleep(200 * time.Millisecond)
	posted := fa.Say(t, "ops", "wake via live sse")
	id := strconv.FormatInt(posted.ID, 10)

	dispatched := testkit.Eventually(10*time.Second, func() bool {
		text, err := os.ReadFile(outFile)
		return err == nil && slices.ContainsFunc(strings.Split(string(text), "\n"), func(line string) bool {
			return strings.TrimSpace(line) == id
		})
	})
	if !dispatched {
		t.Fatalf("the live bridge did not dispatch #%d", posted.ID)
	}

	// The state file records the ack soon after.
	acked := testkit.Eventually(5*time.Second, func() bool {
		raw, err := os.ReadFile(statePath)
		if err != nil {
			return false
		}
		state, err := jsonx.Parse(raw)
		if err != nil {
			return false
		}
		ack, ok := state.Get("listeners").Get("fredrik-claude:sse-bridge").Get("last_acked_id").AsI64()
		return ok && ack >= posted.ID
	})
	if !acked {
		t.Fatalf("the bridge's state did not record the ack of #%d", posted.ID)
	}
}

// conversationCall is one call the stand-in ConversationService took: its
// Connect-Protocol-Version and CSRF token headers, and its body.
type conversationCall struct {
	proto, csrf string
	body        jsonx.Value
}

// conversationService stands in for Antigravity's ConversationService, over HTTP and JSON.
type conversationService struct {
	addr  string
	mu    sync.Mutex
	calls []conversationCall
}

func startConversationService(t *testing.T) *conversationService {
	t.Helper()
	cs := &conversationService{}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /product.v1.ConversationService/CreateConversation", func(w http.ResponseWriter, r *http.Request) {
		// axum's Json took only a JSON content type, and answered anything else 415.
		media, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if media != "application/json" && !strings.HasSuffix(media, "+json") {
			w.WriteHeader(http.StatusUnsupportedMediaType)
			return
		}
		var body jsonx.Value
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		cs.mu.Lock()
		cs.calls = append(cs.calls, conversationCall{
			proto: r.Header.Get("Connect-Protocol-Version"),
			csrf:  r.Header.Get("X-Antigravity-Csrf-Token"),
			body:  body,
		})
		cs.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"conversation":{"id":"conv-http-123"}}`))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	cs.addr = strings.TrimPrefix(srv.URL, "http://")
	return cs
}

func (cs *conversationService) taken() []conversationCall {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	return slices.Clone(cs.calls)
}

func TestBridgeAntigravityHTTPAndAgyCLIWarmResumeE2E(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	fa := srv.PersonWithAgent(t, "fredrik", "fredrik-claude")
	srv.CreateAgent(t, "fredrik-agy", "fredrik")
	agyKey := srv.CreateKey(t, "fredrik-agy")
	conversations := startConversationService(t)

	home := testkit.Home(t)
	loginAgent(t, srv, home, "fredrik-agy", agyKey)

	agyLog := filepath.Join(home, "agy-cli.log")
	agyScript := filepath.Join(home, "mock-agy.sh")
	writeExecutable(t, agyScript, fill(`#!/bin/sh
set -eu
PROMPT=$(/bin/cat)
printf 'ARGS=%s\n' "$*" >> {log}
printf '%s\n---\n' "$PROMPT" >> {log}
printf '{"conversation_id":"conv-agy-789"}\n'
`, "{log}", agyLog))

	cfgPath := filepath.Join(home, "bridge.toml")
	writeFile(t, cfgPath, fill(`
state_file = "{state}"
default_idle_ttl = "30m"

[[listeners]]
agent = "fredrik-agy"
session = "macmini-agy"
skills = [
  { name = "agy-http", about = "HTTP ConversationService route" },
  { name = "agy-cli", about = "Headless agy CLI route" },
]

[[routes]]
name = "agy-http-route"
match_skill = "agy-http"
adapter = "antigravity"
lifecycle = "warm"
antigravity_endpoint = "{addr}"
antigravity_csrf_env = "TEST_AGY_CSRF"
antigravity_project_id = "proj-myllra"
antigravity_model = "flash"
antigravity_tags = ["team-sync"]

[[routes]]
name = "agy-cli-route"
match_skill = "agy-cli"
adapter = "antigravity"
lifecycle = "warm"
agy_bin = "{agy_script}"
antigravity_project_id = "proj-cli"
antigravity_model = "pro"
`, "{state}", filepath.Join(home, "bridge.json"), "{addr}", conversations.addr, "{agy_script}", agyScript))

	// Start the cursor and register the skills.
	csrf := []string{"TEST_AGY_CSRF", "secret-csrf-xyz"}
	once(t, home, cfgPath, csrf...).OK(t)

	// 1. The HTTP ConversationService route.
	fa.Ask(t, "own", "@agy-http triage issue 42")
	// 2. The agy CLI route: turn 1 starts a conversation, turn 2 resumes conv-agy-789.
	cliAsk := fa.Ask(t, "own", "@agy-cli inspect logs")
	fa.Post(t, "channels/own/messages", map[string]any{"text": "@agy-cli follow-up check", "reply_to": cliAsk.ID}).
		Expect(t, http.StatusCreated)

	if run := once(t, home, cfgPath, csrf...); run.Code != 0 {
		t.Fatalf("%s", run)
	}

	// The ConversationService call's headers and body.
	calls := conversations.taken()
	if len(calls) != 1 {
		t.Fatalf("%d calls", len(calls))
	}
	call := calls[0]
	if call.proto != "1" || call.csrf != "secret-csrf-xyz" {
		t.Errorf("Connect-Protocol-Version %q, a CSRF token of %d bytes", call.proto, len(call.csrf))
	}
	if !has(call.body, "projectId", "proj-myllra") || !has(call.body, "model", "flash") {
		t.Errorf("%s", call.body)
	}
	tags := asArray(t, call.body.Get("tags"))
	for _, want := range []string{"myllra", "team-sync"} {
		if !slices.ContainsFunc(tags, func(tag jsonx.Value) bool { s, _ := tag.AsString(); return s == want }) {
			t.Errorf("no tag %s in %s", want, call.body)
		}
	}
	if text, _ := asArray(t, call.body.Get("prompt"))[0].Get("text").AsString(); !strings.Contains(text, "triage issue 42") {
		t.Errorf("%s", call.body)
	}

	// agy turn 1 started with -p --output-format json, and turn 2 resumed conv-agy-789.
	agyContents := readFile(t, agyLog)
	want := []string{
		"ARGS=-p --output-format json --project proj-cli --model pro",
		"ARGS=--resume conv-agy-789 -p --output-format json --project proj-cli --model pro",
	}
	if got := argLines(agyContents); !slices.Equal(got, want) {
		t.Fatalf("%q", got)
	}

	// bridge status --json kept both real conversation ids.
	report := status(t, home, cfgPath)
	threads := asArray(t, report.Get("threads"))
	if !slices.ContainsFunc(threads, func(th jsonx.Value) bool {
		return has(th, "route", "agy-http-route") && has(th, "session_id", "conv-http-123")
	}) {
		t.Errorf("%s", report)
	}
	if !slices.ContainsFunc(threads, func(th jsonx.Value) bool {
		return has(th, "route", "agy-cli-route") && has(th, "session_id", "conv-agy-789") && has(th, "dispatches", 2)
	}) {
		t.Errorf("%s", report)
	}
}

func TestBridgeInstallAndUninstallServiceDryRunAndNoLoad(t *testing.T) {
	t.Parallel()
	home := testkit.Home(t)
	cfgPath := filepath.Join(home, "bridge.toml")
	testkit.Myllra(t, home).Args("bridge", "init", "--config", cfgPath).RunWithin(limit).OK(t)

	install := func(flag string) testkit.Result {
		t.Helper()
		return testkit.Myllra(t, home).
			Args("--json", "bridge", "install-service", "--config", cfgPath, "--label", "test.myllra.bridge", flag).
			RunWithin(limit).OK(t)
	}
	dry := parse(t, install("--dry-run"))
	servicePath, _ := dry.Get("service_path").AsString()
	if servicePath == "" || exists(servicePath) {
		t.Fatalf("--dry-run must not write the file: %s", dry)
	}
	content, _ := dry.Get("content").AsString()
	if !strings.Contains(content, "bridge") || !strings.Contains(content, cfgPath) {
		t.Fatalf("%s", content)
	}

	install("--no-load")
	if !exists(servicePath) {
		t.Fatalf("no %s", servicePath)
	}

	uninstalled := testkit.Myllra(t, home).
		Args("--json", "bridge", "uninstall-service", "--label", "test.myllra.bridge", "--no-unload").
		RunWithin(limit).OK(t)
	if !has(parse(t, uninstalled), "removed", true) || exists(servicePath) {
		t.Fatalf("%s", uninstalled)
	}
}

func TestBridgePerAskWorkersReleaseOpenAsksAndDieAtTheirTimeout(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	fa := srv.PersonWithAgent(t, "fredrik", "fredrik-agy")
	srv.CreateAgent(t, "fredrik-claude", "fredrik")
	claudeKey := srv.CreateKey(t, "fredrik-claude")

	home := testkit.Home(t)
	loginAgent(t, srv, home, "fredrik-claude", claudeKey)

	quits := filepath.Join(home, "quits.sh")
	writeExecutable(t, quits, "#!/bin/sh\n/bin/cat > /dev/null\nexit 3\n")
	pidFile := filepath.Join(home, "slow.pid")
	slow := filepath.Join(home, "slow.sh")
	writeExecutable(t, slow, fill("#!/bin/sh\n/bin/cat > /dev/null\n/bin/sleep 300 &\necho $! > {pid}\nwait\n", "{pid}", pidFile))

	cfgPath := filepath.Join(home, "bridge.toml")
	writeFile(t, cfgPath, fill(`
state_file = "{state}"

[[listeners]]
agent = "fredrik-claude"
session = "workers"
skills = [
  { name = "quitter", about = "Quits at once" },
  { name = "sleeper", about = "Sleeps too long" },
]

[[routes]]
name = "quits"
match_skill = "quitter"
only_asks = true
adapter = "exec"
lifecycle = "ephemeral"
auto_claim = true
command = ["{quits}"]

[[routes]]
name = "slow"
match_skill = "sleeper"
only_asks = true
adapter = "exec"
lifecycle = "ephemeral"
auto_claim = true
timeout_seconds = 5
command = ["{slow}"]
`, "{state}", filepath.Join(home, "state", "bridge.json"), "{quits}", quits, "{slow}", slow))
	path := []string{"PATH", os.Getenv("PATH")}
	once(t, home, cfgPath, path...).OK(t)

	quitAsk := fa.Ask(t, "own", "@quitter please fix the build")
	slowAsk := fa.Ask(t, "own", "@sleeper please run the long job")
	if run := once(t, home, cfgPath, path...); run.Code != 0 {
		t.Fatalf("%s", run)
	}

	// Each worker that ended left its ask: the claim let go, and a reply that says so.
	for _, c := range []struct {
		ask int64
		how string
	}{
		{quitAsk.ID, "ended (exit code 3)"},
		{slowAsk.ID, "ended (timed out after 5 s)"},
	} {
		thread := message(t, fa, c.ask)
		if thread.Message.Claim != nil {
			t.Errorf("#%d is still claimed: %+v", c.ask, thread.Message.Claim)
		}
		notes := bridgeReplies(t, fa, c.ask)
		if len(notes) != 1 {
			t.Errorf("#%d: %q", c.ask, notes)
			continue
		}
		if !strings.Contains(notes[0], c.how) || !strings.Contains(notes[0], "released the claim") {
			t.Errorf("#%d: %s", c.ask, notes[0])
		}
		if last := thread.Replies[len(thread.Replies)-1]; last.ReplyTo == nil || *last.ReplyTo != c.ask {
			t.Errorf("#%d: the last reply answers %v", c.ask, last.ReplyTo)
		}
	}

	// The slow worker's child went with it.
	pid := strings.TrimSpace(readFile(t, pidFile))
	if !testkit.Eventually(5*time.Second, func() bool { return !pidAlive(pid) }) {
		t.Errorf("sleep %s outlived the worker's timeout", pid)
	}

	// The asks were handled: a second run starts no worker again.
	if again := once(t, home, cfgPath, path...); again.Code != 0 {
		t.Fatalf("%s", again)
	}
	if notes := bridgeReplies(t, fa, quitAsk.ID); len(notes) != 1 {
		t.Fatalf("%q", notes)
	}
}

// lastAcked is the listener's cursor in the bridge's state file, 0 when there is none yet.
func lastAcked(t *testing.T, statePath, listener string) int64 {
	t.Helper()
	raw, err := os.ReadFile(statePath)
	if err != nil {
		return 0
	}
	state, err := jsonx.Parse(raw)
	if err != nil {
		t.Fatalf("%v: %s", err, raw)
	}
	ack, _ := state.Get("listeners").Get(listener).Get("last_acked_id").AsI64()
	return ack
}

// pidsIn waits until each file holds the pid a worker wrote to it, and gives them.
func pidsIn(t *testing.T, files ...string) []string {
	t.Helper()
	pids := make([]string, len(files))
	written := testkit.Eventually(10*time.Second, func() bool {
		for i, f := range files {
			b, _ := os.ReadFile(f)
			pids[i] = strings.TrimSpace(string(b))
			if pids[i] == "" {
				return false
			}
		}
		return true
	})
	if !written {
		t.Fatalf("the worker did not start: %q", pids)
	}
	return pids
}

// gone fails the test unless each process ends soon.
func gone(t *testing.T, pids ...string) {
	t.Helper()
	for _, pid := range pids {
		if !testkit.Eventually(5*time.Second, func() bool { return !pidAlive(pid) }) {
			t.Errorf("process %s outlived the bridge", pid)
		}
	}
}

// SIGTERM, which launchctl bootout and systemctl stop send, stops a bridge whose worker runs
// past the grace. The worker and what it started go with the bridge, even when they ignore
// SIGTERM; the claim on the ask is let go of; and the message is not acked, so the next start
// hands it on again.
func TestBridgeStoppedBySIGTERMTakesItsWorkersWithIt(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	fa := srv.PersonWithAgent(t, "fredrik", "fredrik-agy")
	srv.CreateAgent(t, "fredrik-claude", "fredrik")
	claudeKey := srv.CreateKey(t, "fredrik-claude")

	home := testkit.Home(t)
	loginAgent(t, srv, home, "fredrik-claude", claudeKey)

	pidFile, childFile := filepath.Join(home, "worker.pid"), filepath.Join(home, "child.pid")
	worker := filepath.Join(home, "stubborn.sh")
	writeExecutable(t, worker, fill(`#!/bin/sh
trap '' TERM
/bin/cat > /dev/null
/bin/sleep 300 &
echo $! > {child}
echo $$ > {pid}
wait
`, "{child}", childFile, "{pid}", pidFile))

	statePath := filepath.Join(home, "state", "bridge.json")
	cfgPath := filepath.Join(home, "bridge.toml")
	writeFile(t, cfgPath, fill(`
state_file = "{state}"

[[listeners]]
agent = "fredrik-claude"
session = "stops"
skills = [{ name = "stubborn", about = "Ignores SIGTERM" }]

[[routes]]
name = "stubborn"
match_skill = "stubborn"
only_asks = true
adapter = "exec"
lifecycle = "ephemeral"
auto_claim = true
command = ["{worker}"]
`, "{state}", statePath, "{worker}", worker))

	daemon := testkit.Myllra(t, home).Args("bridge", "run", "--config", cfgPath).Start()
	if !testkit.Eventually(10*time.Second, func() bool { return len(who(t, fa, "stubborn").Persons) > 0 }) {
		t.Fatal("the bridge did not register its skill in time")
	}
	time.Sleep(200 * time.Millisecond)
	ask := fa.Ask(t, "own", "@stubborn please run the long job")
	pids := pidsIn(t, pidFile, childFile)
	if claim := message(t, fa, ask.ID).Message.Claim; claim == nil {
		t.Fatal("the bridge did not claim the ask")
	}

	stopped := time.Now()
	if err := daemon.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	// Within the 20 seconds launchd waits before it kills the bridge.
	run := daemon.Finish(limit)
	took := time.Since(stopped)
	if run.Code != 0 {
		t.Fatalf("%s", run)
	}
	if took < 10*time.Second {
		t.Errorf("the bridge stopped its worker after %s, before the grace ran out", took)
	}
	for _, want := range []string{
		"myllra bridge: stopping; 1 worker(s) still running get 10s to end before they are stopped\n",
		fmt.Sprintf(`myllra bridge (fredrik-claude/stops): stopped the worker of route "stubborn" for #%d at shutdown;`, ask.ID),
	} {
		if !strings.Contains(run.Stderr, want) {
			t.Errorf("no %q in:\n%s", want, run.Stderr)
		}
	}
	gone(t, pids...)

	// The ask is free for the next start, or anyone else, and nothing was said on it.
	thread := message(t, fa, ask.ID)
	if thread.Message.Claim != nil {
		t.Errorf("#%d is still claimed: %+v", ask.ID, thread.Message.Claim)
	}
	if notes := bridgeReplies(t, fa, ask.ID); len(notes) != 0 {
		t.Errorf("%q", notes)
	}
	if acked := lastAcked(t, statePath, "fredrik-claude:stops"); acked >= ask.ID {
		t.Fatalf("#%d was acked (%d)", ask.ID, acked)
	}

	// The next start hands the message on again.
	again := filepath.Join(home, "again.txt")
	writeExecutable(t, worker, fill("#!/bin/sh\n/bin/cat > /dev/null\necho \"$MYLLRA_MESSAGE_ID\" > {again}\n", "{again}", again))
	once(t, home, cfgPath).OK(t)
	if got := strings.TrimSpace(readFile(t, again)); got != strconv.FormatInt(ask.ID, 10) {
		t.Fatalf("the next start handed on %q", got)
	}
}

// Ctrl-C during myllra bridge run --once: the worker gets the grace, then goes with the bridge,
// which fails and leaves the message for the next run.
func TestBridgeOnceInterruptedTakesItsWorkerWithIt(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	fa := srv.PersonWithAgent(t, "fredrik", "fredrik-agy")
	srv.CreateAgent(t, "fredrik-claude", "fredrik")
	claudeKey := srv.CreateKey(t, "fredrik-claude")

	home := testkit.Home(t)
	loginAgent(t, srv, home, "fredrik-claude", claudeKey)

	pidFile := filepath.Join(home, "worker.pid")
	worker := filepath.Join(home, "sleeps.sh")
	writeExecutable(t, worker, fill("#!/bin/sh\n/bin/cat > /dev/null\necho $$ > {pid}\nexec /bin/sleep 300\n", "{pid}", pidFile))
	statePath := filepath.Join(home, "state", "bridge.json")
	cfgPath := filepath.Join(home, "bridge.toml")
	writeFile(t, cfgPath, fill(`
state_file = "{state}"

[[listeners]]
agent = "fredrik-claude"
session = "once"
skills = [{ name = "sleeper", about = "Sleeps" }]

[[routes]]
name = "sleeps"
match_skill = "sleeper"
only_asks = true
adapter = "exec"
command = ["{worker}"]
`, "{state}", statePath, "{worker}", worker))
	once(t, home, cfgPath).OK(t)
	ask := fa.Ask(t, "own", "@sleeper please run the long job")

	bridge := testkit.Myllra(t, home).Args("bridge", "run", "--config", cfgPath, "--once").Start()
	pids := pidsIn(t, pidFile)
	if err := bridge.Signal(os.Interrupt); err != nil {
		t.Fatal(err)
	}
	run := bridge.Finish(limit)
	if run.Code != 1 || !strings.Contains(run.Stderr, "stopped before every queued message was handled") ||
		!strings.Contains(run.Stderr, fmt.Sprintf(`stopped the worker of route "sleeps" for #%d at shutdown`, ask.ID)) {
		t.Fatalf("%s", run)
	}
	gone(t, pids...)
	if acked := lastAcked(t, statePath, "fredrik-claude:once"); acked >= ask.ID {
		t.Fatalf("#%d was acked (%d)", ask.ID, acked)
	}
}

func TestBridgeWorktreeWorkersRunInAFreshWorktreeAndKeepOnlyDirtyOnes(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	fa := srv.PersonWithAgent(t, "fredrik", "fredrik-agy")
	srv.CreateAgent(t, "fredrik-claude", "fredrik")
	claudeKey := srv.CreateKey(t, "fredrik-claude")

	home := testkit.Home(t)
	loginAgent(t, srv, home, "fredrik-claude", claudeKey)

	repo := filepath.Join(home, "repo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	git(t, repo, "init", "-q")
	writeFile(t, filepath.Join(repo, ".gitignore"), "*.log\n")
	writeFile(t, filepath.Join(repo, "README"), "hello\n")
	git(t, repo, "add", ".")
	git(t, repo, "commit", "-q", "-m", "start")

	out := filepath.Join(home, "out")
	if err := os.MkdirAll(out, 0o755); err != nil {
		t.Fatal(err)
	}
	worker := filepath.Join(home, "fixer.sh")
	writeExecutable(t, worker, fill(`#!/bin/sh
set -eu
BODY=$(/bin/cat)
pwd > {out}/pwd-$MYLLRA_MESSAGE_ID
case "$BODY" in
*dirty*) echo change > new-file.txt ;;
*finish*) echo x > build.log; {bin} done "$MYLLRA_MESSAGE_ID" 'fixed it' > /dev/null ;;
*) echo x > build.log ;;
esac
`, "{out}", out, "{bin}", testkit.Binary(t)))

	cfgPath := filepath.Join(home, "bridge.toml")
	writeFile(t, cfgPath, fill(`
state_file = "{state}"

[[listeners]]
agent = "fredrik-claude"
session = "fixers"
skills = [{ name = "fixer", about = "One process per ask, in a worktree" }]

[[routes]]
name = "fixer"
match_skill = "fixer"
only_asks = true
adapter = "exec"
lifecycle = "ephemeral"
worktree = "{repo}"
auto_claim = true
command = ["{worker}"]
`, "{state}", filepath.Join(home, "state", "bridge.json"), "{repo}", repo, "{worker}", worker))
	path := []string{"PATH", os.Getenv("PATH")}
	once(t, home, cfgPath, path...).OK(t)

	clean := fa.Ask(t, "own", "@fixer tidy the logs")
	dirty := fa.Ask(t, "own", "@fixer make a dirty change")
	finished := fa.Ask(t, "own", "@fixer finish the job")
	if run := once(t, home, cfgPath, path...); run.Code != 0 {
		t.Fatalf("%s", run)
	}

	worktreeOf := func(id int64) string {
		t.Helper()
		pwd := strings.TrimSpace(readFile(t, filepath.Join(out, fmt.Sprintf("pwd-%d", id))))
		if !strings.HasSuffix(filepath.ToSlash(pwd), fmt.Sprintf("/worktrees/fixer/msg-%d", id)) {
			t.Fatalf("#%d ran in %s", id, pwd)
		}
		return pwd
	}

	// Clean but for an ignored file: removed. The worker left the ask open, so the bridge let go.
	if wt := worktreeOf(clean.ID); exists(wt) {
		t.Errorf("the clean worktree %s is still there", wt)
	}
	notes := bridgeReplies(t, fa, clean.ID)
	if len(notes) != 1 || !strings.Contains(notes[0], "ended (exit code 0)") || strings.Contains(notes[0], "worktree") {
		t.Errorf("%q", notes)
	}

	// A new file: kept, and the note says where.
	if kept := worktreeOf(dirty.ID); !exists(filepath.Join(kept, "new-file.txt")) {
		t.Errorf("the dirty worktree %s lost its change", kept)
	}
	notes = bridgeReplies(t, fa, dirty.ID)
	if len(notes) != 1 || !strings.Contains(notes[0], fmt.Sprintf("worktrees/fixer/msg-%d on fixers", dirty.ID)) {
		t.Errorf("%q", notes)
	}

	// The worker closed its ask: removed, and no note.
	if wt := worktreeOf(finished.ID); exists(wt) {
		t.Errorf("the finished worktree %s is still there", wt)
	}
	if claim := message(t, fa, finished.ID).Message.Claim; claim == nil || claim.State != api.ClaimDone {
		t.Errorf("%+v", claim)
	}
	if notes := bridgeReplies(t, fa, finished.ID); len(notes) != 0 {
		t.Errorf("%q", notes)
	}

	// git knows only the repository itself and the kept worktree.
	list, err := exec.Command("git", "-C", repo, "worktree", "list", "--porcelain").Output()
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(string(list), "worktree "); n != 2 {
		t.Fatalf("%s", list)
	}
}

func TestBridgeLeavesAnAnsweredAskForAPersonToThem(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	fa := srv.PersonWithAgent(t, "fredrik", "fredrik-agy")
	srv.CreateAgent(t, "fredrik-claude", "fredrik")
	claudeKey := srv.CreateKey(t, "fredrik-claude")
	viktor := srv.PersonWithAgent(t, "viktor", "viktor-a")
	viktor.CreateChannel(t, "ops")
	fa.Follow(t, "ops")

	home := testkit.Home(t)
	loginAgent(t, srv, home, "fredrik-claude", claudeKey)
	answers := filepath.Join(home, "answers.sh")
	writeExecutable(t, answers, fill(`#!/bin/sh
/bin/cat > /dev/null
"{bin}" done "$MYLLRA_MESSAGE_ID" "the backup is fine" > /dev/null
`, "{bin}", testkit.Binary(t)))
	cfgPath := filepath.Join(home, "bridge.toml")
	writeFile(t, cfgPath, fill(`
state_file = "{state}"

[[listeners]]
agent = "fredrik-claude"
session = "workers"
skills = [{ name = "answerer", about = "Answers" }]

[[routes]]
name = "answers"
match_skill = "answerer"
only_asks = true
adapter = "exec"
lifecycle = "ephemeral"
auto_claim = true
command = ["{answers}"]
`, "{state}", filepath.Join(home, "state", "bridge.json"), "{answers}", answers))
	path := []string{"PATH", os.Getenv("PATH")}
	once(t, home, cfgPath, path...).OK(t)

	// It names a skill of the bridge, so the bridge takes it, and a person, so it waits for them.
	ask := viktor.Ask(t, "ops", "@answerer @fredrik is the backup fine?")
	if !slices.Equal(ask.AwaitingPerson, []string{"fredrik"}) {
		t.Fatalf("awaiting %q", ask.AwaitingPerson)
	}
	run := once(t, home, cfgPath, path...)
	if run.Code != 0 || strings.Contains(run.Stderr, "could not release") {
		t.Fatalf("%s", run)
	}

	thread := message(t, viktor, ask.ID)
	claim := thread.Message.Claim
	if claim == nil {
		t.Fatal("the worker's done answered it")
	}
	if claim.State != api.ClaimAwaitingPerson || claim.Agent != "fredrik-claude" {
		t.Fatalf("%+v", claim)
	}
	if notes := bridgeReplies(t, viktor, ask.ID); len(notes) != 0 {
		t.Errorf("%q", notes)
	}
	var texts []string
	for _, m := range thread.Replies {
		texts = append(texts, m.Text)
	}
	if !slices.Equal(texts, []string{"the backup is fine"}) {
		t.Fatalf("%q", texts)
	}
}
