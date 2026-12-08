package db

import (
	"math"
	"testing"
)

func TestBumpWakesAndKeepsTheNewestID(t *testing.T) {
	h := NewHub()
	_, woke := h.Subscribe()
	h.Bump(5)
	<-woke
	h.Bump(3)
	if got := h.Current(); got.Seq != 2 || got.LatestID != 5 {
		t.Fatalf("%+v", got)
	}
	h.Bump(math.MaxInt64)
	h.Bump(4)
	if got := h.Current(); got.LatestID != 4 {
		t.Fatalf("after a reconnect the next id stands: %+v", got)
	}
	h.Stop()
	h.Stop()
	<-h.Stopping()
}
