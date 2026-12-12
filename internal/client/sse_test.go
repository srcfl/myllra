package client

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/srcfl/myllra/internal/api"
)

func messageJSON(id int64, text string) string {
	return fmt.Sprintf(`{"id":%d,"channel":"alarms","author":{"kind":"agent","handle":"tobias-claude","name":"Tobias",`+
		`"owner":"tobias","session":"mac/infra"},"text":%q,"reply_to":null,"ask":false,"mentions":[],`+
		`"created_at":"2026-12-03T10:06:00Z","redacted":false,"claim":null}`, id, text)
}

func TestParseSSEMessage(t *testing.T) {
	m := messageJSON(7, "hi")
	for _, tc := range []struct {
		block  string
		id     int64
		text   string
		parsed bool
	}{
		{"id: 12\nevent: message\ndata: " + m + "\n\n", 12, "hi", true},
		{": keep-alive\nid:12\ndata:" + m + "\n\n", 12, "hi", true},
		// No id, or one that is no number: the message's own.
		{"data: " + m + "\n\n", 7, "hi", true},
		{"id: x\ndata: " + m + "\n\n", 7, "hi", true},
		{"id: 3\nid: x\ndata: " + m + "\n\n", 7, "hi", true},
		// Data lines are joined with a newline, which JSON takes as space.
		{"id: 4\ndata: " + m[:8] + "\ndata: " + m[8:] + "\n\n", 4, "hi", true},
		{"event: ping\ndata: " + m + "\n\n", 0, "", false},
		{": keep-alive\n\n", 0, "", false},
		{"data: \n\n", 0, "", false},
		{"data: {\"id\":1}\n\n", 0, "", false},
		{"data: " + strings.Replace(m, `"redacted":false,`, "", 1) + "\n\n", 0, "", false},
		{"data: " + strings.Replace(m, `"session":"mac/infra"`, `"x":1`, 1) + "\n\n", 0, "", false},
	} {
		event, ok := parseSSEMessage(tc.block)
		if ok != tc.parsed || event.ID != tc.id || event.Message.Text != tc.text {
			t.Errorf("%q: %d %q %v", tc.block, event.ID, event.Message.Text, ok)
		}
	}
	event, _ := parseSSEMessage("data: " + m + "\n\n")
	message := event.Message
	if message.Author.Kind != api.AuthorAgent || message.Author.Handle != "tobias-claude" || message.Channel != "alarms" {
		t.Fatalf("%+v", message)
	}
}

// stream is a fake /api/v1/stream: each connection gets the next script, which writes to it.
type stream struct {
	*httptest.Server
	mu      sync.Mutex
	scripts []func(w http.ResponseWriter, r *http.Request, flush func())
	got     []seen
}

func newStream(t *testing.T, scripts ...func(w http.ResponseWriter, r *http.Request, flush func())) *stream {
	s := &stream{scripts: scripts}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		s.got = append(s.got, seen{r.Method, r.RequestURI, r.Header.Clone(), ""})
		var script func(http.ResponseWriter, *http.Request, func())
		if len(s.scripts) > 0 {
			script, s.scripts = s.scripts[0], s.scripts[1:]
		}
		s.mu.Unlock()
		if script == nil {
			w.WriteHeader(http.StatusTeapot)
			return
		}
		script(w, r, func() { w.(http.Flusher).Flush() })
	}))
	t.Cleanup(s.Close)
	return s
}

func (s *stream) seen() []seen {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]seen(nil), s.got...)
}

func events(w http.ResponseWriter, flush func(), blocks ...string) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.WriteHeader(200)
	for _, b := range blocks {
		io.WriteString(w, b)
		flush()
	}
}

