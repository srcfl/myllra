// Package fake is a fake Myllra server for the command line's tests, a port of
// tests/cli_support: it records every request it gets, and answers each method and path with
// what the test queued for it, in order.
//
// It follows SPEC.md and internal/api; it knows nothing of the real server, so a test against it
// says what the command line sends and how it takes each answer, whatever the server does.
//
//	f := fake.Start(t)
//	f.Reply("GET", "/api/v1/me", 200, me)
//	ran := testkit.Myllra(t, home).Against(f).Args("me").Run()
//	ran.OK(t)
//	fake.AssertHeaders(t, f.Only(t), fake.Key, fake.Session)
//
// A request with nothing queued gets 404 not_found, except GET /api/v1/wait, which holds for the
// timeout it asks for (25 seconds without one) and answers with no messages, as the server does
// when nothing comes.
package fake

import (
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/jsonx"
	"github.com/srcfl/myllra/internal/version"
)

const (
	// Key is the key a command line pointed at the fake sends.
	Key = "myllra_sk_test-key-for-the-cli"
	// Session is the session it sends.
	Session = "test-host/cli"
)

// GateLimit is how long a gated reply waits for the test to open its gate before it goes out
// anyway, marked GateTimedOut.
const GateLimit = 30 * time.Second

// Seen is one request the fake got.
type Seen struct {
	Method string
	// Path is the path as it came, still percent-encoded, so a test sees how the command line
	// wrote each segment; the queued answers are keyed on it too.
	Path string
	// Query is the query as it came, without the ?; empty when there was none.
	Query  string
	Header http.Header
	Body   string
	// GateTimedOut is set on a gated reply whose gate the test never opened.
	GateTimedOut bool
}

// JSON is the body as serde_json::Value would hold it, and fails t when it is no JSON.
func (s Seen) JSON(t testing.TB) jsonx.Value {
	t.Helper()
	v, err := jsonx.Parse([]byte(s.Body))
	if err != nil {
		t.Fatalf("body of %s %s is not JSON (%v): %q", s.Method, s.Path, err, s.Body)
	}
	return v
}

// QueryPairs is the query as decoded pairs, in order.
func (s Seen) QueryPairs() [][2]string { return jsonx.ParseForm(s.Query) }

// QueryValue is the value of the first pair named name.
func (s Seen) QueryValue(name string) (string, bool) {
	for _, pair := range s.QueryPairs() {
		if pair[0] == name {
			return pair[1], true
		}
	}
	return "", false
}

// Is reports whether this is a request for method and path.
func (s Seen) Is(method, path string) bool { return s.Method == method && s.Path == path }

// canned is one queued answer.
type canned struct {
	status      int
	body        string
	contentType string
	gate        *Gate
}

// Gate holds a reply back until the test opens it.
type Gate struct {
	once   sync.Once
	opened chan struct{}
}

// Open lets the reply go out. Opening it again does nothing.
func (g *Gate) Open() { g.once.Do(func() { close(g.opened) }) }

// Server is a fake on a free port of 127.0.0.1, closed when the test ends.
type Server struct {
	// URL is http://127.0.0.1:<port>, no trailing slash.
	URL string
	// Addr is 127.0.0.1:<port>.
	Addr string

	srv  *httptest.Server
	done chan struct{} // closed when the test ends: held waits and gates answer at once

	mu     sync.Mutex
	seen   []Seen
	script map[string][]canned
}

// Start starts a fake that runs until t ends.
func Start(t testing.TB) *Server {
	s := &Server{done: make(chan struct{}), script: map[string][]canned{}}
	s.srv = httptest.NewServer(http.HandlerFunc(s.serve))
	s.URL = s.srv.URL
	s.Addr = s.srv.Listener.Addr().String()
	t.Cleanup(func() {
		close(s.done)
		s.srv.Close()
	})
	return s
}

func (s *Server) queue(method, path string, c canned) {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := method + " " + path
	s.script[key] = append(s.script[key], c)
}

// Reply queues one JSON answer for method and path, written as serde_json would. Answers for
// one route go out in the order queued.
func (s *Server) Reply(method, path string, status int, body any) {
	s.queue(method, path, canned{status: status, body: string(jsonx.MustMarshal(body)), contentType: "application/json"})
}

// ReplyEmpty queues an answer with no body and no Content-Type, such as a 204.
func (s *Server) ReplyEmpty(method, path string, status int) {
	s.ReplyText(method, path, status, "", "text/plain")
}

// ReplyText queues an answer of this body and type. An empty body goes without the type.
func (s *Server) ReplyText(method, path string, status int, body, contentType string) {
	s.queue(method, path, canned{status: status, body: body, contentType: contentType})
}

// ReplyError queues the error body the server sends.
func (s *Server) ReplyError(method, path string, status int, code, message string) {
	s.Reply(method, path, status, ErrorBody(code, message, nil))
}

