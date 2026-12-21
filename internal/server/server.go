package server

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/auth"
	"github.com/srcfl/myllra/internal/core"
	"github.com/srcfl/myllra/internal/crypto"
	"github.com/srcfl/myllra/internal/db"
	"github.com/srcfl/myllra/internal/egress"
	"github.com/srcfl/myllra/internal/extoauth"
	"github.com/srcfl/myllra/internal/httpapi"
	"github.com/srcfl/myllra/internal/mcp"
	"github.com/srcfl/myllra/internal/oauthbroker"
	"github.com/srcfl/myllra/internal/outbound"
	"github.com/srcfl/myllra/internal/portal"
	"github.com/srcfl/myllra/internal/rustcompat"
)

const (
	// HeaderReadTimeout is how long a client may take to send a request's headers: hyper's
	// default once axum gave it a timer.
	HeaderReadTimeout = 30 * time.Second
	// TLSHandshakeTimeout is how long a client may take over the TLS handshake.
	TLSHandshakeTimeout = 5 * time.Second
	// MaxHeaderBytes is the most a request's line and headers may take; a longer one is 431.
	// Myllra's own headers are a key or a token and a few short values, so this leaves room to
	// spare while bounding what is parsed before anyone is known.
	MaxHeaderBytes = 64 << 10
)

// Running is a server that is listening.
type Running struct {
	// Addr is the address it really listens on.
	Addr netip.AddrPort

	log  *slog.Logger
	http *http.Server
	hub  *db.Hub
	db   *db.DB
	// served is closed once the HTTP server stopped serving; failed, set before that, is why,
	// when it stopped by itself.
	served chan struct{}
	failed error
	// stopWorkers ends the LISTEN and the workers (webhooks, the purge, attachments, quiet
	// hooks); workers is done once they returned.
	stopWorkers context.CancelFunc
	workers     sync.WaitGroup
	// cutOff ends the context of every request still running.
	cutOff   context.CancelFunc
	stopOnce sync.Once
}

// Start runs the migrations, then listens. It returns once the socket is bound. ctx bounds the
// start only; the server runs until Shutdown.
func Start(ctx context.Context, cfg Config, log *slog.Logger) (*Running, error) {
	return start(ctx, cfg, log, assemble)
}

// app is what runs on top of the platform: the HTTP surface, and workers that run until their
// context ends.
type app struct {
	handler http.Handler
	workers []func(context.Context)
	// clients is the Service's ClientPolicy, which the releases watch keeps up to date.
	clients *core.ClientPolicy
}

// assembler builds the app from the configuration and the platform's part of core.Deps (the
// pool, the Hub, the log, the public URL, the cipher). Start uses assemble; tests put in their
// own.
type assembler func(cfg Config, deps core.Deps) (app, error)

