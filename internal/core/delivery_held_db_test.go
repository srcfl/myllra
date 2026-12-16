package core_test

import (
	"context"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/core"
	"github.com/srcfl/myllra/internal/db"
)

// What held waits and streams cost the database when messages that are not for them land: one
// look per wake-up and no write, and the cursor written once when the wait ends.

// dlvCounter counts the statements a pool runs, and the updates among them.
type dlvCounter struct {
	all, updates atomic.Int64
	unbounded    atomic.Bool
	// endless counts the statements of any kind that ran with no deadline.
	endless atomic.Int64
}

func (c *dlvCounter) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	c.all.Add(1)
	if _, ok := ctx.Deadline(); !ok {
		c.endless.Add(1)
	}
	if strings.HasPrefix(strings.ToLower(strings.TrimSpace(data.SQL)), "update") {
		c.updates.Add(1)
		if _, ok := ctx.Deadline(); !ok {
			c.unbounded.Store(true)
		}
	}
	return ctx
}

func (c *dlvCounter) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// settle waits until the pool has run nothing for 300 ms, and gives the counts then.
func (c *dlvCounter) settle(t *testing.T) (all, updates int64) {
	t.Helper()
	last, still := c.all.Load(), time.Now()
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); {
		time.Sleep(20 * time.Millisecond)
		if now := c.all.Load(); now != last {
			last, still = now, time.Now()
		} else if time.Since(still) >= 300*time.Millisecond {
			return last, c.updates.Load()
		}
	}
	t.Fatal("the pool never went quiet")
	return 0, 0
}

// counted is a Service like w.s whose pool counts what it runs.
func (w *dlvWorld) counted() (*core.Service, *dlvCounter) {
	w.t.Helper()
	cfg := w.db.Pool.Config()
	counter := &dlvCounter{}
	cfg.ConnConfig.Tracer = counter
	pool, err := pgxpool.NewWithConfig(w.ctx, cfg)
	if err != nil {
		w.t.Fatal(err)
	}
	w.t.Cleanup(pool.Close)
	return core.New(core.Deps{DB: &db.DB{Pool: pool}, Hub: w.hub}), counter
}

const (
	dlvHeld  = 10 // waits or streams held at once
	dlvPosts = 3  // messages for none of them
)

func TestDlvHeldWaitsLookOncePerWakeUpAndWriteTheirCursorWhenTheyEnd(t *testing.T) {
	w := newDlvWorld(t)
	p, _ := w.person("pia")
	pia := w.agent("pia-a", p)
	reader := w.agent("pia-b", p)
	ops := w.team("ops") // nobody follows it
	s, counter := w.counted()

	ctx, cancel := context.WithCancel(w.ctx)
	defer cancel()
	type result struct {
		resp api.WaitResponse
		err  error
	}
	results := make(chan result, dlvHeld)
	sessions := make([]*core.Caller, dlvHeld)
	timeout := uint64(api.MaxWaitSeconds)
	for i := range sessions {
		sessions[i] = dlvSession(reader, fmt.Sprintf("s%d", i))
		go func() {
			resp, err := s.Wait(ctx, sessions[i], api.WaitQuery{Timeout: &timeout})
			results <- result{resp, err}
		}()
	}
	dlvEventually(t, "every wait holds", func() bool { return s.Metrics.ActiveWaiters.Load() == dlvHeld })
	allBefore, updatesBefore := counter.settle(t)
	start := w.cursor(sessions[0])

	for range dlvPosts {
		w.hub.Bump(w.say(pia, ops, "for nobody", dlvMsg{}))
		counter.settle(t)
	}
	all, updates := counter.settle(t)
	all, updates = all-allBefore, updates-updatesBefore
	t.Logf("%d held waits, %d posts for none of them: %d statements, %d updates (%.1f statements per wait per post)",
		dlvHeld, dlvPosts, all, updates, float64(all)/dlvHeld/dlvPosts)
	// The wake-up named the newest id, so the look itself is the one statement.
	if updates != 0 || all > dlvHeld*dlvPosts {
		t.Errorf("%d statements and %d updates; want at most %d and none", all, updates, dlvHeld*dlvPosts)
	}
	for _, c := range sessions {
		if got := w.cursor(c); got != start {
			t.Errorf("%s: the cursor moved to %d while the wait held", c.Session, got)
		}
	}

	// The client goes; each wait writes how far it looked.
	cancel()
	newest := w.newest()
	for range sessions {
		r := <-results
		if r.err != nil || len(r.resp.Messages) != 0 || r.resp.Cursor != newest {
			t.Errorf("a wait answered %+v %v, want no messages and the cursor at %d", r.resp, r.err, newest)
		}
	}
	if counter.unbounded.Load() {
		t.Error("a cursor write could wait forever on a locked row")
	}
	for _, c := range sessions {
		if got := w.cursor(c); got != newest {
			t.Errorf("%s: the cursor is %d after the wait, want %d", c.Session, got, newest)
		}
	}
}

