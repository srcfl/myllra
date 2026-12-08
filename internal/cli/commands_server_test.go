package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/cli/cmdenv"
	"github.com/srcfl/myllra/internal/client"
)

// The commands whose subtle part is a sequence of calls, against a fake server in the manner of
// tests/cli_support. They need the client unit, and skip until it is merged; tests/ holds the
// whole acceptance suite.

const (
	testKey     = "myllra_sk_test-key-for-the-cli"
	olderKey    = "myllra_sk_test-key-of-an-older-login"
	testSession = "test-host/cli"
)

// seen is a request the fake server got.
type seen struct {
	Method, Path string
	Header       http.Header
	Body         string
}

type canned struct {
	status      int
	body        string
	contentType string
}

// fake answers each method and path with the replies queued for it, in order, and 404 when none
// is left.
type fake struct {
	t       *testing.T
	srv     *httptest.Server
	mu      sync.Mutex
	replies map[string][]canned
	log     []seen
}

func startFake(t *testing.T) *fake {
	f := &fake{t: t, replies: map[string][]canned{}}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		f.mu.Lock()
		f.log = append(f.log, seen{Method: r.Method, Path: r.URL.Path, Header: r.Header.Clone(), Body: string(body)})
		key := r.Method + " " + r.URL.Path
		queue := f.replies[key]
		var c canned
		if len(queue) > 0 {
			c, f.replies[key] = queue[0], queue[1:]
		} else {
			c = canned{404, `{"error":{"code":"not_found","message":"Nothing here."}}`, "application/json"}
		}
		f.mu.Unlock()
		if c.contentType != "" {
			w.Header().Set("Content-Type", c.contentType)
		}
		w.WriteHeader(c.status)
		_, _ = io.WriteString(w, c.body)
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fake) queue(method, path string, c canned) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.replies[method+" "+path] = append(f.replies[method+" "+path], c)
}

func (f *fake) reply(method, path string, status int, v any) {
	b, err := json.Marshal(v)
	if err != nil {
		f.t.Fatal(err)
	}
	f.queue(method, path, canned{status, string(b), "application/json"})
}

func (f *fake) replyError(method, path string, status int, code, message string) {
	f.reply(method, path, status, api.ErrorBody{Error: api.ErrorDetail{Code: code, Message: message}})
}

func (f *fake) replyEmpty(method, path string, status int) {
	f.queue(method, path, canned{status: status})
}

func (f *fake) seen() []seen {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]seen(nil), f.log...)
}

