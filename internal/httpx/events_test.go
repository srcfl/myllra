package httpx

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"testing/synctest"
	"time"

	"github.com/srcfl/myllra/internal/api"
)

func TestLastEventID(t *testing.T) {
	for _, tc := range []struct {
		values []string
		want   string // "" for none
	}{
		{nil, ""},
		{[]string{"42"}, "42"},
		{[]string{" 42\t"}, "42"},
		{[]string{"-1"}, "-1"},
		{[]string{"+7"}, "7"},
		{[]string{"9223372036854775807"}, "9223372036854775807"},
		{[]string{"9223372036854775808"}, ""},
		{[]string{"4 2"}, ""},
		{[]string{"abc"}, ""},
		{[]string{""}, ""},
		// HeaderValue::to_str refuses anything but visible ASCII and tabs.
		{[]string{"42\xff"}, ""},
		// The first value counts.
		{[]string{"1", "2"}, "1"},
	} {
		h := http.Header{}
		for _, v := range tc.values {
			h.Add("Last-Event-ID", v)
		}
		got := ""
		if id := LastEventID(h); id != nil {
			got = strconv.FormatInt(*id, 10)
		}
		if got != tc.want {
			t.Errorf("%q: %q, want %q", tc.values, got, tc.want)
		}
	}
}

func testFrame(api.Message) []byte { return []byte("data: test\n\n") }

func TestEventsKeepAliveAfterEachQuietSpell(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rec := httptest.NewRecorder()
		ServeEvents(t.Context(), rec, http.MethodGet, testFrame, func(ctx context.Context, send func(api.Message) bool) {
			time.Sleep(16 * time.Second)
			for range 2 {
				if !send(api.Message{}) {
					t.Error("send failed")
					return
				}
				time.Sleep(14 * time.Second)
			}
			time.Sleep(2 * time.Second)
		})
		if got, want := rec.Body.String(), ":\n\ndata: test\n\ndata: test\n\n:\n\n"; got != want || !rec.Flushed {
			t.Errorf("flushed %v, got %q, want %q", rec.Flushed, got, want)
		}
	})
}

type brokenWriter struct{ *httptest.ResponseRecorder }

func (brokenWriter) Write([]byte) (int, error) { return 0, errors.New("gone") }

func TestEventsStopOnWriteFailure(t *testing.T) {
	ServeEvents(t.Context(), brokenWriter{httptest.NewRecorder()}, http.MethodGet, testFrame, func(ctx context.Context, send func(api.Message) bool) {
		if send(api.Message{}) {
			t.Error("reported success for a failed write")
		}
	})
}

func TestEventsStopWhenTheClientGoes(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	ServeEvents(ctx, httptest.NewRecorder(), http.MethodGet, testFrame, func(ctx context.Context, send func(api.Message) bool) {
		cancel()
		<-ctx.Done()
	})
}

func TestHeadDoesNotStartAnEventReader(t *testing.T) {
	rec := httptest.NewRecorder()
	ServeEvents(t.Context(), rec, http.MethodHead, testFrame, func(context.Context, func(api.Message) bool) {
		t.Error("started reading messages for HEAD")
	})
	if rec.Body.Len() != 0 || rec.Header().Get("Content-Type") != "text/event-stream" {
		t.Error("HEAD must give the stream headers alone")
	}
}

// A stream whose time is up ends; it does not break. The client tells the two apart: after an end
// it opens the next stream at once.
func TestEventsEndCleanlyWhenTheirTimeIsUp(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 100*time.Millisecond)
		defer cancel()
		ServeEvents(ctx, w, r.Method, testFrame, func(ctx context.Context, send func(api.Message) bool) {
			send(api.Message{})
			<-ctx.Done()
		})
	}))
	defer srv.Close()
	resp, err := http.Get(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if got, err := io.ReadAll(resp.Body); err != nil || string(got) != "data: test\n\n" {
		t.Errorf("got %q and %v, want the event and a clean end", got, err)
	}
}

// A reader that leaves its socket open without taking any data must not keep
// the request (and its stream slot) forever. net.Pipe has no write buffer.
type stalledWriter struct {
	*httptest.ResponseRecorder
	conn net.Conn
}

func (w stalledWriter) SetWriteDeadline(d time.Time) error { return w.conn.SetWriteDeadline(d) }
func (w stalledWriter) Write(b []byte) (int, error)        { return w.conn.Write(b) }

func TestEventsBoundAStalledWrite(t *testing.T) {
	for _, lifetime := range []time.Duration{time.Hour, 5 * time.Second} {
		t.Run(lifetime.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				server, client := net.Pipe()
				defer server.Close()
				defer client.Close()
				// Backstop the test if the writer never sets a deadline.
				time.AfterFunc(time.Minute, func() { client.Close() })
				ctx, cancel := context.WithTimeout(t.Context(), lifetime)
				defer cancel()
				start := time.Now()
				w := stalledWriter{httptest.NewRecorder(), server}
				ServeEvents(ctx, w, http.MethodGet, testFrame, func(ctx context.Context, send func(api.Message) bool) {
					if send(api.Message{}) {
						t.Error("acknowledged a stalled write")
					}
				})
				if got, want := time.Since(start), min(lifetime, 35*time.Second); got != want {
					t.Errorf("stalled for %s, want %s", got, want)
				}
			})
		})
	}
}