func start(ctx context.Context, cfg Config, log *slog.Logger, build assembler) (_ *Running, err error) {
	if log == nil {
		log = slog.Default()
	}
	if err := cfg.Check(); err != nil {
		return nil, err
	}
	var cipher *crypto.SecretCipher
	if cfg.EncryptionKey != nil {
		if cipher, err = crypto.NewSecretCipher(*cfg.EncryptionKey); err != nil {
			return nil, err
		}
	}
	var tlsConfig *tls.Config
	if cfg.TLSCert != nil && cfg.TLSKey != nil {
		if tlsConfig, err = crypto.ServerTLSConfig(*cfg.TLSCert, *cfg.TLSKey, cfg.TLS13Only); err != nil {
			return nil, err
		}
	}

	// What is open so far is closed again when a later step fails, or panics.
	var undo []func()
	defer func() {
		failed := recover()
		if err != nil || failed != nil {
			for i := len(undo) - 1; i >= 0; i-- {
				undo[i]()
			}
		}
		if failed != nil {
			panic(failed)
		}
	}()
	size := int32(db.DefaultPoolSize)
	if cfg.PoolSize != nil {
		size = int32(min(*cfg.PoolSize, math.MaxInt32))
	}
	pool, err := db.Open(ctx, cfg.DatabaseURL, size)
	if err != nil {
		return nil, fmt.Errorf("could not connect to the database at DATABASE_URL: %w", err)
	}
	undo = append(undo, pool.Close)
	if err := migratePool(ctx, pool); err != nil {
		return nil, fmt.Errorf("could not run the database migrations: %w", err)
	}
	listener, err := db.Listen(ctx, cfg.DatabaseURL)
	if err != nil {
		return nil, fmt.Errorf("could not LISTEN for new messages: %w", err)
	}
	listener.Log = log
	undo = append(undo, listener.Close)
	socket, err := listenTCP(ctx, cfg.Bind)
	if err != nil {
		return nil, fmt.Errorf("could not listen on %s: %w", cfg.Bind, err)
	}
	undo = append(undo, func() { _ = socket.Close() })
	addr := socket.Addr().(*net.TCPAddr).AddrPort()
	if cfg.Bind.Addr().Is4() {
		addr = netip.AddrPortFrom(addr.Addr().Unmap(), addr.Port())
	}

	hub := db.NewHub()
	a, err := build(cfg, core.Deps{
		DB:            pool,
		Hub:           hub,
		Log:           log,
		PublicURL:     cfg.PublicURL,
		WebhooksLocal: cfg.WebhooksLocal,
		Cipher:        cipher,
		Clients:       &core.ClientPolicy{Min: cfg.ClientMin, Pinned: cfg.ClientLatest, Canonical: cfg.CanonicalURL},

		AttachmentMaxBytes:      cfg.AttachmentMaxBytes,
		ChannelAttachmentBytes:  cfg.ChannelAttachmentBytes,
		AttachmentRetentionDays: &cfg.AttachmentRetentionDays,
	})
	if err != nil {
		return nil, err
	}

	r := &Running{Addr: addr, log: log, hub: hub, db: pool, served: make(chan struct{})}
	workers, stopWorkers := context.WithCancel(context.Background())
	r.stopWorkers = stopWorkers
	r.workers.Go(func() { listener.Run(workers, hub) })
	if cfg.ReleasesURL != "" && cfg.ClientLatest == "" {
		watch := watchReleases(cfg.ReleasesURL, a.clients, log)
		r.workers.Go(func() { watch(workers) })
	}
	for _, run := range a.workers {
		r.workers.Go(func() { run(workers) })
	}
	requests, cutOff := context.WithCancel(context.Background())
	r.cutOff = cutOff
	r.http = &http.Server{
		Handler:           a.handler,
		ReadHeaderTimeout: HeaderReadTimeout,
		MaxHeaderBytes:    MaxHeaderBytes,
		// The router answers every method and path itself, OPTIONS * included.
		DisableGeneralOptionsHandler: true,
		BaseContext:                  func(net.Listener) context.Context { return requests },
		ErrorLog:                     slog.NewLogLogger(log.Handler(), slog.LevelWarn),
	}
	var served net.Listener = socket
	if tlsConfig != nil {
		served = newTLSListener(socket, tlsConfig, log)
	}
	go r.serve(served)
	return r, nil
}

// serve answers the requests that come in on l, until Shutdown or until l fails for good.
func (r *Running) serve(l net.Listener) {
	defer close(r.served)
	if err := r.http.Serve(l); err != nil && !errors.Is(err, http.ErrServerClosed) {
		r.log.Error("the HTTP server failed", "error", err.Error())
		r.failed = fmt.Errorf("the HTTP server failed: %w", err)
	}
}

// wait returns nil once stop closes, or why the HTTP server stopped by itself. net/http goes on
// after a failure that passes, such as too many open files; after any other the process would
// live on and answer no one.
func (r *Running) wait(stop <-chan struct{}) error {
	select {
	case <-stop:
		return nil
	case <-r.served:
		return r.failed
	}
}

