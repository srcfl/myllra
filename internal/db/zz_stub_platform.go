package db

import (
	"context"

	"github.com/jackc/pgx/v5"
)

// Open connects the request pool: at most size connections (DefaultPoolSize when 0), each
// request waiting AcquireTimeout for one at most.
func Open(ctx context.Context, url string, size int32) (*DB, error) { panic("not ported: platform") }

// Close closes the pool, waiting at most timeout... as Running.Shutdown needs.
func (d *DB) Close() { panic("not ported: platform") }

// Migrate runs migrations.FS against conn exactly as sqlx 0.8's Migrator::run does, so the Rust
// and Go builds share one _sqlx_migrations table in either order: the advisory lock
// 0x3d32ad9e * crc32(current_database()), the table's shape, version and description (the file
// name with '_' as ' '), checksum = SHA-384 of the file bytes, each file in its own transaction,
// success and execution_time in nanoseconds, and the same refusals (dirty, changed or missing
// migrations).
func Migrate(ctx context.Context, conn *pgx.Conn) error { panic("not ported: platform") }

// Listener is the one LISTEN connection per process, outside the request pool.
type Listener struct{}

// Listen connects and starts LISTEN on NotifyChannel. Start calls it before it returns, so no
// message posted after the server is up can slip past the waiters.
func Listen(ctx context.Context, url string) (*Listener, error) { panic("not ported: platform") }

// Run feeds notifications into hub until ctx ends: Bump(payload id) for each, Bump(MaxInt64)
// after a lost connection, and a new connection one second after a failure.
func (l *Listener) Run(ctx context.Context, hub *Hub) { panic("not ported: platform") }
