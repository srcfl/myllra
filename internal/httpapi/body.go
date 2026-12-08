package httpapi

import (
	"io"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/srcfl/myllra/internal/httpx"
)

// The request body, as the endpoints read it, and what becomes of the connection after it.
//
// net/http reads a body without regard to the request's context. A client could send its headers
// with a length and then the body slowly, or never, and hold an endpoint in its read for as long
// as it liked; even an endpoint that never reads the body would wait, since net/http reads what
// is left of a body before the answer goes out. The Rust build's 35-second timeout covered
// reading the body, and hyper answered without waiting for a body no one read. So:
//
//   - A body may be read until the request's deadline, the one the 35-second limit puts on the
//     context: it becomes the connection's read deadline (the stream's, over HTTP/2), a read
//     still waiting then fails, and the request is answered 503.
//   - Once a body has all come, net/http takes the deadline off itself, as it starts to read
//     ahead on the connection to see the client hang up (TestTheConnectionOutlivesTheLimit holds
//     it to that). That read failing on a deadline would end the context of the request and of
//     every later one on the connection, so a request without a body, where net/http reads
//     ahead from the start, never gets the deadline.
//   - Over HTTP/1, when the answer goes out before the body has all come, nothing waits for the
//     rest: the connection closes after the answer, as hyper closed one whose body was left
//     unread. HTTP/2 never waits for the rest of a body, and a Connection header there would
//     close the connection other requests share.

// aLongTimeAgo is a read deadline that has passed: a read fails at once.
var aLongTimeAgo = time.Unix(1, 0)

// limitBody puts the body of r under the request's limits, for every endpoint alike. It may be
// read up to one byte past the 64 KiB limit: httpx.ReadBody reads up to that byte and answers
// 413 too_large itself, and a reader that goes on gets *http.MaxBytesError, so no handler can read
// more. The body is only refused when a handler reads it, as axum's DefaultBodyLimit did: GET
// /api/v1/me with a large body still answers. And it may be read until deadline, where w can set
// a read deadline (a test's recorder cannot).
//
// The hook it returns, if any, must run just before the head of the answer goes out.
func limitBody(w http.ResponseWriter, r *http.Request, deadline time.Time) (beforeHead func(http.Header, int)) {
	if r.Body == nil || r.Body == http.NoBody {
		return nil
	}
	conn := http.NewResponseController(w)
	if conn.SetReadDeadline(deadline) == nil && r.ProtoMajor == 1 {
		body := &watchedBody{ReadCloser: r.Body, conn: conn}
		r.Body, beforeHead = body, body.beforeHead
	}
	r.Body = http.MaxBytesReader(nil, r.Body, httpx.MaxBodyBytes+1)
	return beforeHead
}

// watchedBody is an HTTP/1 request body that knows whether it has all come.
type watchedBody struct {
	io.ReadCloser
	conn  *http.ResponseController
	ended atomic.Bool
}

func (b *watchedBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if err == io.EOF {
		b.ended.Store(true)
	}
	return n, err
}

// beforeHead closes the connection after the answer when the body has not all come, and makes
// net/http's own reads of the rest fail at once instead of waiting for it. Until the body has all
// come net/http does not read ahead, so no read of its fails on that deadline but these.
func (b *watchedBody) beforeHead(h http.Header, _ int) {
	if b.ended.Load() {
		return
	}
	_ = b.conn.SetReadDeadline(aLongTimeAgo)
	h.Set("Connection", "close")
}
