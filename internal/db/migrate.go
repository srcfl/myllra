package db

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha512"
	"errors"
	"fmt"
	"hash/crc32"
	"io/fs"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"github.com/srcfl/myllra/migrations"
)

// The migrator does what sqlx 0.8's Migrator::run did for the Rust build, step by step, so that
// the two builds share one _sqlx_migrations table and either may start on a database the other
// migrated, with nothing run twice:
//
//  1. take the advisory lock 0x3d32ad9e * crc32(current_database()), which also keeps a Rust
//     and a Go migrator from running at once;
//  2. make _sqlx_migrations if it is not there, in sqlx's shape;
//  3. refuse a row with success = false (a migration that stopped half way);
//  4. refuse a row whose version has no file any more;
//  5. for each file in version order: refuse one that ran with other bytes (the checksum is
//     SHA-384 of the file), else run it and its row in one transaction, then write how long it
//     took in nanoseconds;
//  6. let go of the lock.
//
// The refusals carry sqlx's texts. Unlike sqlx, a failure lets go of the lock too.

// Migrate runs migrations.FS against conn exactly as sqlx 0.8's Migrator::run does, so the Rust
// and Go builds share one _sqlx_migrations table in either order: the advisory lock
// 0x3d32ad9e * crc32(current_database()), the table's shape, version and description (the file
// name with '_' as ' '), checksum = SHA-384 of the file bytes, each file in its own transaction,
// success and execution_time in nanoseconds, and the same refusals (dirty, changed or missing
// migrations).
func Migrate(ctx context.Context, conn *pgx.Conn) error {
	return MigrateFS(ctx, conn, migrations.FS)
}

// MigrateFS is Migrate with the migrations read from fsys, for tests.
func MigrateFS(ctx context.Context, conn *pgx.Conn, fsys fs.FS) (err error) {
	list, err := ReadMigrations(fsys)
	if err != nil {
		return fmt.Errorf("while resolving migrations: %w", err)
	}
	lockID, err := migrationLockID(ctx, conn)
	if err != nil {
		return executing(err)
	}
	if _, err := conn.Exec(ctx, "SELECT pg_advisory_lock($1)", lockID); err != nil {
		return executing(err)
	}
	unlocked := false
	defer func() {
		if !unlocked {
			// A failure lets go of the lock too, on a connection that may live on in a pool.
			// When the connection itself broke, the lock went with it.
			unlock, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
			defer cancel()
			_, _ = conn.Exec(unlock, "SELECT pg_advisory_unlock($1)", lockID)
		}
	}()

	if _, err := conn.Exec(ctx, createMigrationsTable); err != nil {
		return executing(err)
	}
	var dirty int64
	switch err := conn.QueryRow(ctx,
		"SELECT version FROM _sqlx_migrations WHERE success = false ORDER BY version LIMIT 1").Scan(&dirty); {
	case err == nil:
		return fmt.Errorf("migration %d is partially applied; fix and remove row from `_sqlx_migrations` table", dirty)
	case !errors.Is(err, pgx.ErrNoRows):
		return executing(err)
	}
	applied, err := appliedMigrations(ctx, conn)
	if err != nil {
		return executing(err)
	}
	for version := range applied {
		if !slices.ContainsFunc(list, func(m Migration) bool { return m.Version == version }) {
			return fmt.Errorf("migration %d was previously applied but is missing in the resolved migrations", version)
		}
	}
	for _, m := range list {
		if m.Down {
			continue
		}
		if checksum, ok := applied[m.Version]; ok {
			if !bytes.Equal(checksum, m.Checksum) {
				return fmt.Errorf("migration %d was previously applied but has been modified", m.Version)
			}
			continue
		}
		if err := apply(ctx, conn, m); err != nil {
			return err
		}
	}

	// A second SELECT current_database(), as sqlx's unlock does.
	if lockID, err = migrationLockID(ctx, conn); err != nil {
		return executing(err)
	}
	if _, err := conn.Exec(ctx, "SELECT pg_advisory_unlock($1)", lockID); err != nil {
		return executing(err)
	}
	unlocked = true
	return nil
}

// createMigrationsTable is sqlx's, byte for byte.
const createMigrationsTable = `
CREATE TABLE IF NOT EXISTS _sqlx_migrations (
    version BIGINT PRIMARY KEY,
    description TEXT NOT NULL,
    installed_on TIMESTAMPTZ NOT NULL DEFAULT now(),
    success BOOLEAN NOT NULL,
    checksum BYTEA NOT NULL,
    execution_time BIGINT NOT NULL
);
                `

