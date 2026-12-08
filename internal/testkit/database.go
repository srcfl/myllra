package testkit

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/srcfl/myllra/internal/db"
)

// DirectPool is the size of the pool a test gets to its own database.
const DirectPool = 4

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
// TEST_DATABASE_URL, drops it when t ends, and gives the new database's URL. t fails when
// TEST_DATABASE_URL is unset.
//
// It never writes to the database TEST_DATABASE_URL names, and drops only databases it made.
// It waits while too many test databases are open (see PerProcess).
func EmptyDB(t testing.TB) string {
	t.Helper()
	made, _ := newDatabase(t, false)
	return made
}

// newDatabase makes a database for t, migrated or empty, and gives its URL and name. A migrated
// one is a copy of the template (see templateDB).
func newDatabase(t testing.TB, migrated bool) (dbURL, name string) {
	t.Helper()
	base := baseURL(t)
	slots.take(t, base.String())

	create := ""
	if migrated {
		template, err := templateDB(base.String())
		if err != nil {
			t.Fatal(err)
		}
		create = ` template "` + template + `"`
	}
	name = "myllra_" + randomHex(16) + "_test"
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	conn, err := pgx.Connect(ctx, base.String())
	if err != nil {
		t.Fatalf("connect through TEST_DATABASE_URL: %v", err)
	}
	_, err = conn.Exec(ctx, `create database "`+name+`"`+create)
	_ = conn.Close(ctx)
	if err != nil {
		t.Fatalf("create the test database: %v", err)
	}
	t.Cleanup(func() { dropDatabase(base.String(), name) })
	return withDatabase(base.String(), name), name
}

// withDatabase is the URL base with its database changed to name.
func withDatabase(base, name string) string {
	made, err := url.Parse(base)
	if err != nil {
		panic(err) // base passed CheckTestURL
	}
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
	url, _ := newDatabase(t, true)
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

func randomHex(chars int) string {
	b := make([]byte, (chars+1)/2)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)[:chars]
}
