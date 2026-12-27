package gateway

import (
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/tlsx"
	"github.com/srcfl/myllra/internal/version"
	"github.com/srcfl/myllra/pwa/push"
)

// Gateway answers the app's requests. Make one with New.
type Gateway struct {
	cfg    Config
	files  *files
	seals  *seals
	grants *push.Keys
	oauth  *oauth
	http   *http.Client
	now    func() time.Time
}

// userAgent is how the gateway names itself to Myllra, which shows it beside the session.
var userAgent = "myllra-web/" + version.Version

// New makes the gateway's handler.
func New(cfg Config) (http.Handler, error) {
	g, err := build(cfg)
	if err != nil {
		return nil, err
	}
	return g.handler(), nil
}

func build(cfg Config) (*Gateway, error) {
	f, err := readFiles(cfg.App)
	if err != nil {
		return nil, err
	}
	s, err := newSeals(cfg.Secret, cfg.Previous)
	if err != nil {
		return nil, err
	}
	grants, err := push.NewKeys(cfg.Secret, cfg.Previous)
	if err != nil {
		return nil, err
	}
	g := &Gateway{cfg: cfg, files: f, seals: s, grants: grants, now: time.Now, http: &http.Client{
		Transport: tlsx.Transport(10 * time.Second),
		// Myllra's API redirects nowhere, and a token must not follow one.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
	g.oauth = newOAuth(g)
	return g, nil
}

func (g *Gateway) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "version": version.Version})
	})

	mux.HandleFunc("GET /auth/options", g.signInOptions)
	mux.HandleFunc("GET /auth/login", g.login)
	mux.HandleFunc("GET /auth/callback", g.callback)
	mux.HandleFunc("POST /auth/key", g.own(g.keyLogin))
	mux.HandleFunc("POST /auth/logout", g.own(g.logout))

	// All the app does with Myllra. It never asks for wait, ack, stream or follow: those take an
	// agent's deliveries or change what wakes it. What is not here is not reachable through it.
	for _, pattern := range []string{"me", "who", "open", "channels", "channels/{channel}/messages", "messages/{id}", "files/{id}/content"} {
		mux.HandleFunc("GET "+api.APIPrefix+"/"+pattern, g.pass)
	}
	mux.HandleFunc("GET "+api.APIPrefix+"/feed", g.feed)
	for _, pattern := range []string{"channels/{channel}/messages", "messages/{id}/claim", "messages/{id}/done", "messages/{id}/release"} {
		mux.HandleFunc("POST "+api.APIPrefix+"/"+pattern, g.own(g.pass))
	}
	mux.HandleFunc("GET "+api.APIPrefix+"/", func(w http.ResponseWriter, _ *http.Request) {
		fail(w, http.StatusNotFound, "not_found", "The web app has no use for this.")
	})

	if g.cfg.Push != nil {
		mux.Handle("POST /push/hook", &push.Hook{Keys: g.grants, Sender: g.cfg.Push, App: g.cfg.Public, Log: g.cfg.Log, Now: g.now})
		mux.HandleFunc("GET /push/status", g.pushStatus)
		mux.HandleFunc("POST /push/subscribe", g.own(g.pushSubscribe))
		mux.HandleFunc("POST /push/unsubscribe", g.own(g.pushUnsubscribe))
	}
	mux.HandleFunc("GET /", g.files.serve)
	return g.headers(mux)
}

// headers go on every answer. An answer of the app's own pages adds its policy.
func (g *Gateway) headers(next http.Handler) http.Handler {
	secure := strings.HasPrefix(g.cfg.Public, "https://")
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "same-origin")
		h.Set("Cross-Origin-Opener-Policy", "same-origin")
		h.Set("Cross-Origin-Resource-Policy", "same-origin")
		h.Set("Content-Security-Policy", "default-src 'none'; frame-ancestors 'none'; sandbox")
		h.Set("Cache-Control", "no-store")
		if secure {
			h.Set("Strict-Transport-Security", "max-age=31536000")
		}
		next.ServeHTTP(w, r)
	})
}

// ownHeader must be on every request that changes something. Another site's page cannot set it
// without asking the gateway first, which never agrees.
const ownHeader = "Myllra-Web"

// own lets a request through only when the app itself made it. The cookie is SameSite=Strict too, but
// a sibling of the app's host name counts as the same site.
func (g *Gateway) own(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(ownHeader) == "" || r.Header.Get("Origin") != g.cfg.Public {
			fail(w, http.StatusForbidden, "forbidden", "This request did not come from the app.")
			return
		}
		next(w, r)
	}
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

// fail answers in the shape of Myllra's own errors, so that the app reads one kind.
func fail(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, map[string]any{"error": map[string]string{"code": code, "message": message}})
}