// apply runs one migration and records it: in one transaction unless the file starts with
// "-- no-transaction", then the time it took, which is only for the record.
func apply(ctx context.Context, conn *pgx.Conn, m Migration) error {
	start := time.Now()
	record := func(ctx context.Context, q Querier) error {
		// No arguments: pgx sends the file with the simple protocol, as sqlx did, so it may hold
		// many statements.
		if _, err := q.Exec(ctx, m.SQL); err != nil {
			return fmt.Errorf("while executing migration %d: %w", m.Version, err)
		}
		_, err := q.Exec(ctx, `
    INSERT INTO _sqlx_migrations ( version, description, success, checksum, execution_time )
    VALUES ( $1, $2, TRUE, $3, -1 )
                `, m.Version, m.Description, m.Checksum)
		if err != nil {
			return executing(err)
		}
		return nil
	}
	if m.NoTx {
		if err := record(ctx, conn); err != nil {
			return err
		}
	} else {
		tx, err := conn.Begin(ctx)
		if err != nil {
			return executing(err)
		}
		if err := record(ctx, tx); err != nil {
			_ = tx.Rollback(context.WithoutCancel(ctx))
			return err
		}
		if err := tx.Commit(ctx); err != nil {
			return executing(err)
		}
	}
	_, err := conn.Exec(ctx, `
    UPDATE _sqlx_migrations
    SET execution_time = $1
    WHERE version = $2
                `, time.Since(start).Nanoseconds(), m.Version)
	if err != nil {
		return executing(err)
	}
	return nil
}

// executing is sqlx's MigrateError::Execute: a database call of the migrator that failed.
func executing(err error) error { return fmt.Errorf("while executing migrations: %w", err) }

func appliedMigrations(ctx context.Context, conn *pgx.Conn) (map[int64][]byte, error) {
	rows, err := conn.Query(ctx, "SELECT version, checksum FROM _sqlx_migrations ORDER BY version")
	if err != nil {
		return nil, err
	}
	applied := map[int64][]byte{}
	var version int64
	var checksum []byte
	_, err = pgx.ForEachRow(rows, []any{&version, &checksum}, func() error {
		applied[version] = slices.Clone(checksum)
		return nil
	})
	return applied, err
}

// migrationLockID is sqlx's generate_lock_id for the database conn is on: 0x3d32ad9e times the
// CRC-32 (IEEE) of its name.
func migrationLockID(ctx context.Context, conn *pgx.Conn) (int64, error) {
	var name string
	if err := conn.QueryRow(ctx, "SELECT current_database()").Scan(&name); err != nil {
		return 0, err
	}
	return MigrationLockID(name), nil
}

// MigrationLockID is the advisory lock sqlx's migrator takes on the database named name.
func MigrationLockID(name string) int64 {
	return 0x3d32ad9e * int64(crc32.ChecksumIEEE([]byte(name)))
}

// Migration is one file of migrations, as sqlx resolves it.
type Migration struct {
	Version int64
	// Description is the file name after the version, without .sql, with '_' as ' '.
	Description string
	SQL         string
	// Checksum is SHA-384 of the file's bytes.
	Checksum []byte
	// NoTx: the file starts with "-- no-transaction" and runs outside a transaction.
	NoTx bool
	// Down marks a <version>_<name>.down.sql file, which Migrate skips.
	Down bool
}

// ReadMigrations reads the migrations in fsys as sqlx's resolve_blocking does: every file named
// <version>_<description>.sql, ordered by version; other names are skipped.
func ReadMigrations(fsys fs.FS) ([]Migration, error) {
	entries, err := fs.ReadDir(fsys, ".")
	if err != nil {
		return nil, err
	}
	var list []Migration
	for _, e := range entries {
		if !e.Type().IsRegular() {
			continue
		}
		name := e.Name()
		version, rest, ok := strings.Cut(name, "_")
		if !ok || !strings.HasSuffix(rest, ".sql") {
			continue
		}
		v, err := strconv.ParseInt(version, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("error parsing migration filename %s; expected integer version prefix (e.g. `01_foo.sql`)", strconv.Quote(name))
		}
		suffix := ".sql"
		down := false
		switch {
		case strings.HasSuffix(rest, ".up.sql"):
			suffix = ".up.sql"
		case strings.HasSuffix(rest, ".down.sql"):
			suffix, down = ".down.sql", true
		}
		for strings.HasSuffix(rest, suffix) {
			rest = strings.TrimSuffix(rest, suffix)
		}
		body, err := fs.ReadFile(fsys, name)
		if err != nil {
			return nil, fmt.Errorf("error reading contents of migration %s: %w", name, err)
		}
		if !utf8.Valid(body) {
			return nil, fmt.Errorf("error reading contents of migration %s: stream did not contain valid UTF-8", name)
		}
		sum := sha512.Sum384(body)
		list = append(list, Migration{
			Version:     v,
			Description: strings.ReplaceAll(rest, "_", " "),
			SQL:         string(body),
			Checksum:    sum[:],
			NoTx:        bytes.HasPrefix(body, []byte("-- no-transaction")),
			Down:        down,
		})
	}
	slices.SortStableFunc(list, func(a, b Migration) int { return cmp.Compare(a.Version, b.Version) })
	return list, nil
}
