package gateway

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/srcfl/myllra/internal/api"
)

const (
	// passTimeout bounds every request but the feed and a file.
	passTimeout = 30 * time.Second
	// maxWrite is the largest body the app sends: a text of 16 KiB, as JSON may spell it.
	maxWrite = 128 << 10
)

var (
	// label is what a device's session is called. Myllra shows no session its own posts, so a label
	// must never be one that a running agent uses: theirs do not end in /web.
	label     = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,40}/web$`)
	channelOK = regexp.MustCompile(`^[a-z0-9][a-z0-9:_-]{0,99}$`)
	numberOK  = regexp.MustCompile(`^[0-9]{1,19}$`)

	errLabel = errors.New("the session must be named <device>/web")
	errPath  = errors.New("there is no such address")
)

// upstream makes a request to Myllra's API for the person of s. path starts with a slash.
func (g *Gateway) upstream(ctx context.Context, method, path string, body []byte, s session, from *http.Request) (*http.Request, error) {
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, g.cfg.Upstream+api.APIPrefix+path, reader)
	if err != nil {
		return nil, errPath
	}
	device := from.Header.Get(api.SessionHeader)
	if !label.MatchString(device) {
		return nil, errLabel
	}
	req.Header.Set("Authorization", "Bearer "+s.Access)
	req.Header.Set(api.SessionHeader, device)
	req.Header.Set("User-Agent", userAgent)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	return req, nil
}

// target is the address at Myllra of a request the routes let in. It is built from parts that were
// checked, so no spelling of a path leads past the list of routes.
func target(r *http.Request) (string, error) {
	path := strings.TrimPrefix(r.URL.Path, api.APIPrefix)
	if c := r.PathValue("channel"); c != "" {
		if !channelOK.MatchString(c) {
			return "", errPath
		}
		path = "/channels/" + url.PathEscape(c) + "/messages"
	}
	if id := r.PathValue("id"); id != "" && !numberOK.MatchString(id) {
		return "", errPath
	}
	if q := r.URL.Query(); len(q) > 0 {
		path += "?" + q.Encode()
	}
	return path, nil
}

// open sends the app's request on, and gives Myllra's answer; nil when it has answered the app itself.
func (g *Gateway) open(ctx context.Context, w http.ResponseWriter, r *http.Request) *http.Response {
	s, err := g.session(w, r)
	if err != nil {
		g.refuse(w, err)
		return nil
	}
	path, err := target(r)
	if err != nil {
		fail(w, http.StatusNotFound, "not_found", err.Error())
		return nil
	}
	var body []byte
	if r.Method == http.MethodPost {
		if body, err = io.ReadAll(http.MaxBytesReader(w, r.Body, maxWrite)); err != nil {
			fail(w, http.StatusRequestEntityTooLarge, "invalid", "The request is too large.")
			return nil
		}
	}
	req, err := g.upstream(ctx, r.Method, path, body, s, r)
	if err != nil {
		fail(w, http.StatusBadRequest, "invalid", err.Error())
		return nil
	}
	if id := r.Header.Get("Last-Event-ID"); numberOK.MatchString(id) {
		req.Header.Set("Last-Event-ID", id)
	}
	resp, err := g.http.Do(req)
	if err != nil {
		if r.Context().Err() == nil {
			fail(w, http.StatusBadGateway, "unavailable", "Myllra does not answer right now.")
		}
		return nil
	}
	if resp.StatusCode == http.StatusUnauthorized {
		_ = resp.Body.Close()
		g.signedOut(w)
		return nil
	}
	return resp
}

// passedOn are the headers of an answer that mean something to the app.
var passedOn = []string{"Content-Type", "Content-Disposition", "Retry-After"}

// pass sends a request on to Myllra and its answer back.
func (g *Gateway) pass(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if !strings.HasSuffix(r.URL.Path, "/content") {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, passTimeout)
		defer cancel()
	}
	resp := g.open(ctx, w, r)
	if resp == nil {
		return
	}
	defer resp.Body.Close()
	h := w.Header()
	for _, name := range passedOn {
		if v := resp.Header.Get(name); v != "" {
			h.Set(name, v)
		}
	}
	// A phone gains much from this: a page of messages shrinks to a fourth.
	if strings.HasPrefix(resp.Header.Get("Content-Type"), "application/json") {
		h.Add("Vary", "Accept-Encoding")
		if accepts(r, "gzip") {
			h.Set("Content-Encoding", "gzip")
			w.WriteHeader(resp.StatusCode)
			zip := gzips.Get().(*gzip.Writer)
			defer gzips.Put(zip)
			zip.Reset(w)
			_, _ = io.Copy(zip, resp.Body)
			_ = zip.Close()
			return
		}
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, resp.Body)
}

var gzips = sync.Pool{New: func() any {
	w, _ := gzip.NewWriterLevel(io.Discard, 5)
	return w
}}

// feed passes Myllra's live feed on, each event as it comes.
func (g *Gateway) feed(w http.ResponseWriter, r *http.Request) {
	resp := g.open(r.Context(), w, r)
	if resp == nil {
		return
	}
	defer resp.Body.Close()
	h := w.Header()
	for _, name := range passedOn {
		if v := resp.Header.Get(name); v != "" {
			h.Set(name, v)
		}
	}
	// Some proxies hold an answer back to fill a buffer unless told not to.
	h.Set("X-Accel-Buffering", "no")
	w.WriteHeader(resp.StatusCode)
	if resp.StatusCode == http.StatusOK {
		// And some hold even the head back until there is something after it, which on a quiet feed is
		// a while. A line like this is a comment, which says nothing to who reads the feed.
		_, _ = io.WriteString(w, ":\n\n")
	}
	out := http.NewResponseController(w)
	_ = out.Flush()
	buf := make([]byte, 32<<10)
	for {
		n, err := resp.Body.Read(buf)
		if n > 0 {
			if _, err := w.Write(buf[:n]); err != nil {
				return
			}
			if err := out.Flush(); err != nil {
				return
			}
		}
		if err != nil {
			return
		}
	}
}
