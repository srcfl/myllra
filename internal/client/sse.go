package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/rustcompat"
)

// StreamQuiet is how long the stream may send nothing before Follow gives it up. The server
// writes a comment every 15 seconds, so a stream that is silent this long is dead (a laptop
// that slept, a proxy that dropped the connection without closing it).
const StreamQuiet = 60 * time.Second

// ErrQuiet is what Follow returns when the stream sent nothing for StreamQuiet.
var ErrQuiet = errors.New("the stream went quiet")

// maxPending bounds the part of an event that has come without its end, so a stream that never
// ends one cannot fill the memory. An event holds one message of at most 16 KiB of text.
const maxPending = 4 << 20

// StreamError is a stream that broke after it opened. Error() is what the Rust build printed for
// it (reqwest's words); Cause is why.
type StreamError struct{ Cause error }

func (e *StreamError) Error() string { return "error decoding response body" }
func (e *StreamError) Unwrap() error { return e.Cause }

// Event is one message from the stream, with its SSE id.
type Event struct {
	ID      int64
	Message api.Message
	Body    string // the original JSON from the data lines
}

// Follow opens GET /api/v1/stream (from lastEventID when set) and calls fn for each message
// event until ctx ends, fn fails or the stream breaks. A 401 renews the token once.
//
// It returns an *Error when the stream could not be opened (IsTransient says whether to try
// again), fn's error as it came, ctx.Err() when ctx ended, ErrQuiet when the stream went
// silent, a *StreamError when it broke, and nil when the server ended it. Each caller decides
// how long to pause before it opens the stream again. Sending lastEventID acks up to it.
func (c *Client) Follow(ctx context.Context, lastEventID *int64, fn func(Event) error) error {
	return c.follow(ctx, "stream", lastEventID, nil, fn)
}

// Feed is Follow for GET /api/v1/feed: every new message in the channels the agent may read,
// after message after. It acks nothing and makes no cursor. It calls opened once the server has
// answered, before the first event. The *Error of a server that has no feed has Status 404.
func (c *Client) Feed(ctx context.Context, after int64, opened func(), fn func(Event) error) error {
	return c.follow(ctx, "feed", &after, opened, fn)
}

func (c *Client) follow(ctx context.Context, path string, lastEventID *int64, opened func(), fn func(Event) error) error {
	c.auth.renewIfDue(ctx)
	quiet := c.quiet
	if quiet == 0 {
		quiet = StreamQuiet
	}
	// Cancel the HTTP request only while waiting for the server. An open
	// stream has no overall deadline, and a slow consumer is fine.
	stream, cancel := context.WithCancel(ctx)
	defer cancel()
	open := func(token string) (*http.Response, error) {
		timer := time.AfterFunc(quiet, cancel)
		resp, err := c.openStream(stream, path, lastEventID, token)
		if !timer.Stop() {
			if resp != nil {
				resp.Body.Close()
			}
			return nil, networkError(context.DeadlineExceeded, c.origin)
		}
		return resp, err
	}
	used, _ := c.auth.current()
	resp, err := open(used)
	var e *Error
	if errors.As(err, &e) && e.Status == http.StatusUnauthorized {
		renewed, rerr := c.auth.renew(ctx, used)
		if rerr != nil {
			return rerr
		}
		if renewed {
			token, _ := c.auth.current()
			resp, err = open(token)
		}
	}
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if opened != nil {
		opened()
	}
	return readEvents(ctx, resp.Body, quiet, cancel, fn)
}

func (c *Client) openStream(ctx context.Context, path string, lastEventID *int64, token string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.url([]string{path}, ""), nil)
	if err != nil {
		return nil, &Error{Kind: ErrSetup, Message: "could not make the request: " + err.Error(), Cause: err}
	}
	c.identify(req.Header, token)
	req.Header.Set("Accept", "text/event-stream")
	if lastEventID != nil {
		req.Header.Set("Last-Event-ID", strconv.FormatInt(*lastEventID, 10))
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, networkError(err, c.origin)
	}
	if resp.StatusCode >= 200 && resp.StatusCode <= 299 {
		return resp, nil
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, networkError(err, "")
	}
	return nil, answerError(resp.StatusCode, rustcompat.Lossy(raw))
}