// serverRun is a run against the fake server, with a home of its own and env added to it.
func serverRun(t *testing.T, f *fake, env map[string]string) (*cmdenv.Run, *strings.Builder, *strings.Builder) {
	vars := map[string]string{"HOME": t.TempDir(), "MYLLRA_URL": f.srv.URL, "MYLLRA_KEY": testKey,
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

// command runs a command, and skips the test while the client it needs is still a stub.
func command(t *testing.T, f func() (cmdenv.Outcome, error)) error {
	t.Helper()
	defer func() {
		if p := recover(); p != nil {
			if text, ok := p.(string); ok && strings.HasPrefix(text, "not ported") {
				t.Skip("needs the client unit:", text)
			}
			panic(p)
		}
	}()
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

func clientIDOf(t *testing.T, s seen) string {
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
	f := startFake(t)
	f.replyError("POST", postPath, 503, "unavailable", "The database is away.")
	f.reply("POST", postPath, 201, postReply(422))
	r, out, _ := serverRun(t, f, nil)
	if err := command(t, func() (cmdenv.Outcome, error) {
		return Post(t.Context(), r, PostArgs{Channel: "alarms", Text: ptr("hi")})
	}); err != nil {
		t.Fatal(err)
	}
	if out.String() != "posted 422 in #alarms as tobias-claude\n" {
		t.Errorf("%q", out.String())
	}
	got := f.seen()
	if len(got) != 2 || clientIDOf(t, got[0]) != clientIDOf(t, got[1]) || got[0].Body != got[1].Body {
		t.Errorf("%+v", got)
	}
}

func TestPostGivesUpAfterOneRetry(t *testing.T) {
	shortRetryPause(t)
	f := startFake(t)
	f.replyError("POST", postPath, 503, "unavailable", "The database is away.")
	f.queue("POST", postPath, canned{502, "<html>bad gateway</html>", "text/html"})
	f.reply("POST", postPath, 201, postReply(423))
	r, out, _ := serverRun(t, f, nil)
	err := command(t, func() (cmdenv.Outcome, error) {
		return Post(t.Context(), r, PostArgs{Channel: "alarms", Text: ptr("hi")})
	})
	if statusOf(err) != 502 || out.Len() > 0 || len(f.seen()) != 2 {
		t.Errorf("%v %q %d", err, out.String(), len(f.seen()))
	}
}

func TestPostDoesNotRetryA4xx(t *testing.T) {
	shortRetryPause(t)
	f := startFake(t)
	f.replyError("POST", postPath, 422, "secret_in_text", "The text holds what looks like a GitHub token.")
	r, _, _ := serverRun(t, f, nil)
	err := command(t, func() (cmdenv.Outcome, error) {
		return Post(t.Context(), r, PostArgs{Channel: "alarms", Text: ptr("hi")})
	})
	if statusOf(err) != 422 || len(f.seen()) != 1 {
		t.Errorf("%v %d", err, len(f.seen()))
	}
}

func TestPostWithEmptyInputFailsBeforeSending(t *testing.T) {
	f := startFake(t)
	r, _, _ := serverRun(t, f, nil)
	r.Stdin = strings.NewReader("\n")
	err := command(t, func() (cmdenv.Outcome, error) { return Post(t.Context(), r, PostArgs{Channel: "alarms"}) })
	if failText(t, err) != "the text is empty" || len(f.seen()) != 0 {
		t.Error(err, f.seen())
	}
}

func lease(id int64, resource, agent string) api.Lease {
	return api.Lease{ID: id, Resource: resource, Agent: agent, Owner: "fredrik", Session: testSession,
		TakenAt: at(10, 0), RenewedAt: at(10, 0), ExpiresAt: at(11, 0)}
}

// By resource, the CLI finds its own lease on exactly that resource.
func TestLeaseReleaseByResource(t *testing.T) {
	f := startFake(t)
	f.reply("GET", "/api/v1/leases", 200, api.LeasesResponse{Leases: []api.Lease{
		lease(6, "myllra:src/server/*", "tobias-claude"),
		lease(7, "myllra:src/server/**", "fredrik-claude"),
		lease(4, "myllra:src/server/*", "fredrik-claude"),
	}})
	f.reply("GET", "/api/v1/me", 200, meAs("fredrik-claude"))
	f.replyEmpty("DELETE", "/api/v1/leases/4", 204)
	r, out, _ := serverRun(t, f, nil)
	if err := command(t, func() (cmdenv.Outcome, error) {
		return Lease(t.Context(), r, LeaseArgs{Name: "rm", Lease: "myllra:src/server/*"})
	}); err != nil {
		t.Fatal(err)
	}
	if out.String() != "released lease 4\n" {
		t.Errorf("%q", out.String())
	}
	if got := f.seen(); got[len(got)-1].Method != "DELETE" || got[len(got)-1].Path != "/api/v1/leases/4" {
		t.Errorf("%+v", got)
	}

	// None of its own: nothing is released.
	f = startFake(t)
	f.reply("GET", "/api/v1/leases", 200, api.LeasesResponse{Leases: []api.Lease{lease(6, "db-1", "tobias-claude")}})
	f.reply("GET", "/api/v1/me", 200, meAs("fredrik-claude"))
	r, _, _ = serverRun(t, f, nil)
	err := command(t, func() (cmdenv.Outcome, error) {
		return Lease(t.Context(), r, LeaseArgs{Name: "release", Lease: "db-1"})
	})
	if failText(t, err) != "your agent holds no live lease on db-1" || len(f.seen()) != 2 {
		t.Error(err, f.seen())
	}
}

func TestExportAsJSONPrintsTheBodyAsItCame(t *testing.T) {
	f := startFake(t)
	f.queue("GET", postPath, canned{200, `{"messages":[],"from_a_newer_server":true}`, "application/json"})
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

func TestAuditVerifyFailsWhenTheChainBreaks(t *testing.T) {
	f := startFake(t)
	f.reply("GET", "/api/v1/admin/audit/verify", 200, api.AuditVerifyResponse{Entries: 9,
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
func loginRun(t *testing.T, f *fake) (*cmdenv.Run, *strings.Builder, string) {
	r, out, _ := serverRun(t, f, map[string]string{"MYLLRA_URL": "", "MYLLRA_KEY": ""})
	r.URL, r.Key = &f.srv.URL, ptr(testKey)
	path := configFile(t, r, fmt.Sprintf("url = %q\nkey = %q\n", f.srv.URL, olderKey))
	return r, out, path
}

func TestLoginSettlesAKeyFromAnOlderLogin(t *testing.T) {
	login := func(r *cmdenv.Run) error {
		return command(t, func() (cmdenv.Outcome, error) { return Login(t.Context(), r, LoginArgs{}) })
	}

	// The server is asked whose the new key is, then whose the old one is: it gets that name.
	f := startFake(t)
	f.reply("GET", "/api/v1/me", 200, meAs("fredrik-claude"))
	f.reply("GET", "/api/v1/me", 200, meAs("Fredrik-Agy"))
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
	if got := f.seen(); len(got) != 2 || got[1].Header.Get("Authorization") != "Bearer "+olderKey {
		t.Errorf("%+v", got)
	}
	if !strings.Contains(out.String(), "the file now has keys for") || strings.Contains(out.String(), "myllra_sk_") {
		t.Errorf("%q", out.String())
	}

	// One the server no longer knows is dropped.
	f = startFake(t)
	f.reply("GET", "/api/v1/me", 200, meAs("fredrik-claude"))
	f.replyError("GET", "/api/v1/me", 401, "unauthorized", "Unknown key.")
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
	f = startFake(t)
	f.reply("GET", "/api/v1/me", 200, meAs("fredrik-claude"))
	f.replyError("GET", "/api/v1/me", 503, "unavailable", "Try again.")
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
	f = startFake(t)
	f.reply("GET", "/api/v1/me", 200, meAs("fredrik-claude"))
	r, _, path = loginRun(t, f)
	r.Key = ptr(olderKey)
	if err := login(r); err != nil {
		t.Fatal(err)
	}
	if written, err = client.ReadFile(path); err != nil || written.Key != nil || len(f.seen()) != 1 {
		t.Errorf("%+v %v %d", written, err, len(f.seen()))
	}
}

func TestLoginRefusesAKeyThatIsNotTheAgentTheRunNames(t *testing.T) {
	f := startFake(t)
	f.reply("GET", "/api/v1/me", 200, meAs("fredrik-claude"))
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
	f := startFake(t)
	r, _, _ := loginRun(t, f)
	path := configFile(t, r, "url = \"https://other.example\"\n\n[agents.fredrik-agy]\nkey = \"myllra_sk_for-the-other-server\"\n")
	err := command(t, func() (cmdenv.Outcome, error) { return Login(t.Context(), r, LoginArgs{}) })
	want := path + " has keys for https://other.example, not for " + f.srv.URL + "; keep them apart: set MYLLRA_CONFIG " +
		"to another file for this server, or remove " + path + " to start over"
	if failText(t, err) != want || len(f.seen()) != 0 {
		t.Errorf("%v, want %q", err, want)
	}
}