// migratePool runs the migrations on a connection of the pool, as sqlx's Migrator::run(&pool)
// did.
func migratePool(ctx context.Context, pool *db.DB) error {
	c, err := pool.Pool.Acquire(ctx)
	if err != nil {
		return fmt.Errorf("while executing migrations: %w", err)
	}
	defer c.Release()
	return db.Migrate(ctx, c.Conn())
}

// listenTCP binds the address as the Rust build did: an IPv4 address only for IPv4 (Go would
// take 0.0.0.0 to mean both families), an IPv6 one as the system has it.
func listenTCP(ctx context.Context, bind netip.AddrPort) (net.Listener, error) {
	network := "tcp"
	if bind.Addr().Is4() {
		network = "tcp4"
	}
	var lc net.ListenConfig
	return lc.Listen(ctx, network, bind.String())
}

// Shutdown stops taking requests, lets the ones in flight finish (8 s, then cuts them off),
// answers held waits at once, stops the workers and then closes the pool. Done within 10 seconds; a
// ctx that ends first cuts the 8 seconds short. Calls after the first do nothing.
func (r *Running) Shutdown(ctx context.Context) {
	r.stopOnce.Do(func() { r.shutdown(ctx) })
}

func (r *Running) shutdown(ctx context.Context) {
	// Held waits and streams answer now with what they have. The LISTEN and the webhook worker
	// stop on the same signal; a post cut off here goes again later, since the cursor moves only
	// after a 2xx.
	r.hub.Stop()
	r.stopWorkers()
	drain, cancel := context.WithTimeout(ctx, DrainTimeout)
	err := r.http.Shutdown(drain)
	cancel()
	if err != nil {
		r.log.Warn("requests still ran after 8 seconds; cutting them off")
		_ = r.http.Close()
	}
	r.cutOff()
	<-r.served

	closed := make(chan struct{})
	go func() {
		// The workers first: the webhook worker still lets go of what it was posting.
		r.workers.Wait()
		r.db.Pool.Close()
		close(closed)
	}()
	wait := time.NewTimer(CloseTimeout)
	defer wait.Stop()
	select {
	case <-closed:
	case <-wait.C:
		r.log.Warn("the workers and the database pool did not finish within 1 second")
	}
}

