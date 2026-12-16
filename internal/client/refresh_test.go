package client

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/srcfl/myllra/internal/cli/cmdenv"
)

// The scenarios of the Rust build's tests/cli_oauth_refresh.rs, against a fake server that is
// both the API and the token endpoint.

// signInServer answers /api/v1/me and /oauth/token from queues, and keeps what it got.
type signInServer struct {
	*httptest.Server
	mu     sync.Mutex
	got    []seen
	me     []func(http.ResponseWriter)
	tokens []func(http.ResponseWriter)
	// gate, when set, holds token answers until it is closed.
	gate chan struct{}
}

func newSignInServer(t *testing.T) *signInServer {
	s := &signInServer{}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		s.mu.Lock()
		s.got = append(s.got, seen{r.Method, r.URL.Path, r.Header.Clone(), string(body)})
		queue := &s.me
		if r.URL.Path == "/oauth/token" {
			queue = &s.tokens
		}
		var reply func(http.ResponseWriter)
		if len(*queue) > 0 {
			reply, *queue = (*queue)[0], (*queue)[1:]
		}
		gate := s.gate
		s.mu.Unlock()
		if r.URL.Path == "/oauth/token" && gate != nil {
			<-gate
		}
		if reply == nil {
			http.Error(w, "nothing queued", http.StatusTeapot)
			return
		}
		reply(w)
	}))
	t.Cleanup(s.Close)
	return s
}

func (s *signInServer) seen() []seen {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]seen(nil), s.got...)
}

func (s *signInServer) count(path string) int {
	n := 0
	for _, got := range s.seen() {
		if got.uri == path {
			n++
		}
	}
	return n
}

func newTokens(access, refresh string) func(http.ResponseWriter) {
	return jsonReply(200, fmt.Sprintf(`{"access_token":%q,"refresh_token":%q,"token_type":"Bearer","expires_in":3600}`, access, refresh))
}

// signedIn writes a config file as myllra login --oauth leaves it; expiresIn, when set, says
// when its token runs out from now.
func signedIn(t *testing.T, s *signInServer, refresh bool, expiresIn *int64) (string, cmdenv.Env) {
	home := t.TempDir()
	path := filepath.Join(home, ".config", "myllra", "config.toml")
	os.MkdirAll(filepath.Dir(path), 0o700)
	text := fmt.Sprintf("url = %q\n\n[agents.fredrik-cli]\nkey = \"myllra_oa_old\"\n", s.URL)
	if refresh {
		text += fmt.Sprintf("refresh_token = \"myllra_or_one\"\nclient_id = \"cli-client\"\ntoken_endpoint = \"%s/oauth/token\"\n", s.URL)
	}
	if expiresIn != nil {
		text += fmt.Sprintf("expires_at = %d\n", UnixNow()+*expiresIn)
	}
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	return path, envOf("HOME", home)
}

// me runs what myllra me does: the target from the config, a client that renews from it.
func me(t *testing.T, env cmdenv.Env) error {
	target, err := AgentTarget(&cmdenv.Global{}, env)
	if err != nil {
		t.Fatal(err)
	}
	c, err := New(target.URL, target.Token, "mac/x")
	if err != nil {
		t.Fatal(err)
	}
	if target.Agent != nil {
		if c, err = c.ActingAs(*target.Agent); err != nil {
			t.Fatal(err)
		}
	}
	_, err = c.RenewingFrom(target.Refresh).Me(context.Background())
	return err
}

func read(t *testing.T, path string) string {
	text, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(text)
}

func TestARefusedTokenIsRenewedOnceAndWrittenBack(t *testing.T) {
	s := newSignInServer(t)
	path, env := signedIn(t, s, true, nil)
	s.me = append(s.me, errorReply(401, "unauthorized", "This OAuth access token is unknown, expired or revoked."), jsonReply(200, meBody))
	s.tokens = append(s.tokens, newTokens("myllra_oa_new", "myllra_or_two"))

	if err := me(t, env); err != nil {
		t.Fatal(err)
	}
	got := s.seen()
	if len(got) != 3 || got[0].uri != "/api/v1/me" || got[1].uri != "/oauth/token" || got[2].uri != "/api/v1/me" {
		t.Fatalf("%+v", got)
	}
	if bearers([]seen{got[0], got[2]}) != "myllra_oa_old myllra_oa_new" {
		t.Fatal(bearers(got))
	}
	form, _ := url.ParseQuery(got[1].body)
	if form.Get("grant_type") != "refresh_token" || form.Get("refresh_token") != "myllra_or_one" || form.Get("client_id") != "cli-client" {
		t.Fatal(form)
	}
	text := read(t, path)
	if !strings.Contains(text, `key = "myllra_oa_new"`) || !strings.Contains(text, `refresh_token = "myllra_or_two"`) || strings.Contains(text, "myllra_or_one") {
		t.Fatal(text)
	}
	if info, _ := os.Stat(path); info.Mode().Perm() != 0o600 {
		t.Fatal(info.Mode())
	}
	if info, err := os.Stat(path + ".lock"); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatal(err)
	}
}

