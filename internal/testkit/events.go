package testkit

import (
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode"
)

// Events reads the Server-Sent Events of an answer the test opened with API.Open, such as
// GET /api/v1/stream or GET /mcp, as they come (Events in tests/stream.rs; tests/mcp.rs read the
// same bytes by hand). It belongs to the test that made it; call its methods from that test's
// goroutine.
type Events struct {
	t    testing.TB
	body io.ReadCloser
	// chunks are the body's bytes as they come; closed when the body ends, after err is set.
	chunks chan []byte
	err    error
	// stop is closed by Close, so the reader does not wait on a test that reads no more.
	stop    chan struct{}
	stopped sync.Once
	buf     string
}

// Event is one server-sent event: its id:, its event: and its data: lines.
type Event struct {
	ID   string
	Kind string
	Data string
}

// ReadEvents reads res's body as events, from now until Close or the end of the test.
func ReadEvents(t testing.TB, res *http.Response) *Events {
	e := &Events{t: t, body: res.Body, chunks: make(chan []byte, 16), stop: make(chan struct{})}
	go e.read()
	t.Cleanup(e.Close)
	return e
}

func (e *Events) read() {
	defer close(e.chunks)
	for {
		b := make([]byte, 8192)
		n, err := e.body.Read(b)
		if n > 0 {
			select {
			case e.chunks <- b[:n]:
			case <-e.stop:
				return
			}
		}
		if err != nil {
			e.err = err
			return
		}
	}
}

// Next is the next event that has an event: line, skipping comments and blocks without one.
// It reports false when none comes within within, or when the stream has ended. A stream that
// breaks off, where the server would end it, fails the test, as it failed the Rust tests.
func (e *Events) Next(within time.Duration) (Event, bool) {
	e.t.Helper()
	timer := time.NewTimer(within)
	defer timer.Stop()
	for {
		for {
			at := strings.Index(e.buf, "\n\n")
			if at < 0 {
				break
			}
			block := e.buf[:at+2]
			e.buf = e.buf[at+2:]
			if event := parseEvent(block); event.Kind != "" {
				return event, true
			}
		}
		select {
		case chunk, open := <-e.chunks:
			if !open {
				if e.err != nil && !errors.Is(e.err, io.EOF) && !e.closed() {
					e.t.Fatalf("the stream reads: %v", e.err)
				}
				return Event{}, false
			}
			e.buf += string(chunk)
		case <-timer.C:
			return Event{}, false
		}
	}
}

// Close closes the stream, as a client that goes away does.
func (e *Events) Close() {
	e.stopped.Do(func() {
		close(e.stop)
		_ = e.body.Close()
	})
}

func (e *Events) closed() bool {
	select {
	case <-e.stop:
		return true
	default:
		return false
	}
}

// parseEvent reads one block, which ends in a blank line. A data: line adds to the data
// without the spaces it starts with.
func parseEvent(block string) Event {
	var event Event
	for _, line := range strings.Split(strings.TrimSuffix(block, "\n\n"), "\n") {
		line = strings.TrimSuffix(line, "\r")
		if v, ok := strings.CutPrefix(line, "id:"); ok {
			event.ID = strings.TrimSpace(v)
		} else if v, ok := strings.CutPrefix(line, "event:"); ok {
			event.Kind = strings.TrimSpace(v)
		} else if v, ok := strings.CutPrefix(line, "data:"); ok {
			event.Data += strings.TrimLeftFunc(v, unicode.IsSpace)
		}
	}
	return event
}
