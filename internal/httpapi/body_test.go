package httpapi

import (
	"bufio"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/srcfl/myllra/internal/httpx"
)

const tooSlowBody = `{"error":{"code":"unavailable","message":"The request took longer than 35 seconds; try again."}}`

// conn is one connection to a served surface, which sends requests as raw bytes and reads the
// answers with net/http's parser.
type conn struct {
	t testing.TB
	c net.Conn
	r *bufio.Reader
}

func dial(t testing.TB, srv *httptest.Server) *conn {
	t.Helper()
	c, err := net.Dial("tcp", srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	// Long enough for every answer these tests wait for, short enough that a held connection
	// fails the test instead of hanging it.
	_ = c.SetDeadline(time.Now().Add(10 * time.Second))
	return &conn{t: t, c: c, r: bufio.NewReader(c)}
}

func (c *conn) send(raw string) {
	c.t.Helper()
	if _, err := io.WriteString(c.c, raw); err != nil {
		c.t.Fatal(err)
	}
}

// answer reads one answer and its body.
func (c *conn) answer() (*http.Response, string) {
	c.t.Helper()
	resp, err := http.ReadResponse(c.r, nil)
	if err != nil {
		c.t.Fatalf("no answer: %v", err)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		c.t.Fatalf("answer body: %v", err)
	}
	return resp, string(body)
}

// closed reports whether the server has closed the connection.
func (c *conn) closed() bool {
	c.t.Helper()
	_, err := c.r.ReadByte()
	return errors.Is(err, io.EOF)
}

// A client that sends its headers and then its body slowly, or not at all, gets 503 when the
// request's time is up, as with the Rust build, whose timeout covered reading the body: the
// endpoint is not held in its read for as long as the client likes. POST /in/{token} reads its
// body before it looks up the hook, so this needs no key.
func TestAStalledBodyIsAnswered503AtTheLimit(t *testing.T) {
	s := testSurface(t, nil)
	s.timeout = 300 * time.Millisecond
	srv := serveSurface(t, s)
	for _, tc := range []struct{ name, request string }{
		{"no body yet", "POST /in/myllra_in_x HTTP/1.1\r\nHost: t\r\nContent-Length: 64\r\n\r\n"},
		{"half a body", "POST /in/myllra_in_x HTTP/1.1\r\nHost: t\r\nContent-Length: 64\r\n\r\n" + strings.Repeat("a", 32)},
		{"chunks that stop", "POST /in/myllra_in_x HTTP/1.1\r\nHost: t\r\nTransfer-Encoding: chunked\r\n\r\n4\r\nabcd\r\n"},
		// The broker's registration reads its body before anything else, even when it is off.
		{"OAuth registration", "POST /oauth/register HTTP/1.1\r\nHost: t\r\nContent-Length: 64\r\n\r\n{"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := dial(t, srv)
			started := time.Now()
			c.send(tc.request)
			resp, body := c.answer()
			took := time.Since(started)
			if resp.StatusCode != http.StatusServiceUnavailable || body != tooSlowBody {
				t.Fatalf("%d %s", resp.StatusCode, body)
			}
			if took < s.timeout || took > s.timeout+2*time.Second {
				t.Errorf("answered after %v, with a limit of %v", took, s.timeout)
			}
			// What is left of the body cannot be told from the next request: the connection ends.
			if !resp.Close || !c.closed() {
				t.Errorf("the connection stays open: %v", resp.Header)
			}
		})
	}
}

// An answer that does not need the body goes out at once, though the body is not all there:
// net/http would otherwise wait for the rest, up to the deadline, before it wrote the answer.
// The connection then closes, as hyper closed one whose body was left unread.
func TestAnUnreadBodyDoesNotHoldTheAnswer(t *testing.T) {
	s := testSurface(t, nil)
	s.timeout = 10 * time.Second
	srv := serveSurface(t, s)
	for _, target := range []string{"GET /api/v1/me", "GET /api/v1/stream", "POST /api/v1/channels/own/messages"} {
		t.Run(target, func(t *testing.T) {
			c := dial(t, srv)
			started := time.Now()
			c.send(target + " HTTP/1.1\r\nHost: t\r\nContent-Length: 100\r\n\r\n{\"text\":")
			resp, _ := c.answer()
			if took := time.Since(started); took > 2*time.Second {
				t.Errorf("answered after %v", took)
			}
			if resp.StatusCode != http.StatusUnauthorized {
				t.Errorf("status %d", resp.StatusCode)
			}
			if !resp.Close || !c.closed() {
				t.Errorf("the connection stays open: %v", resp.Header)
			}
		})
	}
}

