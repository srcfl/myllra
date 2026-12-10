// Package googleoauth holds the tests of tests/google_oauth.rs: the Google Workspace OAuth 2.1
// broker end to end, the portal where people look after their own agents, and which agent a
// sign-in acts as.
//
// Each test runs a server with the broker on against a Google of its own (google), drives it as
// a browser that follows no redirect (browser), and signs people in as an OAuth client (client).
// Rust's tests built each step by hand until the agent-choice tests brought a Broker; here every
// test uses the same steps.
package googleoauth

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/jsonx"
	"github.com/srcfl/myllra/internal/server"
	"github.com/srcfl/myllra/internal/testkit"
)

// domain is the Workspace domain every broker under test lets in.
const domain = "sourceful.energy"

// The addresses a sign-in may go back to.
const (
	// choiceRedirect is where claude.ai's custom connector comes back to.
	choiceRedirect = "https://claude.ai/api/mcp/auth_callback"
	// loopbackRedirect is where myllra login --oauth waits for its code on the person's own
	// machine.
	loopbackRedirect = "http://127.0.0.1:47123/callback"
	// cliCallback is the server's copy-code page, which myllra login --oauth --no-browser comes
	// back to.
	cliCallback = testkit.PublicURL + "/oauth/cli-callback"
)

var b64 = base64.RawURLEncoding

// ---- Google ----------------------------------------------------------------------------------

// google is the part of Google the server talks to: a token endpoint that trades each code the
// test registered for its ID token, once, and the JWKS that verifies those tokens. Google's own
// sign-in page is skipped: the test reads the state and nonce from the redirect to it, and comes
// back to /oauth/callback as Google would.
type google struct {
	issuer, authURL, tokenURL, jwksURL string

	key   *ecdsa.PrivateKey
	mu    sync.Mutex
	codes map[string]string // code → ID token
}

func startGoogle(t *testing.T) *google {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	g := &google{key: key, codes: map[string]string{}}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /jwks.json", g.serveJWKS)
	mux.HandleFunc("POST /token", g.serveToken)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	g.issuer = srv.URL
	g.authURL = srv.URL + "/o/oauth2/v2/auth"
	g.tokenURL = srv.URL + "/token"
	g.jwksURL = srv.URL + "/jwks.json"
	return g
}

func (g *google) serveJWKS(w http.ResponseWriter, _ *http.Request) {
	point, err := g.key.PublicKey.Bytes() // 0x04, then x and y
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"keys": []any{map[string]any{
		"kid": "google-k1",
		"kty": "EC",
		"use": "sig",
		"alg": "ES256",
		"crv": "P-256",
		"x":   b64.EncodeToString(point[1:33]),
		"y":   b64.EncodeToString(point[33:65]),
	}}})
}

func (g *google) serveToken(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	var code string
	for _, pair := range jsonx.ParseForm(string(body)) {
		if pair[0] == "code" {
			code = pair[1]
		}
	}
	g.mu.Lock()
	idToken, ok := g.codes[code]
	delete(g.codes, code)
	g.mu.Unlock()
	if !ok {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_grant"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"id_token": idToken})
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(jsonx.MustMarshal(body))
}

// who is the person Google says signed in.
type who struct {
	email string
	// name is left out of the ID token when it is "".
	name string
}

// signIn is Google signing w in for its client aud, in the flow of this nonce: it registers a
// code for the ID token that says so, and gives the code.
func (g *google) signIn(t *testing.T, aud, nonce string, w who) string {
	t.Helper()
	now := time.Now().Unix()
	claims := map[string]any{
		"iss":            g.issuer,
		"aud":            aud,
		"nonce":          nonce,
		"iat":            now,
		"exp":            now + 300,
		"email":          w.email,
		"email_verified": true,
	}
	if w.name != "" {
		claims["name"] = w.name
	}
	header := b64.EncodeToString(jsonx.MustMarshal(map[string]any{"alg": "ES256", "kid": "google-k1", "typ": "JWT"}))
	input := header + "." + b64.EncodeToString(jsonx.MustMarshal(claims))
	digest := sha256.Sum256([]byte(input))
	r, s, err := ecdsa.Sign(rand.Reader, g.key, digest[:])
	if err != nil {
		t.Fatal(err)
	}
	sig := make([]byte, 64)
	r.FillBytes(sig[:32])
	s.FillBytes(sig[32:])
	code := "g-code-" + nonce
	g.mu.Lock()
	g.codes[code] = input + "." + b64.EncodeToString(sig)
	g.mu.Unlock()
	return code
}

// ---- the browser -----------------------------------------------------------------------------

// pairs are a query or a form, in order; a name may come more than once.
type pairs [][2]string

// browser is a person's browser as the tests drive it: it follows no redirect, so a test sees
// each step, and sends the portal's session cookie once it has one. Queries and forms are
// written as reqwest wrote them.
type browser struct {
	api    *testkit.API
	cookie string
}

func (b browser) get(t *testing.T, path string, query pairs) testkit.Resp {
	t.Helper()
	if len(query) > 0 {
		path += "?" + jsonx.EncodeForm(query)
	}
	return b.send(t, b.api.Request(t, http.MethodGet, path, nil))
}

func (b browser) post(t *testing.T, path string, form pairs) testkit.Resp {
	t.Helper()
	req := b.api.Request(t, http.MethodPost, path, []byte(jsonx.EncodeForm(form)))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	return b.send(t, req)
}

func (b browser) send(t *testing.T, req *http.Request) testkit.Resp {
	t.Helper()
	if b.cookie != "" {
		req.Header.Set("Cookie", b.cookie)
	}
	return b.api.Do(t, req)
}

// location is where an answer sends the browser.
func location(t *testing.T, resp testkit.Resp) string {
	t.Helper()
	loc := resp.Header.Get("Location")
	if loc == "" {
		t.Fatalf("no Location in %s", resp)
	}
	return loc
}

// param is the first value of the query parameter name in the address u.
func param(t *testing.T, u, name string) (string, bool) {
	t.Helper()
	parsed, err := url.Parse(u)
	if err != nil {
		t.Fatalf("%s: %v", u, err)
	}
	for _, pair := range jsonx.ParseForm(parsed.RawQuery) {
		if pair[0] == name {
			return pair[1], true
		}
	}
	return "", false
}

// mustParam is param, failing t when the address has no such parameter.
func mustParam(t *testing.T, u, name string) string {
	t.Helper()
	v, ok := param(t, u, name)
	if !ok {
		t.Fatalf("no %s in %s", name, u)
	}
	return v
}

// between is the text between the first start and the end after it.
func between(t *testing.T, text, start, end string) string {
	t.Helper()
	_, rest, ok := strings.Cut(text, start)
	if ok {
		var found string
		if found, _, ok = strings.Cut(rest, end); ok {
			return found
		}
	}
	t.Fatalf("nothing between %q and %q in:\n%s", start, end, text)
	return ""
}

// csrfToken is the CSRF token of a page's form.
func csrfToken(t *testing.T, html string) string {
	t.Helper()
	return between(t, html, `name="csrf_token" value="`, `"`)
}

// ---- the server ------------------------------------------------------------------------------

// site is a server under test with the Google broker on, against a Google of its own.
type site struct {
	*testkit.Server
	google *google
	// googleClient is the server's client id at Google, the audience of its ID tokens.
	googleClient string
	// browser has no cookie.
	browser browser
}

// startSite starts a server whose broker lets Workspace accounts of domain in, making a person
// and an agent for one it does not know yet. It signs in at Google as googleClient, with secret
// as its client secret unless that is "". more changes the config further.
func startSite(t *testing.T, googleClient, secret string, more ...func(*server.Config)) *site {
	t.Helper()
	g := startGoogle(t)
	srv := testkit.Start(t, append([]func(*server.Config){func(c *server.Config) {
		c.GoogleClientID = &googleClient
		if secret != "" {
			c.GoogleClientSecret = &secret
		}
		c.GoogleAllowedDomains = []string{domain}
		c.GoogleAutoProvision = true
		c.GoogleIssuerURL = g.issuer
		c.GoogleAuthURL = g.authURL
		c.GoogleTokenURL = g.tokenURL
		c.GoogleJWKSURL = g.jwksURL
	}}, more...)...)
	return &site{Server: srv, google: g, googleClient: googleClient, browser: browser{api: srv.Anon().NoRedirects()}}
}

// viaGoogle takes a sign-in on from its redirect to Google: Google signs w in, with the flow's
// nonce, and sends the browser back to /oauth/callback with the flow's state. It gives the
// callback's answer.
func (s *site) viaGoogle(t *testing.T, toGoogle testkit.Resp, w who) testkit.Resp {
	t.Helper()
	loc := location(t, toGoogle.Expect(t, http.StatusFound))
	state := mustParam(t, loc, "state")
	code := s.google.signIn(t, s.googleClient, mustParam(t, loc, "nonce"), w)
	return s.browser.get(t, "/oauth/callback", pairs{{"code", code}, {"state", state}})
}

// logIn signs w in to the portal, from /portal/login through Google, and gives the callback's
// answer.
func (s *site) logIn(t *testing.T, w who) testkit.Resp {
	t.Helper()
	return s.viaGoogle(t, s.browser.get(t, "/portal/login", nil), w)
}

// session is a browser with the cookie a callback's answer set.
func (s *site) session(t *testing.T, callback testkit.Resp) browser {
	t.Helper()
	set := callback.Header.Get("Set-Cookie")
	if set == "" {
		t.Fatalf("no Set-Cookie in %s", callback)
	}
	pair, _, _ := strings.Cut(set, ";")
	b := s.browser
	b.cookie = pair
	return b
}

// me is GET /api/v1/me with this key or token, expecting 200.
func (s *site) me(t *testing.T, key string) api.Me {
	t.Helper()
	var me api.Me
	s.Agent(key).Get(t, "me").Expect(t, http.StatusOK).JSON(t, &me)
	return me
}

// agentOf is the agent these tokens act as.
func (s *site) agentOf(t *testing.T, tk tokens) string {
	t.Helper()
	return s.me(t, tk.AccessToken).Agent.Handle
}

// persons is GET /api/v1/admin/persons.
func (s *site) persons(t *testing.T) []api.PersonInfo {
	t.Helper()
	var who api.Who
	s.Admin().Get(t, "admin/persons").Expect(t, http.StatusOK).JSON(t, &who)
	return who.Persons
}

// exec runs SQL on the test database, for what the API does not offer.
func (s *site) exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	if _, err := s.DB.Pool.Exec(context.Background(), sql, args...); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
}

