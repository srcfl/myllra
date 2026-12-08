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
	"github.com/srcfl/myllra/internal/tokens"
)

// PublicURL is what a test server sets as its public address; hook URLs start with it.
const PublicURL = "http://myllra.test"

// ServerPool is the database connections each test server may use for requests; its LISTEN
// takes one more.
const ServerPool = 4

// Server is a running server on its own database (TestServer in tests/common).
type Server struct {
	// URL is http://127.0.0.1:<port>, no trailing slash.
	URL string
	// AdminToken is nil when the admin API is off.
	AdminToken *string
	// DB is a direct pool to the test database, for checks and for changes the API does not
	// offer, such as making a claim run out.
	DB *db.DB
	// DBName is the test database's name, myllra_<random>_test.
	DBName string

	// config is what the server was started with, and after the first start its real address,
	// so Restart comes back on the same port.
	config server.Config
	proc   serverProcess
	log    *testLog
}

// serverProcess is the server under test: this build's, in the test's process, or the binary
// MYLLRA_TEST_BIN names, as myllra serve in a process of its own.
type serverProcess interface {
	// shutdown stops the server the way SIGTERM does, and waits until it has.
	shutdown(t testing.TB)
	// end ends it when the test does: a child is killed, as the Rust harness's Drop did.
	end()
}

// inProcess is this build's server, running in the test's process.
type inProcess struct{ running *server.Running }

func (p inProcess) shutdown(testing.TB) { p.running.Shutdown(context.Background()) }
func (p inProcess) end()                { p.running.Shutdown(context.Background()) }

// WithoutAdmin starts a server whose admin API is off. People, agents and keys can still be made
// with Server.SeedAgent, which writes to the database directly.
func WithoutAdmin(c *server.Config) { c.AdminToken = nil }

// Start makes a fresh migrated database and starts a server on it with the admin API on, and stops it
// and drops the database when t ends. Each customize changes the configuration first, in order:
// WithoutAdmin, or a func of the test's own. The server's log is shown when t fails.
func Start(t testing.TB, customize ...func(*server.Config)) *Server {
	t.Helper()
	url, name := newDatabase(t, true)
	token := randomText(48)
	pool := uint32(ServerPool)
	cfg := server.DefaultConfig()
	cfg.DatabaseURL = url
	cfg.Bind = netip.AddrPortFrom(netip.AddrFrom4([4]byte{127, 0, 0, 1}), 0)
	cfg.AdminToken = &token
	cfg.PublicURL = PublicURL
	cfg.PoolSize = &pool
	cfg.WebhooksLocal = true
	for _, change := range customize {
		change(&cfg)
	}
	s := &Server{AdminToken: cfg.AdminToken, DBName: name, config: cfg, log: &testLog{}}
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("the server's log:\n%s", s.log.String())
		}
	})
	t.Cleanup(func() {
		if s.proc != nil {
			s.proc.end()
		}
	})
	s.start(t, "the server starts")
	s.URL = "http://" + s.config.Bind.String()
	s.DB = open(t, url)
	return s
}

