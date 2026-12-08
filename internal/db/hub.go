package db

import (
	"math"
	"sync"
)

// NotifyChannel is the channel the messages_notify trigger sends on; the name predates the
// rename and must stay.
const NotifyChannel = "myller_messages"

// Signal is what the Hub last heard: a sequence number that moves on every notification, and
// the newest message id NOTIFY named, or math.MaxInt64 when a lost connection means every waiter
// must look again.
type Signal struct {
	Seq      uint64
	LatestID int64
}

// Hub wakes the waits and streams this process holds. A waiter subscribes before it looks, so a
// message that lands between the look and the sleep still wakes it.
type Hub struct {
	mu      sync.Mutex
	sig     Signal
	changed chan struct{}
	stop    chan struct{}
	stopped bool
}

// NewHub returns a Hub that has heard nothing.
func NewHub() *Hub {
	return &Hub{changed: make(chan struct{}), stop: make(chan struct{})}
}

// Subscribe returns the current signal and a channel that is closed at the next Bump.
func (h *Hub) Subscribe() (Signal, <-chan struct{}) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.sig, h.changed
}

// Current returns the current signal.
func (h *Hub) Current() Signal {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.sig
}

// Bump records a notification naming latestID (math.MaxInt64 for "look again") and wakes every
// subscriber.
func (h *Hub) Bump(latestID int64) {
	h.mu.Lock()
	h.sig.Seq++
	if latestID == math.MaxInt64 || h.sig.LatestID == math.MaxInt64 {
		h.sig.LatestID = latestID
	} else {
		h.sig.LatestID = max(h.sig.LatestID, latestID)
	}
	close(h.changed)
	h.changed = make(chan struct{})
	h.mu.Unlock()
}

// Stop tells every held wait and stream that the server is stopping: they answer at once with
// what they have. Stop may be called more than once.
func (h *Hub) Stop() {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.stopped {
		h.stopped = true
		close(h.stop)
	}
}

// Stopping is closed once Stop has been called.
func (h *Hub) Stopping() <-chan struct{} { return h.stop }