// rows counts the rows of a table.
func (s *site) rows(t *testing.T, table string) int64 {
	t.Helper()
	var n int64
	if err := s.DB.Pool.QueryRow(context.Background(), "select count(*) from "+table).Scan(&n); err != nil {
		t.Fatalf("count %s: %v", table, err)
	}
	return n
}

// used reports whether a client is marked as one that got a code, which the purge of unused
// clients never deletes.
func (s *site) used(t *testing.T, clientID string) bool {
	t.Helper()
	var used bool
	if err := s.DB.Pool.QueryRow(context.Background(),
		"select used_at is not null from oauth_clients where client_id = $1", clientID).Scan(&used); err != nil {
		t.Fatalf("client %s: %v", clientID, err)
	}
	return used
}

// codesIssued is how many authorization codes the broker has handed out.
func (s *site) codesIssued(t *testing.T) int64 {
	t.Helper()
	return s.rows(t, "oauth_codes")
}

// runOut makes the agent run out a minute ago.
func (s *site) runOut(t *testing.T, handle string) {
	t.Helper()
	s.exec(t, "update agents set expires_at = now() - interval '1 minute' where handle = $1", handle)
}

// choicesLogged is the oauth.agent_choice entries of the audit log, newest first.
func (s *site) choicesLogged(t *testing.T) []api.AuditEntry {
	t.Helper()
	var log api.AuditResponse
	s.Admin().Get(t, "admin/audit").Expect(t, http.StatusOK).JSON(t, &log)
	return slices.DeleteFunc(log.Entries, func(e api.AuditEntry) bool { return e.Action != "oauth.agent_choice" })
}

// choiceForm is what a choice page's form sends besides the agent: the page's one-time id and
// its CSRF token.
type choiceForm struct{ id, csrf string }

func choiceFormOf(t *testing.T, html string) choiceForm {
	t.Helper()
	return choiceForm{id: between(t, html, `name="choice" value="`, `"`), csrf: csrfToken(t, html)}
}

// pick posts a choice page's form with agent picked.
func (s *site) pick(t *testing.T, f choiceForm, agent string) testkit.Resp {
	t.Helper()
	return s.browser.post(t, "/oauth/choose", pairs{{"choice", f.id}, {"csrf_token", f.csrf}, {"agent", agent}})
}

// ---- the OAuth client ------------------------------------------------------------------------

// client is an OAuth client registered with the broker: the PKCE verifier it signs in with, the
// address a sign-in goes back to, and the state it sends along, none when "". A test changes
// them as it goes.
type client struct {
	s        *site
	id       string
	verifier string
	redirect string
	state    string
}

// register registers a public client that may come back to these addresses; its sign-ins go
// back to the first.
func (s *site) register(t *testing.T, name string, redirects ...string) *client {
	t.Helper()
	reg := s.Anon().Post(t, "/oauth/register", map[string]any{"client_name": name, "redirect_uris": redirects}).
		Expect(t, http.StatusCreated).Value(t)
	id, ok := reg.Get("client_id").AsString()
	if !ok {
		t.Fatalf("a registration answers with its client_id: %v", reg)
	}
	sameJSON(t, "token_endpoint_auth_method", reg.Get("token_endpoint_auth_method"), "none")
	return &client{s: s, id: id, redirect: redirects[0]}
}

// startBroker is a server with the Google broker on, and one client registered as claude.ai's
// custom connector, which cannot send parameters of its own, would be. The client may also come
// back to a loopback address or the copy-code page, as the command line does; its redirect says
// where a sign-in goes back to.
func startBroker(t *testing.T) *client {
	t.Helper()
	s := startSite(t, "google-choice-1", "google-choice-secret")
	c := s.register(t, "Claude", choiceRedirect, loopbackRedirect, cliCallback)
	c.verifier = strings.Repeat("w", 48)
	c.state = "claude-state"
	return c
}

// authorize is GET /oauth/authorize with the usual query and then extra; a pair of extra named
// as one of the usual ones takes its place.
func (c *client) authorize(t *testing.T, extra pairs) testkit.Resp {
	t.Helper()
	challenge := sha256.Sum256([]byte(c.verifier))
	query := pairs{
		{"response_type", "code"},
		{"client_id", c.id},
		{"redirect_uri", c.redirect},
		{"code_challenge", b64.EncodeToString(challenge[:])},
		{"code_challenge_method", "S256"},
	}
	if c.state != "" {
		query = append(query, [2]string{"state", c.state})
	}
	for _, pair := range extra {
		if i := slices.IndexFunc(query, func(q [2]string) bool { return q[0] == pair[0] }); i >= 0 {
			query[i] = pair
		} else {
			query = append(query, pair)
		}
	}
	return c.s.browser.get(t, "/oauth/authorize", query)
}

// signIn is a fresh sign-in of email through Google, with extra on the authorize query: the
// callback's answer.
func (c *client) signIn(t *testing.T, email string, extra pairs) testkit.Resp {
	t.Helper()
	return c.s.viaGoogle(t, c.authorize(t, extra), who{email: email})
}

// choicePage is the HTML of the page a sign-in with more than one agent to pick from shows.
func (c *client) choicePage(t *testing.T, email string) string {
	t.Helper()
	return string(c.signIn(t, email, nil).Expect(t, http.StatusOK).Body)
}

// backToClient is where an answer sends the browser, after checking it goes back to the client's
// address, with its state.
func (c *client) backToClient(t *testing.T, back testkit.Resp) string {
	t.Helper()
	to := location(t, back)
	if !strings.HasPrefix(to, c.redirect) {
		t.Fatalf("the sign-in goes back to %s, not to %s", to, c.redirect)
	}
	if state, ok := param(t, to, "state"); !ok || state != c.state {
		t.Fatalf("the sign-in goes back without the state %q: %s", c.state, to)
	}
	return to
}

// codeIn is the code in a redirect back to the client.
func (c *client) codeIn(t *testing.T, back testkit.Resp) string {
	t.Helper()
	return mustParam(t, c.backToClient(t, back), "code")
}

// refusedBack is an OAuth error sent back to the client's address (RFC 6749 §4.1.2.1), as a 302
// with the state and no code: its error and error_description.
func (c *client) refusedBack(t *testing.T, resp testkit.Resp) (code, description string) {
	t.Helper()
	to := c.backToClient(t, resp.Expect(t, http.StatusFound))
	if _, ok := param(t, to, "code"); ok {
		t.Fatalf("a refusal comes with a code: %s", to)
	}
	code, _ = param(t, to, "error")
	description, _ = param(t, to, "error_description")
	return code, description
}

// tokens is what /oauth/token gives.
type tokens struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	ExpiresIn    int64  `json:"expires_in"`
	Scope        string `json:"scope"`
}

