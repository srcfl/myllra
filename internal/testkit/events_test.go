package testkit_test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/srcfl/myllra/internal/testkit"
)

// Events, against a server that writes its events in pieces. No database needed.
func TestEventsReadsBlocksAsTheyComeAndSkipsComments(t *testing.T) {
	next := make(chan string)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		for piece := range next {
			_, _ = io.WriteString(w, piece)
			w.(http.Flusher).Flush()
		}
	}))
	defer srv.Close()
	res, err := http.Get(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	events := testkit.ReadEvents(t, res)

	if _, ok := events.Next(50 * time.Millisecond); ok {
		t.Fatal("an event before the server wrote one")
	}
	// A comment, then one event cut in the middle of a line, with \r\n endings in part.
	next <- ": keep-alive\n\n"
	next <- "id: 7\r\nevent: mess"
	next <- "age\ndata: {\"id\":\n"
	next <- "data:  7}\n\n"
	got, ok := events.Next(time.Second)
	if !ok {
		t.Fatal("no event")
	}
	if want := (testkit.Event{ID: "7", Kind: "message", Data: `{"id":7}`}); got != want {
		t.Fatalf("got %+v, want %+v", got, want)
	}
	// A block with data but no event: line is skipped, as tests/stream.rs skipped it.
	next <- "data: x\n\nevent: second\n\n"
	if got, ok := events.Next(time.Second); !ok || got.Kind != "second" {
		t.Fatalf("got %+v, %v", got, ok)
	}
	// The server ends the stream: no more events, and no failure.
	close(next)
	if got, ok := events.Next(time.Second); ok {
		t.Fatalf("an event after the end: %+v", got)
	}
}

func TestEventsCloseEndsTheStream(t *testing.T) {
	done := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "event: one\n\n")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
		close(done)
	}))
	defer srv.Close()
	res, err := http.Get(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	events := testkit.ReadEvents(t, res)
	events.Close()
	if _, ok := events.Next(time.Second); ok {
		// The one event may have been read before Close; nothing comes after it.
		if _, ok := events.Next(time.Second); ok {
			t.Fatal("a second event after Close")
		}
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the server never saw the client go")
	}
}