// The deadline on the connection is for the body alone. Once a body has all come, or when there
// is none, an answer past the limit is the plain 503 and the connection goes on to the next
// request: net/http's read ahead, which watches for the client hanging up, must not end on the
// deadline, as that would end the context of every later request on the connection. With a
// body, this holds net/http to taking the deadline off when the body has all come.
func TestTheConnectionOutlivesTheLimit(t *testing.T) {
	quick := route{method: "GET", pattern: "/quick", handle: func(_ *surface, w http.ResponseWriter, r *http.Request) error {
		if r.Context().Err() != nil {
			return r.Context().Err()
		}
		_, _ = io.WriteString(w, "quick")
		return nil
	}}
	slow := func(read bool) endpoint {
		return func(_ *surface, w http.ResponseWriter, r *http.Request) error {
			if read {
				if _, err := io.ReadAll(r.Body); err != nil {
					return err
				}
			}
			time.Sleep(400 * time.Millisecond)
			_, _ = io.WriteString(w, "late")
			return nil
		}
	}
	s := surfaceWith(t, nil, quick,
		route{method: "POST", pattern: "/reads-then-works", handle: slow(true)},
		route{method: "GET", pattern: "/works", handle: slow(false)},
	)
	s.timeout = 100 * time.Millisecond
	srv := serveSurface(t, s)
	for _, request := range []string{
		"POST /reads-then-works HTTP/1.1\r\nHost: t\r\nContent-Length: 5\r\n\r\nhello",
		"POST /reads-then-works HTTP/1.1\r\nHost: t\r\nTransfer-Encoding: chunked\r\n\r\n5\r\nhello\r\n0\r\n\r\n",
		"GET /works HTTP/1.1\r\nHost: t\r\n\r\n",
	} {
		c := dial(t, srv)
		c.send(request)
		resp, body := c.answer()
		if resp.StatusCode != http.StatusServiceUnavailable || body != tooSlowBody || resp.Close {
			t.Fatalf("%q: %d %s %v", request, resp.StatusCode, body, resp.Header)
		}
		// Twice, to be past the time a read left on the deadline would have ended.
		for range 2 {
			time.Sleep(150 * time.Millisecond)
			c.send("GET /quick HTTP/1.1\r\nHost: t\r\n\r\n")
			if resp, body := c.answer(); resp.StatusCode != http.StatusOK || body != "quick" {
				t.Fatalf("%q, then /quick: %d %s", request, resp.StatusCode, body)
			}
		}
	}
}

// A body that comes slowly but in time is read whole, and the connection goes on.
func TestABodyThatComesInTimeIsRead(t *testing.T) {
	s := surfaceWith(t, nil,
		route{method: "POST", pattern: "/echo", handle: func(_ *surface, w http.ResponseWriter, r *http.Request) error {
			b, err := httpx.ReadBody(r)
			if err != nil {
				return err
			}
			_, _ = w.Write(b)
			return nil
		}},
	)
	s.timeout = time.Second
	srv := serveSurface(t, s)
	c := dial(t, srv)
	for range 2 {
		c.send("POST /echo HTTP/1.1\r\nHost: t\r\nContent-Length: 10\r\n\r\nhello")
		time.Sleep(200 * time.Millisecond)
		c.send("world")
		if resp, body := c.answer(); resp.StatusCode != http.StatusOK || body != "helloworld" || resp.Close {
			t.Fatalf("%d %q %v", resp.StatusCode, body, resp.Header)
		}
	}
}

// Over HTTP/2 the read deadline is the stream's: a stalled body ends at the limit there too, and
// the connection, which other requests share, is left alone (net/http would send GOAWAY for a
// Connection: close).
func TestAStalledBodyIsAnswered503OverHTTP2(t *testing.T) {
	s := testSurface(t, nil)
	s.timeout = 300 * time.Millisecond
	srv := httptest.NewUnstartedServer(http.HandlerFunc(s.serve))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	t.Cleanup(srv.Close)
	client := srv.Client()
	client.Timeout = 10 * time.Second

	stalled, send := io.Pipe()
	defer send.Close()
	go func() { _, _ = io.WriteString(send, "half") }()
	req, err := http.NewRequest("POST", srv.URL+"/in/myllra_in_x", stalled)
	if err != nil {
		t.Fatal(err)
	}
	req.ContentLength = 64
	started := time.Now()
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if took := time.Since(started); took < s.timeout || took > s.timeout+2*time.Second {
		t.Errorf("answered after %v, with a limit of %v", took, s.timeout)
	}
	if resp.ProtoMajor != 2 || resp.StatusCode != http.StatusServiceUnavailable || string(body) != tooSlowBody {
		t.Fatalf("%s %d %s", resp.Proto, resp.StatusCode, body)
	}
	if resp.Header.Get("Connection") != "" {
		t.Errorf("Connection: %q", resp.Header.Get("Connection"))
	}
	// The connection still serves.
	again, err := client.Get(srv.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	_ = again.Body.Close()
	if again.ProtoMajor != 2 || again.StatusCode != http.StatusOK {
		t.Fatalf("%s %d", again.Proto, again.StatusCode)
	}
}