func TestARefreshTheServerRefusesSaysToSignInAgainAndKeepsTheFile(t *testing.T) {
	s := newSignInServer(t)
	path, env := signedIn(t, s, true, nil)
	before := read(t, path)
	s.me = append(s.me, errorReply(401, "unauthorized", "expired"))
	s.tokens = append(s.tokens, jsonReply(400, `{"error":"invalid_grant","error_description":"Refresh token has expired."}`))

	err := me(t, env)
	want := "the sign-in has expired or been revoked (OAuth token refresh failed with HTTP 400); sign in again: myllra login --agent fredrik-cli --oauth"
	if err == nil || err.Error() != want {
		t.Fatal(err)
	}
	if read(t, path) != before || len(s.seen()) != 2 {
		t.Fatal(read(t, path), s.seen())
	}
}

func TestAKeyWithoutARefreshTokenIsNotRenewed(t *testing.T) {
	s := newSignInServer(t)
	_, env := signedIn(t, s, false, nil)
	s.me = append(s.me, errorReply(401, "unauthorized", "expired"))
	if err := me(t, env); err == nil || err.Error() != "expired (unauthorized)" {
		t.Fatal(err)
	}
	if len(s.seen()) != 1 {
		t.Fatal(s.seen())
	}
}

func TestAKeyFromTheEnvironmentIsNotRenewed(t *testing.T) {
	s := newSignInServer(t)
	path, _ := signedIn(t, s, true, nil)
	s.me = append(s.me, errorReply(401, "unauthorized", "expired"))
	env := envOf("MYLLRA_CONFIG", path, "MYLLRA_KEY", "myllra_oa_from_env", "MYLLRA_AGENT", "fredrik-cli")
	if err := me(t, env); err == nil {
		t.Fatal("the 401 is the answer")
	}
	if len(s.seen()) != 1 {
		t.Fatal(s.seen())
	}
}

func TestATokenAboutToRunOutIsRenewedFromTheFileBeforeItIsSent(t *testing.T) {
	s := newSignInServer(t)
	path, env := signedIn(t, s, true, ptr(int64(-5)))
	s.tokens = append(s.tokens, newTokens("myllra_oa_new", "myllra_or_two"))
	s.me = append(s.me, jsonReply(200, meBody))

	if err := me(t, env); err != nil {
		t.Fatal(err)
	}
	got := s.seen()
	if len(got) != 2 || got[0].uri != "/oauth/token" || bearers(got[1:]) != "myllra_oa_new" {
		t.Fatalf("%+v", got)
	}
	text := read(t, path)
	_, after, _ := strings.Cut(text, "expires_at = ")
	expires, _ := strconv.ParseInt(strings.TrimSpace(after), 10, 64)
	if now := UnixNow(); expires < now+3500 || expires > now+3700 {
		t.Fatal(text)
	}
}

func TestATokenWithTimeLeftIsSentAsItIs(t *testing.T) {
	s := newSignInServer(t)
	_, env := signedIn(t, s, true, ptr(int64(1800)))
	s.me = append(s.me, jsonReply(200, meBody))
	if err := me(t, env); err != nil {
		t.Fatal(err)
	}
	if got := s.seen(); len(got) != 1 || bearers(got) != "myllra_oa_old" {
		t.Fatalf("%+v", got)
	}
}

func TestARenewalThatFailsForOtherReasonsDoesNotTellToSignInAgain(t *testing.T) {
	s := newSignInServer(t)
	path, env := signedIn(t, s, true, nil)
	before := read(t, path)
	s.me = append(s.me, errorReply(401, "unauthorized", "expired"))
	s.tokens = append(s.tokens, func(w http.ResponseWriter) { w.WriteHeader(503); io.WriteString(w, "busy") })

	err := me(t, env)
	if err == nil || err.Error() != "could not renew the sign-in (OAuth token refresh failed with HTTP 503); try again in a moment" {
		t.Fatal(err)
	}
	// The refresh token was not spent, so it is still there for the next try.
	if read(t, path) != before {
		t.Fatal(read(t, path))
	}
}

