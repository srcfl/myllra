package gateway

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/jsonx"
	"github.com/srcfl/myllra/pwa/push"
	"github.com/srcfl/myllra/pwa/push/pushtest"
)

const (
	public  = "https://app.example"
	secret  = "a secret of the gateway, long enough"
	device  = "phone-1a2b/web"
	goodKey = api.AgentKeyPrefix + "good"
)

// myllra is a server as the gateway sees it. Its OAuth is as strict as the real one: a refresh token
// that comes twice ends the sign-in.
type myllra struct {
	*httptest.Server
	mu       sync.Mutex
	requests []string
	headers  []http.Header
	clients  map[string]string // id → redirect
	codes    map[string]string // code → challenge
	refresh  map[string]bool   // token → spent
	access   map[string]bool
	made     int
	trades   int
	tokens   int // status of the next answers of /oauth/token, when not 0
	noOAuth  bool
	slow     chan struct{}
	hooks    []api.WebhookInfo
	created  []api.CreateWebhookRequest
	events   chan string
}

func startMyllra(t *testing.T) *myllra {
	m := &myllra{clients: map[string]string{}, codes: map[string]string{}, refresh: map[string]bool{}, access: map[string]bool{}, events: make(chan string)}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /.well-known/oauth-authorization-server", func(w http.ResponseWriter, _ *http.Request) {
		if m.noOAuth {
			http.Error(w, "{}", http.StatusNotFound)
			return
		}
		writeJSON(w, 200, map[string]string{"authorization_endpoint": "https://myllra.example/oauth/authorize"})
	})
	mux.HandleFunc("POST /oauth/register", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Redirects []string `json:"redirect_uris"`
			Method    string   `json:"token_endpoint_auth_method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		m.mu.Lock()
		defer m.mu.Unlock()
		id := fmt.Sprintf("client-%d", len(m.clients)+1)
		m.clients[id] = body.Redirects[0]
		writeJSON(w, 201, map[string]string{"client_id": id})
	})
	mux.HandleFunc("POST /oauth/token", m.token)
	mux.HandleFunc("/api/v1/", func(w http.ResponseWriter, r *http.Request) {
		m.mu.Lock()
		m.requests, m.headers = append(m.requests, r.Method+" "+r.URL.RequestURI()), append(m.headers, r.Header.Clone())
		token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		ok := token == goodKey || m.access[token]
		m.mu.Unlock()
		if !ok {
			fail(w, 401, "unauthorized", "no")
			return
		}
		m.api(w, r)
	})
	m.Server = httptest.NewServer(mux)
	t.Cleanup(m.Close)
	return m
}

func (m *myllra) api(w http.ResponseWriter, r *http.Request) {
	m.mu.Lock()
	defer m.mu.Unlock()
	switch path := strings.TrimPrefix(r.URL.Path, api.APIPrefix); {
	case path == "/feed":
		m.mu.Unlock()
		defer m.mu.Lock()
		w.Header().Set("Content-Type", "text/event-stream")
		w.(http.Flusher).Flush() // at once, as Myllra does
		for e := range m.events {
			_, _ = io.WriteString(w, e)
			w.(http.Flusher).Flush()
		}
	case path == "/me":
		_, _ = w.Write(jsonx.MustMarshal(api.Me{Owner: api.PersonInfo{Handle: "alice"}, Agent: api.AgentInfo{Handle: "alice-claude"}}))
	case path == "/webhooks" && r.Method == "GET":
		_, _ = w.Write(jsonx.MustMarshal(api.WebhooksResponse{Webhooks: m.hooks}))
	case path == "/webhooks":
		var c api.CreateWebhookRequest
		_ = json.NewDecoder(r.Body).Decode(&c)
		m.created = append(m.created, c)
		m.hooks = append(m.hooks, api.WebhookInfo{ID: int64(100 + len(m.created)), Session: r.Header.Get(api.SessionHeader), URL: c.URL})
		writeJSON(w, 201, map[string]any{})
	case strings.HasPrefix(path, "/webhooks/"):
		m.hooks = slices.DeleteFunc(m.hooks, func(h api.WebhookInfo) bool { return fmt.Sprintf("/webhooks/%d", h.ID) == path })
		w.WriteHeader(204)
	case strings.HasSuffix(path, "/content"):
		w.Header().Set("Content-Type", "text/plain")
		w.Header().Set("Content-Disposition", `attachment; filename="a.txt"`)
		_, _ = io.WriteString(w, "a file")
	default:
		writeJSON(w, 200, map[string]string{"path": r.URL.RequestURI(), "pad": strings.Repeat("x", 2000)})
	}
}

func (m *myllra) token(w http.ResponseWriter, r *http.Request) {
	if m.slow != nil {
		<-m.slow
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.trades++
	if m.tokens != 0 {
		writeJSON(w, m.tokens, map[string]string{"error": "x"})
		return
	}
	_ = r.ParseForm()
	redirect, known := m.clients[r.PostForm.Get("client_id")]
	switch r.PostForm.Get("grant_type") {
	case "authorization_code":
		sum := sha256.Sum256([]byte(r.PostForm.Get("code_verifier")))
		challenge, ok := m.codes[r.PostForm.Get("code")]
		if !known || !ok || challenge != b64.EncodeToString(sum[:]) || redirect != r.PostForm.Get("redirect_uri") {
			writeJSON(w, 400, map[string]string{"error": "invalid_grant"})
			return
		}
		delete(m.codes, r.PostForm.Get("code"))
	case "refresh_token":
		spent, ok := m.refresh[r.PostForm.Get("refresh_token")]
		if !known || !ok || spent {
			for k := range m.refresh {
				m.refresh[k] = true
			}
			clear(m.access)
			writeJSON(w, 400, map[string]string{"error": "invalid_grant"})
			return
		}
		m.refresh[r.PostForm.Get("refresh_token")] = true
	}
	m.made++
	access, refresh := fmt.Sprintf("access-%d", m.made), fmt.Sprintf("refresh-%d", m.made)
	m.access[access], m.refresh[refresh] = true, false
	writeJSON(w, 200, map[string]any{"access_token": access, "refresh_token": refresh, "expires_in": 3600})
}

func (m *myllra) last() (string, http.Header) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.requests[len(m.requests)-1], m.headers[len(m.headers)-1]
}

var built = fstest.MapFS{
	"index.html":           {Data: []byte("<html><style>body{}</style><script src=/assets/app-1.js></script></html>")},
	"index.html.br":        {Data: []byte("brotli")},
	"index.html.gz":        {Data: []byte("gzip")},
	"assets/app-1.js":      {Data: []byte("js")},
	"sw.js":                {Data: []byte("sw")},
	"manifest.webmanifest": {Data: []byte("{}")},
}

type clock struct {
	mu sync.Mutex
	at time.Time
}

func (c *clock) now() time.Time       { c.mu.Lock(); defer c.mu.Unlock(); return c.at }
func (c *clock) pass(d time.Duration) { c.mu.Lock(); defer c.mu.Unlock(); c.at = c.at.Add(d) }

// app is a gateway and a browser that keeps its cookies.
type app struct {
	t     *testing.T
	m     *myllra
	g     *Gateway
	h     http.Handler
	clock *clock
	jar   map[string]string
	log   *bytes.Buffer
}

func start(t *testing.T, m *myllra, change ...func(*Config)) *app {
	t.Helper()
	log := &bytes.Buffer{}
	private, _, err := push.NewVapidKey()
	if err != nil {
		t.Fatal(err)
	}
	vapid, err := push.NewVapid(private, "https://example.com")
	if err != nil {
		t.Fatal(err)
	}
	cfg := Config{Upstream: m.URL, Public: public, Secret: secret, KeyLogin: true, App: built, Push: push.NewSender(vapid, true), Log: slog.New(slog.NewTextHandler(log, nil))}
	for _, c := range change {
		c(&cfg)
	}
	g, err := build(cfg)
	if err != nil {
		t.Fatal(err)
	}
	c := &clock{at: time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)}
	g.now = c.now
	return &app{t: t, m: m, g: g, h: g.handler(), clock: c, jar: map[string]string{}, log: log}
}

func (a *app) request(method, path, body string) *http.Request {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.Header.Set(api.SessionHeader, device)
	if method != "GET" {
		r.Header.Set("Origin", public)
		r.Header.Set(ownHeader, "1")
	}
	for name, value := range a.jar {
		r.AddCookie(&http.Cookie{Name: name, Value: value})
	}
	return r
}

func (a *app) do(r *http.Request) *http.Response {
	a.t.Helper()
	w := httptest.NewRecorder()
	a.h.ServeHTTP(w, r)
	resp := w.Result()
	for _, c := range resp.Cookies() {
		if !c.Secure || !c.HttpOnly || c.Path != "/" || c.Domain != "" {
			a.t.Errorf("cookie %s is too open: %+v", c.Name, c)
		}
		if c.MaxAge < 0 {
			delete(a.jar, c.Name)
		} else {
			a.jar[c.Name] = c.Value
		}
	}
	return resp
}

func (a *app) get(path string) *http.Response {
	a.t.Helper()
	return a.do(a.request("GET", path, ""))
}

func (a *app) post(path, body string) *http.Response {
	a.t.Helper()
	return a.do(a.request("POST", path, body))
}

func text(t *testing.T, r *http.Response) string {
	t.Helper()
	b, err := io.ReadAll(r.Body)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func (a *app) status(r *http.Response, want int) *http.Response {
	a.t.Helper()
	if r.StatusCode != want {
		a.t.Fatalf("HTTP %d, want %d: %s\n%s", r.StatusCode, want, text(a.t, r), a.log)
	}
	return r
}

// signIn goes through Myllra's sign-in and gives the address the browser ends at.
func (a *app) signIn(query string) string {
	a.t.Helper()
	to, err := a.status(a.get("/auth/login"+query), 303).Location()
	if err != nil {
		a.t.Fatal(err)
	}
	q := to.Query()
	if to.Host != "myllra.example" || q.Get("code_challenge_method") != "S256" || q.Get("redirect_uri") != public+"/auth/callback" {
		a.t.Fatalf("sent to %s", to)
	}
	a.m.mu.Lock()
	a.m.codes["code"] = q.Get("code_challenge")
	a.m.mu.Unlock()
	return a.status(a.get("/auth/callback?code=code&state="+url.QueryEscape(q.Get("state"))), 303).Header.Get("Location")
}

func TestFromEnv(t *testing.T) {
	private, _, _ := push.NewVapidKey()
	good := map[string]string{"MYLLRA_WEB_UPSTREAM": "https://myllra.example/", "MYLLRA_WEB_PUBLIC_URL": "https://App.example:443", "MYLLRA_WEB_SECRET": secret}
	with := func(pairs ...string) func(string) string {
		env := map[string]string{}
		for k, v := range good {
			env[k] = v
		}
		for i := 0; i < len(pairs); i += 2 {
			env[pairs[i]] = pairs[i+1]
		}
		return func(name string) string { return env[name] }
	}
	c, err := FromEnv(with())
	if err != nil || c.Upstream != "https://myllra.example" || c.Public != "https://app.example" || c.Listen != ":8788" || c.Push != nil || c.KeyLogin {
		t.Errorf("%+v %v", c, err)
	}
	c, err = FromEnv(with("MYLLRA_WEB_PUBLIC_URL", "http://localhost:5173", "MYLLRA_WEB_KEY_LOGIN", "1", "PORT", "9000", "MYLLRA_WEB_BIND", "127.0.0.1",
		"MYLLRA_WEB_VAPID_PRIVATE_KEY", private, "MYLLRA_WEB_VAPID_SUBJECT", "mailto:ops@example.com"))
	if err != nil || c.Push == nil || !c.KeyLogin || c.Listen != "127.0.0.1:9000" {
		t.Errorf("%v", err)
	}
	for _, bad := range [][]string{
		{"MYLLRA_WEB_UPSTREAM", ""}, {"MYLLRA_WEB_UPSTREAM", "https://myllra.example/api"}, {"MYLLRA_WEB_UPSTREAM", "ftp://myllra.example"},
		{"MYLLRA_WEB_PUBLIC_URL", "http://app.example"}, {"MYLLRA_WEB_PUBLIC_URL", "https://u:p@app.example"},
		{"MYLLRA_WEB_SECRET", "short-secret"}, {"MYLLRA_WEB_SECRET_PREVIOUS", "short-secret"},
		{"MYLLRA_WEB_VAPID_PRIVATE_KEY", private}, {"MYLLRA_WEB_VAPID_PRIVATE_KEY", "short-secret", "MYLLRA_WEB_VAPID_SUBJECT", "mailto:a@b.c"},
		{"PORT", "http"}, {"PORT", "0"},
	} {
		_, err := FromEnv(with(bad...))
		if err == nil {
			t.Errorf("took %s=%s", bad[0], bad[1])
		} else if strings.Contains(err.Error(), "short-secret") || strings.Contains(err.Error(), private) {
			t.Errorf("the error shows a secret: %v", err)
		}
	}
}

func TestFiles(t *testing.T) {
	a := start(t, startMyllra(t))
	for path, want := range map[string]int{"/": 200, "/c/general/41": 200, "/c/partner:acme": 200, "/sign-in": 200, "/assets/app-1.js": 200, "/sw.js": 200,
		"/manifest.webmanifest": 200, "/assets/app-0.js": 404, "/favicon.ico": 404, "/auth/nothing": 404, "/push/nothing": 404, "/wp-login.php": 404, "/healthz": 200} {
		if got := a.get(path); got.StatusCode != want {
			t.Errorf("%s: %d, want %d", path, got.StatusCode, want)
		}
	}
	page := a.get("/all")
	policy := page.Header.Get("Content-Security-Policy")
	sum := sha256.Sum256([]byte("body{}"))
	for _, want := range []string{"default-src 'none'", "script-src 'self';", "frame-ancestors 'none'", "require-trusted-types-for 'script'", "'sha256-" + strings.TrimRight(b64.EncodeToString(sum[:8])[:8], "=")} {
		if !strings.Contains(strings.NewReplacer("+", "-", "/", "_").Replace(policy), strings.NewReplacer("+", "-", "/", "_").Replace(want)) {
			t.Errorf("the policy lacks %q: %s", want, policy)
		}
	}
	if strings.Contains(policy, "unsafe") || page.Header.Get("Cache-Control") != "no-cache" {
		t.Errorf("%v", page.Header)
	}
	if got := a.get("/assets/app-1.js").Header.Get("Cache-Control"); !strings.Contains(got, "immutable") {
		t.Errorf("%s", got)
	}
	for accept, want := range map[string]string{"gzip, deflate, br": "br", "gzip": "gzip", "br;q=0, gzip": "gzip", "": "", "br;q=0": ""} {
		r := a.request("GET", "/", "")
		r.Header.Set("Accept-Encoding", accept)
		if got := a.do(r); got.Header.Get("Content-Encoding") != want {
			t.Errorf("%q: %q", accept, got.Header.Get("Content-Encoding"))
		}
	}
	r := a.request("GET", "/", "")
	r.Header.Set("If-None-Match", page.Header.Get("ETag"))
	if got := a.do(r); got.StatusCode != 304 {
		t.Errorf("%d", got.StatusCode)
	}
	if got := start(t, a.m, func(c *Config) { c.App = nil }).get("/"); got.StatusCode != 503 || !strings.Contains(text(t, got), "npm run build") {
		t.Errorf("without a build: %d", got.StatusCode)
	}
}

func TestKeyLogin(t *testing.T) {
	m := startMyllra(t)
	a := start(t, m)
	a.status(a.get("/api/v1/me"), 401)
	if len(m.requests) != 0 {
		t.Error("asked Myllra without a sign-in")
	}
	a.status(a.post("/auth/key", `{"key":"nonsense"}`), 400)
	a.status(a.post("/auth/key", `{"key":"`+api.AgentKeyPrefix+`wrong"}`), 401)
	if len(a.jar) != 0 {
		t.Fatal("a wrong key signed in")
	}
	a.status(a.post("/auth/key", `{"key":" `+goodKey+`\n"}`), 204)
	for name, value := range a.jar {
		if strings.Contains(value, "good") {
			t.Errorf("%s shows the key", name)
		}
	}
	me := a.status(a.get("/api/v1/me"), 200)
	if strings.Contains(text(t, me), goodKey) {
		t.Error("the app sees the key")
	}
	line, h := m.last()
	if line != "GET /api/v1/me" || h.Get("Authorization") != "Bearer "+goodKey || h.Get(api.SessionHeader) != device || !strings.HasPrefix(h.Get("User-Agent"), "myllra-web/") || h.Get("Cookie") != "" {
		t.Errorf("%s %v", line, h)
	}
	if strings.Contains(a.log.String(), "_sk_") {
		t.Error("the log has a key")
	}

	// A cookie that was changed, or made by another gateway, is none.
	kept := a.jar[sessionCookie]
	a.jar[sessionCookie] = kept[:len(kept)-4] + "AAAA"
	a.status(a.get("/api/v1/me"), 401)
	a.jar[sessionCookie] = kept
	b := start(t, m, func(c *Config) { c.Secret = strings.Repeat("another ", 8) })
	b.jar[sessionCookie] = kept
	b.status(b.get("/api/v1/me"), 401)
	// After a change of the secret the old one still opens it.
	b = start(t, m, func(c *Config) { c.Secret, c.Previous = strings.Repeat("another ", 8), secret })
	b.jar[sessionCookie] = kept
	b.status(b.get("/api/v1/me"), 200)

	// One in use lasts, and one that lay unused for a month does not.
	a.clock.pass(25 * 24 * time.Hour)
	a.status(a.get("/api/v1/me"), 200)
	a.clock.pass(25 * 24 * time.Hour)
	a.status(a.get("/api/v1/me"), 200)
	a.clock.pass(31 * 24 * time.Hour)
	a.status(a.get("/api/v1/me"), 401)

	off := start(t, m, func(c *Config) { c.KeyLogin = false })
	off.status(off.post("/auth/key", `{"key":"`+goodKey+`"}`), 404)
}

func TestWritesComeFromTheAppAlone(t *testing.T) {
	m := startMyllra(t)
	a := start(t, m)
	a.status(a.post("/auth/key", `{"key":"`+goodKey+`"}`), 204)
	before := len(m.requests)
	for name, change := range map[string]func(http.Header){
		"no origin":        func(h http.Header) { h.Del("Origin") },
		"another site":     func(h http.Header) { h.Set("Origin", "https://evil.example") },
		"a sibling":        func(h http.Header) { h.Set("Origin", "https://other.app.example") },
		"a sandboxed page": func(h http.Header) { h.Set("Origin", "null") },
		"no header":        func(h http.Header) { h.Del(ownHeader) },
	} {
		for _, path := range []string{"/api/v1/channels/general/messages", "/api/v1/messages/1/claim", "/auth/key", "/auth/logout", "/push/subscribe", "/push/unsubscribe"} {
			r := a.request("POST", path, `{}`)
			change(r.Header)
			if got := a.do(r); got.StatusCode != 403 {
				t.Errorf("%s, %s: %d", name, path, got.StatusCode)
			}
		}
	}
	if len(m.requests) != before {
		t.Error("some of it reached Myllra")
	}
	a.status(a.post("/api/v1/channels/general/messages", `{"text":"hi"}`), 200)
	if line, h := m.last(); line != "POST /api/v1/channels/general/messages" || h.Get("Origin") != "" || h.Get(ownHeader) != "" {
		t.Errorf("%s %v", line, h)
	}
}

func TestOnlyWhatTheAppUsesIsPassedOn(t *testing.T) {
	m := startMyllra(t)
	a := start(t, m)
	a.status(a.post("/auth/key", `{"key":"`+goodKey+`"}`), 204)
	for _, ok := range []string{"GET me", "GET who", "GET open", "GET channels", "GET channels/general/messages?after=3&limit=50", "GET channels/partner:acme/messages",
		"GET messages/41", "POST channels/own/messages", "POST messages/41/claim", "POST messages/41/done", "POST messages/41/release"} {
		method, path, _ := strings.Cut(ok, " ")
		a.status(a.do(a.request(method, "/api/v1/"+path, "{}")), 200)
		line, _ := m.last()
		if got, _ := url.PathUnescape(line); got != method+" /api/v1/"+path {
			t.Errorf("%s became %s", ok, line)
		}
	}
	file := a.status(a.get("/api/v1/files/7/content"), 200)
	if !strings.HasPrefix(file.Header.Get("Content-Disposition"), "attachment") || !strings.Contains(file.Header.Get("Content-Security-Policy"), "sandbox") || text(t, file) != "a file" {
		t.Errorf("%v", file.Header)
	}
	before := len(m.requests)
	for _, no := range []string{"GET wait", "POST ack", "GET stream", "PUT channels/general/follow", "DELETE channels/general/follow", "PUT me/follow-all", "PUT me/status",
		"GET admin/persons", "POST admin/agents", "GET webhooks", "POST webhooks", "DELETE webhooks/1", "GET agents", "POST agents/alice-claude/keys", "GET leases",
		"POST channels", "DELETE channels/general", "POST channels/general/hooks", "DELETE files/7", "GET gate/queue", "POST gate/queue/1/release",
		"GET channels/..%2Fadmin/messages", "GET channels/%2e%2e/messages", "GET channels/a%2Fb/messages", "GET messages/..", "GET messages/1x", "GET files/%2e%2e/content",
		"GET channels/general%3Fx/messages", "GET channels/A/messages"} {
		method, path, _ := strings.Cut(no, " ")
		if got := a.do(a.request(method, "/api/v1/"+path, "{}")); got.StatusCode < 300 {
			t.Errorf("%s: %d", no, got.StatusCode)
		}
	}
	for _, path := range []string{"/mcp", "/in/x", "/portal", "/oauth/token"} {
		a.post(path, "{}")
	}
	if len(m.requests) != before {
		t.Errorf("reached Myllra: %v", m.requests[before:])
	}
	for _, session := range []string{"", "laptop/shop", "default", "web", "a/b/web", "Phone/web", strings.Repeat("a", 60) + "/web"} {
		r := a.request("GET", "/api/v1/me", "")
		r.Header.Set(api.SessionHeader, session)
		if got := a.do(r); got.StatusCode != 400 {
			t.Errorf("took session %q", session)
		}
	}
	r := a.request("GET", "/api/v1/channels", "")
	r.Header.Set("Accept-Encoding", "gzip")
	packed := a.do(r)
	zip, err := gzip.NewReader(packed.Body)
	if err != nil {
		t.Fatal(err)
	}
	if body, _ := io.ReadAll(zip); !json.Valid(body) {
		t.Errorf("%s", body)
	}
	a.status(a.post("/api/v1/channels/general/messages", strings.Repeat("x", maxWrite+1)), 413)
}

func TestSignIn(t *testing.T) {
	m := startMyllra(t)
	a := start(t, m)
	var options map[string]any
	if err := json.Unmarshal([]byte(text(t, a.get("/auth/options"))), &options); err != nil || options["signed_in"] != false || options["oauth"] != true || options["key"] != true || options["push"] != true || options["portal"] != "https://myllra.example/portal" {
		t.Errorf("%v %v", options, err)
	}
	if got := a.signIn("?next=/c/general/41"); got != "/c/general/41" {
		t.Errorf("came back to %s", got)
	}
	if _, ok := a.jar[flowCookie]; ok {
		t.Error("the flow's cookie stays")
	}
	if got := text(t, a.get("/auth/options")); !strings.Contains(got, `"signed_in":true`) {
		t.Errorf("after signing in: %s", got)
	}
	a.status(a.get("/api/v1/me"), 200)
	if _, h := m.last(); h.Get("Authorization") != "Bearer access-1" {
		t.Errorf("%v", h)
	}

	to, _ := a.get("/auth/login?agent=alice-codex").Location()
	if to.Query().Get("requested_agent") != "alice-codex" {
		t.Errorf("%s", to)
	}
	if to, _ = a.get("/auth/login?agent=no%26good").Location(); to.Query().Has("requested_agent") {
		t.Errorf("%s", to)
	}
	for _, next := range []string{"//evil.example", "https://evil.example", "/\\evil.example", "/auth/login", "/c/%0d%0aX", "", "/" + strings.Repeat("a", 300)} {
		if got := a.signIn("?next=" + url.QueryEscape(next)); got != "/" {
			t.Errorf("next=%q leads to %s", next, got)
		}
	}
	if len(m.clients) != 1 {
		t.Errorf("registered %d times", len(m.clients))
	}

	// What does not belong to a sign-in this browser began signs no one in.
	b := start(t, m)
	b.get("/auth/login")
	for _, q := range []string{"?code=code&state=wrong", "?code=code", "?error=access_denied"} {
		if got := b.get("/auth/callback" + q).Header.Get("Location"); got != "/sign-in?problem=expired" {
			t.Errorf("%s: %s", q, got)
		}
	}
	login, _ := b.get("/auth/login").Location()
	b.clock.pass(11 * time.Minute)
	if got := b.get("/auth/callback?code=code&state=" + login.Query().Get("state")).Header.Get("Location"); got != "/sign-in?problem=expired" {
		t.Errorf("%s", got)
	}
	login, _ = b.get("/auth/login").Location()
	if got := b.get("/auth/callback?error=access_denied&state=" + login.Query().Get("state")).Header.Get("Location"); got != "/sign-in?problem=denied" {
		t.Errorf("%s", got)
	}
	if _, ok := b.jar[sessionCookie]; ok {
		t.Error("signed in")
	}

	m.noOAuth = true
	c := start(t, m)
	if got := c.get("/auth/login").Header.Get("Location"); got != "/sign-in?problem=off" {
		t.Errorf("%s", got)
	}
}

func TestARegistrationNoOneUsedIsMadeAgain(t *testing.T) {
	m := startMyllra(t)
	a := start(t, m)
	a.get("/auth/login")
	a.clock.pass(13 * time.Hour)
	a.signIn("")
	if len(m.clients) != 2 {
		t.Errorf("%d registrations", len(m.clients))
	}
	a.clock.pass(1000 * time.Hour)
	a.get("/auth/login")
	if len(m.clients) != 2 {
		t.Error("gave up a client that people signed in through")
	}
	// A gateway that starts anew takes the client from the first session it sees.
	b := start(t, m)
	b.clock.pass(1000 * time.Hour)
	b.jar = a.jar
	a.signIn("")
	b.get("/api/v1/me")
	b.get("/auth/login")
	if len(m.clients) != 2 {
		t.Error("registered again after a restart")
	}
}

func TestRenewalIsSharedAndSurvivesALostAnswer(t *testing.T) {
	m := startMyllra(t)
	a := start(t, m)
	a.signIn("")
	old := a.jar[sessionCookie]
	a.clock.pass(2 * time.Hour)

	m.slow = make(chan struct{})
	var wg sync.WaitGroup
	codes := make([]int, 20)
	for i := range codes {
		r := a.request("GET", "/api/v1/me", "")
		wg.Go(func() {
			w := httptest.NewRecorder()
			a.h.ServeHTTP(w, r)
			codes[i] = w.Code
		})
	}
	close(m.slow)
	wg.Wait()
	if m.trades != 2 || slices.ContainsFunc(codes, func(c int) bool { return c != 200 }) {
		t.Fatalf("%d trades, answers %v", m.trades, codes)
	}

	// The phone got none of those answers: it comes back with the spent token, the next morning too.
	a.jar[sessionCookie] = old
	a.status(a.get("/api/v1/me"), 200)
	a.clock.pass(10 * time.Hour)
	a.jar[sessionCookie] = old
	a.status(a.get("/api/v1/me"), 200)
	if a.jar[sessionCookie] == old || m.trades != 3 {
		t.Errorf("%d trades", m.trades)
	}

	// A server that is down for a moment signs no one out.
	a.clock.pass(2 * time.Hour)
	m.tokens = 503
	a.status(a.get("/api/v1/me"), 502)
	m.tokens = 0
	a.status(a.get("/api/v1/me"), 200)

	// A token that Myllra revoked does.
	m.mu.Lock()
	clear(m.access)
	m.mu.Unlock()
	a.status(a.get("/api/v1/me"), 401)
	if len(a.jar) != 0 {
		t.Error("the cookie stays")
	}
	a.signIn("")
	a.clock.pass(2 * time.Hour)
	m.tokens = 400
	a.status(a.get("/api/v1/me"), 401)
	if len(a.jar) != 0 {
		t.Error("the cookie stays")
	}
	if strings.Contains(a.log.String(), "refresh-") || strings.Contains(a.log.String(), "access-") {
		t.Error("the log has a token")
	}
}

func TestFeedComesAsItHappens(t *testing.T) {
	m := startMyllra(t)
	a := start(t, m)
	a.status(a.post("/auth/key", `{"key":"`+goodKey+`"}`), 204)
	srv := httptest.NewServer(a.h)
	defer srv.Close()
	req, _ := http.NewRequest("GET", srv.URL+"/api/v1/feed", nil)
	req.Header.Set(api.SessionHeader, device)
	req.Header.Set("Last-Event-ID", "41")
	req.AddCookie(&http.Cookie{Name: sessionCookie, Value: a.jar[sessionCookie]})
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.Header.Get("Content-Type") != "text/event-stream" || resp.Header.Get("X-Accel-Buffering") != "no" {
		t.Errorf("%v", resp.Header)
	}
	lines := bufio.NewReader(resp.Body)
	// Something comes before anything has happened, or a proxy may hold the whole answer back.
	for i, want := range []string{":\n", "\n", "id: 42\n", "data: {}\n", "\n"} {
		if i == 2 {
			m.events <- "id: 42\ndata: {}\n\n"
		}
		if got, err := lines.ReadString('\n'); got != want || err != nil {
			t.Fatalf("%q %v", got, err)
		}
	}
	m.events <- ": quiet\n"
	if got, _ := lines.ReadString('\n'); got != ": quiet\n" {
		t.Errorf("%q", got)
	}
	close(m.events)
	if _, err := lines.ReadString('\n'); err != io.EOF {
		t.Errorf("%v", err)
	}
	if line, h := m.last(); line != "GET /api/v1/feed" || h.Get("Last-Event-ID") != "41" {
		t.Errorf("%s %v", line, h)
	}
}

func TestPush(t *testing.T) {
	m := startMyllra(t)
	browser := pushtest.StartService(t)
	taken := func() int { return len(browser.Notes()) }
	a := start(t, m)
	a.status(a.get("/push/status"), 401)
	a.status(a.post("/auth/key", `{"key":"`+goodKey+`"}`), 204)
	gone, fine := "HTTP 410", "HTTP 503"
	m.hooks = []api.WebhookInfo{
		{ID: 1, Session: "laptop/shop", URL: "https://elsewhere.example/hook", Failures: 9, LastError: &gone},
		{ID: 2, Session: "old-1/web", URL: public + "/push/hook", Failures: 3, LastError: &gone},
		{ID: 3, Session: "tablet-1/web", URL: public + "/push/hook", Failures: 3, LastError: &fine},
	}
	on := func() bool {
		t.Helper()
		var got struct {
			Key string `json:"key"`
			On  bool   `json:"on"`
		}
		if err := json.Unmarshal([]byte(text(t, a.status(a.get("/push/status"), 200))), &got); err != nil || got.Key == "" {
			t.Fatalf("%+v %v", got, err)
		}
		return got.On
	}
	ids := func() (ids []int64) {
		for _, h := range m.hooks {
			ids = append(ids, h.ID)
		}
		return ids
	}
	if on() {
		t.Error("on before it was turned on")
	}
	body := `{"hello":true,"prefs":{"mentions":true,"external":true},"subscription":` + string(pushtest.NewBrowser(t).Subscription(t, browser.URL+"/x")) + `}`
	browser.Answer(410)
	a.status(a.post("/push/subscribe", body), 502)
	if len(m.created) != 0 {
		t.Error("set up a device that cannot be reached")
	}
	browser.Answer(201)
	a.status(a.post("/push/subscribe", body), 200)
	if !on() || taken() != 2 || !slices.Equal(ids(), []int64{1, 3, 101}) {
		t.Errorf("taken %d, webhooks %v", taken(), ids())
	}
	made := m.created[0]
	token := strings.TrimPrefix(*made.Authorization, "Bearer ")
	grant, hookSecret, err := a.g.grants.Open(token)
	if err != nil || grant.Owner != "alice" || !grant.Prefs.Mentions || grant.Prefs.Replies || *made.Secret != hookSecret || made.URL != public+"/push/hook" || !made.AllowUntrustedExternal {
		t.Errorf("%+v %v", grant, err)
	}
	if strings.Contains(token, "127.0.0.1") {
		t.Error("the token shows the endpoint")
	}

	// Again, as after a change of what to be told of: the one before goes.
	a.status(a.post("/push/subscribe", strings.Replace(body, `"hello":true,`, "", 1)), 200)
	if taken() != 2 || !slices.Equal(ids(), []int64{1, 3, 102}) {
		t.Errorf("taken %d, webhooks %v", taken(), ids())
	}
	m.hooks[2].Failures, m.hooks[2].LastError = 1, &gone
	if on() {
		t.Error("says on although the browser gave it up")
	}
	// The other device shows, and can be turned off from here: it may be lost.
	if got := text(t, a.get("/push/status")); !strings.Contains(got, `"session":"tablet-1/web"`) || !strings.Contains(got, `"works":false`) || strings.Contains(got, "laptop/shop") {
		t.Errorf("%s", got)
	}
	m.hooks[2].Failures = 0
	a.status(a.post("/push/unsubscribe", `{"session":"tablet-1/web"}`), 204)
	if !slices.Equal(ids(), []int64{1, 102}) || !on() {
		t.Errorf("webhooks %v", ids())
	}
	a.status(a.post("/push/unsubscribe", `{"session":"laptop/shop"}`), 204)
	a.status(a.post("/push/unsubscribe", `nonsense`), 400)
	if !slices.Equal(ids(), []int64{1, 102}) {
		t.Errorf("another program's webhook went: %v", ids())
	}
	a.status(a.post("/push/unsubscribe", ""), 204)
	a.status(a.post("/push/subscribe", body), 200)
	a.status(a.post("/auth/logout", ""), 204)
	if !slices.Equal(ids(), []int64{1}) || len(a.jar) != 0 {
		t.Errorf("after signing out: webhooks %v, cookies %v", ids(), a.jar)
	}
	if strings.Contains(a.log.String(), browser.URL) {
		t.Error("the log has an endpoint")
	}

	// The list of push services holds outside of tests.
	private, _, _ := push.NewVapidKey()
	vapid, _ := push.NewVapid(private, "https://example.com")
	strict := start(t, m, func(c *Config) { c.Push = push.NewSender(vapid, false) })
	strict.status(strict.post("/auth/key", `{"key":"`+goodKey+`"}`), 204)
	strict.status(strict.post("/push/subscribe", body), 400)
	without := start(t, m, func(c *Config) { c.Push = nil })
	without.status(without.get("/push/status"), 404)
	without.status(without.post("/push/hook", "{}"), 405)
}

func TestLogoutWorksWhileMyllraIsDown(t *testing.T) {
	m := startMyllra(t)
	a := start(t, m)
	a.status(a.post("/auth/key", `{"key":"`+goodKey+`"}`), 204)
	m.Close()
	a.status(a.get("/api/v1/me"), 502)
	if len(a.jar) != 1 {
		t.Error("signed out because Myllra is down")
	}
	a.status(a.post("/auth/logout", ""), 204)
	if len(a.jar) != 0 {
		t.Error("still signed in")
	}
}
