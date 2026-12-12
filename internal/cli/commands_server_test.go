package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/cli/cmdenv"
	"github.com/srcfl/myllra/internal/client"
	"github.com/srcfl/myllra/internal/testkit/fake"
)

// The commands whose subtle part is a sequence of calls, against the fake server of
// tests/cli_support (testkit/fake); tests/ holds the whole acceptance suite.

const (
	testKey     = fake.Key
	olderKey    = "myllra_sk_test-key-of-an-older-login"
	testSession = fake.Session
)

// serverRun is a run against the fake server, with a home of its own and env added to it.
func serverRun(t *testing.T, f *fake.Server, env map[string]string) (*cmdenv.Run, *strings.Builder, *strings.Builder) {
	vars := map[string]string{"HOME": t.TempDir(), "MYLLRA_URL": f.URL, "MYLLRA_KEY": testKey,
		"MYLLRA_SESSION": testSession}
	for k, v := range env {
		if v == "" {
			delete(vars, k)
		} else {
			vars[k] = v
		}
	}
	var out, errOut strings.Builder
	return &cmdenv.Run{
		Env:    func(name string) (string, bool) { v, ok := vars[name]; return v, ok },
		Stdin:  strings.NewReader(""),
		Stdout: &out,
		Stderr: &errOut,
	}, &out, &errOut
}

// command runs a command and gives its error.
func command(t *testing.T, f func() (cmdenv.Outcome, error)) error {
	t.Helper()
	_, err := f()
	return err
}

func meAs(handle string) api.Me {
	return api.Me{
		Agent:      api.AgentInfo{Handle: handle, Name: handle, Owner: "fredrik", Kind: "claude-code"},
		Owner:      api.PersonInfo{Handle: "fredrik", Name: "Fredrik"},
		Session:    testSession,
		OwnChannel: "own-fredrik",
		Follows:    []string{},
		Skills:     []api.Skill{},
	}
}

const postPath = "/api/v1/channels/alarms/messages"

func postReply(id int64) api.PostResponse {
	return api.PostResponse{Message: message(id, "hi"), UnknownMentions: []string{}}
}

func clientIDOf(t *testing.T, s fake.Seen) string {
	t.Helper()
	var body struct {
		ClientID string `json:"client_id"`
	}
	if err := json.Unmarshal([]byte(s.Body), &body); err != nil || len(body.ClientID) != 32 {
		t.Fatalf("no client_id in %q: %v", s.Body, err)
	}
	return body.ClientID
}

func shortRetryPause(t *testing.T) {
	old := postRetryPause
	postRetryPause = time.Millisecond
	t.Cleanup(func() { postRetryPause = old })
}

func TestPostRetriesOnceWithTheSameClientID(t *testing.T) {
	shortRetryPause(t)
	f := fake.Start(t)
	f.ReplyError("POST", postPath, 503, "unavailable", "The database is away.")
	f.Reply("POST", postPath, 201, postReply(422))
	r, out, _ := serverRun(t, f, nil)
	if err := command(t, func() (cmdenv.Outcome, error) {
		return Post(t.Context(), r, PostArgs{Channel: "alarms", Text: ptr("hi")})
	}); err != nil {
		t.Fatal(err)
	}
	if out.String() != "posted 422 in #alarms as tobias-claude\n" {
		t.Errorf("%q", out.String())
	}
	got := f.Seen()
	if len(got) != 2 || clientIDOf(t, got[0]) != clientIDOf(t, got[1]) || got[0].Body != got[1].Body {
		t.Errorf("%+v", got)
	}
}

