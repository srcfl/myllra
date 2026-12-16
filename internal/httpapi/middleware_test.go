package httpapi

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/srcfl/myllra/internal/httpx"
	"github.com/srcfl/myllra/internal/version"
	"github.com/srcfl/myllra/internal/web"
)

// syncBuffer is a log sink a server goroutine may write to while a test reads it.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// surfaceWith is the test surface with routes of the test's own.
func surfaceWith(t *testing.T, logs io.Writer, routes ...route) *surface {
	s := testSurface(t, logs)
	s.router = newRouter(routes)
	return s
}

func do(s *surface, method, target string, body io.Reader) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	s.serve(w, httptest.NewRequest(method, target, body))
	return w
}

func TestSecurityHeadersWinOverTheHandlers(t *testing.T) {
	own := func(_ *surface, w http.ResponseWriter, _ *http.Request) error {
		w.Header().Set("Cache-Control", "public, max-age=86400")
		w.Header().Set("X-Frame-Options", "SAMEORIGIN")
		w.Header().Set("Myllra-Version", "0.0.1")
		return nil
	}
	s := surfaceWith(t, nil,
		route{method: "GET", pattern: "/x", handle: own},
		route{method: "GET", pattern: "/healthz", handle: own},
	)
	w := do(s, "GET", "/x", nil)
	for k, v := range map[string]string{
		"Cache-Control":          "no-store",
		"X-Frame-Options":        "DENY",
		"X-Content-Type-Options": "nosniff",
		"Referrer-Policy":        "no-referrer",
		"Myllra-Version":         version.Version,
		"Myller-Version":         version.Version,
	} {
		if got := w.Header().Values(k); len(got) != 1 || got[0] != v {
			t.Errorf("%s: %q, want %q", k, got, v)
		}
	}
	// /healthz keeps what it says about caching; it is the one route a cache may keep.
	if got := do(s, "GET", "/healthz", nil).Header().Get("Cache-Control"); got != "public, max-age=86400" {
		t.Errorf("/healthz: %q", got)
	}
	// So does a 405 on /healthz, and a 404 does not.
	if got := do(s, "POST", "/healthz", nil).Header().Get("Cache-Control"); got != "" {
		t.Errorf("POST /healthz: %q", got)
	}
	if got := do(s, "GET", "/nothing", nil).Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("404: %q", got)
	}
}

func TestAnAnswerNotReadyIn35SecondsIs503(t *testing.T) {
	const tooSlow = `{"error":{"code":"unavailable","message":"The request took longer than 35 seconds; try again."}}`
	s := surfaceWith(t, nil,
		// Work that watches its context stops at the deadline and fails with it.
		route{method: "GET", pattern: "/waits", handle: func(_ *surface, _ http.ResponseWriter, r *http.Request) error {
			<-r.Context().Done()
			return fmt.Errorf("query: %w", r.Context().Err())
		}},
		// An answer that comes too late is thrown away, its headers too.
		route{method: "GET", pattern: "/late", handle: func(_ *surface, w http.ResponseWriter, _ *http.Request) error {
			time.Sleep(80 * time.Millisecond)
			w.Header().Set("X-Late", "1")
			httpx.WriteJSON(w, http.StatusCreated, map[string]int{"id": 1})
			return nil
		}},
		// A stream is not cut off.
		route{method: "GET", pattern: "/stream", stream: true, handle: func(_ *surface, w http.ResponseWriter, _ *http.Request) error {
			time.Sleep(80 * time.Millisecond)
			_, _ = io.WriteString(w, "still here")
			return nil
		}},
	)
	s.timeout = 30 * time.Millisecond
	for _, path := range []string{"/waits", "/late"} {
		w := do(s, "GET", path, nil)
		if w.Code != http.StatusServiceUnavailable || w.Body.String() != tooSlow {
			t.Errorf("%s: %d %s", path, w.Code, w.Body.String())
		}
		if w.Header().Get("X-Late") != "" || w.Header().Get("Content-Type") != "application/json" ||
			w.Header().Get("X-Frame-Options") != "DENY" {
			t.Errorf("%s: headers %v", path, w.Header())
		}
	}
	if w := do(s, "GET", "/stream", nil); w.Code != http.StatusOK || w.Body.String() != "still here" {
		t.Errorf("stream: %d %q", w.Code, w.Body.String())
	}
}

