package testkit

import (
	"context"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

// How many test databases may be open at once.
//
// Each one comes with connections: the server's pool and its LISTEN, the test's own pool, and
// the migration. Postgres takes max_connections (100 by default, as in compose.yaml and CI), and
// go test ./... runs the test binaries of several packages at once, where cargo ran one after
// the other. A limit per test binary, as the Rust harness had, so does not bound a whole run. Two
// limits do here:
//
//   - PerProcess databases in one test binary, as the Rust harness allowed six servers.
//   - What Postgres has room for, across every test process that uses it. Each such slot is a
//     session advisory lock in the database TEST_DATABASE_URL names, held on one connection per
//     process. A process that ends, even killed, closes that connection, and Postgres gives its
//     slots back at once.
//
// A test and its subtests share one slot: a test that makes a second database while it holds
// the first takes no second slot, so it can never wait for itself.
const (
	// PerProcess is how many top-level tests of one test binary may hold databases at once.
	PerProcess = 6
	// slotClass is the first key of the slots' advisory locks; the slot's number is the second.
	slotClass int32 = 7586100
	// connsPerSlot is what one test database may use at most: the server's pool and its
	// LISTEN, the test's own pool, and one more for the migration.
	connsPerSlot = ServerPool + 1 + DirectPool + 1
	// headroom is the connections left for the rest: each process's slot connection, the
	// connections that make and drop databases, and a psql or two.
	headroom = 20
	// slotWait is how long a test waits for a slot before it fails.
	slotWait = 5 * time.Minute
)

// slots is this process's share of the test databases.
var slots = &limiter{held: map[string]*share{}, local: make(chan struct{}, PerProcess)}

// limiter hands out slots, one per top-level test.
type limiter struct {
	mu     sync.Mutex
	held   map[string]*share // by top-level test name
	local  chan struct{}
	global globalSlots
}

// share is the slot of one top-level test, which its subtests use too.
type share struct {
	ready chan struct{} // closed once the slot is held, or could not be
	err   error
	users int
	give  func()
}

// take holds a slot for t's top-level test until t ends, and fails t when none comes free
// within slotWait.
func (l *limiter) take(t testing.TB, base string) {
	t.Helper()
	root, _, _ := strings.Cut(t.Name(), "/")
	l.mu.Lock()
	sh := l.held[root]
	first := sh == nil
	if first {
		sh = &share{ready: make(chan struct{})}
		l.held[root] = sh
	}
	sh.users++
	l.mu.Unlock()
	if first {
		sh.give, sh.err = l.wait(base)
		close(sh.ready)
	}
	<-sh.ready
	t.Cleanup(func() { l.put(root) })
	if sh.err != nil {
		t.Fatal(sh.err)
	}
}

// put lets go of one use of root's slot, and of the slot with the last one.
func (l *limiter) put(root string) {
	l.mu.Lock()
	sh := l.held[root]
	sh.users--
	if sh.users > 0 {
		l.mu.Unlock()
		return
	}
	delete(l.held, root)
	l.mu.Unlock()
	if sh.give != nil {
		sh.give()
	}
}

// wait takes a slot of this process, then one of the whole run.
func (l *limiter) wait(base string) (func(), error) {
	deadline := time.Now().Add(slotWait)
	timer := time.NewTimer(slotWait)
	defer timer.Stop()
	select {
	case l.local <- struct{}{}:
	case <-timer.C:
		return nil, fmt.Errorf("no test database came free within %v: %d tests of this test binary "+
			"hold one each, and none ended", slotWait, PerProcess)
	}
	n, err := l.global.take(base, deadline)
	if err != nil {
		<-l.local
		return nil, err
	}
	return func() {
		l.global.give(n)
		<-l.local
	}, nil
}

// globalSlots are the slots this process holds of what Postgres has room for.
type globalSlots struct {
	mu   sync.Mutex // the connection is one session, which runs one statement at a time
	conn *pgx.Conn
	size int
	mine []bool
}

// slotsFor is how many test databases fit in room connections.
func slotsFor(room int) int { return max(1, (room-headroom)/connsPerSlot) }

// take holds a free slot, waiting until deadline for one.
func (g *globalSlots) take(base string, deadline time.Time) (int, error) {
	pause := 20 * time.Millisecond
	for {
		n, err := g.try(base)
		if err != nil || n >= 0 {
			return n, err
		}
		if time.Now().After(deadline) {
			return -1, fmt.Errorf("no test database came free within %v: other test processes hold "+
				"all %d that this Postgres has room for (max_connections)", slotWait, g.size)
		}
		time.Sleep(pause)
		pause = min(2*pause, 500*time.Millisecond)
	}
}

// try takes a free slot, or reports -1 when there is none.
func (g *globalSlots) try(base string) (int, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if g.conn == nil {
		if err := g.connect(ctx, base); err != nil {
			return -1, err
		}
	}
	for n, held := range g.mine {
		if held {
			// A session gets a lock it holds again, so this process must not ask.
			continue
		}
		var got bool
		if err := g.conn.QueryRow(ctx, "select pg_try_advisory_lock($1, $2)", slotClass, int32(n)).Scan(&got); err != nil {
			return -1, fmt.Errorf("take a test database slot: %w", err)
		}
		if got {
			g.mine[n] = true
			return n, nil
		}
	}
	return -1, nil
}

// connect opens the session that holds this process's slots, and counts them.
func (g *globalSlots) connect(ctx context.Context, base string) error {
	conn, err := pgx.Connect(ctx, base)
	if err != nil {
		return fmt.Errorf("connect through TEST_DATABASE_URL: %w", err)
	}
	var room int
	err = conn.QueryRow(ctx, `select current_setting('max_connections')::int
	                                - current_setting('superuser_reserved_connections')::int
	                                - coalesce(current_setting('reserved_connections', true)::int, 0)`).Scan(&room)
	if err != nil {
		_ = conn.Close(ctx)
		return fmt.Errorf("read max_connections through TEST_DATABASE_URL: %w", err)
	}
	g.conn = conn
	g.size = slotsFor(room)
	g.mine = make([]bool, g.size)
	return nil
}

// give lets go of slot n.
func (g *globalSlots) give(n int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.mine[n] = false
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := g.conn.Exec(ctx, "select pg_advisory_unlock($1, $2)", slotClass, int32(n)); err != nil {
		// The session is gone, and the locks went with it.
		fmt.Fprintf(os.Stderr, "could not give back test database slot %d: %v\n", n, err)
	}
}

// close ends the session, which gives back every slot it still holds.
func (g *globalSlots) close() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.conn != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = g.conn.Close(ctx)
		g.conn = nil
	}
}
