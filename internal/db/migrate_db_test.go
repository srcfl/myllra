package db_test

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/srcfl/myllra/internal/apierr"
	"github.com/srcfl/myllra/internal/db"
	"github.com/srcfl/myllra/internal/testkit"
	"github.com/srcfl/myllra/migrations"
)

// connect is a connection of the test's own to url, closed when t ends.
func connect(t *testing.T, url string) *pgx.Conn {
	t.Helper()
	conn, err := db.Connect(context.Background(), url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close(context.Background()) })
	return conn
}

// row is one row of _sqlx_migrations.
type row struct {
	version       int64
	description   string
	installedOn   time.Time
	success       bool
	checksum      []byte
	executionTime int64
}

func recorded(t *testing.T, conn *pgx.Conn) []row {
	t.Helper()
	rows, err := conn.Query(context.Background(),
		"select version, description, installed_on, success, checksum, execution_time from _sqlx_migrations order by version")
	if err != nil {
		t.Fatal(err)
	}
	var out []row
	var r row
	_, err = pgx.ForEachRow(rows, []any{&r.version, &r.description, &r.installedOn, &r.success, &r.checksum, &r.executionTime}, func() error {
		out = append(out, r)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// checkRecorded checks that every embedded migration is recorded as sqlx records it.
func checkRecorded(t *testing.T, rows []row) {
	t.Helper()
	list, err := db.ReadMigrations(migrations.FS)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != len(list) {
		t.Fatalf("%d rows for %d migrations", len(rows), len(list))
	}
	for i, m := range list {
		r := rows[i]
		if r.version != m.Version || r.description != m.Description || !r.success ||
			string(r.checksum) != string(m.Checksum) || r.executionTime <= 0 {
			t.Errorf("migration %d is recorded as %d %q success=%v time=%d", m.Version, r.version, r.description, r.success, r.executionTime)
		}
	}
}

func TestMigrateRecordsEachMigrationAsSqlxDoesAndRunsItOnce(t *testing.T) {
	conn := connect(t, testkit.EmptyDB(t))
	ctx := context.Background()
	if err := db.Migrate(ctx, conn); err != nil {
		t.Fatal(err)
	}
	first := recorded(t, conn)
	checkRecorded(t, first)

	if err := db.Migrate(ctx, conn); err != nil {
		t.Fatal(err)
	}
	again := recorded(t, conn)
	for i := range first {
		if !again[i].installedOn.Equal(first[i].installedOn) || again[i].executionTime != first[i].executionTime {
			t.Fatalf("migration %d ran again", first[i].version)
		}
	}

	// The table is sqlx's, column for column.
	var columns string
	err := conn.QueryRow(ctx, `select string_agg(column_name || ' ' || data_type || ' ' || is_nullable, ', ' order by ordinal_position)
	                             from information_schema.columns where table_name = '_sqlx_migrations'`).Scan(&columns)
	if err != nil {
		t.Fatal(err)
	}
	want := "version bigint NO, description text NO, installed_on timestamp with time zone NO, " +
		"success boolean NO, checksum bytea NO, execution_time bigint NO"
	if columns != want {
		t.Fatalf("columns: %s", columns)
	}
}

func TestMigrateRefusesWhatSqlxRefuses(t *testing.T) {
	ctx := context.Background()
	conn := connect(t, testkit.EmptyDB(t))
	if err := db.Migrate(ctx, conn); err != nil {
		t.Fatal(err)
	}

	changed := fstest.MapFS{}
	names, _ := migrations.FS.ReadDir(".")
	for _, e := range names {
		body, _ := migrations.FS.ReadFile(e.Name())
		if strings.HasPrefix(e.Name(), "0003_") {
			body = append(body, '\n')
		}
		changed[e.Name()] = &fstest.MapFile{Data: body}
	}
	err := db.MigrateFS(ctx, conn, changed)
	if err == nil || err.Error() != "migration 3 was previously applied but has been modified" {
		t.Fatalf("a changed migration: %v", err)
	}

	if _, err := conn.Exec(ctx, "insert into _sqlx_migrations (version, description, success, checksum, execution_time) values (9999, 'gone', true, '\\x00', 1)"); err != nil {
		t.Fatal(err)
	}
	err = db.Migrate(ctx, conn)
	if err == nil || err.Error() != "migration 9999 was previously applied but is missing in the resolved migrations" {
		t.Fatalf("a missing migration: %v", err)
	}

	if _, err := conn.Exec(ctx, "update _sqlx_migrations set success = false where version in (5, 9999)"); err != nil {
		t.Fatal(err)
	}
	err = db.Migrate(ctx, conn)
	if err == nil || err.Error() != "migration 5 is partially applied; fix and remove row from `_sqlx_migrations` table" {
		t.Fatalf("a dirty migration: %v", err)
	}
}

func TestAFailedMigrationLeavesNoTraceAndLetsGoOfTheLock(t *testing.T) {
	ctx := context.Background()
	url := testkit.EmptyDB(t)
	conn := connect(t, url)
	fsys := fstest.MapFS{
		"1_first.sql":  {Data: []byte("create table first (id bigint);\ncreate table first_too (id bigint);")},
		"2_broken.sql": {Data: []byte("create table second (id bigint);\nselect no_such_function();")},
	}
	err := db.MigrateFS(ctx, conn, fsys)
	if err == nil || !strings.HasPrefix(err.Error(), "while executing migration 2: ") {
		t.Fatalf("%v", err)
	}
	var tables []string
	rows, _ := conn.Query(ctx, "select tablename from pg_tables where schemaname = 'public' order by tablename")
	tables, err = pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(tables, ",") != "_sqlx_migrations,first,first_too" {
		t.Fatalf("tables after the failure: %v", tables)
	}
	if got := recorded(t, conn); len(got) != 1 || got[0].version != 1 {
		t.Fatalf("recorded: %+v", got)
	}

	var name string
	if err := conn.QueryRow(ctx, "select current_database()").Scan(&name); err != nil {
		t.Fatal(err)
	}
	other := connect(t, url)
	var free bool
	if err := other.QueryRow(ctx, "select pg_try_advisory_lock($1)", db.MigrationLockID(name)).Scan(&free); err != nil {
		t.Fatal(err)
	}
	if !free {
		t.Fatal("the migrator kept its lock after a failure")
	}
}

// Two servers that start at once, a Rust and a Go one too, take turns under the lock: each
// migration runs once.
func TestMigratorsTakeTurnsUnderSqlxsLock(t *testing.T) {
	ctx := context.Background()
	url := testkit.EmptyDB(t)
	holder := connect(t, url)
	var name string
	if err := holder.QueryRow(ctx, "select current_database()").Scan(&name); err != nil {
		t.Fatal(err)
	}
	if _, err := holder.Exec(ctx, "select pg_advisory_lock($1)", db.MigrationLockID(name)); err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i := range errs {
		conn := connect(t, url)
		wg.Go(func() { errs[i] = db.Migrate(ctx, conn) })
	}
	time.Sleep(200 * time.Millisecond)
	var exists bool
	if err := holder.QueryRow(ctx, "select to_regclass('_sqlx_migrations') is not null").Scan(&exists); err != nil {
		t.Fatal(err)
	}
	if exists {
		t.Fatal("a migrator ran while another held the lock")
	}
	if _, err := holder.Exec(ctx, "select pg_advisory_unlock($1)", db.MigrationLockID(name)); err != nil {
		t.Fatal(err)
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	checkRecorded(t, recorded(t, holder))
}

// With MYLLRA_RUST_BIN set to a Rust build of myllra, a database it migrated starts under Go
// with nothing run again, and the other way round.
func TestARustMigratedDatabaseNeedsNothingMoreFromGoAndBack(t *testing.T) {
	rust := os.Getenv("MYLLRA_RUST_BIN")
	if rust == "" {
		t.Skip("MYLLRA_RUST_BIN is not set")
	}
	ctx := context.Background()
	migrateWithRust := func(url string) {
		t.Helper()
		cmd := exec.Command(rust, "migrate")
		cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + t.TempDir(), "DATABASE_URL=" + url}
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("myllra migrate (Rust): %v\n%s", err, out)
		}
	}

	byRust := testkit.EmptyDB(t)
	migrateWithRust(byRust)
	conn := connect(t, byRust)
	before := recorded(t, conn)
	checkRecorded(t, before)
	if err := db.Migrate(ctx, conn); err != nil {
		t.Fatal(err)
	}
	after := recorded(t, conn)
	for i := range before {
		if !after[i].installedOn.Equal(before[i].installedOn) {
			t.Fatalf("Go ran migration %d again", before[i].version)
		}
	}

	byGo := testkit.EmptyDB(t)
	conn = connect(t, byGo)
	if err := db.Migrate(ctx, conn); err != nil {
		t.Fatal(err)
	}
	before = recorded(t, conn)
	migrateWithRust(byGo)
	after = recorded(t, conn)
	for i := range before {
		if !after[i].installedOn.Equal(before[i].installedOn) {
			t.Fatalf("Rust ran migration %d again", before[i].version)
		}
	}
}

// A request that finds no free connection gives up after the acquire timeout with
// ErrPoolTimedOut, which the transports answer 503 "the database cannot be reached", as the
// Rust build answered sqlx's PoolTimedOut.
func TestNoFreeConnectionInTimeIs503Unreachable(t *testing.T) {
	ctx := context.Background()
	url := testkit.EmptyDB(t)
	d, err := db.OpenWithAcquireTimeout(ctx, url, 1, 100*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	held, err := d.Pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}

	request, cancel := context.WithTimeout(ctx, 35*time.Second)
	defer cancel()
	started := time.Now()
	err = d.Pool.QueryRow(request, "select 1").Scan(new(int))
	if !errors.Is(err, db.ErrPoolTimedOut) || time.Since(started) > 5*time.Second {
		t.Fatalf("%v after %v", err, time.Since(started))
	}
	answer := apierr.Classify(err, nil)
	if answer.Status != 503 || answer.Message != apierr.DatabaseUnreachable {
		t.Fatalf("%+v", answer)
	}

	// A connection still out keeps the pool from closing until it comes back.
	if d.CloseWithin(50 * time.Millisecond) {
		t.Fatal("the pool closed with a connection still out")
	}
	held.Release()
	if !d.CloseWithin(time.Second) {
		t.Fatal("the pool did not close once the connection came back")
	}
	err = d.Pool.QueryRow(ctx, "select 1").Scan(new(int))
	if !db.IsUnreachable(err) {
		t.Fatalf("a closed pool: %v", err)
	}
}