func TestPostGivesUpAfterOneRetry(t *testing.T) {
	shortRetryPause(t)
	f := fake.Start(t)
	f.ReplyError("POST", postPath, 503, "unavailable", "The database is away.")
	f.ReplyText("POST", postPath, 502, "<html>bad gateway</html>", "text/html")
	f.Reply("POST", postPath, 201, postReply(423))
	r, out, _ := serverRun(t, f, nil)
	err := command(t, func() (cmdenv.Outcome, error) {
		return Post(t.Context(), r, PostArgs{Channel: "alarms", Text: ptr("hi")})
	})
	if statusOf(err) != 502 || out.Len() > 0 || len(f.Seen()) != 2 {
		t.Errorf("%v %q %d", err, out.String(), len(f.Seen()))
	}
}

func TestPostDoesNotRetryA4xx(t *testing.T) {
	shortRetryPause(t)
	f := fake.Start(t)
	f.ReplyError("POST", postPath, 422, "secret_in_text", "The text holds what looks like a GitHub token.")
	r, _, _ := serverRun(t, f, nil)
	err := command(t, func() (cmdenv.Outcome, error) {
		return Post(t.Context(), r, PostArgs{Channel: "alarms", Text: ptr("hi")})
	})
	if statusOf(err) != 422 || len(f.Seen()) != 1 {
		t.Errorf("%v %d", err, len(f.Seen()))
	}
}

func TestPostWithEmptyInputFailsBeforeSending(t *testing.T) {
	f := fake.Start(t)
	r, _, _ := serverRun(t, f, nil)
	r.Stdin = strings.NewReader("\n")
	err := command(t, func() (cmdenv.Outcome, error) { return Post(t.Context(), r, PostArgs{Channel: "alarms"}) })
	if failText(t, err) != "the text is empty" || len(f.Seen()) != 0 {
		t.Error(err, f.Seen())
	}
}

func lease(id int64, resource, agent string) api.Lease {
	return api.Lease{ID: id, Resource: resource, Agent: agent, Owner: "fredrik", Session: testSession,
		TakenAt: at(10, 0), RenewedAt: at(10, 0), ExpiresAt: at(11, 0)}
}

// By resource, the CLI finds its own lease on exactly that resource.
func TestLeaseReleaseByResource(t *testing.T) {
	f := fake.Start(t)
	f.Reply("GET", "/api/v1/leases", 200, api.LeasesResponse{Leases: []api.Lease{
		lease(6, "myllra:src/server/*", "tobias-claude"),
		lease(7, "myllra:src/server/**", "fredrik-claude"),
		lease(4, "myllra:src/server/*", "fredrik-claude"),
	}})
	f.Reply("GET", "/api/v1/me", 200, meAs("fredrik-claude"))
	f.ReplyEmpty("DELETE", "/api/v1/leases/4", 204)
	r, out, _ := serverRun(t, f, nil)
	if err := command(t, func() (cmdenv.Outcome, error) {
		return Lease(t.Context(), r, LeaseArgs{Name: "rm", Lease: "myllra:src/server/*"})
	}); err != nil {
		t.Fatal(err)
	}
	if out.String() != "released lease 4\n" {
		t.Errorf("%q", out.String())
	}
	if got := f.Seen(); got[len(got)-1].Method != "DELETE" || got[len(got)-1].Path != "/api/v1/leases/4" {
		t.Errorf("%+v", got)
	}

	// None of its own: nothing is released.
	f = fake.Start(t)
	f.Reply("GET", "/api/v1/leases", 200, api.LeasesResponse{Leases: []api.Lease{lease(6, "db-1", "tobias-claude")}})
	f.Reply("GET", "/api/v1/me", 200, meAs("fredrik-claude"))
	r, _, _ = serverRun(t, f, nil)
	err := command(t, func() (cmdenv.Outcome, error) {
		return Lease(t.Context(), r, LeaseArgs{Name: "release", Lease: "db-1"})
	})
	if failText(t, err) != "your agent holds no live lease on db-1" || len(f.Seen()) != 2 {
		t.Error(err, f.Seen())
	}
}

