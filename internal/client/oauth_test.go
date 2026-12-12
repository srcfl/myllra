package client

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/srcfl/myllra/internal/cli/cmdenv"
)

func TestTheAuthorizeURLNamesTheAgentOnlyWhenTheRunDoes(t *testing.T) {
	query := func(agent *string) url.Values {
		u, err := buildAuthorizeURL("https://myllra.example.com/oauth/authorize", "myllra_cl_1",
			"http://127.0.0.1:4444/callback", "challenge", "state-1", "https://myllra.example.com", agent)
		if err != nil {
			t.Fatal(err)
		}
		return u.Query()
	}
	named := query(ptr("fredrik-claude"))
	if named.Get("requested_agent") != "fredrik-claude" || named.Get("resource") != "https://myllra.example.com" {
		t.Fatal(named)
	}
	if _, ok := query(nil)["requested_agent"]; ok {
		t.Fatal("no agent, no requested_agent")
	}
	u, _ := buildAuthorizeURL("https://h/authorize?x=1", "c", "http://127.0.0.1:1/callback", "ch", "st", "https://h", nil)
	want := "https://h/authorize?x=1&response_type=code&client_id=c&redirect_uri=http%3A%2F%2F127.0.0.1%3A1%2Fcallback" +
		"&code_challenge=ch&code_challenge_method=S256&state=st&scope=read+write+hooks+channels&resource=https%3A%2F%2Fh"
	if got := urlString(u); got != want {
		t.Fatalf("got  %s\nwant %s", got, want)
	}
}

func TestPKCES256MatchesRFC7636Example(t *testing.T) {
	if got := s256Challenge("dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk"); got != "E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM" {
		t.Fatal(got)
	}
}

func TestRandomVerifierHasExpectedLengthAndCharset(t *testing.T) {
	v := randomBase64URL(48)
	if len(v) != 64 || strings.Trim(v, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-_") != "" {
		t.Fatal(v)
	}
	if randomBase64URL(48) == v {
		t.Fatal("not random")
	}
}

func TestHTMLEscapingBlocksInjection(t *testing.T) {
	page := htmlPage("Err", "<script>alert('x')</script>")
	if strings.Contains(page, "<script>") || !strings.Contains(page, "&lt;script&gt;alert(&#39;x&#39;)") {
		t.Fatal(page)
	}
}

