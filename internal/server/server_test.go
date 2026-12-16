package server_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/srcfl/myllra/internal/core"
	"github.com/srcfl/myllra/internal/db"
	"github.com/srcfl/myllra/internal/server"
	"github.com/srcfl/myllra/internal/testkit"
)

// world is a server on the platform alone, with a small app in place of the real transports:
//
//	GET /healthz  the Service's health check
//	GET /wait     holds until the Hub hears of a message or the server stops, then says which
//	GET /stubborn holds until its own request ends, whatever the Hub says
type world struct {
	t       *testing.T
	cfg     server.Config
	running *server.Running
	log     *safeBuffer
	// workerStopped is closed when the worker's context ended.
	workerStopped chan struct{}
	// stubbornEnded is closed when a /stubborn request saw its context end.
	stubbornEnded chan struct{}
}

func newWorld(t *testing.T) *world {
	t.Helper()
	cfg := server.DefaultConfig()
	cfg.DatabaseURL = testkit.EmptyDB(t)
	cfg.Bind = netip.MustParseAddrPort("127.0.0.1:0")
	pool := uint32(testkit.ServerPool)
	cfg.PoolSize = &pool
	return &world{t: t, cfg: cfg, log: &safeBuffer{}}
}

func (w *world) build(_ server.Config, deps core.Deps) (http.Handler, []func(context.Context), error) {
	svc := core.New(deps)
	w.workerStopped = make(chan struct{})
	w.stubbornEnded = make(chan struct{})
	var stubbornOnce sync.Once
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(rw http.ResponseWriter, r *http.Request) {
		if err := svc.Health(r.Context()); err != nil {
			rw.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_, _ = io.WriteString(rw, `{"ok":true}`)
	})
	mux.HandleFunc("GET /wait", func(rw http.ResponseWriter, r *http.Request) {
		_, woke := svc.Hub.Subscribe()
		select {
		case <-woke:
			fmt.Fprintf(rw, "message %d", svc.Hub.Current().LatestID)
		case <-svc.Hub.Stopping():
			_, _ = io.WriteString(rw, "stopping")
		case <-time.After(25 * time.Second):
			_, _ = io.WriteString(rw, "nothing")
		}
	})
	mux.HandleFunc("GET /stubborn", func(rw http.ResponseWriter, r *http.Request) {
		rw.WriteHeader(http.StatusOK)
		rw.(http.Flusher).Flush()
		<-r.Context().Done()
		stubbornOnce.Do(func() { close(w.stubbornEnded) })
	})
	stopped := w.workerStopped
	worker := func(ctx context.Context) {
		<-ctx.Done()
		close(stopped)
	}
	return mux, []func(context.Context){worker}, nil
}

func (w *world) start() {
	w.t.Helper()
	log := slog.New(slog.NewTextHandler(w.log, &slog.HandlerOptions{Level: slog.LevelDebug}))
	running, err := server.StartWith(context.Background(), w.cfg, log, w.build)
	if err != nil {
		w.t.Fatalf("the server starts: %v", err)
	}
	w.running = running
	w.t.Cleanup(func() { running.Shutdown(context.Background()) })
}

func (w *world) url(path string) string { return "http://" + w.running.Addr.String() + path }

func (w *world) get(path string) (int, string) {
	w.t.Helper()
	res, err := http.Get(w.url(path))
	if err != nil {
		w.t.Fatalf("GET %s: %v", path, err)
	}
	defer res.Body.Close()
	body, _ := io.ReadAll(res.Body)
	return res.StatusCode, string(body)
}

// pool is a direct pool to the world's database.
func (w *world) pool() *db.DB {
	w.t.Helper()
	d, err := db.Open(context.Background(), w.cfg.DatabaseURL, 2)
	if err != nil {
		w.t.Fatal(err)
	}
	w.t.Cleanup(d.Close)
	return d
}