func TestDlvHeldStreamsWriteTheirCursorAtMostOnceAMinute(t *testing.T) {
	w := newDlvWorld(t)
	p, _ := w.person("pia")
	pia := w.agent("pia-a", p)
	reader := w.agent("pia-b", p)
	ops := w.team("ops") // nobody follows it
	s, counter := w.counted()

	ctx, cancel := context.WithCancel(w.ctx)
	defer cancel()
	outs := make([]chan api.Message, dlvHeld)
	sessions := make([]*core.Caller, dlvHeld)
	for i := range sessions {
		sessions[i] = dlvSession(reader, fmt.Sprintf("s%d", i))
		start, err := s.OpenStream(w.ctx, sessions[i], nil)
		if err != nil {
			t.Fatal(err)
		}
		outs[i] = make(chan api.Message, 1)
		go dlvStream(s, ctx, sessions[i], start, false, outs[i])
	}
	allBefore, updatesBefore := counter.settle(t)

	var firstAll, firstUpdates int64
	for i := range dlvPosts {
		w.hub.Bump(w.say(pia, ops, "for nobody", dlvMsg{}))
		all, updates := counter.settle(t)
		if i == 0 {
			firstAll, firstUpdates = all, updates
		}
	}
	all, updates := counter.settle(t)
	t.Logf("%d held streams, %d posts for none of them: %d statements, %d updates; the first post %d and %d",
		dlvHeld, dlvPosts, all-allBefore, updates-updatesBefore, firstAll-allBefore, firstUpdates-updatesBefore)
	// The first quiet look writes at once; the next ones wait for the minute.
	if firstUpdates-updatesBefore != dlvHeld || updates != firstUpdates {
		t.Errorf("%d updates for the first post and %d after; want %d and none",
			firstUpdates-updatesBefore, updates-firstUpdates, dlvHeld)
	}
	if got, most := all-firstAll, int64(dlvHeld*(dlvPosts-1)); got > most {
		t.Errorf("%d statements for the later posts; want at most %d", got, most)
	}

	// The client goes; each stream writes how far it looked.
	cancel()
	for _, out := range outs {
		for range out {
		}
	}
	newest := w.newest()
	if counter.unbounded.Load() {
		t.Error("a cursor write could wait forever on a locked row")
	}
	for _, c := range sessions {
		if got := w.cursor(c); got != newest {
			t.Errorf("%s: the cursor is %d after the stream, want %d", c.Session, got, newest)
		}
	}
}