// callback starts waitForCallback on a new listener and returns its address and result.
func callback(t *testing.T, state string) (string, <-chan [2]string) {
	listener, err := net.ListenTCP("tcp", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	done := make(chan [2]string, 1)
	go func() {
		code, err := waitForCallback(context.Background(), listener, state, 5*time.Second)
		done <- [2]string{code, message(err)}
	}()
	return listener.Addr().String(), done
}

func httpGet(t *testing.T, target string) (int, string) {
	t.Helper()
	resp, err := (&http.Client{Timeout: 3 * time.Second}).Get(target)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(body)
}

func TestCallbackIgnoresFaviconAndRejectsStateMismatch(t *testing.T) {
	addr, done := callback(t, "expected-state")
	if status, _ := httpGet(t, "http://"+addr+"/favicon.ico"); status != 404 {
		t.Fatal(status)
	}
	status, body := httpGet(t, "http://"+addr+"/callback?code=auth-code-123&state=expected-state")
	if status != 200 || !strings.Contains(body, "Signed in to Myllra") {
		t.Fatal(status, body)
	}
	if got := <-done; got != [2]string{"auth-code-123", ""} {
		t.Fatal(got)
	}

	addr, done = callback(t, "expected-state")
	if status, _ := httpGet(t, "http://"+addr+"/callback?code=c&state=wrong"); status != 400 {
		t.Fatal(status)
	}
	if got := <-done; got[1] != "OAuth state mismatch; please retry login" {
		t.Fatal(got)
	}
}

func TestCallbackIgnoresIncompleteAndOversizedRequests(t *testing.T) {
	for _, end := range []string{"", strings.Repeat("x", maxCallbackBytes) + "\r\n\r\n"} {
		addr, done := callback(t, "s")
		conn, err := net.Dial("tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
		fmt.Fprint(conn, "GET /callback?code=partial&state=s HTTP/1.1\r\nHost: "+end)
		conn.(*net.TCPConn).CloseWrite()
		_, _ = io.Copy(io.Discard, conn)
		conn.Close()
		if status, _ := httpGet(t, "http://"+addr+"/callback?code=complete&state=s"); status != 200 {
			t.Fatal("the complete callback was refused")
		}
		if result := <-done; result != [2]string{"complete", ""} {
			t.Fatal("login accepted a partial callback")
		}
	}
}

func TestCallbackDeadlineIncludesAnIdleConnection(t *testing.T) {
	listener, _, err := bindLoopbackListener()
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	conn, err := net.Dial("tcp", listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	_, err = waitForCallback(ctx, listener, "s", 100*time.Millisecond)
	if ctx.Err() != nil || message(err) != "timed out waiting for browser OAuth callback" {
		t.Fatal("the accepted connection outlived the callback deadline")
	}
}

func TestCallbackReportsOAuthErrorParam(t *testing.T) {
	addr, done := callback(t, "s")
	status, body := httpGet(t, "http://"+addr+"/callback?error=access_denied&error_description=User%20cancelled")
	if status != 400 || !strings.Contains(body, "User cancelled") {
		t.Fatal(status, body)
	}
	if got := <-done; got[1] != "OAuth sign-in failed: User cancelled" {
		t.Fatal(got)
	}
}

func TestTheCallbackAnswersInRustsWords(t *testing.T) {
	addr, done := callback(t, "s")
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	fmt.Fprint(conn, "POST /callback HTTP/1.1\r\nHost: x\r\n\r\n")
	answer, _ := io.ReadAll(conn)
	conn.Close()
	body := htmlPage("Method Not Allowed", "Expected GET callback.")
	want := fmt.Sprintf("HTTP/1.1 405 Method Not Allowed\r\nContent-Type: text/html; charset=utf-8\r\nCache-Control: no-store\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s", len(body), body)
	if string(answer) != want {
		t.Fatalf("%q", answer)
	}
	httpGet(t, "http://"+addr+"/callback?code=c&state=s")
	<-done
}

func TestParseModeChoiceHandlesDefaultsAndAliases(t *testing.T) {
	for _, tc := range []struct {
		input      string
		def        bool
		remote, ok bool
	}{
		{"", false, false, true},
		{"", true, true, true},
		{"1", true, false, true},
		{"LOCAL", true, false, true},
		{"l", true, false, true},
		{"2", false, true, true},
		{"remote", false, true, true},
		{"SSH", false, true, true},
		{" r\n", false, true, true},
		{"3", false, false, false},
		{"foo", true, false, false},
	} {
		if remote, ok := parseModeChoice(tc.input, tc.def); remote != tc.remote || ok != tc.ok {
			t.Errorf("%q %v: %v %v", tc.input, tc.def, remote, ok)
		}
	}
}

func TestParsePastedCallbackHandlesCodeStateURLAndBareCode(t *testing.T) {
	ok := func(raw, want string) {
		t.Helper()
		if got, err := parsePastedCallback(raw, "expected-state"); err != nil || got != want {
			t.Errorf("%q: %q %v", raw, got, err)
		}
	}
	fails := func(raw, want string) {
		t.Helper()
		if _, err := parsePastedCallback(raw, "expected-state"); message(err) != want {
			t.Errorf("%q: %v", raw, err)
		}
	}
	ok("my-code#expected-state\n", "my-code")
	fails("my-code#wrong-state", "OAuth state mismatch; please retry login")
	ok("https://myllra.example.com/oauth/cli-callback?code=cb-1&state=expected-state", "cb-1")
	ok("http://127.0.0.1:54321/callback?code=cb-2&state=expected-state", "cb-2")
	ok("bare-code-123", "bare-code-123")
	fails("   ", "empty sign-in code")
	fails("bad code with spaces", "invalid sign-in code; paste the code or full callback URL")
	fails("bad?query=1", "invalid sign-in code; paste the code or full callback URL")
	fails("a b#expected-state", "invalid sign-in code format")
	fails("http://127.0.0.1:1/callback?state=expected-state", "OAuth callback did not include an authorization code")

	fails("http://127.0.0.1:54321/callback?error=access_denied&error_description=User%20cancelled", "OAuth sign-in failed: User cancelled")
}

func TestAPastedCodeWaitsForALineAndGivesUp(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	lines := newLineSource(r)
	defer lines.close()
	go fmt.Fprint(w, "\n  \ncode-1#s\n")
	if code, err := readPastedCode(context.Background(), lines, "s", 5*time.Second); err != nil || code != "code-1" {
		t.Fatal(code, err)
	}
	if _, err := readPastedCode(context.Background(), lines, "s", 50*time.Millisecond); message(err) != "timed out waiting for pasted OAuth code" {
		t.Fatal(err)
	}
	w.Close()
	if _, err := readPastedCode(context.Background(), lines, "s", 5*time.Second); message(err) != "stdin closed before an OAuth code was pasted" {
		t.Fatal(err)
	}
	if IsTerminal(r) || IsTerminal(strings.NewReader("")) {
		t.Fatal("a pipe is no terminal")
	}
}

// runFor is a command's streams for a test, with standard error safe to read while it runs.
type runFor struct {
	stdin  io.Reader
	stderr *strings.Builder
	mu     sync.Mutex
}

func (r *runFor) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.stderr.Write(p)
}

func (r *runFor) notes() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.stderr.String()
}

func (r *runFor) run() *cmdenv.Run {
	return &cmdenv.Run{Env: envOf(), Stdin: r.stdin, Stdout: io.Discard, Stderr: r}
}

// oauthServer is a fake authorization server: metadata, registration and the token endpoint.
func oauthServer(t *testing.T, token func(w http.ResponseWriter, form url.Values)) *fake {
	f := &fake{}
	f.Server = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		f.mu.Lock()
		f.got = append(f.got, seen{r.Method, r.RequestURI, r.Header.Clone(), string(body)})
		f.mu.Unlock()
		switch r.URL.Path {
		case "/.well-known/oauth-authorization-server":
			fmt.Fprintf(w, `{"authorization_endpoint":"%[1]s/oauth/authorize","token_endpoint":"%[1]s/oauth/token",
				"registration_endpoint":"%[1]s/oauth/register","cli_callback_endpoint":"%[1]s/oauth/cli-callback",
				"code_challenge_methods_supported":["S256"]}`, f.URL)
		case "/oauth/register":
			w.WriteHeader(201)
			io.WriteString(w, `{"client_id":"cli-client"}`)
		case "/oauth/token":
			form, _ := url.ParseQuery(string(body))
			token(w, form)
		default:
			http.NotFound(w, r)
		}
	}))
	f.Start()
	t.Cleanup(f.Close)
	return f
}