func TestWholeAnswersCarryTheirLength(t *testing.T) {
	s := surfaceWith(t, nil,
		route{method: "GET", pattern: "/two-writes", handle: func(_ *surface, w http.ResponseWriter, _ *http.Request) error {
			w.Header().Set("Content-Type", "text/plain")
			_, _ = io.WriteString(w, "hel")
			_, _ = io.WriteString(w, "lo")
			return nil
		}},
		route{method: "DELETE", pattern: "/gone", handle: func(_ *surface, w http.ResponseWriter, _ *http.Request) error {
			w.WriteHeader(http.StatusNoContent)
			return nil
		}},
		route{method: "GET", pattern: "/nothing", handle: func(*surface, http.ResponseWriter, *http.Request) error { return nil }},
	)
	srv := serveSurface(t, s)
	addr := srv.Listener.Addr().String()
	for _, tc := range []struct{ method, path, want string }{
		{"GET", "/two-writes", "HTTP/1.1 200 OK\nconnection: close\ncontent-length: 5\ncontent-type: text/plain\n"},
		// HEAD gets the length of what GET would send, and no body.
		{"HEAD", "/two-writes", "HTTP/1.1 200 OK\nconnection: close\ncontent-length: 5\ncontent-type: text/plain\n"},
		// No length with 204, as hyper.
		{"DELETE", "/gone", "HTTP/1.1 204 No Content\nconnection: close\n"},
		// An endpoint that writes nothing answers 200, with every header.
		{"GET", "/nothing", "HTTP/1.1 200 OK\ncache-control: no-store\nconnection: close\ncontent-length: 0\n"},
	} {
		got, err := rawExchange(t, addr, tc.method, tc.path, nil)
		if err != nil {
			t.Fatal(err)
		}
		head, body, _ := strings.Cut(got, "\n\n")
		var kept []string
		for _, l := range strings.Split(head, "\n") {
			if !strings.HasPrefix(l, "myll") && !strings.HasPrefix(l, "x-") && !strings.HasPrefix(l, "referrer") &&
				(tc.path == "/nothing" || !strings.HasPrefix(l, "cache-control")) {
				kept = append(kept, l)
			}
		}
		if strings.Join(kept, "\n")+"\n" != tc.want {
			t.Errorf("%s %s:\n%s\nwant\n%s", tc.method, tc.path, strings.Join(kept, "\n"), tc.want)
		}
		if tc.method == "GET" && tc.path == "/two-writes" && body != "hello" {
			t.Errorf("body %q", body)
		}
		if tc.method == "HEAD" && body != "" {
			t.Errorf("HEAD body %q", body)
		}
	}
}

func TestStreamsGoOutAsTheyAreWritten(t *testing.T) {
	release := make(chan struct{})
	s := surfaceWith(t, nil,
		route{method: "GET", pattern: "/stream", stream: true, handle: func(_ *surface, w http.ResponseWriter, r *http.Request) error {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, ":\n\n")
			_ = http.NewResponseController(w).Flush()
			select {
			case <-release:
			case <-r.Context().Done():
			}
			return nil
		}},
	)
	srv := serveSurface(t, s)
	defer close(release)
	resp, err := http.Get(srv.URL + "/stream")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.Header.Get("Cache-Control") != "no-store" || resp.Header.Get("Content-Length") != "" {
		t.Fatal(resp.Header)
	}
	line, err := bufio.NewReader(resp.Body).ReadString('\n')
	if err != nil || line != ":\n" {
		t.Fatalf("%q %v", line, err)
	}
}

func TestNoHandlerReadsPastTheBodyLimit(t *testing.T) {
	var read int
	var readErr error
	s := surfaceWith(t, nil,
		route{method: "POST", pattern: "/x", handle: func(_ *surface, w http.ResponseWriter, r *http.Request) error {
			b, err := io.ReadAll(r.Body)
			read, readErr = len(b), err
			return nil
		}},
		route{method: "GET", pattern: "/ignores", handle: func(_ *surface, w http.ResponseWriter, _ *http.Request) error {
			_, _ = io.WriteString(w, "fine")
			return nil
		}},
	)
	do(s, "POST", "/x", bytes.NewReader(make([]byte, 70*1024)))
	var tooBig *http.MaxBytesError
	if read != httpx.MaxBodyBytes+1 || !errors.As(readErr, &tooBig) {
		t.Fatalf("read %d bytes, %v", read, readErr)
	}
	do(s, "POST", "/x", bytes.NewReader(make([]byte, httpx.MaxBodyBytes)))
	if read != httpx.MaxBodyBytes || readErr != nil {
		t.Fatalf("read %d bytes, %v", read, readErr)
	}
	// A body no one reads is no failure.
	if w := do(s, "GET", "/ignores", bytes.NewReader(make([]byte, 100*1024))); w.Code != http.StatusOK {
		t.Fatal(w.Code)
	}
}

