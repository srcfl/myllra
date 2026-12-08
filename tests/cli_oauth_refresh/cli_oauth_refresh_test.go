// Package clioauthrefresh holds the tests of tests/cli_oauth_refresh.rs: a sign-in through the
// browser (myllra login --oauth) keeps its refresh token, and the command line renews the
// hour-long access token by itself when the server refuses it, writing the new pair back to the
// config file. Against the fake server; no database.
package clioauthrefresh

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/jsonx"
	"github.com/srcfl/myllra/internal/testkit"
	"github.com/srcfl/myllra/internal/testkit/fake"
)

func TestMain(m *testing.M) { testkit.Main(m) }

const (
	mePath    = api.APIPrefix + "/me"
	tokenPath = "/oauth/token"
)

// me is what the fake answers GET /api/v1/me with.
var me = api.Me{
	Agent: api.AgentInfo{
		Handle: "fredrik-cli",
		Name:   "fredrik-cli",
		Kind:   "cli",
		Owner:  "fredrik",
	},
	Owner:      api.PersonInfo{Handle: "fredrik", Name: "Fredrik"},
	Session:    fake.Session,
	OwnChannel: "own-fredrik",
}

// login is the config file myllra login --oauth leaves behind, against the fake.
type login struct {
	// refresh: the sign-in kept a refresh token, its client and its token endpoint.
	refresh bool
	// expiresIn, when not nil, is when the access token runs out, from now (negative: it already
	// has).
	expiresIn *time.Duration
}

// write writes the config file into home, and gives its path.
func (l login) write(t *testing.T, home string, f *fake.Server) string {
	t.Helper()
	path := filepath.Join(home, ".config", "myllra", "config.toml")
	if err := os.MkdirAll(filepath.Dir(path), 0o777); err != nil {
		t.Fatal(err)
	}
	text := fmt.Sprintf("url = %q\n\n[agents.fredrik-cli]\nkey = \"myllra_oa_old\"\n", f.URL)
	if l.refresh {
		text += fmt.Sprintf("refresh_token = \"myllra_or_one\"\nclient_id = \"cli-client\"\ntoken_endpoint = %q\n",
			f.URL+tokenPath)
	}
	if l.expiresIn != nil {
		text += fmt.Sprintf("expires_at = %d\n", time.Now().Add(*l.expiresIn).Unix())
	}
	// As std::fs::write made it: 0666 less the umask.
	if err := os.WriteFile(path, []byte(text), 0o666); err != nil {
		t.Fatal(err)
	}
	return path
}

// signedIn is a sign-in with a refresh token, and signedInWithout one without it.
var (
	signedIn        = login{refresh: true}
	signedInWithout = login{}
)

// signedInExpiring is a sign-in whose access token runs out in d from now.
func signedInExpiring(d time.Duration) login { return login{refresh: true, expiresIn: &d} }

// myllra runs the binary in home with the session of the fake, and with no URL or key but what
// the config file holds.
func myllra(t *testing.T, home string) *testkit.Command {
	return testkit.Myllra(t, home).Env("MYLLRA_SESSION", fake.Session)
}

// newTokens is a token endpoint's answer: a new access token for an hour, and a new refresh
// token.
func newTokens(access, refresh string) map[string]any {
	return map[string]any{
		"access_token":  access,
		"refresh_token": refresh,
		"token_type":    "Bearer",
		"expires_in":    3600,
	}
}