// exchange is POST /oauth/token for code: the answer as it came.
func (c *client) exchange(t *testing.T, code string) testkit.Resp {
	t.Helper()
	return c.s.browser.post(t, "/oauth/token", pairs{
		{"grant_type", "authorization_code"},
		{"code", code},
		{"client_id", c.id},
		{"redirect_uri", c.redirect},
		{"code_verifier", c.verifier},
	})
}

// tokensFor trades the code in a redirect back to the client for tokens.
func (c *client) tokensFor(t *testing.T, back testkit.Resp) tokens {
	t.Helper()
	var got tokens
	c.exchange(t, c.codeIn(t, back)).Expect(t, http.StatusOK).JSON(t, &got)
	return got
}

// refresh is POST /oauth/token with a refresh token: the answer as it came.
func (c *client) refresh(t *testing.T, refreshToken string) testkit.Resp {
	t.Helper()
	return c.s.browser.post(t, "/oauth/token", pairs{
		{"grant_type", "refresh_token"},
		{"refresh_token", refreshToken},
		{"client_id", c.id},
	})
}

// renew trades the refresh token of tk for new tokens.
func (c *client) renew(t *testing.T, tk tokens) tokens {
	t.Helper()
	var got tokens
	c.refresh(t, tk.RefreshToken).Expect(t, http.StatusOK).JSON(t, &got)
	return got
}

// oauthError is an OAuth error answer: its status, error and error_description.
type oauthError struct {
	status      int
	code        string
	description string
}

func oauthErrorOf(t *testing.T, resp testkit.Resp) oauthError {
	t.Helper()
	body := resp.Value(t)
	code, _ := body.Get("error").AsString()
	description, _ := body.Get("error_description").AsString()
	return oauthError{resp.Status, code, description}
}

// expect fails t unless e has this status and error.
func (e oauthError) expect(t *testing.T, status int, code string) oauthError {
	t.Helper()
	if e.status != status || e.code != code {
		t.Fatalf("expected %d %s, got %d %s: %s", status, code, e.status, e.code, e.description)
	}
	return e
}

// ---- checks ----------------------------------------------------------------------------------

// sameJSON fails t unless got is want written as JSON.
func sameJSON(t *testing.T, what string, got jsonx.Value, want any) {
	t.Helper()
	if w := string(jsonx.MustMarshal(want)); got.String() != w {
		t.Errorf("%s: %s, want %s", what, got, w)
	}
}

// has fails t unless text holds each of parts, and lacks unless it holds none.
func has(t *testing.T, what, text string, parts ...string) {
	t.Helper()
	for _, part := range parts {
		if !strings.Contains(text, part) {
			t.Errorf("%s does not hold %q:\n%s", what, part, text)
		}
	}
}

func lacks(t *testing.T, what, text string, parts ...string) {
	t.Helper()
	for _, part := range parts {
		if strings.Contains(text, part) {
			t.Errorf("%s holds %q:\n%s", what, part, text)
		}
	}
}

// expectEqual fails t unless got is want.
func expectEqual[T comparable](t *testing.T, what string, got, want T) {
	t.Helper()
	if got != want {
		t.Errorf("%s: %v, want %v", what, got, want)
	}
}

// expectActor fails t unless the entry was done by the person handle.
func expectActor(t *testing.T, e api.AuditEntry, handle string) {
	t.Helper()
	if e.ActorType != "person" || e.ActorID == nil || *e.ActorID != handle {
		t.Errorf("entry %d is not by the person %s: %+v", e.ID, handle, e)
	}
}

// ---- the broker end to end -------------------------------------------------------------------

// TestGoogleOAuthBrokerFullPKCEFlowAndRefreshReuseDetection is
// google_oauth_broker_full_pkce_flow_and_refresh_reuse_detection.
func TestGoogleOAuthBrokerFullPKCEFlowAndRefreshReuseDetection(t *testing.T) {
	t.Parallel()
	s := startSite(t, "google-client-id-1", "google-client-secret-1")

	// 1. Metadata endpoints advertise Myllra itself as the authorization server.
	meta := s.Anon().Get(t, "/.well-known/oauth-authorization-server").Expect(t, http.StatusOK).Value(t)
	for field, want := range map[string]any{
		"issuer":                           testkit.PublicURL,
		"authorization_endpoint":           testkit.PublicURL + "/oauth/authorize",
		"token_endpoint":                   testkit.PublicURL + "/oauth/token",
		"registration_endpoint":            testkit.PublicURL + "/oauth/register",
		"code_challenge_methods_supported": []string{"S256"},
	} {
		sameJSON(t, field, meta.Get(field), want)
	}
	resource := s.Anon().Get(t, "/.well-known/oauth-protected-resource/mcp").Expect(t, http.StatusOK).Value(t)
	sameJSON(t, "authorization_servers", resource.Get("authorization_servers"), []string{testkit.PublicURL})

	// 2. Dynamic client registration rejects non-loopback http and accepts loopback http.
	s.Anon().Post(t, "/oauth/register", map[string]any{"client_name": "Bad", "redirect_uris": []string{"http://evil.example/cb"}}).
		Expect(t, http.StatusBadRequest)
	c := s.register(t, "Test CLI", "http://127.0.0.1:44444/callback")
	c.verifier = strings.Repeat("v", 48)

	// 3. /oauth/authorize rejects bad redirect_uri, bad PKCE method, and mismatched resource.
	c.authorize(t, pairs{{"redirect_uri", "http://127.0.0.1:44444/other"}}).Expect(t, http.StatusBadRequest)
	c.authorize(t, pairs{{"code_challenge_method", "plain"}}).Expect(t, http.StatusBadRequest)
	c.authorize(t, pairs{{"resource", "https://attacker.example/mcp"}}).Expect(t, http.StatusBadRequest)

	// 4. Valid /oauth/authorize redirects to Google with hd hint, account chooser, nonce, and state.
	c.state = "client-csrf-1"
	toGoogle := c.authorize(t, pairs{{"scope", "read write"}, {"resource", testkit.PublicURL + "/mcp"}}).
		Expect(t, http.StatusFound)
	loc := location(t, toGoogle)
	if !strings.HasPrefix(loc, s.google.authURL) {
		t.Errorf("the sign-in goes to %s, not to Google's %s", loc, s.google.authURL)
	}
	hd, _ := param(t, loc, "hd")
	expectEqual(t, "hd", hd, domain)
	// Google shows its account chooser, so a browser signed in to another account can pick this one.
	prompt, _ := param(t, loc, "prompt")
	expectEqual(t, "prompt", prompt, "select_account")

	// 5. Disallowed domain is rejected at /oauth/callback.
	s.viaGoogle(t, toGoogle, who{email: "outsider@gmail.com"}).Expect(t, http.StatusForbidden)

	// 6. Start a fresh flow and complete with valid Workspace identity -> auto-provision alice &
	// alice-mcp.
	c.state = "client-csrf-2"
	back := s.viaGoogle(t, c.authorize(t, pairs{{"scope", "read write"}}),
		who{email: "Alice.Smith@sourceful.energy", name: "Alice Smith"})
	code := c.codeIn(t, back.Expect(t, http.StatusFound))

	// 7. Exchange code for myllra_oa_ + myllra_or_ tokens; code is single-use.
	var first tokens
	c.exchange(t, code).Expect(t, http.StatusOK).JSON(t, &first)
	if !strings.HasPrefix(first.AccessToken, "myllra_oa_") || !strings.HasPrefix(first.RefreshToken, "myllra_or_") {
		t.Errorf("the tokens have the wrong prefixes: %+v", first)
	}
	expectEqual(t, "expires_in", first.ExpiresIn, 3600)
	expectEqual(t, "scope", first.Scope, "read write")
	c.exchange(t, code).Expect(t, http.StatusBadRequest)

	// 8. Access token works on REST & MCP and respects granted scopes (read/write, not
	// channels).
	me := s.me(t, first.AccessToken)
	expectEqual(t, "owner", me.Owner.Handle, "alice-smith")
	expectEqual(t, "agent", me.Agent.Handle, "alice-smith-mcp")
	s.Agent(first.AccessToken).Say(t, "own", "hello from brokered oauth")
	s.Agent(first.AccessToken).Post(t, "channels", map[string]any{"name": "forbidden-chan"}).
		ExpectError(t, http.StatusForbidden, api.CodeForbidden)
	called := s.Agent(first.AccessToken).Post(t, "/mcp", map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params":  map[string]any{"name": "who", "arguments": map[string]any{}},
	}).Expect(t, http.StatusOK).Value(t)
	sameJSON(t, "result.isError", called.Get("result").Get("isError"), false)

	// Static myllra_sk_ keys continue to work alongside brokered tokens.
	expectEqual(t, "the static key's agent", s.me(t, s.CreateKey(t, "alice-smith-mcp")).Agent.Handle, "alice-smith-mcp")

	// 9. Refresh token rotates and revokes the previous token; reusing the first revokes the
	// whole family. The first rotation sends JSON, which the token endpoint takes too.
	var second tokens
	s.browser.api.Post(t, "/oauth/token", map[string]any{
		"grant_type":    "refresh_token",
		"refresh_token": first.RefreshToken,
		"client_id":     c.id,
	}).Expect(t, http.StatusOK).JSON(t, &second)
	if second.AccessToken == first.AccessToken || second.RefreshToken == first.RefreshToken {
		t.Errorf("the rotation gave the same tokens again")
	}

	// The first access token is revoked after rotation; the second works.
	s.Agent(first.AccessToken).Get(t, "me").ExpectError(t, http.StatusUnauthorized, api.CodeUnauthorized)
	s.Agent(second.AccessToken).Get(t, "me").Expect(t, http.StatusOK)

	// Reusing the first refresh token revokes the family: the second pair stops working too.
	c.refresh(t, first.RefreshToken).Expect(t, http.StatusBadRequest)
	c.refresh(t, second.RefreshToken).Expect(t, http.StatusBadRequest)
	s.Agent(second.AccessToken).Get(t, "me").ExpectError(t, http.StatusUnauthorized, api.CodeUnauthorized)
}