func TestTheRequestLogHoldsNoPathQueryOrHeader(t *testing.T) {
	var logs syncBuffer
	s := surfaceWith(t, &logs,
		route{method: "POST", pattern: "/in/{token}", handle: func(_ *surface, w http.ResponseWriter, _ *http.Request) error {
			w.WriteHeader(http.StatusCreated)
			return nil
		}},
	)
	before := s.svc.Metrics.TotalRequests.Load()
	r := httptest.NewRequest("POST", "/in/hook-token-one?key=k1", strings.NewReader("text of a message"))
	r.Header.Set("Authorization", "Bearer agent-key-one")
	s.serve(httptest.NewRecorder(), r)
	do(s, "GET", "/nowhere/hook-token-two", nil)

	lines := strings.Split(strings.TrimSpace(logs.String()), "\n")
	if len(lines) != 2 {
		t.Fatalf("%d lines: %s", len(lines), logs.String())
	}
	for _, secret := range []string{"hook-token-one", "k1", "agent-key-one", "text of a message", "hook-token-two"} {
		if strings.Contains(logs.String(), secret) {
			t.Errorf("the log holds %q", secret)
		}
	}
	var first, second struct {
		Msg    string `json:"msg"`
		Method string `json:"method"`
		Route  string `json:"route"`
		Status int    `json:"status"`
		Ms     *int64 `json:"ms"`
	}
	if json.Unmarshal([]byte(lines[0]), &first) != nil || json.Unmarshal([]byte(lines[1]), &second) != nil {
		t.Fatal(lines)
	}
	if first.Msg != "request" || first.Method != "POST" || first.Route != "/in/{token}" || first.Status != 201 || first.Ms == nil {
		t.Errorf("%+v", first)
	}
	if second.Route != "-" || second.Status != 404 {
		t.Errorf("%+v", second)
	}
	if got := s.svc.Metrics.TotalRequests.Load() - before; got != 2 {
		t.Errorf("counted %d requests", got)
	}
}

func TestFailuresAreClassifiedOnce(t *testing.T) {
	var logs syncBuffer
	s := surfaceWith(t, &logs,
		route{method: "GET", pattern: "/broken", handle: func(*surface, http.ResponseWriter, *http.Request) error {
			return errors.New("relation \"nothing\" does not exist")
		}},
		route{method: "GET", pattern: "/own-deadline", handle: func(*surface, http.ResponseWriter, *http.Request) error {
			return fmt.Errorf("lock: %w", context.DeadlineExceeded)
		}},
	)
	w := do(s, "GET", "/broken", nil)
	if w.Code != 500 || w.Body.String() != `{"error":{"code":"internal","message":"The server failed; try again, and tell the operator if it keeps failing."}}` {
		t.Fatal(w.Code, w.Body.String())
	}
	if n := strings.Count(logs.String(), "does not exist"); n != 1 {
		t.Fatalf("logged %d times: %s", n, logs.String())
	}
	if w := do(s, "GET", "/own-deadline", nil); w.Code != 503 {
		t.Fatal(w.Code, w.Body.String())
	}
}

type flushFailure struct{ *httptest.ResponseRecorder }

func (flushFailure) FlushError() error { return io.ErrClosedPipe }

func TestStreamSeesFlushFailureThroughMiddleware(t *testing.T) {
	w := flushFailure{httptest.NewRecorder()}
	var flushErr error
	s := surfaceWith(t, nil, route{method: "GET", pattern: "/events", stream: true,
		handle: func(_ *surface, w http.ResponseWriter, _ *http.Request) error {
			flushErr = http.NewResponseController(w).Flush()
			return nil
		}})
	s.serve(w, httptest.NewRequest("GET", "/events", nil))
	if !errors.Is(flushErr, io.ErrClosedPipe) {
		t.Errorf("flush returned %v, want the connection's error", flushErr)
	}
	if w.Result().Header.Get("Cache-Control") != "no-store" {
		t.Error("flush skipped the response headers")
	}
}

