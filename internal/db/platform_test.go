package db

import (
	"context"
	"crypto/sha512"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"net"
	"os"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"testing/fstest"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/srcfl/myllra/migrations"
)

// The embedded migrations resolve as sqlx's migrate! resolved them for the Rust build: the
// same versions, descriptions and checksums, so a database either build migrated passes the
// other's check.
func TestTheEmbeddedMigrationsResolveAsSqlxDid(t *testing.T) {
	list, err := ReadMigrations(migrations.FS)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"init", "follow all", "webhooks", "skills", "skill mentions", "security and scale",
		"google oauth", "routing and descriptions", "webhook auth and custom secret",
		"partner channels", "client diagnostics", "ask chains", "audit hash chain", "leases",
		"webhook wake", "audit actor", "person asks", "oauth agent choice", "messages by hook",
		"gate author owner now", "oauth retention", "agent handle history", "agent clients",
		"hook resolve", "hook expect", "attachments", "attachment retention", "session status",
		"hook expect since",
		"mcp event subscriptions",
		"managed oauth client",
	}
	if len(list) != len(want) {
		t.Fatalf("%d migrations, want %d", len(list), len(want))
	}
	names, err := fs.Glob(migrations.FS, "*.sql")
	if err != nil {
		t.Fatal(err)
	}
	for i, m := range list {
		// The version is the number the file's name starts with; changes made side by side may
		// leave a number out for a while.
		number, _, _ := strings.Cut(names[i], "_")
		version, err := strconv.ParseInt(number, 10, 64)
		if err != nil || m.Version != version || m.Description != want[i] || m.NoTx || m.Down {
			t.Errorf("migration %d: %d %q notx=%v down=%v", i+1, m.Version, m.Description, m.NoTx, m.Down)
		}
		body, err := fs.ReadFile(migrations.FS, names[i])
		if err != nil {
			t.Fatal(err)
		}
		if sum := sha512.Sum384(body); hex.EncodeToString(m.Checksum) != hex.EncodeToString(sum[:]) || m.SQL != string(body) {
			t.Errorf("%s: the checksum is not SHA-384 of the file", names[i])
		}
	}
	// Pinned with sha384sum, so a change to a file that already ran shows here first.
	golden := map[int64]string{
		1:  "f7fb2d35dc4294f1868299a99f2c3a030c4475772bcb3e7b5367a6b4a3cefc95863e1f127304f8977a6d7cebe05a6d49",
		18: "68695b865a42dbf43d3fe6789001710272c894616319e3172a05a508c443d7692d57ab9155c9e75be54dd68ed420f328",
		19: "dd12495bdf3543401e18c3e9bffab76309661da5e194413add2b9f01397d58cc267d8dc024b693fc02d8f77964a99346",
		20: "5e81e40ee19517990688b365677fd066b4486bb07722a08dc21a09ecd90b8ace9ab18ab8241cdda14006a33456f74214",
		21: "a9aa38f6ca5bd6f0c534271eed4d157c19f6a7e827c5b67521c5355a2b496f1206390dd00f2895c73c3129e69c749816",
		22: "83fdff9828ef4ca5ab2abb6024928a9389e64e2b6b54196e0b3c43da951e6b61edd1e27d84b2c1b1265aeda7df99d997",
		23: "e0b762cf9cd8073cf59c1fccd7c0b629878d1e3673fbceddd069e5d79f421fcc608255fc68dbac71b99cf71365f64a21",
		24: "55d5942bc81656615e21556ee1c862d12963a85a9094463c43da8ea44f86e99c83e6634e406b72b207c6f2b11a7254c2",
		25: "2904b6c48ecda8e8cfd666c6878d020df0a950af896d11f88e875ce0d67a42b42515da0ab7a0f5d8bee654cefa2da915",
	}
	for _, m := range list {
		if sum, ok := golden[m.Version]; ok && hex.EncodeToString(m.Checksum) != sum {
			t.Errorf("migration %d changed; a migration that has run cannot change, add a new file", m.Version)
		}
	}
}

func TestMigrationNamesAreReadAsSqlxReadsThem(t *testing.T) {
	fsys := fstest.MapFS{
		"0002_b.sql":             {Data: []byte("select 2")},
		"1_a_b_c.sql":            {Data: []byte("-- no-transaction\nselect 1")},
		"0003_up.up.sql":         {Data: []byte("select 3")},
		"0003_up.down.sql":       {Data: []byte("select -3")},
		"readme.md":              {Data: []byte("not a migration")},
		"nounderscore.sql":       {Data: []byte("skipped")},
		"0004_text.txt":          {Data: []byte("skipped")},
		"0005_twice.sql.sql":     {Data: []byte("select 5")},
		"embed.go":               {Data: []byte("package migrations")},
		"0006_dir.sql/inner.sql": {Data: []byte("in a folder")},
	}
	list, err := ReadMigrations(fsys)
	if err != nil {
		t.Fatal(err)
	}
	got := ""
	for _, m := range list {
		got += fmt.Sprintf("%d %q notx=%v down=%v\n", m.Version, m.Description, m.NoTx, m.Down)
	}
	// The two files of version 3 keep the order of the listing, by name.
	want := `1 "a b c" notx=true down=false
2 "b" notx=false down=false
3 "up" notx=false down=true
3 "up" notx=false down=false
5 "twice" notx=false down=false
`
	if got != want {
		t.Fatalf("got\n%s", got)
	}

	_, err = ReadMigrations(fstest.MapFS{"x_y.sql": {Data: []byte("select 1")}})
	if err == nil || err.Error() != "error parsing migration filename \"x_y.sql\"; expected integer version prefix (e.g. `01_foo.sql`)" {
		t.Fatalf("%v", err)
	}
	_, err = ReadMigrations(fstest.MapFS{"1_y.sql": {Data: []byte{0xff}}})
	if err == nil {
		t.Fatal("a file that is not UTF-8 resolved")
	}
}