// An open stream or feed has no deadline of its own, so each of its looks needs one: a database
// host that went silent would otherwise keep the pool's connections until TCP gave up.
func TestDlvTheLooksOfStreamsAndFeedsHaveATimeLimit(t *testing.T) {
	w := newDlvWorld(t)
	p, own := w.person("pia")
	pia := w.agent("pia-a", p)
	sibling := w.agent("pia-b", p)
	s, counter := w.counted()
	start, err := s.OpenStream(w.ctx, sibling, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(w.hub.Stop)
	counter.endless.Store(0)
	streamed, fed := make(chan api.Message, 8), make(chan api.Message, 8)
	go dlvStream(s, w.ctx, sibling, start, true, streamed)
	go func() {
		defer close(fed)
		s.RunFeed(w.ctx, sibling, start, func(m api.Message) bool { fed <- m; return true })
	}()
	counter.settle(t)
	for range 2 {
		w.hub.Bump(w.say(pia, own, "news", dlvMsg{}))
		dlvReceive(t, streamed)
		dlvReceive(t, fed)
	}
	w.hub.Stop()
	for range streamed {
	}
	for range fed {
	}
	if n := counter.endless.Load(); n != 0 {
		t.Errorf("%d statements of an open stream and feed ran with no time limit", n)
	}
}

// The next message lands at any moment of the one before: while its look runs, while it is sent,
// while its ack is written. None may wait for the recheck, which comes after 30 s.
func TestDlvMessagesInQuickSuccessionAllWakeTheirHolders(t *testing.T) {
	w := newDlvWorld(t)
	p, own := w.person("pia")
	pia := w.agent("pia-a", p)
	sibling := w.agent("pia-b", p)
	waiter := dlvSession(sibling, "waits")
	start, err := w.s.OpenStream(w.ctx, sibling, nil)
	if err != nil {
		t.Fatal(err)
	}
	w.wait(waiter, api.WaitQuery{Timeout: new(uint64)}) // makes its cursor
	const posts = 200
	streamed, fed, waited := make(chan api.Message, posts), make(chan api.Message, posts), make(chan api.Message, posts)
	go dlvStream(w.s, w.ctx, sibling, start, true, streamed)
	go w.s.RunFeed(w.ctx, sibling, start, func(m api.Message) bool { fed <- m; return true })
	go func() {
		timeout, ack := uint64(20), true
		for n := 0; n < posts; {
			got, err := w.s.Wait(w.ctx, waiter, api.WaitQuery{Timeout: &timeout, Ack: &ack})
			if err != nil {
				t.Error(err)
				return
			}
			for _, m := range got.Messages {
				waited <- m
			}
			n += len(got.Messages)
		}
	}()
	t.Cleanup(w.hub.Stop)
	var ids []int64
	for i := range posts {
		id := w.say(pia, own, "news", dlvMsg{})
		w.hub.Bump(id)
		ids = append(ids, id)
		// Now and then let one of them catch up, so the posts meet every state of each.
		if i%7 == 0 {
			time.Sleep(time.Duration(i%5) * time.Millisecond)
		}
	}
	for name, out := range map[string]chan api.Message{"stream": streamed, "feed": fed, "wait": waited} {
		for _, id := range ids {
			if m := dlvReceive(t, out); m.ID != id {
				t.Fatalf("the %s gave %d, want %d", name, m.ID, id)
			}
		}
	}
}

// What a held wait skipped over counts at once for the session's other requests in this process,
// as when it was written at every wake-up: an ack, a second wait and the cursor MCP's inbox shows.
func TestDlvAHeldWaitsSkipCountsForTheSessionsOtherRequests(t *testing.T) {
	w := newDlvWorld(t)
	p, own := w.person("pia")
	pia := w.agent("pia-a", p)
	reader := w.agent("pia-b", p)
	ops := w.team("ops")
	start := w.wait(reader, api.WaitQuery{Timeout: dlvNow}).Cursor

	ctx, cancel := context.WithCancel(w.ctx)
	defer cancel()
	done := make(chan api.WaitResponse, 1)
	go func() {
		timeout := uint64(api.MaxWaitSeconds)
		resp, err := w.s.Wait(ctx, reader, api.WaitQuery{Timeout: &timeout})
		if err != nil {
			t.Error(err)
		}
		done <- resp
	}()
	dlvEventually(t, "the wait holds", func() bool { return w.s.Metrics.ActiveWaiters.Load() == 1 })
	noise := w.say(pia, ops, "for nobody", dlvMsg{})
	w.hub.Bump(noise)
	dlvEventually(t, "the wait looks past the noise", func() bool {
		cursor, err := w.s.Cursor(w.ctx, reader.AgentID, reader.Session)
		return err == nil && cursor == noise
	})

	// A second wait of the session starts past the noise.
	if got := w.wait(reader, api.WaitQuery{Timeout: dlvNow}); got.Cursor != noise || len(got.Messages) != 0 {
		t.Errorf("a second wait: %+v, want the cursor at %d", got, noise)
	}
	// So does a stream.
	if got, err := w.s.OpenStream(w.ctx, reader, nil); err != nil || got != noise {
		t.Errorf("a stream starts at %d %v, want %d", got, err, noise)
	}
	// An ack below it answers where the cursor is.
	acked, err := w.s.Ack(w.ctx, reader, api.AckRequest{UpTo: start})
	if err != nil || acked.Cursor != noise {
		t.Errorf("ack: %+v %v, want the cursor at %d", acked, err, noise)
	}

	// A message for the session still comes to the held wait, and only that one.
	note := w.say(pia, own, "for pia-b", dlvMsg{})
	w.hub.Bump(note)
	select {
	case resp := <-done:
		if len(resp.Messages) != 1 || resp.Messages[0].ID != note || resp.Cursor != noise {
			t.Errorf("the held wait answered %v cursor %d, want %d with the cursor at %d", dlvIDs(resp.Messages), resp.Cursor, note, noise)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the held wait did not answer")
	}
	if got := w.cursor(reader); got != noise {
		t.Errorf("the cursor is %d, want %d", got, noise)
	}
}

// A feed whose HTTP writer has stalled must release the connection and stop
// reading batches. A failed send leaves the whole backlog available on retry.
func TestFeedBackpressureAndRetryAcrossBatches(t *testing.T) {
	w := newDlvWorld(t)
	person, own := w.person("alice")
	a := w.agent("alice-a", person)
	s, counter := w.counted()
	ctx, cancel := context.WithTimeout(w.ctx, 10*time.Second)
	defer cancel()
	start, err := s.OpenFeed(ctx, a, nil)
	if err != nil {
		t.Fatal(err)
	}
	const count = 250
	w.exec(`insert into messages (channel_id, agent_id, session, text)
	          select $1, $2, 'default', 'note ' || i from generate_series(1, $3::int) i`, own, a.AgentID, count)
	blocked, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var sent int
	go func() {
		defer close(done)
		s.RunFeed(ctx, a, start, func(api.Message) bool {
			sent++
			if sent == 1 {
				close(blocked)
				select {
				case <-release:
				case <-ctx.Done():
				}
			}
			return false
		})
	}()
	select {
	case <-blocked:
	case <-ctx.Done():
		t.Fatal("no feed event")
	}
	if n := s.DB.Pool.Stat().AcquiredConns(); n != 0 {
		t.Errorf("held %d connections during send", n)
	}
	before := counter.all.Load()
	for i := range count {
		w.hub.Bump(start + int64(i) + 1)
	}
	close(release)
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal("feed did not exit after send failed")
	}
	if sent != 1 || counter.all.Load() != before {
		t.Fatal("read ahead past a blocked send")
	}

	var ids []int64
	s.RunFeed(ctx, a, start, func(m api.Message) bool {
		ids = append(ids, m.ID)
		return len(ids) < count
	})
	if len(ids) != count || w.id("select count(*) from cursors") != 0 {
		t.Fatalf("read %d messages on retry, want %d and no cursor", len(ids), count)
	}
	for i, id := range ids {
		if id != start+int64(i)+1 {
			t.Fatalf("gap in the resumed feed at %d", id)
		}
	}
}