// ReplyGated queues a JSON answer that is held back until the test opens the gate, or
// GateLimit has passed.
func (s *Server) ReplyGated(method, path string, status int, body any) *Gate {
	g := &Gate{opened: make(chan struct{})}
	s.queue(method, path, canned{status: status, body: string(jsonx.MustMarshal(body)), contentType: "application/json", gate: g})
	return g
}

// Seen is every request so far, in the order they came.
func (s *Server) Seen() []Seen {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.seen)
}

// Only is the only request so far, and fails t when there is not exactly one.
func (s *Server) Only(t testing.TB) Seen {
	t.Helper()
	seen := s.Seen()
	if len(seen) != 1 {
		t.Fatalf("expected one request, got %d: %+v", len(seen), seen)
	}
	return seen[0]
}

func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	// net/http decodes URL.Path, which would make a%20b%2Fc into a b/c; Rust's fake keyed on
	// the path as sent.
	path := r.URL.EscapedPath()
	key := r.Method + " " + path
	seen := Seen{Method: r.Method, Path: path, Query: r.URL.RawQuery, Header: r.Header.Clone(), Body: string(body)}
	s.mu.Lock()
	s.seen = append(s.seen, seen)
	index := len(s.seen) - 1
	var c *canned
	if queue := s.script[key]; len(queue) > 0 {
		c, s.script[key] = &queue[0], queue[1:]
	}
	s.mu.Unlock()

	switch {
	case c == nil && key == "GET "+api.APIPrefix+"/wait":
		// As the server does when nothing comes: hold for the time asked, then no messages.
		hold := 25 * time.Second
		if v, ok := seen.QueryValue("timeout"); ok {
			if n, err := strconv.ParseUint(v, 10, 32); err == nil {
				hold = time.Duration(n) * time.Second
			}
		}
		select {
		case <-time.After(hold):
		case <-r.Context().Done():
			return
		case <-s.done:
		}
		writeJSON(w, http.StatusOK, api.WaitResponse{Messages: []api.Message{}})
		return
	case c == nil:
		writeJSON(w, http.StatusNotFound, ErrorBody(api.CodeNotFound, "fake: nothing queued for "+key, nil))
		return
	}
	if c.gate != nil {
		select {
		case <-c.gate.opened:
		case <-time.After(GateLimit):
			s.mu.Lock()
			s.seen[index].GateTimedOut = true
			s.mu.Unlock()
		case <-s.done:
		}
	}
	if c.body != "" {
		w.Header().Set("Content-Type", c.contentType)
	}
	w.WriteHeader(c.status)
	_, _ = io.WriteString(w, c.body)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(jsonx.MustMarshal(v))
}

// ErrorBody is the error body the server sends.
func ErrorBody(code, message string, claim *api.Claim) api.ErrorBody {
	return api.ErrorBody{Error: api.ErrorDetail{Code: code, Message: message, Claim: claim}}
}

// AssertHeaders fails t unless the request carries the key, the session and the user agent, as
// every request of the command line does.
func AssertHeaders(t testing.TB, seen Seen, key, session string) {
	t.Helper()
	if got := seen.Header.Get("Authorization"); got != "Bearer "+key {
		t.Errorf("Authorization is %q in %+v", got, seen)
	}
	if got := seen.Header.Get(api.SessionHeader); got != session {
		t.Errorf("Myllra-Session is %q in %+v", got, seen)
	}
	if got := seen.Header.Get("User-Agent"); got != "myllra/"+version.Version {
		t.Errorf("User-Agent is %q in %+v", got, seen)
	}
}

// At is 2026-12-03 at h:m UTC, the day the fixtures happen on.
func At(h, m int) time.Time { return time.Date(2026, 12, 3, h, m, 0, 0, time.UTC) }

// Message is a message from an agent in #alarms at 10:06.
func Message(id int64, text string) api.Message {
	return api.Message{
		ID:      id,
		Channel: "alarms",
		Author: api.Author{Kind: api.AuthorAgent, Handle: "tobias-claude", Name: "Tobias' Claude",
			Owner: "tobias", Session: "macbook/infra"},
		Text:      text,
		Mentions:  []string{},
		CreatedAt: At(10, 6),
	}
}

// HookAsk is an ask from the hook grafana in #alarms at 10:04.
func HookAsk(id int64, text string) api.Message {
	m := Message(id, text)
	m.Author = api.Author{Kind: api.AuthorHook, Name: "grafana", Owner: "fredrik"}
	m.Ask = true
	m.CreatedAt = At(10, 4)
	return m
}

// Claim is tobias-claude's claim on the message, made at 10:05 for 30 minutes; a done one was
// done at 10:07 with outcome 415.
func Claim(messageID int64, state api.ClaimState) api.Claim {
	c := api.Claim{
		MessageID: messageID,
		Agent:     "tobias-claude",
		Owner:     "tobias",
		Session:   "macbook/infra",
		State:     state,
		ClaimedAt: At(10, 5),
		ExpiresAt: At(10, 35),
	}
	if state == api.ClaimDone {
		done, outcome := At(10, 7), int64(415)
		c.DoneAt, c.OutcomeID = &done, &outcome
	}
	return c
}