func TestTokenRequestsSayWhatWentWrong(t *testing.T) {
	var status int
	var answer string
	f := oauthServer(t, func(w http.ResponseWriter, form url.Values) {
		w.WriteHeader(status)
		io.WriteString(w, answer)
	})
	endpoint := f.URL + "/oauth/token"
	for _, tc := range []struct {
		status  int
		answer  string
		want    string
		refused bool
	}{
		{400, `{"error":"invalid_grant"}`, "OAuth token refresh failed with HTTP 400", true},
		{401, ``, "OAuth token refresh failed with HTTP 401", true},
		{503, `busy`, "OAuth token refresh failed with HTTP 503", false},
		{200, `{"token_type":"Bearer"}`, "invalid OAuth token response: error decoding response body", false},
		{200, `{"access_token":" "}`, "OAuth token endpoint returned an empty access_token", false},
	} {
		status, answer = tc.status, tc.answer
		_, fail := refreshGrant(context.Background(), endpoint, "cli-client", "myllra_or_one")
		if fail == nil || fail.message != tc.want || fail.refused != tc.refused {
			t.Errorf("%d %s: %+v", tc.status, tc.answer, fail)
		}
	}
	status, answer = 200, `{"access_token":"myllra_oa_new","expires_in":3600}`
	tokens, fail := refreshGrant(context.Background(), endpoint, "cli-client", "myllra_or_one")
	if fail != nil || tokens.AccessToken != "myllra_oa_new" || *tokens.RefreshToken != "myllra_or_one" {
		t.Fatal(fail, tokens)
	}
	if *tokens.ExpiresAt < UnixNow()+3500 || *tokens.ExpiresAt > UnixNow()+3700 {
		t.Fatal(*tokens.ExpiresAt)
	}
	entry := tokens.AgentKey()
	if !entry.CanRefresh() || *entry.TokenEndpoint != endpoint || *entry.ClientID != "cli-client" {
		t.Fatal(entry)
	}
	last := f.seen()[len(f.seen())-1]
	if last.header.Get("Content-Type") != "application/x-www-form-urlencoded" || last.header.Get("User-Agent") != UserAgent ||
		last.body != "grant_type=refresh_token&refresh_token=myllra_or_one&client_id=cli-client" {
		t.Fatal(last)
	}

	listener, _ := net.Listen("tcp", "127.0.0.1:0")
	dead := "http://" + listener.Addr().String() + "/oauth/token"
	listener.Close()
	if _, fail := refreshGrant(context.Background(), dead, "c", "r"); fail == nil || fail.refused ||
		fail.message != "OAuth token refresh failed: error sending request for url ("+dead+")" {
		t.Fatal(fail)
	}
}

