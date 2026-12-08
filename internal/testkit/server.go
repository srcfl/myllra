package testkit

import (
	"bytes"
	"context"
	"crypto/rand"
	"log/slog"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/db"
	"github.com/srcfl/myllra/internal/server"
)

// PublicURL is what a test server sets as its public address; hook URLs start with it.
const PublicURL = "http://myllra.test"

// ServerPool is the database connections each test server may use for requests; its LISTEN
// takes one more.
const ServerPool = 4

// Server is a running server on its own database.
type Server struct {
	// URL is http://127.0.0.1:<port>, no trailing slash.
	URL string
	// AdminToken is nil when the admin API is off.
	AdminToken *string
	// DB is a direct pool to the test database, for checks and changes the API does not offer.
	DB *db.DB
	// Config is what the server was started with, and after the first start its real address,
	// so Restart comes back on the same port.
	Config server.Config

	running *server.Running
	log     *testLog
}

// Start starts a server with the admin API on, on a fresh database, and stops it when t ends;
// customize may change the configuration first (nil changes nothing). The server's log is
// shown when t fails.
func Start(t testing.TB, customize func(*server.Config)) *Server {
	t.Helper()
	url := EmptyDB(t)
	token := randomText(48)
	pool := uint32(ServerPool)
	cfg := server.DefaultConfig()
	cfg.DatabaseURL = url
	cfg.Bind = netip.AddrPortFrom(netip.AddrFrom4([4]byte{127, 0, 0, 1}), 0)
	cfg.AdminToken = &token
	cfg.PublicURL = PublicURL
	cfg.PoolSize = &pool
	cfg.WebhooksLocal = true
	if customize != nil {
		customize(&cfg)
	}
	s := &Server{AdminToken: cfg.AdminToken, Config: cfg, log: &testLog{}}
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("the server's log:\n%s", s.log.String())
		}
	})
	s.start(t)
	s.Config.Bind = s.running.Addr
	s.URL = "http://" + s.running.Addr.String()
	s.DB = open(t, url)
	t.Cleanup(s.Shutdown)
	return s
}

func (s *Server) start(t testing.TB) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	running, err := server.Start(ctx, s.Config, slog.New(slog.NewJSONHandler(s.log, &slog.HandlerOptions{Level: slog.LevelDebug})))
	if err != nil {
		t.Fatalf("the server starts: %v", err)
	}
	s.running = running
}

// Shutdown stops the server the way SIGTERM would, and waits until it has. The database stays.
func (s *Server) Shutdown() {
	if s.running != nil {
		s.running.Shutdown(context.Background())
		s.running = nil
	}
}

// Restart stops the server if it runs, then starts it again on the same address and database,
// as a deploy does. Clients that knew the old server reach the new one at the same URL.
func (s *Server) Restart(t testing.TB) {
	t.Helper()
	s.Shutdown()
	s.start(t)
}

// Anon is a client with no key.
func (s *Server) Anon() *API { return &API{Base: s.URL, HTTP: httpClient} }

// Agent is a client that sends this key.
func (s *Server) Agent(key string) *API {
	a := s.Anon()
	a.Key = &key
	return a
}

// Admin is a client that sends the admin token. It panics when the admin API is off.
func (s *Server) Admin() *API {
	if s.AdminToken == nil {
		panic("this server runs without an admin token")
	}
	return s.Agent(*s.AdminToken)
}

// CreatePerson makes a person named "Person <handle>" through the admin API.
func (s *Server) CreatePerson(t testing.TB, handle string) api.PersonInfo {
	t.Helper()
	var made api.PersonResponse
	s.Admin().Post(t, "admin/persons", map[string]any{"handle": handle, "name": "Person " + handle}).Expect(t, http.StatusCreated, &made)
	return made.Person
}

// CreateAgent makes an agent of owner, of kind "test", through the admin API.
func (s *Server) CreateAgent(t testing.TB, handle, owner string) api.AgentInfo {
	t.Helper()
	var made api.AgentResponse
	s.Admin().Post(t, "admin/agents", map[string]any{"handle": handle, "owner": owner, "kind": "test"}).Expect(t, http.StatusCreated, &made)
	return made.Agent
}

// CreateKey makes a key for the agent and returns the key itself.
func (s *Server) CreateKey(t testing.TB, agent string) string {
	t.Helper()
	var made api.KeyResponse
	s.Admin().Post(t, "admin/agents/"+agent+"/keys", map[string]any{}).Expect(t, http.StatusCreated, &made)
	if made.Secret == nil {
		t.Fatal("a new key comes with its secret")
	}
	return *made.Secret
}

// NewAgent makes an agent of an existing person, with a key, as a client.
func (s *Server) NewAgent(t testing.TB, handle, owner string) *API {
	t.Helper()
	s.CreateAgent(t, handle, owner)
	return s.Agent(s.CreateKey(t, handle))
}

// PersonWithAgent makes a person with one agent and a key, as a client of that agent.
func (s *Server) PersonWithAgent(t testing.TB, person, agent string) *API {
	t.Helper()
	s.CreatePerson(t, person)
	return s.NewAgent(t, agent, person)
}

// NewestID is the newest message id in the database, or 0.
func (s *Server) NewestID(t testing.TB) int64 {
	t.Helper()
	var id int64
	if err := s.DB.Pool.QueryRow(context.Background(), "select coalesce(max(id), 0) from messages").Scan(&id); err != nil {
		t.Fatalf("read the newest id: %v", err)
	}
	return id
}

// HookPath is the path of a hook's address on this server: /in/<token>.
func HookPath(t testing.TB, hookURL string) string {
	t.Helper()
	path, ok := strings.CutPrefix(hookURL, PublicURL)
	if !ok {
		t.Fatalf("a hook URL starts with the public URL: %s", hookURL)
	}
	return path
}

// testLog keeps what a test server logs, to show when the test fails.
type testLog struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *testLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *testLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

func randomText(chars int) string {
	const alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789"
	b := make([]byte, chars)
	_, _ = rand.Read(b)
	for i := range b {
		b[i] = alphabet[int(b[i])%len(alphabet)]
	}
	return string(b)
}