// readEvents hands fn each message event in body. cancel interrupts a blocked HTTP read.
func readEvents(ctx context.Context, body io.Reader, quiet time.Duration, cancel context.CancelFunc, fn func(Event) error) error {
	buf := make([]byte, 32<<10)
	var pending []byte
	for {
		timer := time.AfterFunc(quiet, cancel)
		n, err := body.Read(buf)
		if !timer.Stop() {
			return ErrQuiet
		}
		// JSON escapes a carriage return, so any in the stream is framing.
		for _, b := range buf[:n] {
			if b != '\r' {
				pending = append(pending, b)
			}
		}
		for {
			at := bytes.Index(pending, []byte("\n\n"))
			if at < 0 {
				break
			}
			block := rustcompat.Lossy(pending[:at+2])
			pending = pending[at+2:]
			if event, ok := parseSSEMessage(block); ok {
				if err := fn(event); err != nil {
					return err
				}
			}
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		switch {
		case errors.Is(err, io.EOF):
			return nil
		case err != nil:
			return &StreamError{Cause: err}
		case len(pending) > maxPending:
			return &StreamError{Cause: errors.New("an event longer than this client reads")}
		}
	}
}

// parseSSEMessage reads a message event. Its SSE id defaults to the message id.
func parseSSEMessage(block string) (Event, bool) {
	var id, kind string
	var data strings.Builder
	for _, line := range rustLines(block) {
		field, value, _ := strings.Cut(line, ":")
		switch field {
		case "id":
			id = strings.TrimSpace(value)
		case "event":
			kind = strings.TrimSpace(value)
		case "data":
			if data.Len() > 0 {
				data.WriteByte('\n')
			}
			data.WriteString(strings.TrimPrefix(value, " "))
		}
	}
	if data.Len() == 0 || (kind != "" && kind != "message") {
		return Event{}, false
	}
	event := Event{Body: data.String()}
	raw := json.RawMessage(event.Body)
	if !messageShaped(raw) || json.Unmarshal(raw, &event.Message) != nil {
		return Event{}, false
	}
	event.ID = event.Message.ID
	if n, err := strconv.ParseInt(id, 10, 64); err == nil {
		event.ID = n
	}
	return event, true
}

// messageShaped reports whether raw has every field api.Message must have, as serde would
// require them (encoding/json would leave a missing one at its zero value).
func messageShaped(raw json.RawMessage) bool {
	if !hasFields(raw, "id", "channel", "author", "text", "ask", "mentions", "created_at", "redacted") {
		return false
	}
	var fields map[string]json.RawMessage
	_ = json.Unmarshal(raw, &fields)
	if claim, ok := fields["claim"]; ok && string(claim) != "null" && !hasFields(claim, claimFields...) {
		return false
	}
	if relayed, ok := fields["relayed_from"]; ok && string(relayed) != "null" && !hasFields(relayed, "channel", "message_id") {
		return false
	}
	var author map[string]json.RawMessage
	if json.Unmarshal(fields["author"], &author) != nil || author == nil {
		return false
	}
	kind, ok := jsonString(author["kind"])
	if !ok {
		return false
	}
	switch api.AuthorKind(kind) {
	case api.AuthorAgent:
		return hasFields(fields["author"], "handle", "name", "owner", "session")
	case api.AuthorHook:
		return hasFields(fields["author"], "name", "owner")
	}
	return true
}

// rustLines splits as Rust's str::lines: at \n, with a \r before it dropped, and no empty last
// line after a final \n.
func rustLines(s string) []string {
	if s == "" {
		return nil
	}
	lines := strings.Split(strings.TrimSuffix(s, "\n"), "\n")
	for i, l := range lines {
		lines[i] = strings.TrimSuffix(l, "\r")
	}
	return lines
}