// Writes block until the peer reads from the other end of the pipe.
type blockedResponse struct {
	*httptest.ResponseRecorder
	conn net.Conn
}

func (w blockedResponse) SetWriteDeadline(d time.Time) error { return w.conn.SetWriteDeadline(d) }
func (w blockedResponse) Write(p []byte) (int, error)        { return w.conn.Write(p) }

// A download can keep making progress long after the handler has finished.
func TestSlowFileDownloadOutlivesRequestDeadline(t *testing.T) {
	const chunk = 32 << 10
	body := bytes.Repeat([]byte("abcd"), chunk) // four chunks over 40 seconds
	s := surfaceWith(t, nil, route{method: "GET", pattern: "/api/v1/files/{id}/content",
		handle: func(_ *surface, w http.ResponseWriter, _ *http.Request) error {
			httpx.WriteFile(w, "example.bin", "application/octet-stream", "", body)
			return nil
		}})
	synctest.Test(t, func(t *testing.T) {
		server, client := net.Pipe()
		defer client.Close()
		w := blockedResponse{httptest.NewRecorder(), server}
		go func() {
			defer server.Close()
			s.serve(w, httptest.NewRequest(http.MethodGet, "/api/v1/files/1/content", nil))
		}()
		got := make([]byte, len(body))
		for i := 0; i < len(got); i += chunk {
			time.Sleep(10 * time.Second)
			if n, err := io.ReadFull(client, got[i:i+chunk]); err != nil {
				t.Fatalf("download stopped after %d of %d bytes: %v", i+n, len(body), err)
			}
		}
		synctest.Wait()
		if w.Code != http.StatusOK || !bytes.Equal(got, body) {
			t.Fatalf("status %d, complete download %v", w.Code, bytes.Equal(got, body))
		}
	})
}

// A client that stops taking a download is cut off, at the start or on the way.
func TestAStalledDownloadIsCutOff(t *testing.T) {
	body := bytes.Repeat([]byte("abcd"), 64<<10)
	s := surfaceWith(t, nil, route{method: "GET", pattern: "/api/v1/files/{id}/content",
		handle: func(_ *surface, w http.ResponseWriter, _ *http.Request) error {
			httpx.WriteFile(w, "example.bin", "application/octet-stream", "", body)
			return nil
		}})
	for _, takes := range []int{0, 100 << 10} {
		t.Run(fmt.Sprint(takes), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				server, client := net.Pipe()
				defer server.Close()
				// Ends the test if the server never gives up.
				backstop := time.AfterFunc(10*time.Minute, func() { client.Close() })
				defer backstop.Stop()
				defer client.Close()
				go func() { _, _ = io.ReadFull(client, make([]byte, takes)) }()
				start := time.Now()
				s.serve(blockedResponse{httptest.NewRecorder(), server}, httptest.NewRequest(http.MethodGet, "/api/v1/files/1/content", nil))
				if got := time.Since(start); got != sendWithin {
					t.Errorf("held for %s, want %s", got, sendWithin)
				}
			})
		})
	}
}

// A browser may keep the fonts and icons for a day. It keeps nothing else, and no failure.
func TestOnlyTheFontsAndIconsMayBeCached(t *testing.T) {
	s := testSurface(t, nil)
	for _, tc := range []struct{ method, path, want string }{
		{"GET", "/fonts/geist.woff2", web.AssetCacheControl},
		{"HEAD", "/fonts/geist.woff2", web.AssetCacheControl},
		{"GET", "/fonts/jetbrains-mono.woff2", web.AssetCacheControl},
		{"GET", "/favicon.svg", web.AssetCacheControl},
		{"GET", "/favicon.ico", web.AssetCacheControl},
		{"POST", "/fonts/geist.woff2", "no-store"},
		{"GET", "/fonts/other.woff2", "no-store"},
		{"GET", "/", "no-store"},
		{"GET", "/api/v1/me", "no-store"},
	} {
		if got := do(s, tc.method, tc.path, nil).Header().Values("Cache-Control"); len(got) != 1 || got[0] != tc.want {
			t.Errorf("%s %s: %q, want %q", tc.method, tc.path, got, tc.want)
		}
	}
}
