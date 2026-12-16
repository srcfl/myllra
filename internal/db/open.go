package db

import (
	"context"
	"errors"
	"strings"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// ErrPoolTimedOut is a wait for a connection that ran out of AcquireTimeout: sqlx's
// PoolTimedOut, which the server answers 503, the database cannot be reached just now.
var ErrPoolTimedOut = errors.New("pool timed out while waiting for an open connection")

// CloseTimeout is how long Close waits for connections still in use to come back.
const CloseTimeout = time.Second

// ConnectTimeout is how long a connection of its own (myllra migrate, the LISTEN) keeps trying
// while the database refuses: sqlx's default acquire timeout.
const ConnectTimeout = 30 * time.Second

// Open connects the request pool: at most size connections (DefaultPoolSize when 0), each
// request waiting AcquireTimeout for one at most.
//
// Like sqlx's PgPoolOptions::connect, it opens one connection before it returns, and while the
// database refuses connections or is still starting up it tries again, with a pause that
// doubles from 10 ms, until AcquireTimeout has passed.
func Open(ctx context.Context, url string, size int32) (*DB, error) {
	return openWith(ctx, url, size, AcquireTimeout)
}

func openWith(ctx context.Context, url string, size int32, acquireTimeout time.Duration) (*DB, error) {
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		return nil, err
	}
	if size <= 0 {
		size = DefaultPoolSize
	}
	cfg.MaxConns = size
	// sqlx's defaults, which the Rust build ran with.
	cfg.MaxConnLifetime = 30 * time.Minute
	cfg.MaxConnIdleTime = 10 * time.Minute
	cfg.ConnConfig.Tracer = acquireLimit{timeout: acquireTimeout}
	if !setsIdleInTransaction(cfg.ConnConfig.RuntimeParams) {
		cfg.AfterConnect = endIdleTransactions
	}
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, err
	}
	err = retryConnect(ctx, acquireTimeout, func(ctx context.Context) error {
		c, err := pool.Acquire(ctx)
		if err != nil {
			return err
		}
		c.Release()
		return nil
	})
	if err != nil {
		pool.Close()
		return nil, err
	}
	return &DB{Pool: pool}, nil
}

// idleInTransaction is Postgres's setting for how long a transaction may wait for its next
// statement before Postgres ends it, with its connection.
const idleInTransaction = "idle_in_transaction_session_timeout"

// endIdleTransactions sets idleInTransaction to 30 seconds on a new connection of the pool; by
// default there is no limit. No transaction here waits for anything but the database, so one that
// stays idle belongs to a server whose machine or network went away. It may hold the writers' lock
// (messages_in_order), and no one can post until it ends.
//
// It is a statement, not a parameter of the connection's startup: a pooler in front of the
// database may refuse a startup parameter it does not know. It goes past pgx's tracer, so that the
// tests that count a request's statements count only those.
func endIdleTransactions(ctx context.Context, conn *pgx.Conn) error {
	return conn.PgConn().Exec(ctx, "set "+idleInTransaction+" = '30s'").Close()
}

// setsIdleInTransaction reports whether the database URL sets idleInTransaction itself, by its name
// or in options (-c); then that value stands.
func setsIdleInTransaction(params map[string]string) bool {
	_, named := params[idleInTransaction]
	return named || strings.Contains(params["options"], idleInTransaction)
}

// Connect opens one connection of its own, outside any pool, trying again as Open does for
// ConnectTimeout.
func Connect(ctx context.Context, url string) (*pgx.Conn, error) {
	cfg, err := pgx.ParseConfig(url)
	if err != nil {
		return nil, err
	}
	var conn *pgx.Conn
	err = retryConnect(ctx, ConnectTimeout, func(ctx context.Context) error {
		c, err := pgx.ConnectConfig(ctx, cfg)
		conn = c
		return err
	})
	return conn, err
}

// Close closes the pool, waiting CloseTimeout at most for connections still in use.
func (d *DB) Close() { d.CloseWithin(CloseTimeout) }

// CloseWithin closes the pool: no new connection is handed out, idle ones close at once and
// the ones in use as they come back. It waits at most timeout for that and reports whether
// every connection was closed in time.
func (d *DB) CloseWithin(timeout time.Duration) bool {
	closed := make(chan struct{})
	go func() {
		d.Pool.Close()
		close(closed)
	}()
	t := time.NewTimer(timeout)
	defer t.Stop()
	select {
	case <-closed:
		return true
	case <-t.C:
		return false
	}
}

// retryConnect runs connect until it succeeds, fails for good, or timeout has passed. Refused
// connections and a database that is starting up or full (53300, 57P03) are tried again, as
// sqlx does, assuming the system is still coming up; running out of time is ErrPoolTimedOut.
func retryConnect(ctx context.Context, timeout time.Duration, connect func(context.Context) error) error {
	deadline := time.Now().Add(timeout)
	attempt, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	backoff, maxBackoff := 10*time.Millisecond, timeout/5
	for {
		err := connect(attempt)
		switch {
		case err == nil:
			return nil
		case ctx.Err() != nil:
			return ctx.Err()
		case attempt.Err() != nil || errors.Is(err, ErrPoolTimedOut):
			return ErrPoolTimedOut
		case !refusedForNow(err):
			return err
		}
		pause := time.NewTimer(backoff)
		select {
		case <-pause.C:
		case <-attempt.Done():
			pause.Stop()
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return ErrPoolTimedOut
		}
		backoff = min(backoff*2, maxBackoff)
	}
}

// refusedForNow reports a failure to connect that may pass on its own: a refused connection
// (the database is not up yet), too many connections (53300) or a database that is starting up
// (57P03). sqlx tries these again until its acquire timeout.
func refusedForNow(err error) bool {
	var pg *pgconn.PgError
	if errors.As(err, &pg) {
		return pg.Code == "53300" || pg.Code == "57P03"
	}
	return errors.Is(err, syscall.ECONNREFUSED)
}

// acquireLimit gives every wait for a pool connection AcquireTimeout at most, as sqlx's
// acquire_timeout did, and makes running out of it ErrPoolTimedOut rather than the request's
// own deadline, so that a request that finds no connection is answered "the database cannot be
// reached" after 10 seconds instead of "took longer than 35 seconds" after 35.
//
// pgxpool has no such setting, but it acquires with the context its AcquireTracer returns.
type acquireLimit struct{ timeout time.Duration }

func (acquireLimit) TraceQueryStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryStartData) context.Context {
	return ctx
}

func (acquireLimit) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func (l acquireLimit) TraceAcquireStart(ctx context.Context, _ *pgxpool.Pool, _ pgxpool.TraceAcquireStartData) context.Context {
	limited, cancel := context.WithTimeoutCause(ctx, l.timeout, ErrPoolTimedOut)
	return &acquireCtx{Context: limited, cancel: cancel}
}

func (acquireLimit) TraceAcquireEnd(ctx context.Context, _ *pgxpool.Pool, _ pgxpool.TraceAcquireEndData) {
	if a, ok := ctx.(*acquireCtx); ok {
		a.cancel()
	}
}

// acquireCtx is the context one acquire runs under. Its Err is ErrPoolTimedOut once its own
// time is up, so the error reaches the caller as that; pgxpool and puddle return ctx.Err()
// as it is.
type acquireCtx struct {
	context.Context
	cancel context.CancelFunc
}

func (a *acquireCtx) Err() error {
	err := a.Context.Err()
	if err != nil && errors.Is(context.Cause(a.Context), ErrPoolTimedOut) {
		return ErrPoolTimedOut
	}
	return err
}