// assemble builds the app of the real server: the Service, the transports and the workers (the
// webhook worker, the purge of spent sign-in rows, the sweep of attachments and the look for
// hooks that fell quiet), each with the settings it needs and no more.
func assemble(cfg Config, deps core.Deps) (app, error) {
	client, err := egress.NewClient(cfg.WebhooksLocal)
	if err != nil {
		deps.Log.Error("could not make the webhook client; webhooks are off", "error", err.Error())
		deps.Log.Warn("could not make the notify client", "error", err.Error())
	} else {
		deps.Egress = client
	}
	deps.Limits = core.DefaultLimits()
	svc := core.New(deps)

	var validator *extoauth.Validator
	if cfg.OAuthIssuer != nil {
		audience := cfg.PublicURL + "/mcp"
		if cfg.OAuthAudience != nil {
			audience = *cfg.OAuthAudience
		}
		validator, err = extoauth.New(extoauth.Config{
			Issuer:           *cfg.OAuthIssuer,
			JWKSURL:          cfg.OAuthJWKSURL,
			IntrospectionURL: cfg.OAuthIntrospectionURL,
			ClientID:         cfg.OAuthClientID,
			ClientSecret:     cfg.OAuthClientSecret,
			Audience:         audience,
			MaxTokenAge:      seconds(cfg.OAuthMaxTokenAgeSecs),
			PublicURL:        cfg.PublicURL,
			AllowedDomains:   cfg.OAuthAllowedDomains,
		}, svc)
		if err != nil {
			return app{}, err
		}
	}
	var broker *oauthbroker.Broker
	if cfg.GoogleClientID != nil {
		broker, err = oauthbroker.New(oauthbroker.Config{
			ManagedClientID:    cfg.ManagedOAuthClientID,
			ManagedRedirectURI: cfg.ManagedOAuthRedirectURI,
			ClientID:           *cfg.GoogleClientID,
			ClientSecret:       cfg.GoogleClientSecret,
			AllowedDomains:     cfg.GoogleAllowedDomains,
			AutoProvision:      cfg.GoogleAutoProvision,
			IssuerURL:          cfg.GoogleIssuerURL,
			AuthURL:            cfg.GoogleAuthURL,
			TokenURL:           cfg.GoogleTokenURL,
			JWKSURL:            cfg.GoogleJWKSURL,
			PublicURL:          cfg.PublicURL,
		}, svc)
		if err != nil {
			return app{}, err
		}
	}

	adminToken := ""
	if cfg.AdminToken != nil {
		adminToken = *cfg.AdminToken
	}
	authn := auth.New(svc, auth.Config{
		AdminToken:    adminToken,
		TrustProxy:    cfg.TrustProxy,
		AuthFailLimit: cfg.AuthFailLimit,
		OAuth:         validator,
	})
	// A 401 on /mcp names the metadata of whichever OAuth is on, the Google broker first.
	metadataURL := ""
	switch {
	case broker != nil:
		metadataURL = broker.ResourceMetadataURL()
	case validator != nil:
		metadataURL = validator.ResourceMetadataURL()
	}
	events, err := mcp.NewEvents(svc, cfg.MCPEventCallbackHost, broker != nil)
	if err != nil {
		return app{}, err
	}
	handler := httpapi.NewHandler(httpapi.Deps{
		Svc:    svc,
		Auth:   authn,
		OAuth:  validator,
		Broker: broker,
		Portal: portal.New(broker, svc),
		MCP: mcp.Handler(mcp.Deps{
			Events:              events,
			Svc:                 svc,
			Auth:                authn,
			PublicURL:           cfg.PublicURL,
			AllowedOrigins:      cfg.AllowedOrigins,
			ResourceMetadataURL: metadataURL,
		}),
		PublicURL:     cfg.PublicURL,
		RegisterLimit: cfg.RegisterLimit,
		SignInLimit:   cfg.SignInLimit,
	})
	a := app{handler: handler, clients: svc.Clients, workers: []func(context.Context){oauthbroker.Purger(svc), svc.AttachmentSweeper(), svc.WatchQuietHooks}}
	if events != nil {
		a.workers = append(a.workers, events.Run)
	}
	if client != nil {
		a.workers = append(a.workers, outbound.NewWorker(svc, client).Run)
	}
	return a, nil
}

// seconds is a whole number of seconds as a Duration, the longest one for a number too large.
func seconds(n uint64) time.Duration {
	if n > uint64(math.MaxInt64/int64(time.Second)) {
		return math.MaxInt64
	}
	return time.Duration(n) * time.Second
}

// Serve is myllra serve: logging from LOG_LEVEL, the configuration from the environment, Start,
// then wait for SIGINT or SIGTERM and Shutdown.
//
// The signals are caught only once the server is up, as the Rust build did: one that comes
// during the start ends the process at once. A second one during the stop is ignored.
//
// When the HTTP server fails by itself, Serve stops the rest and returns why, so that the process
// ends and whatever runs it can start it again.
func Serve(ctx context.Context, get api.Lookup) error {
	level, ok := get("LOG_LEVEL")
	if !ok || !utf8.ValidString(level) {
		level = ""
	}
	log, err := NewLogger(level, os.Stderr)
	if err != nil {
		return err
	}
	slog.SetDefault(log)
	cfg, err := FromLookup(get)
	if err != nil {
		return err
	}
	limitMemory(get, cgroupLimits, log)
	running, err := Start(ctx, cfg, log)
	if err != nil {
		return err
	}
	stop, release := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer release()
	log.Info("listening", "addr", running.Addr.String())
	failed := running.wait(stop.Done())
	log.Info("stopping")
	running.Shutdown(context.Background())
	log.Info("stopped")
	return failed
}

