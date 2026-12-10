package core_test

import (
	"testing"
	"time"

	"github.com/srcfl/myllra/internal/api"
)

// A resolve finds its ask before it takes the ask's lock. An ask that is redacted in between must
// get neither the line as a reply nor a claim: the resolve looks again and falls back to the
// older non-redacted ask with the same key, just as if the redaction had finished first.
func TestAResolveLeavesAnAskRedactedWhileItWaitedForTheLock(t *testing.T) {
	w := newClaimsWorld(t)
	fa := w.personWithAgent("fredrik", "fredrik-a")
	w.team("alarms", false, fa)
	_, token := w.hook(fa, "alarms", "grafana", nil)
	key := "disk"
	older, err := w.hookPost(token, &key, "disk full earlier")
	if err != nil {
		t.Fatal(err)
	}
	w.mustDone(fa, older.ID, "cleared earlier")
	alarm, err := w.hookPost(token, &key, "disk full, password hunter2")
	if err != nil {
		t.Fatal(err)
	}

	// A redaction that has not committed yet holds the ask's row.
	redaction, err := w.db.Pool.Begin(w.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer redaction.Rollback(w.ctx)
	if _, err := redaction.Exec(w.ctx, "update messages set text = '', redacted_at = now() where id = $1", alarm.ID); err != nil {
		t.Fatal(err)
	}
	type outcome struct {
		answer api.IncomingResponse
		err    error
	}
	resolved := make(chan outcome, 1)
	go func() {
		answer, err := w.s.HookPost(w.ctx, token, &key, true, []byte("disk has room again"))
		resolved <- outcome{answer, err}
	}()
	// The resolve found the ask, which was not redacted for it yet, and now waits for the row.
	for waiting, deadline := int64(0), time.Now().Add(10*time.Second); waiting == 0; {
		if time.Now().After(deadline) {
			t.Fatal("the resolve never waited for the ask's lock")
		}
		time.Sleep(10 * time.Millisecond)
		waiting = w.id(`select count(*) from pg_stat_activity
		                 where datname = current_database() and wait_event_type = 'Lock'`)
	}
	if err := redaction.Commit(w.ctx); err != nil {
		t.Fatal(err)
	}

	got := <-resolved
	if got.err != nil {
		t.Fatal(got.err)
	}
	line := w.message(got.answer.ID)
	if got.answer.Resolved != nil || line.ReplyTo == nil || *line.ReplyTo != older.ID || line.Ask || line.Channel != "alarms" {
		t.Fatalf("the resolve answered %+v and wrote %+v, want reply under %d", got.answer, line, older.ID)
	}
	if claims := w.id("select count(*) from claims where message_id = $1", alarm.ID); claims != 0 {
		t.Fatalf("the redacted ask got %d claims", claims)
	}
	if replies := w.replies(alarm.ID); replies != 0 {
		t.Fatalf("the redacted ask got %d replies", replies)
	}
}

// Even when the person who acked an ask has since been removed (so the ask no longer waits for
// any live person), person_acks still marks it closed: a resolve writes its reply under it and
// creates no claim.
func TestAResolveLeavesAnAskAckedByARemovedPerson(t *testing.T) {
	w := newClaimsWorld(t)
	fa := w.personWithAgent("fredrik", "fredrik-a")
	tobias := w.person("tobias", 0)
	w.team("alarms", false, fa)
	_, token := w.hook(fa, "alarms", "grafana", nil)
	key := "disk"
	alarm, err := w.hookPost(token, &key, "@tobias disk full")
	if err != nil {
		t.Fatal(err)
	}
	if err := w.s.AckAsk(w.ctx, tobias, "tobias", "Tobias", alarm.ID); err != nil {
		t.Fatal(err)
	}
	w.exec("update persons set removed_at = now() where id = $1", tobias)

	over, err := w.s.HookPost(w.ctx, token, &key, true, []byte("disk has room again"))
	if err != nil {
		t.Fatal(err)
	}
	if over.Resolved != nil {
		t.Fatalf("the resolve closed %d, which was acked by Tobias", *over.Resolved)
	}
	line := w.message(over.ID)
	if line.ReplyTo == nil || *line.ReplyTo != alarm.ID || line.Ask {
		t.Fatalf("the reply is %+v, want plain reply under %d", line, alarm.ID)
	}
	if claims := w.id("select count(*) from claims where message_id = $1", alarm.ID); claims != 0 {
		t.Fatalf("the acked ask got %d claims", claims)
	}
}
