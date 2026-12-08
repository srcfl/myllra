package testkit

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/db"
	"github.com/srcfl/myllra/internal/jsonx"
	"github.com/srcfl/myllra/internal/server"
)

// PublicURL is what a test server sets as its public address; hook URLs start with it.
const PublicURL = "http://myllra.test"

// ServerPool is the database connections each test server may use for requests; its LISTEN
// takes one more.
const ServerPool = 4

// DirectPool is the size of the pool a test gets to its own database.
const DirectPool = 4

// slots allows at most this many test databases at once in one test binary. Postgres on the
// test machine also serves other databases, so the harness keeps its share of connections
// small: six servers with their direct pools stay under about 60.
var slots = make(chan struct{}, 6)

// httpClient is shared by every API; a request gives up after 60 seconds.
var httpClient = &http.Client{Timeout: 60 * time.Second}

// CheckTestURL checks TEST_DATABASE_URL before anything connects through it: it must be a
// postgres URL whose path names a database ending in _test, and nothing in its query may name
// another database. A dbname= parameter overrides the path, so a URL such as
// .../x_test?dbname=myllra would pass a check of the path alone and reach myllra. pgx reads
// database= and a service file the same way, so those are refused too, and the name pgx would
// really use is checked last.
func CheckTestURL(raw string) (*url.URL, error) {
	parsed, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("TEST_DATABASE_URL is no URL: %w", err)
	}
	if parsed.Scheme == "" || parsed.Opaque != "" {
		return nil, errors.New("TEST_DATABASE_URL is no URL: relative URL without a base")
	}
	for _, pair := range strings.FieldsFunc(parsed.RawQuery, func(r rune) bool { return r == '&' || r == ';' }) {
		key, _, _ := strings.Cut(pair, "=")
		if decoded, err := url.QueryUnescape(key); err == nil {
			key = decoded
		}
		switch strings.ToLower(key) {
		case "dbname", "database", "service", "servicefile":
			return nil, fmt.Errorf("TEST_DATABASE_URL names a database in its query (%s=...); name it in the path only", key)
		}
	}
	name := strings.TrimLeft(parsed.Path, "/")
	if len(name) <= len("_test") || !strings.HasSuffix(name, "_test") || strings.Contains(name, "/") {
		return nil, fmt.Errorf("TEST_DATABASE_URL names the database %q; the tests only run against one whose name ends in _test", name)
	}
	cfg, err := pgx.ParseConfig(raw)
	if err != nil {
		return nil, fmt.Errorf("TEST_DATABASE_URL is no URL: %w", err)
	}
	if cfg.Database != name {
		return nil, fmt.Errorf("TEST_DATABASE_URL reaches the database %q, not %q", cfg.Database, name)
	}
	return parsed, nil
}

// baseURL is TEST_DATABASE_URL, checked. t fails when it is unset: a run without the database
// would pass while proving less than it seems to.
func baseURL(t testing.TB) *url.URL {
	t.Helper()
	raw := os.Getenv("TEST_DATABASE_URL")
	if raw == "" {
		t.Fatal("TEST_DATABASE_URL is not set. Point it at a Postgres database whose name ends in " +
			"_test, such as postgres://myllra:myllra@127.0.0.1:5432/myllra_test; each test makes " +
			"and drops its own database through it.")
	}
	parsed, err := CheckTestURL(raw)
	if err != nil {
		t.Fatal(err)
	}
	return parsed
}

// EmptyDB makes a fresh database named myllra_<random>_test, with nothing in it, through
// TEST_DATABASE_URL, and drops it again when t ends, also when it fails. It returns the new
// database's URL. t fails when TEST_DATABASE_URL is unset.
//
// It never writes to the database TEST_DATABASE_URL names, and drops only databases it made.
func EmptyDB(t testing.TB) string {
	t.Helper()
	base := baseURL(t)
	slots <- struct{}{}
	t.Cleanup(func() { <-slots })

	name := "myllra_" + randomHex(16) + "_test"
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	conn, err := pgx.Connect(ctx, base.String())
	if err != nil {
		t.Fatalf("connect through TEST_DATABASE_URL: %v", err)
	}
	_, err = conn.Exec(ctx, `create database "`+name+`"`)
	_ = conn.Close(ctx)
	if err != nil {
		t.Fatalf("create the test database: %v", err)
	}
	t.Cleanup(func() { dropDatabase(base.String(), name) })

	made := *base
	made.Path = "/" + name
	made.RawPath = ""
	return made.String()
}

// dropDatabase drops a database the harness made. with (force) ends any connection left.
func dropDatabase(base, name string) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	conn, err := pgx.Connect(ctx, base)
	if err == nil {
		_, err = conn.Exec(ctx, `drop database if exists "`+name+`" with (force)`)
		_ = conn.Close(ctx)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "could not drop test database %s: %v\n", name, err)
	}
}

// NewDB makes a fresh migrated database for t and drops it when t ends. t fails when
// TEST_DATABASE_URL is unset.
func NewDB(t testing.TB) *db.DB {
	t.Helper()
	url := EmptyDB(t)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	conn, err := db.Connect(ctx, url)
	if err != nil {
		t.Fatalf("connect to the test database: %v", err)
	}
	err = db.Migrate(ctx, conn)
	_ = conn.Close(ctx)
	if err != nil {
		t.Fatalf("migrate the test database: %v", err)
	}
	return open(t, url)
}

// open is a direct pool to a test database, closed when t ends.
func open(t testing.TB, url string) *db.DB {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	d, err := db.Open(ctx, url, DirectPool)
	if err != nil {
		t.Fatalf("a pool to the test database: %v", err)
	}
	t.Cleanup(d.Close)
	return d
}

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

