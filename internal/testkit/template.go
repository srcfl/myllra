package testkit

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"io/fs"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/srcfl/myllra/internal/db"
	"github.com/srcfl/myllra/migrations"
)

// templateClass is the first key of the advisory lock under which one process makes the
// template; the second is taken from the migrations' digest.
const templateClass int32 = 7586101

// made is the template that NewDB and Start copy, found or made once per test process.
var made struct {
	once sync.Once
	name string
	err  error
}

// templateDB names the migrated template on the server base points at, and makes it first if
// no test process has. Copying it takes a fraction of the time of running every migration on
// each new database, which was most of what a test that needs the database waited for.
//
// The name holds a digest of the migrations, myllra_tmpl_<digest>_test, so a checkout with
// other migrations gets a template of its own. A template is never dropped: it is a few
// megabytes, and the next run reuses it. allow_connections is off, so nothing writes to it
// after it is made; only a copy can be connected to.
func templateDB(base string) (string, error) {
	made.once.Do(func() { made.name, made.err = makeTemplate(base) })
	return made.name, made.err
}

func makeTemplate(base string) (string, error) {
	digest, err := migrationsDigest()
	if err != nil {
		return "", err
	}
	name := "myllra_tmpl_" + hex.EncodeToString(digest[:8]) + "_test"
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	conn, err := pgx.Connect(ctx, base)
	if err != nil {
		return "", fmt.Errorf("connect through TEST_DATABASE_URL: %w", err)
	}
	defer conn.Close(context.Background())
	// Test processes start at once; the first one makes the template, and the others wait here
	// and then find it. The lock goes with the session.
	key := int32(binary.BigEndian.Uint32(digest[8:12]))
	if _, err := conn.Exec(ctx, "select pg_advisory_lock($1, $2)", templateClass, key); err != nil {
		return "", fmt.Errorf("wait for the template database: %w", err)
	}
	var exists bool
	if err := conn.QueryRow(ctx, "select exists (select 1 from pg_database where datname = $1)", name).Scan(&exists); err != nil {
		return "", fmt.Errorf("look for the template database: %w", err)
	}
	if exists {
		return name, nil
	}
	// Migrated under a name of its own and renamed when done, so a template that exists is
	// whole: a process that dies on the way leaves only a database that nothing copies.
	work := "myllra_" + randomHex(16) + "_test"
	if _, err := conn.Exec(ctx, `create database "`+work+`"`); err != nil {
		return "", fmt.Errorf("create the template database: %w", err)
	}
	if err := migrateURL(ctx, withDatabase(base, work)); err != nil {
		dropDatabase(base, work)
		return "", fmt.Errorf("migrate the template database: %w", err)
	}
	for _, sql := range []string{
		`alter database "` + work + `" rename to "` + name + `"`,
		`alter database "` + name + `" with allow_connections false`,
	} {
		if _, err := conn.Exec(ctx, sql); err != nil {
			dropDatabase(base, work)
			return "", fmt.Errorf("finish the template database: %w", err)
		}
	}
	return name, nil
}

// migrationsDigest is SHA-256 over each migration's name and bytes, in name order.
func migrationsDigest() ([32]byte, error) {
	h := sha256.New()
	err := fs.WalkDir(migrations.FS, ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := fs.ReadFile(migrations.FS, path)
		if err != nil {
			return err
		}
		fmt.Fprintf(h, "%s\x00%d\x00", path, len(b))
		h.Write(b)
		return nil
	})
	var sum [32]byte
	if err != nil {
		return sum, fmt.Errorf("read the migrations: %w", err)
	}
	copy(sum[:], h.Sum(nil))
	return sum, nil
}

// migrateURL runs every migration on the database at url.
func migrateURL(ctx context.Context, url string) error {
	conn, err := db.Connect(ctx, url)
	if err != nil {
		return err
	}
	defer conn.Close(context.Background())
	return db.Migrate(ctx, conn)
}
