package db_test

import (
	"context"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/srcfl/myllra/internal/db"
	"github.com/srcfl/myllra/internal/testkit"
)

// openWithParam opens a pool to d's database with name set to value in the URL, or as d's URL is
// when name is empty.
func openWithParam(t *testing.T, d *db.DB, name, value string) *db.DB {
	t.Helper()
	u, err := url.Parse(d.Pool.Config().ConnString())
	if err != nil {
		t.Fatal(err)
	}
	if name != "" {
		q := u.Query()
		q.Set(name, value)
		// Postgres URLs write a space as %20, not as +.
		u.RawQuery = strings.ReplaceAll(q.Encode(), "+", "%20")
	}
	pool, err := db.Open(context.Background(), u.String(), 2)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}

// Every connection of the pool ends a transaction that stays idle for 30 seconds, unless the
// database URL says otherwise.
func TestThePoolEndsIdleTransactions(t *testing.T) {
	d := testkit.NewDB(t)
	ctx := context.Background()
	for _, c := range []struct{ name, value, want string }{
		{"", "", "30s"},
		{"idle_in_transaction_session_timeout", "5s", "5s"},
		{"options", "-c idle_in_transaction_session_timeout=7s", "7s"},
		{"options", "-c statement_timeout=9s", "30s"},
	} {
		pool := openWithParam(t, d, c.name, c.value)
		// Two connections at once, so that the second is a new one too.
		for range 2 {
			conn, err := pool.Pool.Acquire(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Release()
			var got string
			if err := conn.QueryRow(ctx, "show idle_in_transaction_session_timeout").Scan(&got); err != nil {
				t.Fatal(err)
			}
			if got != c.want {
				t.Errorf("with %s=%q the timeout is %s, want %s", c.name, c.value, got, c.want)
			}
		}
	}
}

// A transaction that goes quiet with the writers' lock gives it up when its time is out, so
// others can post again, and the pool replaces its connection.
func TestAnIdleTransactionLetsGoOfTheWritersLock(t *testing.T) {
	d := testkit.NewDB(t)
	seed(t, d)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	quiet := openWithParam(t, d, "idle_in_transaction_session_timeout", "300ms")
	tx, err := quiet.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := db.XactLock(ctx, tx, db.MessagesLock); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Pool.Exec(ctx, `insert into messages (channel_id, agent_id, text)
		select c.id, a.id, 'hi' from channels c, agents a`); err != nil {
		t.Fatalf("a post while a transaction sat idle: %v", err)
	}
	if err := tx.Commit(ctx); err == nil {
		t.Error("the idle transaction could still commit")
	}
	if err := quiet.Ping(ctx); err != nil {
		t.Errorf("the pool after it lost a connection: %v", err)
	}
}