// API is an HTTP client bound to one key and one session. A path that starts with / is sent as
// it is; any other path is under /api/v1/.
type API struct {
	Base         string
	Key          *string
	SessionLabel *string
	AgentHandle  *string
	HTTP         *http.Client
}

// Session is the same key in another session.
func (a *API) Session(label string) *API {
	c := *a
	c.SessionLabel = &label
	return &c
}

// Naming is the same key, sent with Myllra-Agent: handle.
func (a *API) Naming(handle string) *API {
	c := *a
	c.AgentHandle = &handle
	return &c
}

// URL is the full address of path.
func (a *API) URL(path string) string {
	if strings.HasPrefix(path, "/") {
		return a.Base + path
	}
	return a.Base + api.APIPrefix + "/" + path
}

// Request is a request to path with this client's key and headers. A body that is not nil goes
// as JSON, even when empty.
func (a *API) Request(t testing.TB, method, path string, body []byte) *http.Request {
	t.Helper()
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequest(method, a.URL(path), reader)
	if err != nil {
		t.Fatalf("a request to %s: %v", path, err)
	}
	if a.Key != nil {
		req.Header.Set("Authorization", "Bearer "+*a.Key)
	}
	if a.SessionLabel != nil {
		req.Header.Set(api.SessionHeader, *a.SessionLabel)
	}
	if a.AgentHandle != nil {
		req.Header.Set(api.AgentHeader, *a.AgentHandle)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	return req
}

// Send sends a request and reads the whole answer. A body that is not nil goes as JSON.
func (a *API) Send(t testing.TB, method, path string, body []byte) Resp {
	t.Helper()
	res, err := a.HTTP.Do(a.Request(t, method, path, body))
	if err != nil {
		t.Fatalf("the request reaches the server: %v", err)
	}
	defer res.Body.Close()
	data, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatalf("a response body: %v", err)
	}
	return Resp{Status: res.StatusCode, Header: res.Header, Body: data}
}

// Open sends a GET whose answer the test reads as it comes, such as the stream; extra headers
// go too. The caller closes the body.
func (a *API) Open(t testing.TB, path string, headers map[string]string) *http.Response {
	t.Helper()
	req := a.Request(t, http.MethodGet, path, nil)
	for name, value := range headers {
		req.Header.Set(name, value)
	}
	res, err := a.HTTP.Do(req)
	if err != nil {
		t.Fatalf("the request reaches the server: %v", err)
	}
	return res
}

// Get sends a GET.
func (a *API) Get(t testing.TB, path string) Resp { return a.Send(t, http.MethodGet, path, nil) }

// Post sends body as JSON, written as serde_json would.
func (a *API) Post(t testing.TB, path string, body any) Resp {
	return a.Send(t, http.MethodPost, path, marshal(t, body))
}

// PostRaw sends these bytes as the body, JSON or not.
func (a *API) PostRaw(t testing.TB, path string, body []byte) Resp {
	if body == nil {
		body = []byte{}
	}
	return a.Send(t, http.MethodPost, path, body)
}

// PostEmpty sends a POST with no body at all.
func (a *API) PostEmpty(t testing.TB, path string) Resp {
	return a.Send(t, http.MethodPost, path, nil)
}

// Put sends a PUT with no body.
func (a *API) Put(t testing.TB, path string) Resp { return a.Send(t, http.MethodPut, path, nil) }

// PutJSON sends a PUT with body as JSON.
func (a *API) PutJSON(t testing.TB, path string, body any) Resp {
	return a.Send(t, http.MethodPut, path, marshal(t, body))
}

// Patch sends a PATCH with body as JSON.
func (a *API) Patch(t testing.TB, path string, body any) Resp {
	return a.Send(t, http.MethodPatch, path, marshal(t, body))
}

// Delete sends a DELETE.
func (a *API) Delete(t testing.TB, path string) Resp { return a.Send(t, http.MethodDelete, path, nil) }

func marshal(t testing.TB, body any) []byte {
	t.Helper()
	data, err := jsonx.Marshal(body)
	if err != nil {
		t.Fatalf("a JSON body: %v", err)
	}
	return data
}

// Resp is a status, the headers and the body.
type Resp struct {
	Status int
	Header http.Header
	Body   []byte
}

// Expect fails t unless the status is want, and decodes the body into v when v is not nil.
func (r Resp) Expect(t testing.TB, want int, v any) Resp {
	t.Helper()
	if r.Status != want {
		t.Fatalf("expected %d, got %d with %s", want, r.Status, r.Body)
	}
	if v != nil {
		if err := json.Unmarshal(r.Body, v); err != nil {
			t.Fatalf("the body does not fit the type: %v: %s", err, r.Body)
		}
	}
	return r
}

// ExpectError fails t unless the status is want and the body is an error with this code.
func (r Resp) ExpectError(t testing.TB, want int, code string) Resp {
	t.Helper()
	r.Expect(t, want, nil)
	if got := r.Code(t); got != code {
		t.Fatalf("expected the code %s, got %s in %s", code, got, r.Body)
	}
	return r
}

// Code is the error code, after checking the body has the error shape.
func (r Resp) Code(t testing.TB) string {
	t.Helper()
	var body api.ErrorBody
	r.Expect(t, r.Status, &body)
	if body.Error.Code == "" {
		t.Fatalf("the body is no error: %s", r.Body)
	}
	return body.Error.Code
}

// Eventually calls check every 20 ms until it reports true or within has passed, and reports
// whether it did.
func Eventually(within time.Duration, check func() bool) bool {
	end := time.Now().Add(within)
	for {
		if check() {
			return true
		}
		if time.Now().After(end) {
			return false
		}
		time.Sleep(20 * time.Millisecond)
	}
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

func randomHex(chars int) string {
	b := make([]byte, (chars+1)/2)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)[:chars]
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
