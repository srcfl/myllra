// Package acceptance_test runs the web app's gateway against a real Myllra server: signing in,
// reading, writing and notifications, from a message on the server to the note a browser decrypts.
// TestInABrowser hands the same to Playwright. It needs the test database, as the tests of the
// server do.
package acceptance_test

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/srcfl/myllra/internal/server"
	"github.com/srcfl/myllra/internal/testkit"
	"github.com/srcfl/myllra/pwa/gateway"
	"github.com/srcfl/myllra/pwa/push"
	"github.com/srcfl/myllra/pwa/push/pushtest"
	"github.com/srcfl/myllra/pwa/web"
)

func TestMain(m *testing.M) { testkit.Main(m) }

const (
	soon = 15 * time.Second
	// domain is the one Google says people are from.
	domain = "example.com"
)

var b64 = base64.RawURLEncoding

// stack is everything a person with the app meets.
type stack struct {
	*testkit.Server
	// App is the gateway's address.
	App    string
	google *google
	push   *pushtest.Service
}

func start(t *testing.T) *stack {
	t.Helper()
	s := &stack{google: startGoogle(t), push: pushtest.StartService(t)}
	// The server tells browsers where its sign-in is, so it must know its own port beforehand.
	bind := freePort(t)
	id, secret := "the-server", "its-secret"
	s.Server = testkit.Start(t, func(c *server.Config) {
		c.Bind = bind
		c.PublicURL = "http://" + bind.String()
		c.GoogleClientID, c.GoogleClientSecret = &id, &secret
		c.GoogleAllowedDomains = []string{domain}
		c.GoogleIssuerURL = s.google.URL
		c.GoogleAuthURL = s.google.URL + "/auth"
		c.GoogleTokenURL = s.google.URL + "/token"
		c.GoogleJWKSURL = s.google.URL + "/jwks.json"
	})
	private, _, err := push.NewVapidKey()
	if err != nil {
		t.Fatal(err)
	}
	vapid, err := push.NewVapid(private, "https://example.com")
	if err != nil {
		t.Fatal(err)
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s.App = "http://" + l.Addr().String()
	cfg := gateway.Config{
		Upstream: s.URL, Public: s.App, Secret: rand.Text() + rand.Text(), KeyLogin: true,
		Push: push.NewSender(vapid, true), Log: slog.New(slog.NewTextHandler(t.Output(), nil)),
	}
	if app, ok := web.Built(); ok {
		cfg.App = app
	}
	h, err := gateway.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	srv := &httptest.Server{Listener: l, Config: &http.Server{Handler: h}}
	srv.Start()
	// Feeds are open as long as a browser wants them.
	t.Cleanup(func() { srv.CloseClientConnections(); srv.Close() })
	return s
}

func freePort(t *testing.T) netip.AddrPort {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).AddrPort()
}

// google is the part of Google that Myllra's sign-in uses. Its page asks nothing: it says at once
// that the person set in who signed in.
type google struct {
	*httptest.Server
	key *ecdsa.PrivateKey

	mu     sync.Mutex
	who    string // an email address
	tokens map[string]string
}

func startGoogle(t *testing.T) *google {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	g := &google{key: key, who: "dana@" + domain, tokens: map[string]string{}}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /auth", g.auth)
	mux.HandleFunc("POST /token", func(w http.ResponseWriter, r *http.Request) {
		g.mu.Lock()
		defer g.mu.Unlock()
		answer(w, map[string]any{"id_token": g.tokens[r.FormValue("code")]})
	})
	mux.HandleFunc("GET /jwks.json", func(w http.ResponseWriter, _ *http.Request) {
		point, _ := g.key.PublicKey.Bytes()
		answer(w, map[string]any{"keys": []any{map[string]any{
			"kid": "k1", "kty": "EC", "use": "sig", "alg": "ES256", "crv": "P-256",
			"x": b64.EncodeToString(point[1:33]), "y": b64.EncodeToString(point[33:]),
		}}})
	})
	g.Server = httptest.NewServer(mux)
	t.Cleanup(g.Close)
	return g
}

func (g *google) auth(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	defer g.mu.Unlock()
	now, part := time.Now().Unix(), func(v any) string { b, _ := json.Marshal(v); return b64.EncodeToString(b) }
	input := part(map[string]any{"alg": "ES256", "kid": "k1", "typ": "JWT"}) + "." + part(map[string]any{
		"iss": g.URL, "aud": r.FormValue("client_id"), "nonce": r.FormValue("nonce"), "iat": now, "exp": now + 300,
		"email": g.who, "email_verified": true, "name": "Dana",
	})
	digest := sha256.Sum256([]byte(input))
	x, y, err := ecdsa.Sign(rand.Reader, g.key, digest[:])
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	sig, code := make([]byte, 64), rand.Text()
	x.FillBytes(sig[:32])
	y.FillBytes(sig[32:])
	g.tokens[code] = input + "." + b64.EncodeToString(sig)
	http.Redirect(w, r, r.FormValue("redirect_uri")+"?"+url.Values{"code": {code}, "state": {r.FormValue("state")}}.Encode(), http.StatusFound)
}

func answer(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

// phone is a browser with the app, without the app: it makes the requests the app makes.
type phone struct {
	t      *testing.T
	s      *stack
	device string
	http   http.Client
}

func (s *stack) phone(t *testing.T, device string) *phone {
	t.Helper()
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	return &phone{t: t, s: s, device: device + "/web", http: http.Client{Jar: secureJar{jar}, Timeout: soon}}
}

// secureJar sends Secure cookies to this machine over http, as browsers do.
type secureJar struct{ http.CookieJar }

func (j secureJar) SetCookies(u *url.URL, c []*http.Cookie) { j.CookieJar.SetCookies(https(u), c) }
func (j secureJar) Cookies(u *url.URL) []*http.Cookie       { return j.CookieJar.Cookies(https(u)) }

// https is u as if it were https. Cookies do not tell ports apart, but this machine's servers do not
// share names of cookies either.
func https(u *url.URL) *url.URL {
	c := *u
	c.Scheme = "https"
	return &c
}

// send makes a request and gives its status; v takes the answer when there is one.
func (p *phone) send(method, path string, body, v any) int {
	p.t.Helper()
	var r io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			p.t.Fatal(err)
		}
		r = strings.NewReader(string(b))
	}
	req, err := http.NewRequestWithContext(p.t.Context(), method, p.s.App+path, r)
	if err != nil {
		p.t.Fatal(err)
	}
	req.Header.Set("Myllra-Session", p.device)
	if method != http.MethodGet {
		req.Header.Set("Origin", p.s.App)
		req.Header.Set("Myllra-Web", "1")
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := p.http.Do(req)
	if err != nil {
		p.t.Fatal(err)
	}
	defer resp.Body.Close()
	got, err := io.ReadAll(resp.Body)
	if err != nil {
		p.t.Fatal(err)
	}
	if v != nil {
		if err := json.Unmarshal(got, v); err != nil {
			p.t.Fatalf("%s %s: HTTP %d: %v in %.300s", method, path, resp.StatusCode, err, got)
		}
	}
	return resp.StatusCode
}

func (p *phone) want(status int, method, path string, body, v any) {
	p.t.Helper()
	if got := p.send(method, path, body, v); got != status {
		p.t.Fatalf("%s %s: HTTP %d, want %d", method, path, got, status)
	}
}

func (p *phone) withKey(key string) *phone {
	p.t.Helper()
	p.want(http.StatusNoContent, "POST", "/auth/key", map[string]any{"key": key}, nil)
	return p
}