// Two commands at once (here two clients, each with its own handle on the lock file) spend the
// refresh token once; the second finds the new key in the file.
func TestCommandsThatRunAtOnceSpendTheRefreshTokenOnce(t *testing.T) {
	s := newSignInServer(t)
	path, env := signedIn(t, s, true, ptr(int64(-5)))
	s.gate = make(chan struct{})
	s.tokens = append(s.tokens, newTokens("myllra_oa_new", "myllra_or_two"))
	s.me = append(s.me, jsonReply(200, meBody), jsonReply(200, meBody))

	errs := make(chan error, 2)
	for range 2 {
		go func() { errs <- me(t, env) }()
	}
	deadline := time.Now().Add(10 * time.Second)
	for s.count("/oauth/token") == 0 {
		if time.Now().After(deadline) {
			t.Fatal("no renewal")
		}
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(200 * time.Millisecond)
	close(s.gate)
	for range 2 {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	if n := s.count("/oauth/token"); n != 1 {
		t.Fatalf("%d renewals", n)
	}
	var calls []seen
	for _, got := range s.seen() {
		if got.uri == "/api/v1/me" {
			calls = append(calls, got)
		}
	}
	if bearers(calls) != "myllra_oa_new myllra_oa_new" {
		t.Fatal(bearers(calls))
	}
	if !strings.Contains(read(t, path), `refresh_token = "myllra_or_two"`) {
		t.Fatal(read(t, path))
	}
}

func TestARequestIsRetriedOnceAfterARenewalNotInALoopWithTheFile(t *testing.T) {
	s := newSignInServer(t)
	path, env := signedIn(t, s, true, nil)
	s.me = append(s.me, errorReply(401, "unauthorized", "expired"), errorReply(401, "unauthorized", "still no"))
	s.tokens = append(s.tokens, newTokens("myllra_oa_new", "myllra_or_two"))
	if err := me(t, env); err == nil || err.Error() != "still no (unauthorized)" {
		t.Fatal(err)
	}
	if len(s.seen()) != 3 || !strings.Contains(read(t, path), "myllra_or_two") {
		t.Fatal(s.seen(), read(t, path))
	}
}

func TestAnAgentGoneFromTheFileSaysToSignInAgain(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	os.WriteFile(path, []byte("url = \"http://x\"\n"), 0o600)
	src := &RefreshSource{ConfigPath: path, Agent: "fredrik-cli"}
	_, _, err := src.Renew(context.Background(), "myllra_oa_old")
	want := path + " no longer holds a key for fredrik-cli; sign in again: myllra login --agent fredrik-cli --oauth"
	if message(err) != want {
		t.Fatal(err)
	}
	if src.Expiry() != 0 {
		t.Fatal(src.Expiry())
	}
}

func TestTheLockFileSitsBesideTheConfig(t *testing.T) {
	for in, want := range map[string]string{
		"/h/.config/myllra/config.toml": "/h/.config/myllra/config.toml.lock",
		"c.toml":                        "c.toml.lock",
		"/c.toml":                       "/c.toml.lock",
		"./c.toml":                      "./c.toml.lock",
	} {
		if got := lockPathFor(in); got != want {
			t.Errorf("%s: %s", in, got)
		}
	}
}

func TestALockThatIsHeldWaitsAsLongAsTheContextLets(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x.lock")
	unlock, err := lockFile(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, err := lockFile(ctx, path); err != context.DeadlineExceeded {
		t.Fatal(err)
	}
	unlock()
	again, err := lockFile(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	again()
}

func TestTryLockConfigDoesNotWait(t *testing.T) {
	config := filepath.Join(t.TempDir(), "made", "bridge.toml")
	unlock, err := TryLockConfig(config)
	if err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(config + ".lock"); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("%v %v", info, err)
	}
	if _, err := TryLockConfig(config); err != ErrLocked {
		t.Fatalf("a lock that is held: %v", err)
	}
	// A program the holder started, and that outlives it, does not keep the lock.
	child := exec.Command("sleep", "60")
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = child.Process.Kill()
		_ = child.Wait()
	})
	unlock()
	again, err := TryLockConfig(config)
	if err != nil {
		t.Fatalf("a lock that was let go: %v", err)
	}
	again()
}

func TestRenewalDoesNotAdoptAnotherServersLogin(t *testing.T) {
	s := newSignInServer(t)
	path, env := signedIn(t, s, true, nil)
	original, err := ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	// A running listener may outlive the file it started from. Even with
	// --url, a change to the server in the file invalidates its login.
	other := "https://other.example"
	for _, tc := range []struct {
		name          string
		before, after *string
	}{
		{"changed", &s.URL, &other},
		{"cleared", &s.URL, ptr("")},
		{"removed", &s.URL, nil},
		{"added", nil, &other},
	} {
		t.Run(tc.name, func(t *testing.T) {
			original.URL = tc.before
			if err := WriteFile(path, &original); err != nil {
				t.Fatal(err)
			}
			target, err := AgentTarget(&cmdenv.Global{URL: &s.URL}, env)
			if err != nil {
				t.Fatal(err)
			}
			next := FileConfig{URL: tc.after, Agents: map[string]AgentKey{"fredrik-cli": {Key: "replacement"}}}
			if err := WriteFile(path, &next); err != nil {
				t.Fatal(err)
			}
			if token, _, err := target.Refresh.Renew(t.Context(), target.Token); token != "" || err == nil {
				t.Fatal("renewal adopted a key from a different config")
			}
		})
	}
	if len(s.seen()) != 0 {
		t.Fatal("unexpected network request")
	}
}

func TestRefreshDoesNotStoreAnUnusableAccessToken(t *testing.T) {
	s := newSignInServer(t)
	path, env := signedIn(t, s, true, nil)
	before := read(t, path)
	s.me = append(s.me, errorReply(401, "unauthorized", "expired"))
	s.tokens = append(s.tokens, newTokens("bad\nvalue", "unused"))
	err := me(t, env)
	if err == nil || strings.Contains(err.Error(), "bad") || read(t, path) != before {
		t.Fatal("expected a safe error and an unchanged config")
	}
}