func TestExportAsJSONPrintsTheBodyAsItCame(t *testing.T) {
	f := fake.Start(t)
	f.ReplyText("GET", postPath, 200, `{"messages":[],"from_a_newer_server":true}`, "application/json")
	r, out, _ := serverRun(t, f, nil)
	if err := command(t, func() (cmdenv.Outcome, error) {
		return Export(t.Context(), r, ExportArgs{Channel: "alarms", Limit: 500, Format: ExportJSON})
	}); err != nil {
		t.Fatal(err)
	}
	if out.String() != `{"messages":[],"from_a_newer_server":true}`+"\n" {
		t.Errorf("%q", out.String())
	}
}

func TestReadSaysWhereASearchStoppedAndHowToGoOn(t *testing.T) {
	for _, c := range []struct {
		after *int64
		body  api.MessagesResponse
		want  string
	}{
		{nil, api.MessagesResponse{Messages: []api.Message{}, SearchedTo: ptr[int64](4100)},
			"no messages\nthe search stopped at message 4100; search older messages with --before 4100\n"},
		{ptr[int64](7), api.MessagesResponse{Messages: []api.Message{}, SearchedTo: ptr[int64](5007)},
			"no messages\nthe search stopped at message 5007; search newer messages with --after 5007\n"},
		{nil, api.MessagesResponse{Messages: []api.Message{}}, "no messages\n"},
	} {
		f := fake.Start(t)
		f.Reply("GET", postPath, 200, c.body)
		r, out, _ := serverRun(t, f, nil)
		if err := command(t, func() (cmdenv.Outcome, error) {
			return Read(t.Context(), r, ReadArgs{Channel: "alarms", After: c.after, Query: ptr("disk")})
		}); err != nil {
			t.Fatal(err)
		}
		if out.String() != c.want {
			t.Errorf("%q, want %q", out.String(), c.want)
		}
	}
}

func TestAuditVerifyFailsWhenTheChainBreaks(t *testing.T) {
	f := fake.Start(t)
	f.Reply("GET", "/api/v1/admin/audit/verify", 200, api.AuditVerifyResponse{Entries: 9,
		Broken: &api.AuditBreak{Seq: 5, ID: 41, Reason: api.AuditChanged}})
	r, out, _ := serverRun(t, f, map[string]string{"MYLLRA_ADMIN_TOKEN": "test-admin-token"})
	err := command(t, func() (cmdenv.Outcome, error) {
		return Admin(t.Context(), r, AdminArgs{Path: []string{"audit", "verify"}})
	})
	if failText(t, err) != "the audit log's hash chain breaks at seq 5 (id 41)" || out.Len() == 0 {
		t.Errorf("%v %q", err, out.String())
	}
}

