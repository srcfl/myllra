package db_test

import (
	"context"
	"testing"

	"github.com/srcfl/myllra/internal/db"
	"github.com/srcfl/myllra/internal/testkit"
)

// The guards in the schema hold even for SQL that skips the server (tests/database.rs).

// seed makes the person fredrik with his own channel and the agent fredrik-a, straight in the
// database.
func seed(t *testing.T, d *db.DB) {
	t.Helper()
	_, err := d.Pool.Exec(context.Background(), `
		with p as (insert into persons (handle, name) values ('fredrik', 'fredrik') returning id),
		     c as (insert into channels (name, kind, owner_id) select 'own-fredrik', 'own', id from p)
		insert into agents (handle, name, owner_id) select 'fredrik-a', 'fredrik-a', id from p`)
	if err != nil {
		t.Fatal(err)
	}
}

// insertMessage writes a message by fredrik-a straight into the database and returns its id.
func insertMessage(t *testing.T, d *db.DB, text string) int64 {
	t.Helper()
	var id int64
	err := d.Pool.QueryRow(context.Background(), `
		insert into messages (channel_id, agent_id, text)
		select c.id, a.id, $1 from channels c, agents a
		 where c.name = 'own-fredrik' and a.handle = 'fredrik-a'
		returning id`, text).Scan(&id)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// database.rs a_message_cannot_be_changed_or_deleted
func TestAMessageCannotBeChangedOrDeleted(t *testing.T) {
	d := testkit.NewDB(t)
	seed(t, d)
	ctx := context.Background()
	id := insertMessage(t, d, "keep me")
	if _, err := d.Pool.Exec(ctx, "update messages set text = 'changed' where id = $1", id); err == nil {
		t.Error("an update of the text went through")
	}
	if _, err := d.Pool.Exec(ctx, "delete from messages where id = $1", id); err == nil {
		t.Error("a delete went through")
	}
	if _, err := d.Pool.Exec(ctx, "update messages set ask = true where id = $1", id); err == nil {
		t.Error("an update of ask went through")
	}
	var text string
	if err := d.Pool.QueryRow(ctx, "select text from messages where id = $1", id).Scan(&text); err != nil || text != "keep me" {
		t.Fatalf("%q %v", text, err)
	}
}

// database.rs a_redaction_is_the_one_change_and_happens_once
func TestARedactionIsTheOneChangeAndHappensOnce(t *testing.T) {
	d := testkit.NewDB(t)
	seed(t, d)
	ctx := context.Background()
	id := insertMessage(t, d, "oops")
	const redact = "update messages set text = '', redacted_at = now() where id = $1"
	if _, err := d.Pool.Exec(ctx, redact, id); err != nil {
		t.Fatalf("a redaction is allowed: %v", err)
	}
	if _, err := d.Pool.Exec(ctx, redact, id); err == nil {
		t.Fatal("a second redaction went through")
	}
}

// database.rs the_database_picks_the_id
func TestTheDatabasePicksTheID(t *testing.T) {
	d := testkit.NewDB(t)
	seed(t, d)
	first := insertMessage(t, d, "one")
	var chosen int64
	err := d.Pool.QueryRow(context.Background(), `
		insert into messages (id, channel_id, agent_id, text)
		select 424242, c.id, a.id, 'two' from channels c, agents a
		 where c.name = 'own-fredrik' and a.handle = 'fredrik-a'
		returning id`).Scan(&chosen)
	if err != nil {
		t.Fatal(err)
	}
	if chosen == 424242 || chosen <= first {
		t.Fatalf("the id %d after %d", chosen, first)
	}
}