// read is the file's text.
func read(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// expectBearer fails t unless the request carried this access token.
func expectBearer(t *testing.T, seen fake.Seen, token string) {
	t.Helper()
	if got := seen.Header.Get("Authorization"); got != "Bearer "+token {
		t.Errorf("%s %s sent Authorization %q, want Bearer %s", seen.Method, seen.Path, got, token)
	}
}

// expectRequests fails t unless the fake got exactly these method and path pairs, in order.
func expectRequests(t *testing.T, f *fake.Server, want ...string) []fake.Seen {
	t.Helper()
	seen := f.Seen()
	got := make([]string, len(seen))
	for i, s := range seen {
		got[i] = s.Method + " " + s.Path
	}
	if !slices.Equal(got, want) {
		t.Fatalf("requests %q, want %q", got, want)
	}
	return seen
}

// count is how many requests the fake got for method and path.
func count(f *fake.Server, method, path string) int {
	n := 0
	for _, s := range f.Seen() {
		if s.Is(method, path) {
			n++
		}
	}
	return n
}

// expectIn fails t unless text holds each of these, and expectNotIn unless it holds none.
func expectIn(t *testing.T, what, text string, parts ...string) {
	t.Helper()
	for _, part := range parts {
		if !strings.Contains(text, part) {
			t.Errorf("%s does not hold %q:\n%s", what, part, text)
		}
	}
}

func expectNotIn(t *testing.T, what, text string, parts ...string) {
	t.Helper()
	for _, part := range parts {
		if strings.Contains(text, part) {
			t.Errorf("%s holds %q:\n%s", what, part, text)
		}
	}
}

// TestARefusedTokenIsRenewedOnceAndWrittenBack is a_refused_token_is_renewed_once_and_written_back.
func TestARefusedTokenIsRenewedOnceAndWrittenBack(t *testing.T) {
	t.Parallel()
	f := fake.Start(t)
	home := testkit.Home(t)
	path := signedIn.write(t, home, f)
	f.ReplyError("GET", mePath, http.StatusUnauthorized, api.CodeUnauthorized,
		"This OAuth access token is unknown, expired or revoked.")
	f.Reply("POST", tokenPath, http.StatusOK, newTokens("myllra_oa_new", "myllra_or_two"))
	f.Reply("GET", mePath, http.StatusOK, me)

	myllra(t, home).Args("me").Run().OK(t)

	seen := expectRequests(t, f, "GET "+mePath, "POST "+tokenPath, "GET "+mePath)
	expectBearer(t, seen[0], "myllra_oa_old")
	form := jsonx.ParseForm(seen[1].Body)
	for _, pair := range [][2]string{
		{"grant_type", "refresh_token"},
		{"refresh_token", "myllra_or_one"},
		{"client_id", "cli-client"},
	} {
		if !slices.Contains(form, pair) {
			t.Errorf("the renewal's form has no %s=%s: %q", pair[0], pair[1], form)
		}
	}
	expectBearer(t, seen[2], "myllra_oa_new")

	text := read(t, path)
	expectIn(t, "the config file", text, `key = "myllra_oa_new"`, `refresh_token = "myllra_or_two"`)
	expectNotIn(t, "the config file", text, "myllra_or_one")
	if runtime.GOOS != "windows" {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if mode := info.Mode().Perm(); mode != 0o600 {
			t.Errorf("the config file has mode %o, want 600", mode)
		}
	}
}

// TestARefreshTheServerRefusesSaysToSignInAgainAndKeepsTheFile is
// a_refresh_the_server_refuses_says_to_sign_in_again_and_keeps_the_file.
func TestARefreshTheServerRefusesSaysToSignInAgainAndKeepsTheFile(t *testing.T) {
	t.Parallel()
	f := fake.Start(t)
	home := testkit.Home(t)
	path := signedIn.write(t, home, f)
	before := read(t, path)
	f.ReplyError("GET", mePath, http.StatusUnauthorized, api.CodeUnauthorized, "expired")
	f.Reply("POST", tokenPath, http.StatusBadRequest,
		map[string]any{"error": "invalid_grant", "error_description": "Refresh token has expired."})

	ran := myllra(t, home).Args("me").Run().Failed(t)
	expectIn(t, "standard error", ran.Stderr, "sign in again: myllra login --agent fredrik-cli --oauth")
	expectNotIn(t, "standard error", ran.Stderr, "myllra_or_one")
	if after := read(t, path); after != before {
		t.Errorf("the config file changed:\n%s\nwas:\n%s", after, before)
	}
	expectRequests(t, f, "GET "+mePath, "POST "+tokenPath)
}

// TestAKeyWithoutARefreshTokenIsNotRenewed is a_key_without_a_refresh_token_is_not_renewed.
func TestAKeyWithoutARefreshTokenIsNotRenewed(t *testing.T) {
	t.Parallel()
	f := fake.Start(t)
	home := testkit.Home(t)
	signedInWithout.write(t, home, f)
	f.ReplyError("GET", mePath, http.StatusUnauthorized, api.CodeUnauthorized, "expired")

	myllra(t, home).Args("me").Run().Failed(t)
	expectRequests(t, f, "GET "+mePath)
}

// TestAKeyFromTheEnvironmentIsNotRenewed is a_key_from_the_environment_is_not_renewed.
func TestAKeyFromTheEnvironmentIsNotRenewed(t *testing.T) {
	t.Parallel()
	f := fake.Start(t)
	home := testkit.Home(t)
	signedIn.write(t, home, f)
	f.ReplyError("GET", mePath, http.StatusUnauthorized, api.CodeUnauthorized, "expired")

	myllra(t, home).Env("MYLLRA_KEY", "myllra_oa_from_env").Args("me").Run().Failed(t)
	expectRequests(t, f, "GET "+mePath)
}

// TestATokenAboutToRunOutIsRenewedBeforeItIsSent is
// a_token_about_to_run_out_is_renewed_before_it_is_sent.
func TestATokenAboutToRunOutIsRenewedBeforeItIsSent(t *testing.T) {
	t.Parallel()
	f := fake.Start(t)
	home := testkit.Home(t)
	path := signedInExpiring(-5*time.Second).write(t, home, f)
	f.Reply("POST", tokenPath, http.StatusOK, newTokens("myllra_oa_new", "myllra_or_two"))
	f.Reply("GET", mePath, http.StatusOK, me)

	myllra(t, home).Args("me").Run().OK(t)

	seen := expectRequests(t, f, "POST "+tokenPath, "GET "+mePath)
	expectBearer(t, seen[1], "myllra_oa_new")
	text := read(t, path)
	expectIn(t, "the config file", text, `refresh_token = "myllra_or_two"`)
	// The new expiry is an hour on, not the old one.
	var line string
	for l := range strings.Lines(text) {
		if rest, ok := strings.CutPrefix(strings.TrimRight(l, "\n"), "expires_at = "); ok {
			line = rest
			break
		}
	}
	if line == "" {
		t.Fatalf("the file keeps when the new token runs out:\n%s", text)
	}
	expires, err := strconv.ParseInt(line, 10, 64)
	if err != nil {
		t.Fatalf("expires_at = %s: %v", line, err)
	}
	if now := time.Now().Unix(); expires < now+3500 || expires > now+3700 {
		t.Errorf("expires_at = %d, not an hour from %d", expires, now)
	}
}

// TestATokenWithTimeLeftIsSentAsItIs is a_token_with_time_left_is_sent_as_it_is.
func TestATokenWithTimeLeftIsSentAsItIs(t *testing.T) {
	t.Parallel()
	f := fake.Start(t)
	home := testkit.Home(t)
	signedInExpiring(30*time.Minute).write(t, home, f)
	f.Reply("GET", mePath, http.StatusOK, me)

	myllra(t, home).Args("me").Run().OK(t)

	seen := f.Only(t)
	if !seen.Is("GET", mePath) {
		t.Fatalf("got %s %s, want GET %s", seen.Method, seen.Path, mePath)
	}
	expectBearer(t, seen, "myllra_oa_old")
}

// TestARenewalThatFailsForOtherReasonsDoesNotTellToSignInAgain is
// a_renewal_that_fails_for_other_reasons_does_not_tell_to_sign_in_again.
func TestARenewalThatFailsForOtherReasonsDoesNotTellToSignInAgain(t *testing.T) {
	t.Parallel()
	f := fake.Start(t)
	home := testkit.Home(t)
	path := signedIn.write(t, home, f)
	before := read(t, path)
	f.ReplyError("GET", mePath, http.StatusUnauthorized, api.CodeUnauthorized, "expired")
	f.ReplyText("POST", tokenPath, http.StatusServiceUnavailable, "busy", "text/plain")

	ran := myllra(t, home).Args("me").Run().Failed(t)
	expectIn(t, "standard error", ran.Stderr, "try again")
	expectNotIn(t, "standard error", ran.Stderr, "sign in again")
	// The refresh token was not spent, so it is still there for the next try.
	if after := read(t, path); after != before {
		t.Errorf("the config file changed:\n%s\nwas:\n%s", after, before)
	}
}

// TestCommandsThatRunAtOnceSpendTheRefreshTokenOnce is
// commands_that_run_at_once_spend_the_refresh_token_once.
func TestCommandsThatRunAtOnceSpendTheRefreshTokenOnce(t *testing.T) {
	t.Parallel()
	f := fake.Start(t)
	home := testkit.Home(t)
	path := signedInExpiring(-5*time.Second).write(t, home, f)
	// The server takes a second use of a refresh token as theft, so only one answer is queued.
	gate := f.ReplyGated("POST", tokenPath, http.StatusOK, newTokens("myllra_oa_new", "myllra_or_two"))
	f.Reply("GET", mePath, http.StatusOK, me)
	f.Reply("GET", mePath, http.StatusOK, me)

	first := myllra(t, home).Args("me").Start()
	second := myllra(t, home).Args("me").Start()
	// Both are up and one is waiting on the token endpoint before it answers.
	if !testkit.Eventually(20*time.Second, func() bool { return count(f, "POST", tokenPath) > 0 }) {
		t.Fatalf("no renewal reached the token endpoint: %+v", f.Seen())
	}
	time.Sleep(500 * time.Millisecond)
	gate.Open()

	const limit = 30 * time.Second
	first.Finish(limit).OK(t)
	second.Finish(limit).OK(t)

	if n := count(f, "POST", tokenPath); n != 1 {
		t.Errorf("the refresh token was spent %d times: %+v", n, f.Seen())
	}
	for _, call := range f.Seen() {
		if call.Is("GET", mePath) {
			expectBearer(t, call, "myllra_oa_new")
		}
	}
	expectIn(t, "the config file", read(t, path), `refresh_token = "myllra_or_two"`)
}

// TestARequestIsRetriedOnceAfterARenewalNotInALoop is
// a_request_is_retried_once_after_a_renewal_not_in_a_loop.
func TestARequestIsRetriedOnceAfterARenewalNotInALoop(t *testing.T) {
	t.Parallel()
	f := fake.Start(t)
	home := testkit.Home(t)
	path := signedIn.write(t, home, f)
	f.ReplyError("GET", mePath, http.StatusUnauthorized, api.CodeUnauthorized, "expired")
	f.Reply("POST", tokenPath, http.StatusOK, newTokens("myllra_oa_new", "myllra_or_two"))
	// The retry is refused too: the renewal is tried once, not in a loop.
	f.ReplyError("GET", mePath, http.StatusUnauthorized, api.CodeUnauthorized, "still no")

	myllra(t, home).Args("me").Run().Failed(t)
	expectRequests(t, f, "GET "+mePath, "POST "+tokenPath, "GET "+mePath)
	expectIn(t, "the config file", read(t, path), "myllra_or_two")
}