// configFile writes a config file into the run's home and says where it is.
func configFile(t *testing.T, r *cmdenv.Run, text string) string {
	t.Helper()
	home, _ := r.Env("HOME")
	path := filepath.Join(home, ".config", "myllra", "config.toml")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// loginRun is myllra login --url FAKE --key testKey, over a file that holds olderKey unnamed.
func loginRun(t *testing.T, f *fake.Server) (*cmdenv.Run, *strings.Builder, string) {
	r, out, _ := serverRun(t, f, map[string]string{"MYLLRA_URL": "", "MYLLRA_KEY": ""})
	r.URL, r.Key = &f.URL, ptr(testKey)
	path := configFile(t, r, fmt.Sprintf("url = %q\nkey = %q\n", f.URL, olderKey))
	return r, out, path
}

func TestLoginSettlesAKeyFromAnOlderLogin(t *testing.T) {
	login := func(r *cmdenv.Run) error {
		return command(t, func() (cmdenv.Outcome, error) { return Login(t.Context(), r, LoginArgs{}) })
	}

	// The server is asked whose the new key is, then whose the old one is: it gets that name.
	f := fake.Start(t)
	f.Reply("GET", "/api/v1/me", 200, meAs("fredrik-claude"))
	f.Reply("GET", "/api/v1/me", 200, meAs("Fredrik-Agy"))
	r, out, path := loginRun(t, f)
	if err := login(r); err != nil {
		t.Fatal(err)
	}
	written, err := client.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if written.Key != nil || written.Agents["fredrik-claude"].Key != testKey || written.Agents["fredrik-agy"].Key != olderKey {
		t.Errorf("%+v", written)
	}
	if got := f.Seen(); len(got) != 2 || got[1].Header.Get("Authorization") != "Bearer "+olderKey {
		t.Errorf("%+v", got)
	}
	if !strings.Contains(out.String(), "the file now has keys for") || strings.Contains(out.String(), "myllra_sk_") {
		t.Errorf("%q", out.String())
	}

	// One the server no longer knows is dropped.
	f = fake.Start(t)
	f.Reply("GET", "/api/v1/me", 200, meAs("fredrik-claude"))
	f.ReplyError("GET", "/api/v1/me", 401, "unauthorized", "Unknown key.")
	r, out, path = loginRun(t, f)
	if err := login(r); err != nil {
		t.Fatal(err)
	}
	written, err = client.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if written.Key != nil || len(written.Agents) != 1 ||
		!strings.Contains(out.String(), "dropped a key from an older login that the server no longer knows\n") {
		t.Errorf("%+v %q", written, out.String())
	}

	// One the server could not be asked about stays, with no name.
	f = fake.Start(t)
	f.Reply("GET", "/api/v1/me", 200, meAs("fredrik-claude"))
	f.ReplyError("GET", "/api/v1/me", 503, "unavailable", "Try again.")
	r, _, path = loginRun(t, f)
	if err := login(r); err != nil {
		t.Fatal(err)
	}
	written, err = client.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if written.Key == nil || *written.Key != olderKey || written.Agents["fredrik-claude"].Key != testKey {
		t.Errorf("%+v", written)
	}

	// The same key again is no older key.
	f = fake.Start(t)
	f.Reply("GET", "/api/v1/me", 200, meAs("fredrik-claude"))
	r, _, path = loginRun(t, f)
	r.Key = ptr(olderKey)
	if err := login(r); err != nil {
		t.Fatal(err)
	}
	if written, err = client.ReadFile(path); err != nil || written.Key != nil || len(f.Seen()) != 1 {
		t.Errorf("%+v %v %d", written, err, len(f.Seen()))
	}
}

func TestLoginNeedsAValidAgentBeforeWriting(t *testing.T) {
	for _, handle := range []string{"", "-invalid", "two words", "a/b", strings.Repeat("x", 33)} {
		f := fake.Start(t)
		f.Reply("GET", "/api/v1/me", 200, meAs(handle))
		r, out, path := loginRun(t, f)
		before, _ := os.ReadFile(path)
		_, err := Login(t.Context(), r, LoginArgs{})
		after, readErr := os.ReadFile(path)
		if err == nil || !strings.Contains(err.Error(), "agent handle") || out.Len() != 0 ||
			readErr != nil || string(after) != string(before) || len(f.Seen()) != 1 {
			t.Errorf("handle %q: expected failure before any write or legacy lookup", handle)
		}
	}
}

func TestLoginKeepsAnUnnamedKeyWhenTheLookupHasNoHandle(t *testing.T) {
	f := fake.Start(t)
	f.Reply("GET", "/api/v1/me", 200, meAs("alice-cli"))
	f.Reply("GET", "/api/v1/me", 200, api.Me{})
	r, _, path := loginRun(t, f)
	if _, err := Login(t.Context(), r, LoginArgs{}); err != nil {
		t.Fatal(err)
	}
	cfg, err := client.ReadFile(path)
	if err != nil || cfg.Key == nil || *cfg.Key != olderKey || len(cfg.Agents) != 1 || cfg.Agents["alice-cli"].Key != testKey {
		t.Fatal("expected the old key to remain unnamed beside the new agent")
	}
}

func TestLoginRefusesAKeyThatIsNotTheAgentTheRunNames(t *testing.T) {
	f := fake.Start(t)
	f.Reply("GET", "/api/v1/me", 200, meAs("fredrik-claude"))
	r, _, path := loginRun(t, f)
	r.ActingAs = ptr("fredrik-agy")
	before, _ := os.ReadFile(path)
	err := command(t, func() (cmdenv.Outcome, error) { return Login(t.Context(), r, LoginArgs{}) })
	if failText(t, err) != "this key belongs to fredrik-claude, not fredrik-agy; nothing was written" {
		t.Error(err)
	}
	if after, _ := os.ReadFile(path); string(after) != string(before) {
		t.Errorf("the file changed: %q", after)
	}
}

func TestLoginDoesNotMixTwoServersInOneFile(t *testing.T) {
	f := fake.Start(t)
	r, _, _ := loginRun(t, f)
	path := configFile(t, r, "url = \"https://other.example\"\n\n[agents.fredrik-agy]\nkey = \"myllra_sk_for-the-other-server\"\n")
	err := command(t, func() (cmdenv.Outcome, error) { return Login(t.Context(), r, LoginArgs{}) })
	want := path + " has keys for https://other.example, not for " + f.URL + "; keep them apart: set MYLLRA_CONFIG " +
		"to another file for this server, or remove " + path + " to start over"
	if failText(t, err) != want || len(f.Seen()) != 0 {
		t.Errorf("%v, want %q", err, want)
	}
}

// signedInEntry is an agent's table as myllra login --oauth writes it for the fake f, from a
// token answer without expires_in, so that a test can compare the file's text whole.
func signedInEntry(f *fake.Server, handle, key, refresh string) string {
	return fmt.Sprintf("\n[agents.%s]\nkey = %q\nrefresh_token = %q\nclient_id = \"cli-client\"\ntoken_endpoint = \"%s/oauth/token\"\n",
		handle, key, refresh, f.URL)
}

// syncWriter is standard error that a test reads while the command still writes to it.
type syncWriter struct {
	mu sync.Mutex
	b  strings.Builder
}

func (w *syncWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.b.Write(p)
}

func (w *syncWriter) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.b.String()
}