func TestStartMigratesListensAndServes(t *testing.T) {
	w := newWorld(t)
	w.start()
	if !w.running.Addr.Addr().Is4() || w.running.Addr.Port() == 0 {
		t.Fatalf("listens on %v", w.running.Addr)
	}
	if status, body := w.get("/healthz"); status != 200 || body != `{"ok":true}` {
		t.Fatalf("%d %s", status, body)
	}
	d := w.pool()
	var ran int
	if err := d.Pool.QueryRow(context.Background(), "select count(*) from _sqlx_migrations where success").Scan(&ran); err != nil || ran != 29 {
		t.Fatalf("%d migrations ran: %v", ran, err)
	}

	// A message committed after Start returned wakes a wait through the LISTEN.
	answer := make(chan string, 1)
	go func() {
		_, body := w.get("/wait")
		answer <- body
	}()
	time.Sleep(100 * time.Millisecond)
	var id int64
	err := d.Pool.QueryRow(context.Background(), `
		with p as (insert into persons (handle, name) values ('fredrik', 'fredrik') returning id),
		     c as (insert into channels (name, kind, owner_id) select 'own-fredrik', 'own', id from p returning id),
		     a as (insert into agents (handle, name, owner_id) select 'fredrik-a', 'fredrik-a', id from p returning id)
		insert into messages (channel_id, agent_id, text) select c.id, a.id, 'hi' from c, a returning id`).Scan(&id)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-answer:
		if got != fmt.Sprintf("message %d", id) {
			t.Fatal(got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the wait never heard of the message")
	}
}

// Headers past MaxHeaderBytes are refused before any handler reads them.
func TestOversizedHeadersAreRefused(t *testing.T) {
	w := newWorld(t)
	w.start()
	send := func(padding int) int {
		t.Helper()
		req, err := http.NewRequest(http.MethodGet, "http://"+w.running.Addr.String()+"/healthz", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("X-Padding", strings.Repeat("a", padding))
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	if got := send(server.MaxHeaderBytes / 2); got != http.StatusOK {
		t.Errorf("headers under the cap: %d", got)
	}
	// net/http allows 4 KiB over MaxHeaderBytes before it refuses.
	if got := send(server.MaxHeaderBytes + 8<<10); got != http.StatusRequestHeaderFieldsTooLarge {
		t.Errorf("headers over the cap: %d, want 431", got)
	}
}

func TestShutdownAnswersHeldWaitsStopsTheWorkersAndClosesTheDoor(t *testing.T) {
	w := newWorld(t)
	w.start()
	answer := make(chan string, 1)
	go func() {
		_, body := w.get("/wait")
		answer <- body
	}()
	time.Sleep(100 * time.Millisecond)

	started := time.Now()
	w.running.Shutdown(context.Background())
	if took := time.Since(started); took > 3*time.Second {
		t.Fatalf("the shutdown took %v", took)
	}
	select {
	case got := <-answer:
		if got != "stopping" {
			t.Fatal(got)
		}
	case <-time.After(time.Second):
		t.Fatal("the held wait was not answered")
	}
	select {
	case <-w.workerStopped:
	default:
		t.Fatal("the worker still runs")
	}
	if _, err := http.Get(w.url("/healthz")); err == nil {
		t.Fatal("the stopped server still answers")
	}
	w.running.Shutdown(context.Background()) // a second call does nothing
}

func TestShutdownCutsOffRequestsThatRunOn(t *testing.T) {
	w := newWorld(t)
	w.start()
	res, err := http.Get(w.url("/stubborn"))
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()

	// The drain would last 8 seconds; a context that ends first cuts it short the same way.
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	started := time.Now()
	w.running.Shutdown(ctx)
	if took := time.Since(started); took > 3*time.Second {
		t.Fatalf("the shutdown took %v", took)
	}
	select {
	case <-w.stubbornEnded:
	case <-time.After(time.Second):
		t.Fatal("the request's context did not end")
	}
	if !strings.Contains(w.log.String(), "requests still ran after 8 seconds; cutting them off") {
		t.Fatal(w.log.String())
	}
}

func TestARestartComesBackOnTheSamePortWithNothingToMigrate(t *testing.T) {
	w := newWorld(t)
	w.start()
	d := w.pool()
	var installed time.Time
	if err := d.Pool.QueryRow(context.Background(), "select max(installed_on) from _sqlx_migrations").Scan(&installed); err != nil {
		t.Fatal(err)
	}
	first := w.running.Addr
	w.running.Shutdown(context.Background())
	w.cfg.Bind = first
	w.start()
	if w.running.Addr != first {
		t.Fatalf("came back on %v, not %v", w.running.Addr, first)
	}
	if status, _ := w.get("/healthz"); status != 200 {
		t.Fatal(status)
	}
	var again time.Time
	if err := d.Pool.QueryRow(context.Background(), "select max(installed_on) from _sqlx_migrations").Scan(&again); err != nil || !again.Equal(installed) {
		t.Fatalf("a migration ran again: %v %v", again, err)
	}
}

func TestStartSaysWhatFailed(t *testing.T) {
	w := newWorld(t)

	short := "short"
	cfg := w.cfg
	cfg.AdminToken = &short
	if _, err := server.StartWith(context.Background(), cfg, nil, w.build); err == nil || !strings.HasPrefix(err.Error(), "MYLLRA_ADMIN_TOKEN has fewer than 32 characters") {
		t.Fatalf("%v", err)
	}

	cfg = w.cfg
	cfg.DatabaseURL = "postgres://myllra:myllra@127.0.0.1:1/nothing_test"
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	if _, err := server.StartWith(ctx, cfg, nil, w.build); err == nil || !strings.HasPrefix(err.Error(), "could not connect to the database at DATABASE_URL: ") {
		t.Fatalf("%v", err)
	}

	taken, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer taken.Close()
	cfg = w.cfg
	cfg.Bind = taken.Addr().(*net.TCPAddr).AddrPort()
	if _, err := server.StartWith(context.Background(), cfg, nil, w.build); err == nil || !strings.HasPrefix(err.Error(), "could not listen on "+cfg.Bind.String()+": ") {
		t.Fatalf("%v", err)
	}

	broken := errors.New("no transports today")
	_, err = server.StartWith(context.Background(), w.cfg, nil, func(server.Config, core.Deps) (http.Handler, []func(context.Context), error) {
		return nil, nil, broken
	})
	if !errors.Is(err, broken) {
		t.Fatalf("%v", err)
	}

	// A migration that ran with other bytes stops the start, with sqlx's text under ours.
	d := w.pool()
	if _, err := d.Pool.Exec(context.Background(), "update _sqlx_migrations set checksum = '\\x00' where version = 3"); err != nil {
		t.Fatal(err)
	}
	_, err = server.StartWith(context.Background(), w.cfg, nil, w.build)
	if err == nil || err.Error() != "could not run the database migrations: migration 3 was previously applied but has been modified" {
		t.Fatalf("%v", err)
	}
}

func TestMigrateRunsTheMigrationsAndSaysWhatFailed(t *testing.T) {
	url := testkit.EmptyDB(t)
	env := func(vars map[string]string) func(string) (string, bool) {
		return func(name string) (string, bool) {
			v, ok := vars[name]
			return v, ok
		}
	}
	if err := server.Migrate(context.Background(), env(map[string]string{"DATABASE_URL": url})); err != nil {
		t.Fatal(err)
	}
	if err := server.Migrate(context.Background(), env(map[string]string{"DATABASE_URL": url})); err != nil {
		t.Fatalf("a second run: %v", err)
	}
	err := server.Migrate(context.Background(), env(map[string]string{"DATABASE_URL": ""}))
	if err == nil || err.Error() != "DATABASE_URL is not set; point it at the Postgres database" {
		t.Fatalf("%v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	err = server.Migrate(ctx, env(map[string]string{"DATABASE_URL": "postgres://myllra:myllra@127.0.0.1:1/nothing_test"}))
	if err == nil || !strings.HasPrefix(err.Error(), "could not connect to the database at DATABASE_URL: ") {
		t.Fatalf("%v", err)
	}
}

func TestServeRefusesABadEnvironmentBeforeItStarts(t *testing.T) {
	env := func(vars map[string]string) func(string) (string, bool) {
		return func(name string) (string, bool) {
			v, ok := vars[name]
			return v, ok
		}
	}
	err := server.Serve(context.Background(), env(map[string]string{"LOG_LEVEL": "loud", "DATABASE_URL": "x"}))
	if err == nil || err.Error() != `LOG_LEVEL is "loud"; set it to error, warn, info, debug or trace` {
		t.Fatalf("%v", err)
	}
	defer slog.SetDefault(slog.Default())
	err = server.Serve(context.Background(), env(map[string]string{"LOG_LEVEL": "error"}))
	if err == nil || err.Error() != "DATABASE_URL is not set; point it at the Postgres database" {
		t.Fatalf("%v", err)
	}
}

// failingListener fails each Accept with the next of errs, then waits until it is closed.
type failingListener struct {
	net.Listener
	errs chan error
}

func (l failingListener) Accept() (net.Conn, error) {
	select {
	case err := <-l.errs:
		return nil, &net.OpError{Op: "accept", Net: "tcp", Err: err}
	default:
		return l.Listener.Accept()
	}
}

// A listener that fails for good ends the process, so that it is started again; one that is out
// of open files for a moment does not.
func TestServingEndsWhenTheListenerFailsForGood(t *testing.T) {
	for _, tc := range []struct {
		fails syscall.Errno
		ends  bool
	}{{syscall.ENOMEM, true}, {syscall.EMFILE, false}} {
		t.Run(tc.fails.Error(), func(t *testing.T) {
			inner, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			l := failingListener{inner, make(chan error, 1)}
			l.errs <- tc.fails
			stop := make(chan struct{})
			ended := make(chan error, 1)
			go func() { ended <- server.ServeOn(l, slog.New(slog.DiscardHandler), stop) }()
			if tc.ends {
				select {
				case err := <-ended:
					if !errors.Is(err, tc.fails) {
						t.Errorf("ended with %v, want %v", err, tc.fails)
					}
				case <-time.After(5 * time.Second):
					t.Error("still waiting for a signal after the listener failed")
					close(stop)
				}
				return
			}
			// It answers again after the failure, and a stop is no failure.
			res, err := http.Get("http://" + inner.Addr().String() + "/")
			if err != nil {
				t.Fatal(err)
			}
			res.Body.Close()
			close(stop)
			if err := <-ended; err != nil {
				t.Errorf("a stop gave %v", err)
			}
		})
	}
}

// The TLS listener hands over only connections whose handshake is done, and a client that
// never finishes its handshake holds up no other.
func TestTheTLSListenerHandshakesEachClientOnItsOwn(t *testing.T) {
	inner, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	cert := selfSigned(t)
	var debug safeBuffer
	l := server.NewTLSListener(inner, &tls.Config{Certificates: []tls.Certificate{cert}, NextProtos: []string{"h2", "http/1.1"}},
		slog.New(slog.NewTextHandler(&debug, &slog.HandlerOptions{Level: slog.LevelDebug})))
	var served atomic.Int32
	srv := &http.Server{Handler: http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		served.Add(1)
		fmt.Fprintf(rw, "%s tls=%v", r.Proto, r.TLS != nil)
	})}
	go func() { _ = srv.Serve(l) }()
	defer srv.Close()
	addr := inner.Addr().String()

	// One client connects and says nothing; another speaks plain HTTP to the TLS port.
	silent, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer silent.Close()
	if res, err := http.Get("http://" + addr + "/"); err == nil {
		res.Body.Close()
	}

	client := &http.Client{Timeout: 3 * time.Second, Transport: &http.Transport{
		TLSClientConfig:   &tls.Config{InsecureSkipVerify: true}, //nolint:gosec // a certificate made for this test
		ForceAttemptHTTP2: true,
	}}
	res, err := client.Get("https://" + addr + "/")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if string(body) != "HTTP/2.0 tls=true" {
		t.Fatalf("%s", body)
	}
	if !strings.Contains(debug.String(), "TLS handshake failed") {
		t.Fatalf("the plain request was not logged at debug: %s", debug.String())
	}
	if served.Load() != 1 {
		t.Fatalf("%d requests reached the handler", served.Load())
	}
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := l.Accept(); !errors.Is(err, net.ErrClosed) {
		t.Fatalf("%v", err)
	}
}

func selfSigned(t *testing.T) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "127.0.0.1"},
		IPAddresses:  []net.IP{net.IPv4(127, 0, 0, 1)},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

type safeBuffer struct {
	mu  sync.Mutex
	buf strings.Builder
}

func (b *safeBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *safeBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}
