package testkit

import (
	"context"
	"testing"
)

// SlotsFor is slotsFor, for the tests.
var SlotsFor = slotsFor

// HeldSlots is how many slots this process's session holds in Postgres right now.
func HeldSlots(t testing.TB) int {
	t.Helper()
	g := &slots.global
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.conn == nil {
		return 0
	}
	var n int
	err := g.conn.QueryRow(context.Background(), `select count(*) from pg_locks
		where locktype = 'advisory' and classid::bigint = $1 and objsubid = 2
		  and pid = pg_backend_pid() and granted`, slotClass).Scan(&n)
	if err != nil {
		t.Fatalf("count the slots: %v", err)
	}
	return n
}

// MySlots are the numbers of the slots this process holds.
func MySlots() []int32 {
	g := &slots.global
	g.mu.Lock()
	defer g.mu.Unlock()
	var mine []int32
	for n, held := range g.mine {
		if held {
			mine = append(mine, int32(n))
		}
	}
	return mine
}

// SlotClass is the first key of the slots' advisory locks.
const SlotClass = slotClass

// ToEnv is toEnv, and NamesThatDiffer namesThatDiffer, for the tests.
var (
	ToEnv           = toEnv
	NamesThatDiffer = namesThatDiffer
)