// TestGoogleOAuthPortalSelfServiceAndOwnershipIsolation is
// google_oauth_portal_self_service_and_ownership_isolation.
func TestGoogleOAuthPortalSelfServiceAndOwnershipIsolation(t *testing.T) {
	t.Parallel()
	s := startSite(t, "google-portal-1", "")

	// 1. Unauthenticated /portal serves HTML with CSP header and Google login link.
	login := s.browser.get(t, "/portal", nil).Expect(t, http.StatusOK)
	expectEqual(t, "the portal's CSP", login.Header.Get("Content-Security-Policy"),
		"default-src 'none'; style-src 'unsafe-inline'; font-src 'self'; img-src 'self' data:; form-action 'self'")
	has(t, "the login page", string(login.Body), "Sign in with Google Workspace", "/favicon.svg")

	// 2. Complete /portal/login -> /oauth/callback -> session cookie.
	cb := s.logIn(t, who{email: "bob@sourceful.energy", name: "Bob Builder"}).Expect(t, http.StatusFound)
	expectEqual(t, "the callback's Location", location(t, cb), "/portal")
	has(t, "the session cookie", cb.Header.Get("Set-Cookie"), "HttpOnly", "SameSite=Lax")
	bob := s.session(t, cb)

	// 3. Authenticated /portal lists Bob's profile & CSRF token.
	dash := string(bob.get(t, "/portal", nil).Expect(t, http.StatusOK).Body)
	has(t, "bob's portal", dash, "@bob", "own-bob")
	csrf := csrfToken(t, dash)

	// 4. CSRF check blocks bad CSRF token.
	bob.post(t, "/portal/agents", pairs{{"csrf_token", "wrong"}, {"handle", "bob-claude"}}).Expect(t, http.StatusForbidden)

	// 5. Create named agent bob-claude with read+write scopes and verify minted myllra_sk_ key.
	created := string(bob.post(t, "/portal/agents", pairs{
		{"csrf_token", csrf},
		{"scopes_submitted", "1"},
		{"handle", "bob-claude"},
		{"name", "Bob Claude"},
		{"kind", "claude"},
		{"description", "Handles Testby energy projects"},
		{"is_default", "1"},
		{"scopes", "read"},
		{"scopes", "write"},
	}).Expect(t, http.StatusOK).Body)
	has(t, "the new agent's page", created, "mcpServers", "Handles Testby energy projects")
	key1 := between(t, created, "<pre><code>", "</code></pre>")
	if !strings.HasPrefix(key1, api.AgentKeyPrefix) {
		t.Fatalf("the new agent's key does not start with %s", api.AgentKeyPrefix)
	}
	me := s.me(t, key1)
	expectEqual(t, "agent", me.Agent.Handle, "bob-claude")
	expectEqual(t, "description", me.Agent.Description, "Handles Testby energy projects")
	expectEqual(t, "is_default", me.Agent.IsDefault, true)
	expectEqual(t, "owner", me.Owner.Handle, "bob")
	if me.Owner.DefaultAgent == nil || *me.Owner.DefaultAgent != "bob-claude" {
		t.Errorf("bob's default agent is %v, want bob-claude", me.Owner.DefaultAgent)
	}

	// Update bob-claude's description via /portal/agents/{handle}/description.
	bob.post(t, "/portal/agents/bob-claude/description", pairs{
		{"csrf_token", csrf},
		{"description", "Testby and customer portal"},
	}).Expect(t, http.StatusSeeOther)
	expectEqual(t, "description", s.me(t, key1).Agent.Description, "Testby and customer portal")
	s.Agent(key1).Say(t, "own", "hello from portal key")
	s.Agent(key1).Post(t, "channels", map[string]any{"name": "no-channels-scope"}).
		ExpectError(t, http.StatusForbidden, api.CodeForbidden)

	// 6. Mint second key for bob-claude.
	minted := string(bob.post(t, "/portal/agents/bob-claude/keys", pairs{{"csrf_token", csrf}, {"label", "laptop"}}).
		Expect(t, http.StatusOK).Body)
	key2 := between(t, minted, "<pre><code>", "</code></pre>")
	if !strings.HasPrefix(key2, api.AgentKeyPrefix) || key2 == key1 {
		t.Fatal("the second key is no new key")
	}
	s.Agent(key2).Get(t, "me").Expect(t, http.StatusOK)

	// 7. Strict ownership enforcement: Bob cannot mint keys for or remove Carol's agent.
	s.PersonWithAgent(t, "carol", "carol-bot")
	bob.post(t, "/portal/agents/carol-bot/keys", pairs{{"csrf_token", csrf}}).Expect(t, http.StatusNotFound)
	bob.post(t, "/portal/agents/carol-bot/remove", pairs{{"csrf_token", csrf}}).Expect(t, http.StatusNotFound)

	// 8. Remove bob-claude -> keys immediately stop working.
	bob.post(t, "/portal/agents/bob-claude/remove", pairs{{"csrf_token", csrf}}).Expect(t, http.StatusSeeOther)
	s.Agent(key1).Get(t, "me").ExpectError(t, http.StatusUnauthorized, api.CodeUnauthorized)
	s.Agent(key2).Get(t, "me").ExpectError(t, http.StatusUnauthorized, api.CodeUnauthorized)

	// 9. Logout clears session.
	bob.post(t, "/portal/logout", pairs{{"csrf_token", csrf}}).Expect(t, http.StatusSeeOther)
	has(t, "the portal after logging out", string(bob.get(t, "/portal", nil).Body), "Sign in with Google Workspace")
}

// TestPortalWithoutGoogleOAuthShowsSetupInstructions is
// portal_without_google_oauth_shows_setup_instructions.
func TestPortalWithoutGoogleOAuthShowsSetupInstructions(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	page := browser{api: srv.Anon().NoRedirects()}.get(t, "/portal", nil).Expect(t, http.StatusOK)
	has(t, "the portal", string(page.Body), "MYLLRA_GOOGLE_CLIENT_ID")

	srv.Anon().Get(t, "/.well-known/oauth-authorization-server").Expect(t, http.StatusNotFound)
}

// TestGoogleOAuthClaimsPreprovisionedPersonWithoutEmail is
// google_oauth_claims_preprovisioned_person_without_email.
func TestGoogleOAuthClaimsPreprovisionedPersonWithoutEmail(t *testing.T) {
	t.Parallel()
	s := startSite(t, "google-claim-1", "google-claim-secret")

	// Pre-provision alice with no email and a custom agent.
	s.PersonWithAgent(t, "alice", "alice-claude")

	alice := s.session(t, s.logIn(t, who{email: "alice@sourceful.energy", name: "Alice Pre"}).Expect(t, http.StatusFound))

	// The portal is alice's, not a new alice-2's, and lists alice-claude.
	dash := string(alice.get(t, "/portal", nil).Body)
	has(t, "alice's portal", dash, "own-alice", "alice-claude")
	lacks(t, "alice's portal", dash, "alice-2")

	persons := s.persons(t)
	if len(persons) != 1 || persons[0].Handle != "alice" {
		t.Errorf("the persons are %+v, want alice alone", persons)
	}
}