// start starts the server with s.config, and writes the address it really listens on back
// into it. expect is what t says when the server does not start.
func (s *Server) start(t testing.TB, expect string) {
	t.Helper()
	if bin := externalBinary(t); bin != "" {
		s.proc = startChild(t, bin, &s.config, s.log)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	running, err := server.Start(ctx, s.config, slog.New(slog.NewJSONHandler(s.log, &slog.HandlerOptions{Level: slog.LevelDebug})))
	if err != nil {
		t.Fatalf("%s: %v", expect, err)
	}
	s.proc = inProcess{running}
	s.config.Bind = running.Addr
}

// Shutdown stops the server the way SIGTERM would, and waits until it has. The database stays.
// A server in a process of its own must exit, successfully, within 15 seconds, or t fails.
func (s *Server) Shutdown(t testing.TB) {
	t.Helper()
	if s.proc != nil {
		s.proc.shutdown(t)
		s.proc = nil
	}
}

// Restart stops the server if it runs, then starts it again on the same address and database,
// as a deploy does. Clients that knew the old server reach the new one at the same URL.
func (s *Server) Restart(t testing.TB) {
	t.Helper()
	s.Shutdown(t)
	s.start(t, "the server starts again on the same address")
}

// Anon is a client with no key.
func (s *Server) Anon() *API { return &API{http: httpClient, base: s.URL} }

// Agent is a client that sends this key.
func (s *Server) Agent(key string) *API {
	a := s.Anon()
	a.key = &key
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
	s.Admin().Post(t, "admin/persons", map[string]any{"handle": handle, "name": "Person " + handle}).
		Expect(t, http.StatusCreated).JSON(t, &made)
	return made.Person
}

// CreateAgent makes an agent of owner, of kind "test", through the admin API.
func (s *Server) CreateAgent(t testing.TB, handle, owner string) api.AgentInfo {
	t.Helper()
	var made api.AgentResponse
	s.Admin().Post(t, "admin/agents", map[string]any{"handle": handle, "owner": owner, "kind": "test"}).
		Expect(t, http.StatusCreated).JSON(t, &made)
	return made.Agent
}

// CreateKey makes a key for the agent and returns the key itself.
func (s *Server) CreateKey(t testing.TB, agent string) string {
	t.Helper()
	var made api.KeyResponse
	s.Admin().Post(t, "admin/agents/"+agent+"/keys", map[string]any{}).
		Expect(t, http.StatusCreated).JSON(t, &made)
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

// SeedAgent is PersonWithAgent straight into the database, for a server whose admin API is off:
// the person (named as their handle) with an own channel, the agent, and a key, which it
// returns.
func (s *Server) SeedAgent(t testing.TB, person, agent string) string {
	t.Helper()
	ctx := context.Background()
	var personID, agentID int64
	if err := s.DB.Pool.QueryRow(ctx, "insert into persons (handle, name) values ($1, $1) returning id", person).Scan(&personID); err != nil {
		t.Fatalf("insert a person: %v", err)
	}
	if _, err := s.DB.Pool.Exec(ctx, "insert into channels (name, kind, owner_id) values ($1, 'own', $2)", "own-"+person, personID); err != nil {
		t.Fatalf("insert an own channel: %v", err)
	}
	if err := s.DB.Pool.QueryRow(ctx, "insert into agents (handle, name, owner_id) values ($1, $1, $2) returning id", agent, personID).Scan(&agentID); err != nil {
		t.Fatalf("insert an agent: %v", err)
	}
	key := api.AgentKeyPrefix + randomText(43)
	hash := tokens.Hash(key)
	if _, err := s.DB.Pool.Exec(ctx, "insert into agent_keys (agent_id, hash, prefix) values ($1, $2, $3)",
		agentID, hash[:], key[:tokens.KeyPrefixChars]); err != nil {
		t.Fatalf("insert a key: %v", err)
	}
	return key
}

// ExpireClaim makes the claim on this message run out, by moving its end into the past.
func (s *Server) ExpireClaim(t testing.TB, messageID int64) {
	t.Helper()
	if _, err := s.DB.Pool.Exec(context.Background(),
		"update claims set expires_at = now() - interval '1 second' where message_id = $1", messageID); err != nil {
		t.Fatalf("expire a claim: %v", err)
	}
}

// HasCursor reports whether this agent's session has a cursor, which its first wait makes.
func (s *Server) HasCursor(t testing.TB, agent, session string) bool {
	t.Helper()
	var has bool
	err := s.DB.Pool.QueryRow(context.Background(),
		`select exists (select 1 from cursors c join agents a on a.id = c.agent_id
		                 where a.handle = $1 and c.session = $2)`, agent, session).Scan(&has)
	if err != nil {
		t.Fatalf("look for a cursor: %v", err)
	}
	return has
}

// AckedID is how far this agent's session has acked, or 0 when it has no cursor.
func (s *Server) AckedID(t testing.TB, agent, session string) int64 {
	t.Helper()
	var id int64
	err := s.DB.Pool.QueryRow(context.Background(),
		`select coalesce((select c.acked_id from cursors c join agents a on a.id = c.agent_id
		                   where a.handle = $1 and c.session = $2), 0)`, agent, session).Scan(&id)
	if err != nil {
		t.Fatalf("read a cursor: %v", err)
	}
	return id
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

// HookPath is the path of a hook's address, to post to this server: /in/<token>.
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

func (l *testLog) String() string { return l.since(0) }

// len is how much has been logged so far.
func (l *testLog) len() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Len()
}

// since is what was logged from byte from on.
func (l *testLog) since(from int) string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return string(l.buf.Bytes()[from:])
}

// randomText is chars letters and digits.
func randomText(chars int) string {
	const alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789"
	b := make([]byte, chars)
	_, _ = rand.Read(b)
	for i := range b {
		b[i] = alphabet[int(b[i])%len(alphabet)]
	}
	return string(b)
}