func TestALoginFromAnotherMachineTakesAPastedCode(t *testing.T) {
	var exchanged url.Values
	f := oauthServer(t, func(w http.ResponseWriter, form url.Values) {
		exchanged = form
		io.WriteString(w, `{"access_token":"myllra_oa_new","refresh_token":"myllra_or_one","expires_in":3600}`)
	})
	stdin, input, _ := os.Pipe()
	defer input.Close()
	var stderr strings.Builder
	run := &runFor{stdin: stdin, stderr: &stderr}
	errs := make(chan error, 1)
	var tokens *OAuthTokens
	go func() {
		var err error
		tokens, err = OAuthLogin(context.Background(), run.run(), f.URL+"/", LoginRemote, ptr("fredrik-cli"))
		errs <- err
	}()
	// The state is in the address the user is told to open.
	var state string
	for state == "" {
		time.Sleep(10 * time.Millisecond)
		for _, line := range strings.Split(run.notes(), "\n") {
			if u, err := url.Parse(line); err == nil && u.Query().Get("state") != "" {
				state = u.Query().Get("state")
				if u.Query().Get("redirect_uri") != f.URL+"/oauth/cli-callback" || u.Query().Get("requested_agent") != "fredrik-cli" {
					t.Error(line)
				}
			}
		}
	}
	fmt.Fprintf(input, "the-code#%s\n", state)
	if err := <-errs; err != nil {
		t.Fatal(err)
	}
	if tokens.AccessToken != "myllra_oa_new" || *tokens.RefreshToken != "myllra_or_one" || tokens.ClientID != "cli-client" ||
		tokens.TokenEndpoint != f.URL+"/oauth/token" {
		t.Fatal(tokens)
	}
	if exchanged.Get("grant_type") != "authorization_code" || exchanged.Get("code") != "the-code" ||
		exchanged.Get("redirect_uri") != f.URL+"/oauth/cli-callback" || len(exchanged.Get("code_verifier")) != 64 {
		t.Fatal(exchanged)
	}
	if !strings.HasPrefix(run.notes(), "Open this URL in your browser (on any device) to sign in:\n") {
		t.Fatal(run.notes())
	}
}

func TestALoginWithTheBrowserHereTakesTheCallback(t *testing.T) {
	f := oauthServer(t, func(w http.ResponseWriter, form url.Values) {
		io.WriteString(w, `{"access_token":"myllra_oa_new"}`)
	})
	opened := make(chan string, 1)
	defer func(old func(string)) { openBrowser = old }(openBrowser)
	openBrowser = func(u string) { opened <- u }
	run := &runFor{stdin: strings.NewReader(""), stderr: &strings.Builder{}}
	errs := make(chan error, 1)
	var tokens *OAuthTokens
	go func() {
		var err error
		tokens, err = OAuthLogin(context.Background(), run.run(), f.URL, LoginLocal, nil)
		errs <- err
	}()
	authorize, _ := url.Parse(<-opened)
	q := authorize.Query()
	if !strings.HasPrefix(q.Get("redirect_uri"), "http://127.0.0.1:") || q.Get("code_challenge_method") != "S256" {
		t.Fatal(q)
	}
	httpGet(t, q.Get("redirect_uri")+"?code=c1&state="+url.QueryEscape(q.Get("state")))
	if err := <-errs; err != nil {
		t.Fatal(err)
	}
	if tokens.AccessToken != "myllra_oa_new" || tokens.RefreshToken != nil || tokens.ExpiresAt != nil || tokens.AgentKey().CanRefresh() {
		t.Fatal(tokens)
	}
}

func TestALoginTheServerDoesNotOfferSaysSo(t *testing.T) {
	f := newFake(t, func(w http.ResponseWriter) { w.WriteHeader(404) })
	run := &runFor{stdin: strings.NewReader(""), stderr: &strings.Builder{}}
	_, err := OAuthLogin(context.Background(), run.run(), f.URL+"/", LoginRemote, nil)
	want := "OAuth login is not enabled on " + f.URL + " (metadata endpoint returned 404); pass --key or pipe a key instead"
	if message(err) != want {
		t.Fatal(err)
	}
}