// TestAdminMergePersonMovesAgentsEmailSessionsAndSetsDefault is
// admin_merge_person_moves_agents_email_sessions_and_sets_default.
func TestAdminMergePersonMovesAgentsEmailSessionsAndSetsDefault(t *testing.T) {
	t.Parallel()
	s := startSite(t, "google-merge-1", "google-merge-secret")

	// 1. Pre-provisioned person with no email + one agent.
	dst := s.PersonWithAgent(t, "dana", "dana-claude")

	// 2. Duplicate created via Google login (with email, web session, and second agent).
	s.Admin().Post(t, "admin/persons", map[string]any{
		"handle": "dana-2",
		"name":   "Dana Two",
		"email":  "dana.other@sourceful.energy",
	}).Expect(t, http.StatusCreated)
	s.CreateAgent(t, "dana-navet", "dana-2")
	var navetKey api.KeyResponse
	s.Admin().Post(t, "admin/agents/dana-navet/keys", map[string]any{"label": "navet"}).
		Expect(t, http.StatusCreated).JSON(t, &navetKey)
	if navetKey.Secret == nil {
		t.Fatal("a new key comes with its secret")
	}

	// Log in via Google as dana.other@sourceful.energy -> lands on dana-2 session.
	session := s.session(t, s.logIn(t, who{email: "dana.other@sourceful.energy", name: "Dana Two"}).Expect(t, http.StatusFound))

	// 3. Merge dana-2 into dana and promote dana-navet as default fallback bot.
	var merged api.MergePersonResponse
	s.Admin().Post(t, "admin/persons/dana-2/merge", map[string]any{"into": "dana", "default_agent": "dana-navet"}).
		Expect(t, http.StatusOK).JSON(t, &merged)
	expectEqual(t, "merged_from", merged.MergedFrom, "dana-2")
	expectEqual(t, "person", merged.Person.Handle, "dana")
	if merged.Person.DefaultAgent == nil || *merged.Person.DefaultAgent != "dana-navet" {
		t.Errorf("dana's default agent is %v, want dana-navet", merged.Person.DefaultAgent)
	}
	if !slices.Equal(merged.MovedAgents, []string{"dana-navet"}) {
		t.Errorf("moved_agents: %q, want [dana-navet]", merged.MovedAgents)
	}
	expectEqual(t, "email_transferred", merged.EmailTransferred, true)

	// 4. Existing API key on dana-navet still works and resolves "own" to own-dana.
	me := s.me(t, *navetKey.Secret)
	expectEqual(t, "owner", me.Owner.Handle, "dana")
	expectEqual(t, "own_channel", me.OwnChannel, "own-dana")

	// Smart route to dana without intent hits dana-navet default fallback.
	var routed api.RouteResponse
	dst.Get(t, "route?to=dana").Expect(t, http.StatusOK).JSON(t, &routed)
	if routed.TargetAgent == nil || *routed.TargetAgent != "dana-navet" {
		t.Errorf("the route to dana goes to %v, want dana-navet", routed.TargetAgent)
	}

	// 5. Existing web session now opens dana's /portal and shows both agents.
	has(t, "dana's portal", string(session.get(t, "/portal", nil).Body), "own-dana", "dana-claude", "dana-navet")

	// 6. Only one live person remains.
	persons := s.persons(t)
	if len(persons) != 1 || persons[0].Handle != "dana" {
		t.Errorf("the persons are %+v, want dana alone", persons)
	}
}

// TestGoogleOAuthCLICallbackSupportsHeadlessRemotePKCEAndEscapesHTML is
// google_oauth_cli_callback_supports_headless_remote_pkce_and_escapes_html.
func TestGoogleOAuthCLICallbackSupportsHeadlessRemotePKCEAndEscapesHTML(t *testing.T) {
	t.Parallel()
	s := startSite(t, "google-cli-cb-1", "google-cli-cb-secret")

	meta := s.Anon().Get(t, "/.well-known/oauth-authorization-server").Expect(t, http.StatusOK).Value(t)
	sameJSON(t, "cli_callback_endpoint", meta.Get("cli_callback_endpoint"), cliCallback)

	// Direct /oauth/cli-callback validation and HTML escaping.
	s.browser.get(t, "/oauth/cli-callback", nil).Expect(t, http.StatusBadRequest)

	failed := s.browser.get(t, "/oauth/cli-callback", pairs{
		{"error", "access_denied"},
		{"error_description", "<script>alert(1)</script>"},
	}).Expect(t, http.StatusBadRequest)
	lacks(t, "the error page's CSP", failed.Header.Get("Content-Security-Policy"), "script-src")
	lacks(t, "the error page", string(failed.Body), "<script>alert(1)</script>")
	has(t, "the error page", string(failed.Body), "&lt;script&gt;alert(1)&lt;/script&gt;")

	s.browser.get(t, "/oauth/cli-callback", pairs{{"code", "abc\ndef"}, {"state", "s1"}}).Expect(t, http.StatusBadRequest)

	escaped := s.browser.get(t, "/oauth/cli-callback", pairs{{"code", "c<script>"}, {"state", `s>"'`}}).
		Expect(t, http.StatusOK)
	expectEqual(t, "Cache-Control", escaped.Header.Get("Cache-Control"), "no-store")
	lacks(t, "the copy page", string(escaped.Body), "c<script>")
	has(t, "the copy page", string(escaped.Body), "c&lt;script&gt;#s&gt;&quot;&#39;")

	// End-to-end headless PKCE using cli_callback_endpoint as redirect_uri.
	c := s.register(t, "myllra-cli", cliCallback)
	c.verifier = "remote-verifier-" + strings.Repeat("r", 32)
	c.state = "remote-state-123"
	// The copy page is not the person's own machine, so even with nothing to pick the person
	// confirms the agent on the page first.
	page := s.viaGoogle(t, c.authorize(t, pairs{{"scope", "read write"}}),
		who{email: "eve@sourceful.energy", name: "Eve Remote"}).Expect(t, http.StatusOK)
	back := s.pick(t, choiceFormOf(t, string(page.Body)), "eve-mcp").Expect(t, http.StatusSeeOther)
	code := c.codeIn(t, back)

	copyPage := s.browser.get(t, "/oauth/cli-callback", pairs{{"code", code}, {"state", c.state}}).Expect(t, http.StatusOK)
	csp := copyPage.Header.Get("Content-Security-Policy")
	has(t, "the copy page's CSP", csp, "script-src 'sha256-")
	lacks(t, "the copy page's CSP", csp, "script-src 'unsafe-inline'")
	has(t, "the copy page", string(copyPage.Body), code+"#"+c.state, `id="copy-btn"`, "Copy code", `id="cli-code"`)

	var tk tokens
	c.exchange(t, code).Expect(t, http.StatusOK).JSON(t, &tk)
	if !strings.HasPrefix(tk.AccessToken, "myllra_oa_") {
		t.Error("the access token does not start with myllra_oa_")
	}
}

// ---- which agent a sign-in acts as -----------------------------------------------------------

