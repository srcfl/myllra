package db

import (
	"context"
	"errors"
	"io"
	"net"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// DefaultPoolSize is the number of connections for requests unless MYLLRA_DB_POOL says
// otherwise. A held wait takes none; the LISTEN has one more of its own, outside this pool.
const DefaultPoolSize = 10

// AcquireTimeout is how long a request waits for a free connection before it fails with 503.
const AcquireTimeout = 10 * time.Second

// Querier runs SQL: the pool, one connection, or a transaction. Operations take a Querier when
// they may run inside a caller's transaction.
type Querier interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// DB is the pool that serves requests.
type DB struct {
	Pool *pgxpool.Pool
}

var _ Querier = (*pgxpool.Pool)(nil)
var _ Querier = (pgx.Tx)(nil)

// InTx runs fn in a transaction and commits when fn returns nil; otherwise it rolls back and
// returns fn's error.
func (d *DB) InTx(ctx context.Context, fn func(tx pgx.Tx) error) error {
	return pgx.BeginFunc(ctx, d.Pool, fn)
}

// Ping runs select 1, as /healthz does.
func (d *DB) Ping(ctx context.Context) error {
	_, err := d.Pool.Exec(ctx, "select 1")
	return err
}

// IsUniqueViolation reports a broken unique constraint (23505), such as a name that is taken.
func IsUniqueViolation(err error) bool {
	var pg *pgconn.PgError
	return errors.As(err, &pg) && pg.Code == "23505"
}

// IsForeignKeyViolation reports a broken foreign key (23503), such as a row written for a
// channel that was removed meanwhile.
func IsForeignKeyViolation(err error) bool {
	var pg *pgconn.PgError
	return errors.As(err, &pg) && pg.Code == "23503"
}

// IsUnreachable reports a database that cannot be reached: no free connection in time, a pool
// that is shut, or a broken, refused or timed-out connection. sqlx's PoolTimedOut, PoolClosed,
// Io, Tls and WorkerCrashed in the Rust build.
func IsUnreachable(err error) bool {
	if err == nil {
		return false
	}
	var pg *pgconn.PgError
	if errors.As(err, &pg) {
		return false
	}
	var connect *pgconn.ConnectError
	var netErr net.Error
	switch {
	case errors.Is(err, ErrPoolTimedOut):
		return true
	case errors.As(err, &connect), errors.As(err, &netErr):
		return true
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF), errors.Is(err, net.ErrClosed):
		return true
	case pgconn.Timeout(err) && !errors.Is(err, context.Canceled):
		return true
	case err.Error() == "closed pool":
		return true
	}
	return false
}
