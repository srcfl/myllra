package testkit

import (
	"testing"
)

// Pending is a request in flight on a goroutine of its own, for a test that needs requests
// under way at once: a race for one resource, or a held wait while the test posts. The Rust
// tests spawned these as tokio tasks or in a JoinSet. Await gives the answer.
type Pending struct {
	done chan struct{}
	resp Resp
	err  error
}

// Begin sends a request on a goroutine of its own and returns at once. A nil body sends none, a
// []byte goes as it is, and anything else goes as JSON, written as Post writes it; a body goes
// with Content-Type: application/json. The request is made on the test's goroutine, so a bad
// one fails t here; only the sending happens elsewhere.
func (a *API) Begin(t testing.TB, method, path string, body any) *Pending {
	t.Helper()
	var data []byte
	switch b := body.(type) {
	case nil:
	case []byte:
		data = b
		if data == nil {
			data = []byte{}
		}
	default:
		data = marshal(t, b)
	}
	req := a.Request(t, method, path, data)
	p := &Pending{done: make(chan struct{})}
	go func() {
		defer close(p.done)
		p.resp, p.err = a.roundTrip(req)
	}()
	return p
}

// Done reports whether the answer has come, without waiting for it (JoinHandle::is_finished).
func (p *Pending) Done() bool {
	select {
	case <-p.done:
		return true
	default:
		return false
	}
}

// Await waits for the answer, and fails t when the request did not reach the server. Call it
// from the test's own goroutine.
func (p *Pending) Await(t testing.TB) Resp {
	t.Helper()
	<-p.done
	if p.err != nil {
		t.Fatal(p.err)
	}
	return p.resp
}