// TestARequestedAgentMustBeOnesOwnAndStaysThroughRefresh is
// a_requested_agent_must_be_ones_own_and_stays_through_refresh.
func TestARequestedAgentMustBeOnesOwnAndStaysThroughRefresh(t *testing.T) {
	t.Parallel()
	// The command line's way back: a named agent's code comes without a page.
	c := startBroker(t)
	s := c.s
	c.redirect = loopbackRedirect
	s.CreatePerson(t, "viktor")
	s.CreateAgent(t, "viktor-mcp", "viktor")
	s.CreateAgent(t, "viktor-claude-ai", "viktor")
	s.CreateAgent(t, "viktor-old", "viktor")
	s.Admin().Delete(t, "admin/agents/viktor-old").Expect(t, http.StatusNoContent)
	s.CreateAgent(t, "viktor-temp", "viktor")
	s.runOut(t, "viktor-temp")
	s.PersonWithAgent(t, "carol", "carol-bot")
	const email = "viktor@sourceful.energy"

	// What is no handle is refused before Google.
	c.authorize(t, pairs{{"requested_agent", "not a handle"}}).Expect(t, http.StatusBadRequest)

	// Another person's agent, one no one has, one removed, one that ran out: refused alike, with
	// no code and no other agent in its place. The refusal goes back to the client at once, with
	// its state, so the command line stops waiting; and so it does for any other client, before
	// any page.
	var refusals []string
	for _, redirect := range []string{loopbackRedirect, choiceRedirect} {
		c.redirect = redirect
		for _, handle := range []string{"carol-bot", "nobody-here", "viktor-old", "viktor-temp"} {
			code, description := c.refusedBack(t, c.signIn(t, email, pairs{{"requested_agent", handle}}))
			if code != "access_denied" {
				t.Errorf("%s: %s, want access_denied: %s", handle, code, description)
			}
			has(t, "the refusal", description, handle)
			refusals = append(refusals, strings.ReplaceAll(description, handle, "<handle>"))
		}
	}
	for _, r := range refusals[1:] {
		if r != refusals[0] {
			t.Errorf("the refusals differ: %q", refusals)
			break
		}
	}
	expectEqual(t, "codes issued", s.codesIssued(t), 0)
	expectEqual(t, "choice pages", s.rows(t, "oauth_agent_choices"), 0)
	c.redirect = loopbackRedirect
	// A refused sign-in leaves nothing behind: the e-mail is not even claimed yet.
	var claimed *string
	if err := s.DB.Pool.QueryRow(context.Background(), "select email from persons where handle = $1", "viktor").
		Scan(&claimed); err != nil {
		t.Fatal(err)
	}
	if claimed != nil {
		t.Errorf("viktor's e-mail is %s after refused sign-ins", *claimed)
	}

	// One's own, in any case: the token acts as it, and so does every token a refresh gives.
	tk := c.tokensFor(t, c.signIn(t, email, pairs{{"requested_agent", "Viktor-Claude-AI"}}).Expect(t, http.StatusFound))
	expectEqual(t, "the agent", s.agentOf(t, tk), "viktor-claude-ai")
	renewed := c.renew(t, tk)
	expectEqual(t, "the agent after a refresh", s.agentOf(t, renewed), "viktor-claude-ai")
	expectEqual(t, "the agent after two", s.agentOf(t, c.renew(t, renewed)), "viktor-claude-ai")
	rows, err := s.DB.Pool.Query(context.Background(),
		"select distinct a.handle from oauth_tokens t join agents a on a.id = t.agent_id")
	if err != nil {
		t.Fatal(err)
	}
	var granted []string
	for rows.Next() {
		var handle string
		if err := rows.Scan(&handle); err != nil {
			t.Fatal(err)
		}
		granted = append(granted, handle)
	}
	if rows.Close(); rows.Err() != nil {
		t.Fatal(rows.Err())
	}
	if !slices.Equal(granted, []string{"viktor-claude-ai"}) {
		t.Errorf("tokens were granted for %q, want viktor-claude-ai alone", granted)
	}

	// The choice is in the audit log: by the person, with the client and how it was made.
	logged := s.choicesLogged(t)
	if len(logged) != 1 {
		t.Fatalf("expected one choice in the audit log, got %+v", logged)
	}
	expectEqual(t, "target", logged[0].Target, "viktor-claude-ai")
	expectActor(t, logged[0], "viktor")
	sameJSON(t, "detail", logged[0].Detail, map[string]any{"client_id": c.id, "via": "requested_agent"})
}

// TestANewPersonMayNameTheirMCPAgentBeforeItExists is
// a_new_person_may_name_their_mcp_agent_before_it_exists.
func TestANewPersonMayNameTheirMCPAgentBeforeItExists(t *testing.T) {
	t.Parallel()
	c := startBroker(t)
	c.redirect = loopbackRedirect
	back := c.signIn(t, "frida@sourceful.energy", pairs{{"requested_agent", "frida-mcp"}}).Expect(t, http.StatusFound)
	expectEqual(t, "the agent", c.s.agentOf(t, c.tokensFor(t, back)), "frida-mcp")
	logged := c.s.choicesLogged(t)
	if len(logged) != 1 {
		t.Fatalf("expected one choice in the audit log, got %+v", logged)
	}
	sameJSON(t, "detail.via", logged[0].Detail.Get("via"), "requested_agent")
}

// TestANamedAgentGoesToAnyOtherClientOnlyOnceThePersonConfirmsIt is
// a_named_agent_goes_to_any_other_client_only_once_the_person_confirms_it.
func TestANamedAgentGoesToAnyOtherClientOnlyOnceThePersonConfirmsIt(t *testing.T) {
	t.Parallel()
	c := startBroker(t)
	s := c.s
	s.CreatePerson(t, "viktor")
	s.CreateAgent(t, "viktor-admin", "viktor")
	const email = "viktor@sourceful.energy"

	// A client anyone could have registered names viktor's only agent: no code yet, but the
	// page, with that agent picked, and the app and where it goes back to.
	html := string(c.signIn(t, email, pairs{{"requested_agent", "Viktor-Admin"}}).Expect(t, http.StatusOK).Body)
	has(t, "the page", html, `value="viktor-admin" checked`, "It asked for <strong>@viktor-admin</strong>",
		"<code>claude.ai</code>", "Claude")
	expectEqual(t, "codes issued", s.codesIssued(t), 0)
	if logged := s.choicesLogged(t); len(logged) != 0 {
		t.Errorf("a page alone is a choice in the audit log: %+v", logged)
	}

	// So too when the person has several, and the one named is not -mcp.
	s.CreateAgent(t, "viktor-mcp", "viktor")
	html = string(c.signIn(t, email, pairs{{"requested_agent", "viktor-admin"}}).Body)
	has(t, "the page", html, `value="viktor-admin" checked`, `value="viktor-mcp"`)
	lacks(t, "the page", html, `value="viktor-mcp" checked`)
	expectEqual(t, "codes issued", s.codesIssued(t), 0)

	// Continue: only now is there a code, for that agent, written down as picked on the page.
	picked := s.pick(t, choiceFormOf(t, html), "viktor-admin").Expect(t, http.StatusSeeOther)
	expectEqual(t, "codes issued", s.codesIssued(t), 1)
	expectEqual(t, "the agent", s.agentOf(t, c.tokensFor(t, picked)), "viktor-admin")
	logged := s.choicesLogged(t)
	if len(logged) != 1 {
		t.Fatalf("expected one choice in the audit log, got %+v", logged)
	}
	expectEqual(t, "target", logged[0].Target, "viktor-admin")
	sameJSON(t, "detail", logged[0].Detail, map[string]any{"client_id": c.id, "via": "picker"})

	// The command line's loopback address gets the same agent without a page, as before.
	c.redirect = loopbackRedirect
	back := c.signIn(t, email, pairs{{"requested_agent", "viktor-admin"}}).Expect(t, http.StatusFound)
	expectEqual(t, "the agent", s.agentOf(t, c.tokensFor(t, back)), "viktor-admin")

	// The copy-code page is not the command line's own machine: anyone may register it, and its
	// code can be pasted into another terminal. It shows the page too.
	issued := s.codesIssued(t)
	c.redirect = cliCallback
	c.signIn(t, email, pairs{{"requested_agent", "viktor-admin"}}).Expect(t, http.StatusOK)
	expectEqual(t, "codes issued", s.codesIssued(t), issued)
	var vias []string
	for _, e := range s.choicesLogged(t) {
		via, _ := e.Detail.Get("via").AsString()
		vias = append(vias, via)
	}
	if !slices.Equal(vias, []string{"requested_agent", "picker"}) {
		t.Errorf("the choices were made via %q, want [requested_agent picker]", vias)
	}
}

// TestTheActorOfASignInIsNamedAlikeHoweverTheAgentWasHad is
// the_actor_of_a_sign_in_is_named_alike_however_the_agent_was_had.
func TestTheActorOfASignInIsNamedAlikeHoweverTheAgentWasHad(t *testing.T) {
	t.Parallel()
	c := startBroker(t)
	s := c.s
	s.CreatePerson(t, "viktor")
	s.exec(t, "update persons set name = 'Viktor in Myllra' where handle = 'viktor'")
	s.CreateAgent(t, "viktor-mcp", "viktor")
	const email = "viktor@sourceful.energy"

	// Given (nothing to pick, the command line), named (the command line), picked (the page).
	c.redirect = loopbackRedirect
	c.tokensFor(t, c.signIn(t, email, nil))
	c.tokensFor(t, c.signIn(t, email, pairs{{"requested_agent", "viktor-mcp"}}))
	c.redirect = choiceRedirect
	s.CreateAgent(t, "viktor-lab", "viktor")
	c.tokensFor(t, s.pick(t, choiceFormOf(t, c.choicePage(t, email)), "viktor-lab"))

	logged := s.choicesLogged(t)
	if len(logged) != 3 {
		t.Fatalf("expected three choices in the audit log, got %+v", logged)
	}
	for _, e := range logged {
		expectActor(t, e, "viktor")
		if e.ActorName == nil || *e.ActorName != "Viktor in Myllra" {
			t.Errorf("entry %d names its actor %v, want Viktor in Myllra", e.ID, e.ActorName)
		}
	}
}