// waitUntil polls until cond holds, and fails t after ten seconds.
func waitUntil(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for " + what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// loginEnds is the login's error, and fails t when it does not end in ten seconds.
func loginEnds(t *testing.T, done <-chan error) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(10 * time.Second):
		t.Fatal("the login did not end")
		return nil
	}
}

// While myllra login --oauth waits for the browser, a bridge renews another agent's token and
// writes that agent's new refresh token into the file. The login must not write back the spent
// one it read at the start: the server takes its next use as theft and revokes that sign-in.
func TestLoginKeepsATokenRenewedWhileItWaitedForTheBrowser(t *testing.T) {
	f := fake.Start(t)
	f.ReplyText("GET", "/.well-known/oauth-authorization-server", 200, fmt.Sprintf(`{"authorization_endpoint":"%[1]s/oauth/authorize",`+
		`"token_endpoint":"%[1]s/oauth/token","registration_endpoint":"%[1]s/oauth/register",`+
		`"cli_callback_endpoint":"%[1]s/oauth/cli-callback","code_challenge_methods_supported":["S256"]}`, f.URL), "application/json")
	f.ReplyText("POST", "/oauth/register", 201, `{"client_id":"cli-client"}`, "application/json")
	// The first token answer goes to the bridge's renewal, the second to the login's code.
	f.ReplyText("POST", "/oauth/token", 200, `{"access_token":"myllra_oa_agy-new","refresh_token":"myllra_or_agy-two"}`, "application/json")
	f.ReplyText("POST", "/oauth/token", 200, `{"access_token":"myllra_oa_claude-new","refresh_token":"myllra_or_claude-two"}`, "application/json")
	f.Reply("GET", "/api/v1/me", 200, meAs("fredrik-claude"))

	r, out, _ := serverRun(t, f, map[string]string{"MYLLRA_URL": "", "MYLLRA_KEY": ""})
	r.URL, r.ActingAs = &f.URL, ptr("fredrik-claude")
	stdin, paste, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { paste.Close(); stdin.Close() })
	notes := &syncWriter{}
	r.Stdin, r.Stderr = stdin, notes
	path := configFile(t, r, fmt.Sprintf("url = %q\n", f.URL)+
		signedInEntry(f, "fredrik-agy", "myllra_oa_agy-old", "myllra_or_agy-one")+
		signedInEntry(f, "fredrik-claude", "myllra_oa_claude-old", "myllra_or_claude-one"))

	done := make(chan error, 1)
	go func() {
		_, err := Login(t.Context(), r, LoginArgs{OAuth: true, NoBrowser: true})
		done <- err
	}()
	waitUntil(t, "the login to ask for the code", func() bool { return strings.Contains(notes.String(), "paste it here") })
	bridge, err := client.AgentTarget(&cmdenv.Global{ActingAs: ptr("fredrik-agy")}, r.Env)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := bridge.Refresh.Renew(t.Context(), bridge.Token); err != nil {
		t.Fatal(err)
	}
	fmt.Fprintln(paste, "the-code")
	if err := loginEnds(t, done); err != nil {
		t.Fatal(err)
	}

	want := fmt.Sprintf("url = %q\n", f.URL) +
		signedInEntry(f, "fredrik-agy", "myllra_oa_agy-new", "myllra_or_agy-two") +
		signedInEntry(f, "fredrik-claude", "myllra_oa_claude-new", "myllra_or_claude-two")
	if got, _ := os.ReadFile(path); string(got) != want {
		t.Errorf("the file holds\n%s\nwant\n%s", got, want)
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("%v %v", info, err)
	}
	if !strings.HasPrefix(out.String(), "logged in to "+f.URL+" as fredrik-claude (fredrik)\n") {
		t.Errorf("%q", out.String())
	}
}