// Migrate is myllra migrate: the migrations against DATABASE_URL, then exit.
func Migrate(ctx context.Context, get api.Lookup) error {
	url, ok := get("DATABASE_URL")
	if !ok || url == "" || !utf8.ValidString(url) {
		return errors.New("DATABASE_URL is not set; point it at the Postgres database")
	}
	conn, err := db.Connect(ctx, url)
	if err != nil {
		return fmt.Errorf("could not connect to the database at DATABASE_URL: %w", err)
	}
	defer func() {
		closing, cancel := context.WithTimeout(context.WithoutCancel(ctx), CloseTimeout)
		defer cancel()
		_ = conn.Close(closing)
	}()
	if err := db.Migrate(ctx, conn); err != nil {
		return fmt.Errorf("could not run the database migrations: %w", err)
	}
	return nil
}

// LevelTrace is LOG_LEVEL=trace: below debug, which slog has no name for.
const LevelTrace = slog.LevelDebug - 4

// NewLogger is the server's log: one JSON object a line on w, at LOG_LEVEL (info when empty).
func NewLogger(level string, w io.Writer) (*slog.Logger, error) {
	var lowest slog.Level
	switch level {
	case "error":
		lowest = slog.LevelError
	case "warn":
		lowest = slog.LevelWarn
	case "", "info":
		lowest = slog.LevelInfo
	case "debug":
		lowest = slog.LevelDebug
	case "trace":
		lowest = LevelTrace
	default:
		return nil, fmt.Errorf("LOG_LEVEL is %s; set it to error, warn, info, debug or trace", rustcompat.Debug(level))
	}
	return slog.New(slog.NewJSONHandler(w, &slog.HandlerOptions{
		Level: lowest,
		ReplaceAttr: func(groups []string, a slog.Attr) slog.Attr {
			if len(groups) == 0 && a.Key == slog.LevelKey && a.Value.Any() == LevelTrace {
				a.Value = slog.StringValue("TRACE")
			}
			return a
		},
	})), nil
}

// tlsListener hands the HTTP server connections whose TLS handshake is done. Each handshake
// runs on its own and has TLSHandshakeTimeout to finish, so a slow or broken client holds up no
// other; one that fails is logged at debug and dropped.
type tlsListener struct {
	net.Listener
	config *tls.Config
	log    *slog.Logger
	ready  chan net.Conn
	// open ends when the listener closes.
	open  context.Context
	close context.CancelFunc
}

func newTLSListener(inner net.Listener, config *tls.Config, log *slog.Logger) *tlsListener {
	open, close := context.WithCancel(context.Background())
	l := &tlsListener{Listener: inner, config: config, log: log, ready: make(chan net.Conn), open: open, close: close}
	go l.acceptLoop()
	return l
}

func (l *tlsListener) acceptLoop() {
	for {
		raw, err := l.Listener.Accept()
		switch {
		case err == nil:
			go l.handshake(raw)
		case l.open.Err() != nil || errors.Is(err, net.ErrClosed):
			_ = l.Close()
			return
		default:
			l.log.Warn("accept failed", "error", err.Error())
			pause := time.NewTimer(50 * time.Millisecond)
			select {
			case <-l.open.Done():
				pause.Stop()
				return
			case <-pause.C:
			}
		}
	}
}

func (l *tlsListener) handshake(raw net.Conn) {
	conn := tls.Server(raw, l.config)
	ctx, cancel := context.WithTimeout(l.open, TLSHandshakeTimeout)
	defer cancel()
	if err := conn.HandshakeContext(ctx); err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			l.log.Debug("TLS handshake timed out")
		} else {
			l.log.Debug("TLS handshake failed", "error", err.Error())
		}
		_ = raw.Close()
		return
	}
	select {
	case l.ready <- conn:
	case <-l.open.Done():
		_ = conn.Close()
	}
}

// Accept returns the next connection whose handshake is done.
func (l *tlsListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.ready:
		return c, nil
	case <-l.open.Done():
		return nil, net.ErrClosed
	}
}

// Close stops accepting; handshakes under way are dropped.
func (l *tlsListener) Close() error {
	if l.open.Err() != nil {
		return nil
	}
	l.close()
	return l.Listener.Close()
}