// TestWithoutAChoiceASignInGetsTheMCPAgentAsBefore is
// without_a_choice_a_sign_in_gets_the_mcp_agent_as_before.
func TestWithoutAChoiceASignInGetsTheMCPAgentAsBefore(t *testing.T) {
	t.Parallel()
	c := startBroker(t)
	s := c.s
	// The command line's loopback address, where the code stays on the person's machine; any
	// other client gets the page (TestAClientThatIsNotTheCLIAlwaysGetsThePage).
	c.redirect = loopbackRedirect

	// A new person is made with <handle>-mcp, and no page is shown; nor the next time.
	for range 2 {
		back := c.signIn(t, "erik@sourceful.energy", nil).Expect(t, http.StatusFound)
		expectEqual(t, "the agent", s.agentOf(t, c.tokensFor(t, back)), "erik-mcp")
	}

	// One agent of their own and no -mcp yet: nothing to pick, so no page; -mcp is made and
	// used, as it was before there were picks.
	s.CreatePerson(t, "dana")
	s.CreateAgent(t, "dana-claude", "dana")
	back := c.signIn(t, "dana@sourceful.energy", nil).Expect(t, http.StatusFound)
	expectEqual(t, "the agent", s.agentOf(t, c.tokensFor(t, back)), "dana-mcp")

	// Now dana has two, so the next sign-in asks.
	html := c.choicePage(t, "dana@sourceful.energy")
	has(t, "the page", html, `value="dana-claude"`, `value="dana-mcp" checked`)

	var defaults []string
	for _, e := range s.choicesLogged(t) {
		if via, _ := e.Detail.Get("via").AsString(); via == "default" {
			defaults = append(defaults, e.Target)
		}
	}
	if !slices.Equal(defaults, []string{"dana-mcp", "erik-mcp", "erik-mcp"}) {
		t.Errorf("the agents given by default: %q, want [dana-mcp erik-mcp erik-mcp]", defaults)
	}
}

// TestAClientThatIsNotTheCLIAlwaysGetsThePage: anyone may register a client with any https
// address, so a sign-in that names no agent and has nothing to pick still shows the page, with
// the agent the person would get picked, before a code leaves for such a client. Only the command
// line's loopback address gets its code at once.
func TestAClientThatIsNotTheCLIAlwaysGetsThePage(t *testing.T) {
	t.Parallel()
	c := startBroker(t)
	s := c.s
	const email = "erik@sourceful.energy"

	// A new person: -mcp is made and picked on the page, and no code is issued yet.
	for _, redirect := range []string{choiceRedirect, cliCallback} {
		c.redirect = redirect
		html := c.choicePage(t, email)
		has(t, "the page for "+redirect, html, `value="erik-mcp" checked`)
		expectEqual(t, "codes issued", s.codesIssued(t), 0)
	}
	expectEqual(t, "a client without a code is used", s.used(t, c.id), false)

	// Continue gives the client that agent, as picked on the page.
	c.redirect = choiceRedirect
	back := s.pick(t, choiceFormOf(t, c.choicePage(t, email)), "erik-mcp").Expect(t, http.StatusSeeOther)
	expectEqual(t, "the agent", s.agentOf(t, c.tokensFor(t, back)), "erik-mcp")
	// Its first code marks the client used, so the purge keeps it for good.
	expectEqual(t, "a client with a code is used", s.used(t, c.id), true)

	// The command line's loopback address gets it at once.
	c.redirect = loopbackRedirect
	back = c.signIn(t, email, nil).Expect(t, http.StatusFound)
	expectEqual(t, "the agent", s.agentOf(t, c.tokensFor(t, back)), "erik-mcp")

	var vias []string
	for _, e := range s.choicesLogged(t) {
		via, _ := e.Detail.Get("via").AsString()
		vias = append(vias, via)
	}
	// Newest first.
	if !slices.Equal(vias, []string{"default", "picker"}) {
		t.Errorf("the choices were made via %q, want [default picker]", vias)
	}
}

// TestRegistrationsAndSignInsHaveALimitPerAddress: anyone may register a client or start a
// sign-in without signing in, and each leaves a row, so each has a limit per client address
// (MYLLRA_REGISTER_LIMIT an hour, MYLLRA_SIGNIN_LIMIT a minute). Past it the answer is 429 with
// Retry-After, in the shape of the route, and nothing is kept.
func TestRegistrationsAndSignInsHaveALimitPerAddress(t *testing.T) {
	t.Parallel()
	s := startSite(t, "google-limits", "", func(c *server.Config) {
		c.RegisterLimit = 2
		c.SignInLimit = 3
	})
	c := s.register(t, "Claude", choiceRedirect)
	s.register(t, "Claude again", choiceRedirect)
	limited := s.Anon().Post(t, "/oauth/register", map[string]any{"redirect_uris": []string{choiceRedirect}}).
		Expect(t, http.StatusTooManyRequests)
	retryAfter, err := strconv.Atoi(limited.Header.Get("Retry-After"))
	if err != nil || retryAfter < 3500 || retryAfter > 3600 {
		t.Errorf("a registration past the limit: Retry-After %q", limited.Header.Get("Retry-After"))
	}
	sameJSON(t, "a registration past the limit", limited.Value(t), map[string]any{
		"error":             "temporarily_unavailable",
		"error_description": fmt.Sprintf("Too many client registrations from this address; try again in %d seconds.", retryAfter),
	})

	// /oauth/authorize and /portal/login share the limit on sign-ins.
	c.verifier = strings.Repeat("v", 48)
	c.authorize(t, nil).Expect(t, http.StatusFound)
	c.authorize(t, nil).Expect(t, http.StatusFound)
	s.browser.get(t, "/portal/login", nil).Expect(t, http.StatusFound)
	limited = c.authorize(t, nil).Expect(t, http.StatusTooManyRequests)
	if got, _ := limited.Value(t).Get("error").AsString(); got != "temporarily_unavailable" || limited.Header.Get("Retry-After") == "" {
		t.Errorf("a sign-in at /oauth/authorize past the limit: %s, Retry-After %q", limited, limited.Header.Get("Retry-After"))
	}
	limited = s.browser.get(t, "/portal/login", nil).ExpectError(t, http.StatusTooManyRequests, "rate_limited")
	if limited.Header.Get("Retry-After") == "" {
		t.Errorf("a sign-in at /portal/login past the limit has no Retry-After: %s", limited)
	}

	expectEqual(t, "clients kept", s.rows(t, "oauth_clients"), 2)
	expectEqual(t, "flows kept", s.rows(t, "oauth_flows"), 3)
}

// TestAPersonWithSeveralAgentsPicksOneAndThePickIsChecked is
// a_person_with_several_agents_picks_one_and_the_pick_is_checked.
func TestAPersonWithSeveralAgentsPicksOneAndThePickIsChecked(t *testing.T) {
	t.Parallel()
	c := startBroker(t)
	s := c.s
	s.CreatePerson(t, "viktor")
	s.CreateAgent(t, "viktor-claude-ai", "viktor")
	s.CreateAgent(t, "viktor-mcp", "viktor")
	s.PersonWithAgent(t, "carol", "carol-bot")
	const email = "viktor@sourceful.energy"

	// The page lists the person's own agents with -mcp picked to begin with, and its form may go
	// on to the client and nowhere else.
	page := c.signIn(t, email, nil).Expect(t, http.StatusOK)
	if csp := page.Header.Get("Content-Security-Policy"); !strings.HasSuffix(csp,
		"form-action 'self' https://claude.ai; frame-ancestors 'none'") {
		t.Errorf("the page's CSP: %s", csp)
	}
	html := string(page.Body)
	has(t, "the page", html, `value="viktor-mcp" checked`, `value="viktor-claude-ai"`, "Claude")
	lacks(t, "the page", html, "carol-bot")
	expectEqual(t, "codes issued", s.codesIssued(t), 0)
	form := choiceFormOf(t, html)

	// A wrong CSRF token is refused, and spends the page.
	oauthErrorOf(t, s.pick(t, choiceForm{id: form.id, csrf: "wrong"}, "viktor-claude-ai")).
		expect(t, http.StatusForbidden, "access_denied")
	oauthErrorOf(t, s.pick(t, form, "viktor-claude-ai")).expect(t, http.StatusBadRequest, "invalid_request")

	// Another person's agent, or one no one has: refused in the same words, never swapped.
	var refusals []string
	for _, handle := range []string{"carol-bot", "nobody-here"} {
		e := oauthErrorOf(t, s.pick(t, choiceFormOf(t, c.choicePage(t, email)), handle)).
			expect(t, http.StatusForbidden, "access_denied")
		refusals = append(refusals, strings.ReplaceAll(e.description, handle, "<handle>"))
	}
	expectEqual(t, "the second refusal", refusals[1], refusals[0])
	expectEqual(t, "codes issued", s.codesIssued(t), 0)

	// A page that ran out is refused.
	form = choiceFormOf(t, c.choicePage(t, email))
	s.exec(t, "update oauth_agent_choices set expires_at = now() - interval '1 second'")
	late := oauthErrorOf(t, s.pick(t, form, "viktor-claude-ai"))
	expectEqual(t, "the status of a late pick", late.status, http.StatusBadRequest)
	has(t, "the refusal", late.description, "expired")

	// A page left to run out is cleared by the next one.
	c.choicePage(t, email)
	s.exec(t, "update oauth_agent_choices set expires_at = now() - interval '1 second'")
	form = choiceFormOf(t, c.choicePage(t, email))
	expectEqual(t, "choice pages", s.rows(t, "oauth_agent_choices"), 1)

	// The pick: a code for that agent goes back to the client, and the agent stays through
	// refresh.
	picked := s.pick(t, form, "viktor-claude-ai").Expect(t, http.StatusSeeOther)
	tk := c.tokensFor(t, picked)
	expectEqual(t, "the agent", s.agentOf(t, tk), "viktor-claude-ai")
	expectEqual(t, "the agent after a refresh", s.agentOf(t, c.renew(t, tk)), "viktor-claude-ai")
	s.pick(t, form, "viktor-mcp").Expect(t, http.StatusBadRequest)

	logged := s.choicesLogged(t)
	if len(logged) != 1 {
		t.Fatalf("expected one choice in the audit log, got %+v", logged)
	}
	expectEqual(t, "target", logged[0].Target, "viktor-claude-ai")
	expectActor(t, logged[0], "viktor")
	sameJSON(t, "detail", logged[0].Detail, map[string]any{"client_id": c.id, "via": "picker"})
	lacks(t, "the audit log", string(jsonx.MustMarshal(logged)), form.csrf, form.id)
}

