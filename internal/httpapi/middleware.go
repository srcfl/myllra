package httpapi

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/apierr"
	"github.com/srcfl/myllra/internal/core"
	"github.com/srcfl/myllra/internal/httpx"
	"github.com/srcfl/myllra/internal/version"
)

// What wraps every request, outermost first, as the Rust build layered it:
//
//  1. security headers, set on whatever the handler answers (they win over the handler's own);
//  2. the request log, one line when the status is known;
//  3. the 35-second limit, and the buffer that lets an answer go out whole, with its length;
//  4. the limits on the body: 64 KiB, and the same 35 seconds to come (body.go).
//
// The router matches before all of them, so each knows the route: the log names its pattern,
// the headers leave /healthz and the fonts and icons cacheable, and streams are neither buffered
// nor cut off.

// serve runs one request through the middleware and its endpoint.
func (s *surface) serve(w http.ResponseWriter, r *http.Request) {
	deadline := time.Now().Add(s.timeout)
	f := s.router.lookup(r.Method, r.URL.EscapedPath())
	pattern, ep, stream, cacheable := "-", endpoint(noRoute), false, false
	limit := int64(httpx.MaxBodyBytes)
	if f.res != nil {
		pattern = f.res.pattern
		ep = wrongMethod(f.res.allow)
		if f.route != nil {
			ep, stream, cacheable = f.route.handle, f.route.stream, f.route.cacheable
			setPathValues(r, f.params)
			switch {
			case f.route.upload:
				limit = s.svc.AttachmentMaxBytes()
			case f.route.uploadForm:
				limit = s.svc.AttachmentMaxBytes() + httpx.MaxBodyBytes
			}
		}
	}
	s.svc.Metrics.TotalRequests.Add(1)

	hw := &headerHook{ResponseWriter: w}
	hw.before = append(hw.before, securityHeaders(pattern == "/healthz", cacheable, s.svc.Clients), s.requestLog(r.Method, pattern))
	if settle := limitBody(w, r, deadline, limit); settle != nil {
		hw.before = append(hw.before, settle)
	}
	if stream {
		s.run(ep, hw, r)
	} else {
		s.runWhole(ep, hw, r, deadline)
	}
	if !hw.wrote && r.Context().Err() == nil {
		hw.WriteHeader(http.StatusOK)
	}
}

// run calls the endpoint and writes its failure, if it has one.
func (s *surface) run(ep endpoint, w http.ResponseWriter, r *http.Request) {
	err := ep(s, w, r)
	if err == nil {
		return
	}
	if errors.Is(err, context.Canceled) && r.Context().Err() != nil {
		return // the client went away; there is no one to answer
	}
	httpx.WriteError(w, apierr.Classify(err, s.log))
}

// runWhole runs a non-streaming endpoint under the 35-second limit and sends its answer in one
// piece, with Content-Length, the way hyper sent a full body (HEAD included). An answer that is
// not ready by the deadline is thrown away and the request is answered 503, as the Rust build's
// timeout did. The context's deadline is what stops the work itself, and the same deadline on
// the connection stops a body that is still coming (limitBody).
func (s *surface) runWhole(ep endpoint, w http.ResponseWriter, r *http.Request, deadline time.Time) {
	ctx, cancel := context.WithDeadline(r.Context(), deadline)
	defer cancel()
	buf := &bufferedWriter{header: w.Header()}
	s.run(ep, buf, r.WithContext(ctx))
	switch {
	// The clock decides as well as the context: a body read that failed on the deadline can be
	// back before the context's own timer has fired, and that failure ends the connection's
	// context, which must not pass for a client that went away.
	case errors.Is(ctx.Err(), context.DeadlineExceeded), !time.Now().Before(deadline):
		clear(w.Header())
		httpx.WriteError(w, apierr.Unavailable(apierr.RequestTooSlow))
	case r.Context().Err() != nil:
		// The client went away.
	default:
		// The deadline is for preparing the answer. A client making steady
		// progress can take longer to download a file.
		buf.sendTo(w)
	}
}

// bufferedWriter holds an answer until the endpoint is done. Its headers are the real ones.
type bufferedWriter struct {
	header http.Header
	status int
	body   bytes.Buffer
}

func (b *bufferedWriter) Header() http.Header { return b.header }

func (b *bufferedWriter) WriteHeader(status int) {
	if b.status == 0 && status >= 200 {
		b.status = status
	}
}

func (b *bufferedWriter) Write(p []byte) (int, error) {
	b.WriteHeader(http.StatusOK)
	return b.body.Write(p)
}