func TestFollowHandsOverEachMessageUntilTheServerEndsTheStream(t *testing.T) {
	s := newStream(t, func(w http.ResponseWriter, r *http.Request, flush func()) {
		events(w, flush,
			": hello\r\n\r\n",
			"id: 8\r\nevent: message\r\ndata: "+messageJSON(8, "one")[:30],
			messageJSON(8, "one")[30:]+"\r\n\r\nid: 9\ndata: "+messageJSON(9, "two")+"\n\n",
			"event: ping\ndata: {}\n\n")
	})
	c, _ := New(s.URL, "k", "s")
	var got []string
	err := c.Follow(context.Background(), ptr(int64(7)), func(e Event) error {
		got = append(got, fmt.Sprintf("%d %s", e.ID, e.Message.Text))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(got, ", ") != "8 one, 9 two" {
		t.Fatal(got)
	}
	req := s.seen()[0]
	if req.uri != "/api/v1/stream" || req.header.Get("Last-Event-ID") != "7" || req.header.Get("Accept") != "text/event-stream" ||
		req.header.Get("Authorization") != "Bearer k" || req.header.Get(api.SessionHeader) != "s" {
		t.Fatalf("%+v", req)
	}
}

func TestFollowStopsWhenToldTo(t *testing.T) {
	open := func(w http.ResponseWriter, r *http.Request, flush func()) {
		events(w, flush, "data: "+messageJSON(1, "x")+"\n\n")
		<-r.Context().Done()
	}
	s := newStream(t, open, open)
	c, _ := New(s.URL, "k", "s")

	stop := errors.New("enough")
	if err := c.Follow(context.Background(), nil, func(Event) error { return stop }); err != stop {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	err := c.Follow(ctx, nil, func(Event) error { cancel(); return nil })
	if !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if len(s.seen()) != 2 || s.seen()[0].header.Get("Last-Event-ID") != "" {
		t.Fatal(s.seen())
	}
}

func TestAStalledStreamOpenCanBeRetried(t *testing.T) {
	for _, status := range []int{0, http.StatusBadGateway} {
		s := newStream(t, func(w http.ResponseWriter, r *http.Request, flush func()) {
			if status != 0 {
				w.WriteHeader(status)
				flush() // Headers arrived, but the error body never ends.
			}
			<-r.Context().Done()
		})
		c, _ := New(s.URL, "k", "s")
		c.quiet = 100 * time.Millisecond
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		err := c.Follow(ctx, nil, func(Event) error { return nil })
		var problem *Error
		if ctx.Err() != nil || !errors.As(err, &problem) || !problem.IsTransient() {
			t.Errorf("status %d: %v (parent %v)", status, err, ctx.Err())
		}
		cancel()
	}
}

func TestAStreamThatGoesQuietIsGivenUp(t *testing.T) {
	release := make(chan struct{})
	defer close(release)
	s := newStream(t, func(w http.ResponseWriter, r *http.Request, flush func()) {
		events(w, flush, ": hello\n\n")
		<-release
	})
	c, _ := New(s.URL, "k", "s")
	c.quiet = 100 * time.Millisecond
	start := time.Now()
	if err := c.Follow(context.Background(), nil, func(Event) error { return nil }); err != ErrQuiet {
		t.Fatal(err)
	}
	if time.Since(start) > 5*time.Second {
		t.Fatal("took too long")
	}
}

func TestAStreamThatBreaksOrNeverEndsAnEventIsAStreamError(t *testing.T) {
	s := newStream(t, func(w http.ResponseWriter, r *http.Request, flush func()) {
		events(w, flush, "data: "+strings.Repeat("x", maxPending+1))
		<-r.Context().Done()
	})
	c, _ := New(s.URL, "k", "s")
	var se *StreamError
	err := c.Follow(context.Background(), nil, func(Event) error { return nil })
	if !errors.As(err, &se) || err.Error() != "error decoding response body" {
		t.Fatalf("%#v", err)
	}
}

func TestAStreamThatWillNotOpenSaysWhy(t *testing.T) {
	s := newStream(t,
		func(w http.ResponseWriter, r *http.Request, flush func()) { errorReply(403, "forbidden", "No.")(w) },
		func(w http.ResponseWriter, r *http.Request, flush func()) { w.WriteHeader(503) },
	)
	c, _ := New(s.URL, "k", "s")
	var e *Error
	err := c.Follow(context.Background(), nil, func(Event) error { return nil })
	if !errors.As(err, &e) || e.Kind != ErrAPI || e.Code() != "forbidden" || e.IsTransient() {
		t.Fatalf("%#v", err)
	}
	err = c.Follow(context.Background(), nil, func(Event) error { return nil })
	if !errors.As(err, &e) || e.Kind != ErrStatus || !e.IsTransient() {
		t.Fatalf("%#v", err)
	}
}

func TestAStreamRefusedForItsTokenIsOpenedAgainWithANewOne(t *testing.T) {
	s := newStream(t,
		func(w http.ResponseWriter, r *http.Request, flush func()) {
			errorReply(401, "unauthorized", "expired")(w)
		},
		func(w http.ResponseWriter, r *http.Request, flush func()) {
			events(w, flush, "data: "+messageJSON(5, "x")+"\n\n")
		},
	)
	c, _ := New(s.URL, "old", "s")
	c = c.RenewingFrom(&tokens{next: []string{"new"}})
	n := 0
	if err := c.Follow(context.Background(), nil, func(Event) error { n++; return nil }); err != nil {
		t.Fatal(err)
	}
	if n != 1 || bearers(s.seen()) != "old new" {
		t.Fatal(n, bearers(s.seen()))
	}
}

func TestFeedOpensAfterAMessageAndSaysWhenItIsOpen(t *testing.T) {
	s := newStream(t,
		func(w http.ResponseWriter, r *http.Request, flush func()) {
			events(w, flush, "id: 8\nevent: message\ndata: "+messageJSON(8, "one")+"\n\n")
		},
		func(w http.ResponseWriter, r *http.Request, flush func()) { w.WriteHeader(404) },
	)
	c, _ := New(s.URL, "k", "s")
	var got []string
	opened := func() { got = append(got, "open") }
	take := func(e Event) error {
		got = append(got, fmt.Sprintf("%d %s", e.ID, e.Message.Text))
		return nil
	}
	if err := c.Feed(context.Background(), 7, opened, take); err != nil {
		t.Fatal(err)
	}
	if strings.Join(got, ", ") != "open, 8 one" {
		t.Fatal(got)
	}
	if req := s.seen()[0]; req.uri != "/api/v1/feed" || req.header.Get("Last-Event-ID") != "7" {
		t.Fatalf("%+v", req)
	}
	// A server that has no feed.
	var e *Error
	if err := c.Feed(context.Background(), 8, opened, take); !errors.As(err, &e) || e.Status != 404 || len(got) != 2 {
		t.Fatalf("%#v, %q", err, got)
	}
}