// generate_lock_id in sqlx-postgres; the values were worked out with Python's zlib.crc32.
func TestTheMigrationLockIsSqlxs(t *testing.T) {
	for name, want := range map[string]int64{
		"myllra":      3977726631493203400,
		"myllra_test": 1045377835911445212,
		"postgres":    368907709894077238,
	} {
		if got := MigrationLockID(name); got != want {
			t.Errorf("%s: %d, want %d", name, got, want)
		}
	}
}

func TestANotificationNamesTheNewestID(t *testing.T) {
	for payload, want := range map[string]int64{
		"42":                  42,
		" 7\n":                7,
		"+5":                  5,
		"":                    math.MaxInt64,
		"forty":               math.MaxInt64,
		"1.5":                 math.MaxInt64,
		"9223372036854775808": math.MaxInt64,
	} {
		if got := NotifiedID(payload); got != want {
			t.Errorf("%q: %d, want %d", payload, got, want)
		}
	}
}

func TestAConnectionIsTriedAgainOnlyWhileTheDatabaseMayComeUp(t *testing.T) {
	refusedErr := fmt.Errorf("dial: %w", &net.OpError{Op: "dial", Err: os.NewSyscallError("connect", syscall.ECONNREFUSED)})
	starting := &pgconn.PgError{Code: "57P03"}
	full := &pgconn.PgError{Code: "53300"}
	denied := &pgconn.PgError{Code: "28P01"}
	for _, err := range []error{refusedErr, starting, full} {
		if !refusedForNow(err) {
			t.Errorf("%v is not tried again", err)
		}
	}
	for _, err := range []error{denied, errors.New("no such host")} {
		if refusedForNow(err) {
			t.Errorf("%v is tried again", err)
		}
	}

	ctx := context.Background()
	calls := 0
	err := retryConnect(ctx, time.Second, func(context.Context) error {
		calls++
		if calls < 3 {
			return refusedErr
		}
		return nil
	})
	if err != nil || calls != 3 {
		t.Fatalf("err %v after %d calls", err, calls)
	}

	calls = 0
	err = retryConnect(ctx, time.Second, func(context.Context) error {
		calls++
		return denied
	})
	if !errors.Is(err, denied) || calls != 1 {
		t.Fatalf("a wrong password is tried again: %v after %d calls", err, calls)
	}

	started := time.Now()
	err = retryConnect(ctx, 100*time.Millisecond, func(context.Context) error { return refusedErr })
	if !errors.Is(err, ErrPoolTimedOut) || time.Since(started) > time.Second {
		t.Fatalf("%v after %v", err, time.Since(started))
	}

	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	err = retryConnect(cancelled, time.Second, func(ctx context.Context) error { return ctx.Err() })
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("a cancelled start is %v", err)
	}
}

// A wait for a connection that runs out of its own time is ErrPoolTimedOut; one whose caller
// gave up first stays what the caller's context says.
func TestAnAcquireThatRunsOutIsPoolTimedOut(t *testing.T) {
	limit := acquireLimit{timeout: 20 * time.Millisecond}
	ctx := limit.TraceAcquireStart(context.Background(), nil, pgxpool.TraceAcquireStartData{})
	<-ctx.Done()
	if err := ctx.Err(); !errors.Is(err, ErrPoolTimedOut) || errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("%v", err)
	}
	if !IsUnreachable(ctx.Err()) {
		t.Fatal("a pool timeout is not unreachable")
	}
	limit.TraceAcquireEnd(ctx, nil, pgxpool.TraceAcquireEndData{})

	parent, cancel := context.WithCancel(context.Background())
	ctx = acquireLimit{timeout: time.Hour}.TraceAcquireStart(parent, nil, pgxpool.TraceAcquireStartData{})
	cancel()
	<-ctx.Done()
	if !errors.Is(ctx.Err(), context.Canceled) {
		t.Fatalf("%v", ctx.Err())
	}

	parent, cancel = context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()
	ctx = acquireLimit{timeout: time.Hour}.TraceAcquireStart(parent, nil, pgxpool.TraceAcquireStartData{})
	<-ctx.Done()
	if !errors.Is(ctx.Err(), context.DeadlineExceeded) {
		t.Fatalf("the request's own deadline became %v", ctx.Err())
	}
}
