package testkit

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

// Receiver is a small HTTP server on this machine that keeps every POST to its address, as a
// webhook's address or a person's notify address gets them from the server under test. It is
// the receiver of tests/webhooks.rs and the notify sink of tests/person_routing.rs in one.
// A server started with Start may post to it: webhooks may reach this machine there.
type Receiver struct {
	// URL is the address to hand the server: http://127.0.0.1:<port> and the path.
	URL string

	mu      sync.Mutex
	got     []Received
	answers []int
	// arrived is closed, and replaced, each time a post arrives.
	arrived chan struct{}
}

// Received is one post a Receiver got.
type Received struct {
	Header http.Header
	Body   []byte
}

// JSON decodes the body into v, and fails t when it does not fit.
func (r Received) JSON(t testing.TB, v any) {
	t.Helper()
	if err := json.Unmarshal(r.Body, v); err != nil {
		t.Fatalf("the post's body does not fit the type: %v: %s", err, r.Body)
	}
}

// StartReceiver starts a Receiver whose address ends in path, such as /in. Only a POST to that
// path is kept; anything else is refused and not kept. It stops when t ends.
func StartReceiver(t testing.TB, path string) *Receiver {
	t.Helper()
	r := &Receiver{arrived: make(chan struct{})}
	mux := http.NewServeMux()
	mux.HandleFunc("POST "+path, r.receive)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	r.URL = srv.URL + path
	return r
}

func (r *Receiver) receive(w http.ResponseWriter, req *http.Request) {
	body, err := io.ReadAll(req.Body)
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	r.mu.Lock()
	status := http.StatusOK
	if len(r.answers) > 0 {
		status, r.answers = r.answers[0], r.answers[1:]
	}
	r.got = append(r.got, Received{Header: req.Header.Clone(), Body: body})
	close(r.arrived)
	r.arrived = make(chan struct{})
	r.mu.Unlock()
	w.WriteHeader(status)
}

// Answer queues statuses to answer the next posts with, in turn; once they run out, posts are
// answered 200.
func (r *Receiver) Answer(statuses ...int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.answers = append(r.answers, statuses...)
}

// Count is how many posts have come so far.
func (r *Receiver) Count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.got)
}

// Got is every post so far, oldest first.
func (r *Receiver) Got() []Received {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]Received(nil), r.got...)
}

// Nth waits for post number n, counted from 1, and fails t when it has not come within that
// time.
func (r *Receiver) Nth(t testing.TB, n int, within time.Duration) Received {
	t.Helper()
	timer := time.NewTimer(within)
	defer timer.Stop()
	for {
		r.mu.Lock()
		if len(r.got) >= n {
			got := r.got[n-1]
			r.mu.Unlock()
			return got
		}
		arrived := r.arrived
		r.mu.Unlock()
		select {
		case <-arrived:
		case <-timer.C:
			t.Fatalf("post %d did not come within %v", n, within)
		}
	}
}
