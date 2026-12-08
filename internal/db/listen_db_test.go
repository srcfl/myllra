package db_test

import (
	"context"
	"io"
	"log/slog"
	"math"
	"testing"
	"time"

	"github.com/srcfl/myllra/internal/db"
	"github.com/srcfl/myllra/internal/testkit"
)

// waitFor waits until the Hub's signal passes check, at most 5 seconds.
func waitFor(t *testing.T, hub *db.Hub, what string, check func(db.Signal) bool) {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		sig, changed := hub.Subscribe()
		if check(sig) {
			return
		}
		select {
		case <-changed:
		case <-deadline:
			t.Fatalf("%s: the hub stands at %+v", what, hub.Current())
		}
	}
}

func TestTheListenerWakesTheHubAndComesBackAfterALostConnection(t *testing.T) {
	d := testkit.NewDB(t)
	ctx, stop := context.WithCancel(context.Background())
	l, err := db.Listen(ctx, d.Pool.Config().ConnString())
	if err != nil {
		t.Fatal(err)
	}
	l.Log = slog.New(slog.NewTextHandler(io.Discard, nil))
	hub := db.NewHub()
	done := make(chan struct{})
	go func() {
		l.Run(ctx, hub)
		close(done)
	}()

	// A message's insert notifies its id, through the trigger of 0001_init.sql.
	if _, err := d.Pool.Exec(ctx, `
		with p as (insert into persons (handle, name) values ('fredrik', 'Fredrik') returning id),
		     c as (insert into channels (name, kind, owner_id) select 'own-fredrik', 'own', id from p returning id),
		     a as (insert into agents (handle, name, owner_id) select 'fredrik-a', 'fredrik-a', id from p returning id)
		insert into messages (channel_id, agent_id, text) select c.id, a.id, 'hi' from c, a`); err != nil {
		t.Fatal(err)
	}
	var id int64
	if err := d.Pool.QueryRow(ctx, "select max(id) from messages").Scan(&id); err != nil {
		t.Fatal(err)
	}
	waitFor(t, hub, "a new message", func(s db.Signal) bool { return s.LatestID == id })

	if _, err := d.Pool.Exec(ctx, "select pg_notify('myller_messages', 'not a number')"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, hub, "a payload that is no id", func(s db.Signal) bool { return s.LatestID == math.MaxInt64 })
	if _, err := d.Pool.Exec(ctx, "select pg_notify('myller_messages', '3')"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, hub, "the next id after a look-again", func(s db.Signal) bool { return s.LatestID == 3 })

	// Lose the connection: everyone is woken to look again, and the next notification still
	// arrives over a new one.
	var ended bool
	if err := d.Pool.QueryRow(ctx, `select pg_terminate_backend(pid) from pg_stat_activity
	                                 where datname = current_database() and query like 'LISTEN%'`).Scan(&ended); err != nil || !ended {
		t.Fatalf("end the LISTEN connection: %v %v", ended, err)
	}
	waitFor(t, hub, "a lost connection", func(s db.Signal) bool { return s.LatestID == math.MaxInt64 })
	deadline := time.Now().Add(5 * time.Second)
	for hub.Current().LatestID != 9 && time.Now().Before(deadline) {
		if _, err := d.Pool.Exec(ctx, "select pg_notify('myller_messages', '9')"); err != nil {
			t.Fatal(err)
		}
		time.Sleep(50 * time.Millisecond)
	}
	if got := hub.Current().LatestID; got != 9 {
		t.Fatalf("no notification after the new connection: %d", got)
	}

	stop()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not end with its context")
	}
	closed := testkit.Eventually(5*time.Second, func() bool {
		var listening int
		err := d.Pool.QueryRow(context.Background(), `select count(*) from pg_stat_activity
		                                               where datname = current_database() and query like 'LISTEN%'`).Scan(&listening)
		return err == nil && listening == 0
	})
	if !closed {
		t.Fatal("the LISTEN connection stayed open")
	}
}