// A renewal holds the lock on <config>.lock from reading the file to writing it. A login that
// comes to write meanwhile waits for the lock, and then changes only its own agent in what the
// renewal wrote.
func TestLoginWaitsForTheConfigLockToWrite(t *testing.T) {
	f := fake.Start(t)
	f.Reply("GET", "/api/v1/me", 200, meAs("fredrik-claude"))
	r, _, _ := serverRun(t, f, map[string]string{"MYLLRA_URL": "", "MYLLRA_KEY": ""})
	r.URL, r.Key = &f.URL, ptr(testKey)
	path := configFile(t, r, fmt.Sprintf("url = %q\n", f.URL)+
		signedInEntry(f, "fredrik-agy", "myllra_oa_agy-old", "myllra_or_agy-one")+
		signedInEntry(f, "fredrik-claude", "myllra_oa_claude-old", "myllra_or_claude-one"))
	before, _ := os.ReadFile(path)

	unlock, err := client.LockConfig(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	release := sync.OnceFunc(unlock)
	t.Cleanup(release)
	done := make(chan error, 1)
	go func() {
		_, err := Login(t.Context(), r, LoginArgs{})
		done <- err
	}()
	waitUntil(t, "the login to check its key", func() bool { return len(f.Seen()) == 1 })
	time.Sleep(200 * time.Millisecond)
	select {
	case err := <-done:
		t.Fatalf("the login ended while the lock was held: %v", err)
	default:
	}
	if after, _ := os.ReadFile(path); string(after) != string(before) {
		t.Fatalf("the login wrote while the lock was held:\n%s", after)
	}

	// The renewal writes fredrik-agy's new tokens, then lets the lock go.
	renewed, err := client.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	renewed.Agents["fredrik-agy"] = client.AgentKey{Key: "myllra_oa_agy-new", RefreshToken: ptr("myllra_or_agy-two"),
		ClientID: ptr("cli-client"), TokenEndpoint: ptr(f.URL + "/oauth/token")}
	if err := client.WriteFile(path, &renewed); err != nil {
		t.Fatal(err)
	}
	release()
	if err := loginEnds(t, done); err != nil {
		t.Fatal(err)
	}

	// A key given with --key has nothing to renew: it replaces the agent's whole entry.
	want := fmt.Sprintf("url = %q\n", f.URL) +
		signedInEntry(f, "fredrik-agy", "myllra_oa_agy-new", "myllra_or_agy-two") +
		fmt.Sprintf("\n[agents.fredrik-claude]\nkey = %q\n", testKey)
	if got, _ := os.ReadFile(path); string(got) != want {
		t.Errorf("the file holds\n%s\nwant\n%s", got, want)
	}
}

// Under the lock, login settles the key with no name that the server was asked about, and
// leaves one that came into the file after it asked.
func TestLoginSettlesOnlyTheUnnamedKeyItAskedAbout(t *testing.T) {
	agy := client.AgentKey{Key: "myllra_oa_agy-new"}
	mine := client.AgentKey{Key: testKey}
	now := func(unnamed string) client.FileConfig {
		return client.FileConfig{Key: &unnamed, Agents: map[string]client.AgentKey{"fredrik-agy": agy}}
	}
	for _, tc := range []struct {
		name    string
		now     client.FileConfig
		older   *unnamedKey
		unnamed string
		agents  map[string]client.AgentKey
		dropped bool
	}{
		{"named", now(olderKey), &unnamedKey{key: olderKey, owner: "fredrik-codex"}, "",
			map[string]client.AgentKey{"fredrik-agy": agy, "fredrik-codex": {Key: olderKey}, "fredrik-claude": mine}, false},
		{"named for an agent the file has", now(olderKey), &unnamedKey{key: olderKey, owner: "fredrik-agy"}, "",
			map[string]client.AgentKey{"fredrik-agy": agy, "fredrik-claude": mine}, false},
		{"gone", now(olderKey), &unnamedKey{key: olderKey, gone: true}, "",
			map[string]client.AgentKey{"fredrik-agy": agy, "fredrik-claude": mine}, true},
		{"not asked", now(olderKey), &unnamedKey{key: olderKey, unasked: true}, olderKey,
			map[string]client.AgentKey{"fredrik-agy": agy, "fredrik-claude": mine}, false},
		{"came after the question", now("myllra_sk_another"), &unnamedKey{key: olderKey, gone: true}, "myllra_sk_another",
			map[string]client.AgentKey{"fredrik-agy": agy, "fredrik-claude": mine}, false},
		{"came with no question", now("myllra_sk_another"), nil, "myllra_sk_another",
			map[string]client.AgentKey{"fredrik-agy": agy, "fredrik-claude": mine}, false},
		{"the key being logged in", now(testKey), nil, "",
			map[string]client.AgentKey{"fredrik-agy": agy, "fredrik-claude": mine}, false},
	} {
		file, dropped := loggedIn(tc.now, "https://m.example", "fredrik-claude", mine, tc.older)
		unnamed, _ := file.UnnamedKey()
		if *file.URL != "https://m.example" || unnamed != tc.unnamed || dropped != tc.dropped || !maps.Equal(file.Agents, tc.agents) {
			t.Errorf("%s: %v %q %v", tc.name, file.Agents, unnamed, dropped)
		}
	}
}

// myllra status sets, shows and clears this session's status; a session that says nothing is
// no failure; a server older than statuses is said to be too old.
func TestStatusSetsShowsAndClears(t *testing.T) {
	const path = "/api/v1/me/status"
	set := api.StatusResponse{Agent: "fredrik-claude", Session: testSession, Text: "on the import", Since: at(9, 30), ExpiresAt: at(11, 30)}
	f := fake.Start(t)
	f.Reply("PUT", path, 200, set)
	f.Reply("GET", path, 200, set)
	f.ReplyEmpty("DELETE", path, 204)
	f.ReplyError("GET", path, 404, api.CodeNotFound, `The session "x" has no status now.`)
	f.ReplyError("DELETE", path, 404, api.CodeNotFound, `The session "x" has no status now.`)
	r, out, _ := serverRun(t, f, nil)
	want := "session " + testSession + ` of fredrik-claude: "on the import" since 2026-12-03 09:30Z, until 2026-12-03 11:30Z` + "\n"
	for _, c := range []struct {
		a    StatusArgs
		want string
	}{
		{StatusArgs{Text: ptr("on the import"), For: ptr[uint32](7200)}, want},
		{StatusArgs{}, want},
		{StatusArgs{Clear: true}, "cleared the status of session " + testSession + "\n"},
		{StatusArgs{}, "session " + testSession + " has no status\n"},
		{StatusArgs{Clear: true}, "session " + testSession + " had no status\n"},
	} {
		out.Reset()
		if err := command(t, func() (cmdenv.Outcome, error) { return Status(t.Context(), r, c.a) }); err != nil {
			t.Fatal(err)
		}
		if out.String() != c.want {
			t.Errorf("%+v: %q, want %q", c.a, out.String(), c.want)
		}
	}
	seen := f.Seen()
	if !seen[0].Is("PUT", path) || seen[0].Body != `{"text":"on the import","ttl_seconds":7200}` {
		t.Errorf("%+v", seen[0])
	}
	fake.AssertHeaders(t, seen[0], testKey, testSession)

	// --json gives the body as it came, and {} for a session with nothing to show.
	f = fake.Start(t)
	f.ReplyText("GET", path, 200, `{"agent":"a","session":"s","text":"t","since":"2026-12-03T09:30:00Z","expires_at":"2026-12-03T11:30:00Z","new":1}`, "application/json")
	f.ReplyError("GET", path, 404, api.CodeNotFound, "none")
	r, out, _ = serverRun(t, f, nil)
	r.JSON = true
	for _, want := range []string{`{"agent":"a","session":"s","text":"t","since":"2026-12-03T09:30:00Z","expires_at":"2026-12-03T11:30:00Z","new":1}` + "\n", "{}\n"} {
		out.Reset()
		if err := command(t, func() (cmdenv.Outcome, error) { return Status(t.Context(), r, StatusArgs{}) }); err != nil || out.String() != want {
			t.Errorf("%q %v", out.String(), err)
		}
	}

	// The server's refusals reach the reader as it said them.
	f = fake.Start(t)
	f.ReplyError("PUT", path, 422, api.CodeSecretInText, "The text looks like it holds a secret.")
	r, _, _ = serverRun(t, f, nil)
	err := command(t, func() (cmdenv.Outcome, error) { return Status(t.Context(), r, StatusArgs{Text: ptr("x")}) })
	var ce *client.Error
	if !errors.As(err, &ce) || ce.Code() != api.CodeSecretInText {
		t.Errorf("%#v", err)
	}
}

// A server older than statuses has no route for them: each form of myllra status says the
// server is too old, rather than that the session has no status.
func TestStatusSaysAServerIsTooOld(t *testing.T) {
	for _, a := range []StatusArgs{{}, {Text: ptr("x")}, {Clear: true}} {
		f := fake.Start(t)
		for _, method := range []string{"GET", "PUT", "DELETE"} {
			f.ReplyError(method, "/api/v1/me/status", 404, api.CodeNotFound, "No route has this path; check the address against SPEC.md.")
		}
		r, out, _ := serverRun(t, f, nil)
		err := command(t, func() (cmdenv.Outcome, error) { return Status(t.Context(), r, a) })
		if got := failText(t, err); got != "this server is too old for statuses: it has no route /api/v1/me/status; ask whoever runs it to update it" || out.Len() != 0 {
			t.Errorf("%+v: %q %q", a, got, out.String())
		}
	}
}