// An answer goes out in pieces of sendPiece bytes, and each must leave within sendWithin. So a
// client that takes nothing is cut off, and no longer holds the answer in memory, while a slow
// one may take as long as it needs, from about 1 KB a second.
const (
	sendPiece  = 32 << 10
	sendWithin = 35 * time.Second
)

func (b *bufferedWriter) sendTo(w http.ResponseWriter) {
	status := b.status
	if status == 0 {
		status = http.StatusOK
	}
	// hyper sends no length with 1xx, 204 and 304, and the exact length with every other full
	// body.
	if status != http.StatusNoContent && status != http.StatusNotModified && w.Header().Get("Content-Length") == "" {
		w.Header().Set("Content-Length", strconv.Itoa(b.body.Len()))
	}
	// The last deadline also holds for what net/http sends after this returns, and net/http
	// takes it off the connection before the next request.
	conn := http.NewResponseController(w)
	_ = conn.SetWriteDeadline(time.Now().Add(sendWithin))
	w.WriteHeader(status)
	for rest := b.body.Bytes(); len(rest) > 0; {
		n, err := w.Write(rest[:min(sendPiece, len(rest))])
		if err != nil {
			return
		}
		if rest = rest[n:]; len(rest) > 0 {
			_ = conn.SetWriteDeadline(time.Now().Add(sendWithin))
		}
	}
}

// headerHook calls each of before once, in order, just before the status line goes out.
type headerHook struct {
	http.ResponseWriter
	before []func(h http.Header, status int)
	wrote  bool
}

func (h *headerHook) WriteHeader(status int) {
	if h.wrote || status < 200 {
		h.ResponseWriter.WriteHeader(status)
		return
	}
	h.wrote = true
	for _, f := range h.before {
		f(h.Header(), status)
	}
	h.ResponseWriter.WriteHeader(status)
}

func (h *headerHook) Write(p []byte) (int, error) {
	if !h.wrote {
		h.WriteHeader(http.StatusOK)
	}
	return h.ResponseWriter.Write(p)
}

// FlushError lets a stream see a failure that happened while flushing a buffered write.
func (h *headerHook) FlushError() error {
	if !h.wrote {
		h.WriteHeader(http.StatusOK)
	}
	return http.NewResponseController(h.ResponseWriter).Flush()
}

func (h *headerHook) Unwrap() http.ResponseWriter { return h.ResponseWriter }

// securityHeaders go on every answer and replace any the handler set: nosniff, no referrer, no
// framing, the server's version under its name and under the name CLIs from before the rename
// read, what it tells clients about theirs (the newest release, the oldest it supports, its
// address when it knows it), and no-store everywhere but on /healthz and on a cacheable file that
// is there (200).
func securityHeaders(healthz, cacheable bool, clients *core.ClientPolicy) func(http.Header, int) {
	return func(h http.Header, status int) {
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("X-Frame-Options", "DENY")
		h.Set(api.ServerVersionHeader, version.Version)
		// CLIs from before the rename read this one to say that an update is out.
		h.Set(api.LegacyServerVersionHeader, version.Version)
		h.Set(api.ClientLatestHeader, clients.Latest())
		h.Set(api.ClientMinHeader, clients.MinVersion())
		if canonical := clients.CanonicalURL(); canonical != nil {
			h.Set(api.CanonicalURLHeader, *canonical)
		}
		if !healthz && (!cacheable || status != http.StatusOK) {
			h.Set("Cache-Control", "no-store")
		}
	}
}

// requestLog writes one line per request: method, the route's pattern, status and time. Never
// the path itself, which can hold a hook's token, and never a query string, a header or a body.
// The time runs until the status is known, so a stream counts until it starts.
func (s *surface) requestLog(method, pattern string) func(http.Header, int) {
	started := time.Now()
	return func(_ http.Header, status int) {
		s.log.LogAttrs(context.Background(), slog.LevelInfo, "request",
			slog.String("method", method),
			slog.String("route", pattern),
			slog.Int("status", status),
			slog.Int64("ms", time.Since(started).Milliseconds()),
		)
	}
}

// noRoute answers a path no route has.
func noRoute(_ *surface, w http.ResponseWriter, _ *http.Request) error {
	return apierr.NotFound("No route has this path; check the address against SPEC.md.")
}

// wrongMethod answers a known path with a method it does not take.
func wrongMethod(allow string) endpoint {
	return func(_ *surface, w http.ResponseWriter, _ *http.Request) error {
		if allow != "" {
			w.Header().Set("Allow", allow)
		}
		return apierr.MethodNotAllowed("This route does not take this method; check the method.")
	}
}