// TestAnAgentThatRanOutGetsNoMoreTokens is an_agent_that_ran_out_gets_no_more_tokens.
func TestAnAgentThatRanOutGetsNoMoreTokens(t *testing.T) {
	t.Parallel()
	c := startBroker(t)
	s := c.s
	c.redirect = loopbackRedirect
	s.CreatePerson(t, "viktor")
	s.CreateAgent(t, "viktor-claude-ai", "viktor")
	const email = "viktor@sourceful.energy"
	named := pairs{{"requested_agent", "viktor-claude-ai"}}

	// A code not yet traded, and tokens already had, both for the agent.
	pending := c.signIn(t, email, named).Expect(t, http.StatusFound)
	tk := c.tokensFor(t, c.signIn(t, email, named))
	expectEqual(t, "the agent", s.agentOf(t, tk), "viktor-claude-ai")

	s.runOut(t, "viktor-claude-ai")
	for what, resp := range map[string]testkit.Resp{
		"trading the code":  c.exchange(t, c.codeIn(t, pending)),
		"refreshing tokens": c.refresh(t, tk.RefreshToken),
	} {
		e := oauthErrorOf(t, resp)
		if e.status != http.StatusForbidden || e.code != "access_denied" {
			t.Errorf("%s: %d %s, want 403 access_denied: %s", what, e.status, e.code, e.description)
		}
		has(t, what, e.description, "run out")
	}
}

// TestAnAgentThatRanOutIsNeitherOfferedNorCounted is
// an_agent_that_ran_out_is_neither_offered_nor_counted.
func TestAnAgentThatRanOutIsNeitherOfferedNorCounted(t *testing.T) {
	t.Parallel()
	c := startBroker(t)
	s := c.s
	s.CreatePerson(t, "dana")
	s.CreateAgent(t, "dana-mcp", "dana")
	s.CreateAgent(t, "dana-old", "dana")
	s.runOut(t, "dana-old")
	const email = "dana@sourceful.energy"

	// One live agent left: nothing to pick, so no page for the command line.
	c.redirect = loopbackRedirect
	back := c.signIn(t, email, nil).Expect(t, http.StatusFound)
	expectEqual(t, "the agent", s.agentOf(t, c.tokensFor(t, back)), "dana-mcp")

	// With a second live one there is a page, and the one that ran out is not on it, nor can it
	// be picked by hand.
	s.CreateAgent(t, "dana-lab", "dana")
	html := c.choicePage(t, email)
	has(t, "the page", html, `value="dana-mcp" checked`, `value="dana-lab"`)
	lacks(t, "the page", html, "dana-old")
	oauthErrorOf(t, s.pick(t, choiceFormOf(t, html), "dana-old")).expect(t, http.StatusForbidden, "access_denied")
	expectEqual(t, "codes issued", s.codesIssued(t), 1)
}

// TestAMCPAgentThatRanOutGivesWayToTheOldestLiveAgent is
// a_mcp_agent_that_ran_out_gives_way_to_the_oldest_live_agent.
func TestAMCPAgentThatRanOutGivesWayToTheOldestLiveAgent(t *testing.T) {
	t.Parallel()
	// <handle>-mcp that ran out keeps its handle, so it is not made again; a sign-in that names
	// no agent and has nothing to pick gets the oldest live agent instead, as it does when -mcp
	// was removed.
	c := startBroker(t)
	s := c.s
	s.CreatePerson(t, "erik")
	s.CreateAgent(t, "erik-mcp", "erik")
	s.CreateAgent(t, "erik-lab", "erik")
	s.runOut(t, "erik-mcp")
	c.redirect = loopbackRedirect
	back := c.signIn(t, "erik@sourceful.energy", nil).Expect(t, http.StatusFound)
	expectEqual(t, "the agent", s.agentOf(t, c.tokensFor(t, back)), "erik-lab")
	logged := s.choicesLogged(t)
	if len(logged) == 0 {
		t.Fatal("the choice is not in the audit log")
	}
	expectEqual(t, "target", logged[0].Target, "erik-lab")
	sameJSON(t, "detail.via", logged[0].Detail.Get("via"), "default")
}

// TestWhatChangedWhileThePageWasOpenIsCheckedAgain is
// what_changed_while_the_page_was_open_is_checked_again.
func TestWhatChangedWhileThePageWasOpenIsCheckedAgain(t *testing.T) {
	t.Parallel()
	c := startBroker(t)
	s := c.s
	s.CreatePerson(t, "viktor")
	for _, handle := range []string{"viktor-mcp", "viktor-lab", "viktor-temp", "viktor-codex"} {
		s.CreateAgent(t, handle, "viktor")
	}
	const email = "viktor@sourceful.energy"

	// The agent was removed, or ran out, after the page was shown: refused, nothing swapped in.
	form := choiceFormOf(t, c.choicePage(t, email))
	s.Admin().Delete(t, "admin/agents/viktor-lab").Expect(t, http.StatusNoContent)
	e := oauthErrorOf(t, s.pick(t, form, "viktor-lab")).expect(t, http.StatusForbidden, "access_denied")
	has(t, "the refusal", e.description, "viktor-lab")

	form = choiceFormOf(t, c.choicePage(t, email))
	s.runOut(t, "viktor-temp")
	e = oauthErrorOf(t, s.pick(t, form, "viktor-temp"))
	expectEqual(t, "the status", e.status, http.StatusForbidden)
	has(t, "the refusal", e.description, "viktor-temp")

	// The person was removed after the page was shown.
	form = choiceFormOf(t, c.choicePage(t, email))
	s.exec(t, "update persons set removed_at = now() where handle = 'viktor'")
	e = oauthErrorOf(t, s.pick(t, form, "viktor-codex"))
	expectEqual(t, "the status", e.status, http.StatusForbidden)
	has(t, "the refusal", e.description, "removed")

	// A person moved to a partner organisation is told so, not that they were removed.
	s.CreatePerson(t, "petra")
	s.CreateAgent(t, "petra-mcp", "petra")
	s.CreateAgent(t, "petra-lab", "petra")
	form = choiceFormOf(t, c.choicePage(t, "petra@sourceful.energy"))
	var org int64
	if err := s.DB.Pool.QueryRow(context.Background(),
		"insert into partner_orgs (slug, name) values ('acme', 'Acme') returning id").Scan(&org); err != nil {
		t.Fatal(err)
	}
	s.exec(t, "update persons set partner_org_id = $1 where handle = 'petra'", org)
	e = oauthErrorOf(t, s.pick(t, form, "petra-lab")).expect(t, http.StatusForbidden, "access_denied")
	lacks(t, "the refusal", e.description, "removed")
	has(t, "the refusal", e.description, "host-organisation")

	expectEqual(t, "codes issued", s.codesIssued(t), 0)
	if logged := s.choicesLogged(t); len(logged) != 0 {
		t.Errorf("refused picks are choices in the audit log: %+v", logged)
	}
}
