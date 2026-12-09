package mcp

import (
	"context"
	"log/slog"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/apierr"
	"github.com/srcfl/myllra/internal/auth"
	"github.com/srcfl/myllra/internal/core"
	"github.com/srcfl/myllra/internal/httpx"
	"github.com/srcfl/myllra/internal/jsonx"
	"github.com/srcfl/myllra/internal/rules"
)

// The route /mcp (src/server/mcp/http.rs). Before any JSON-RPC, in this order: the method (405
// with Allow: GET, POST), the Origin, the query string, the session label, the key (401 with
// WWW-Authenticate), then for POST a body of at most 64 KiB and for GET the notification stream.
// These answer with the REST error body. Then one JSON-RPC message, and one answer in plain
// JSON.
//
// The session is the Myllra-Session header, else ?session=, else default, as in REST. The server
// hands out no Mcp-Session-Id and reads none: a fresh id on each connection would make a fresh
// session, whose cursor starts at the newest message, and so lose what came in between.

// Deps are what the endpoint needs.
type Deps struct {
	Svc  *core.Service
	Auth *auth.Authenticator
	// PublicURL is the server's own address; its origin is always allowed.
	PublicURL string
	// AllowedOrigins are further browser origins (MYLLRA_ALLOWED_ORIGINS).
	AllowedOrigins []string
	// ResourceMetadataURL goes into WWW-Authenticate on a 401; empty without OAuth. With the
	// Google broker on it is the public URL (no trailing slash) and
	// /.well-known/oauth-protected-resource/mcp, else with external OAuth the validator's
	// resource metadata URL.
	ResourceMetadataURL string
}

// setupLimit bounds what a notification stream does before it starts: the 35 seconds every
// request has. The router gives streams no limit of its own, since a stream runs as long as the
// client listens.
const setupLimit = 35 * time.Second

// keepAliveEvery is how long a quiet stream waits before a comment keeps it open, as axum's
// KeepAlive did.
const keepAliveEvery = 15 * time.Second

// notAllowedText answers any method but GET and POST.
const notAllowedText = "Send MCP messages to /mcp with POST or open a notification stream with GET " +
	"(Accept: text/event-stream); this server keeps no session to DELETE."

// Handler is the /mcp endpoint, for every method (axum's any()). The router's body limit,
// request log and time limit wrap it, as for REST.
func Handler(d Deps) http.Handler {
	e := &endpoint{
		svc:                 d.Svc,
		auth:                d.Auth,
		origins:             newOriginPolicy(d.PublicURL, d.AllowedOrigins),
		resourceMetadataURL: d.ResourceMetadataURL,
		log:                 slog.Default(),
		keepAlive:           keepAliveEvery,
	}
	if d.Svc != nil {
		e.log = d.Svc.Log
		e.recordClient = func(ctx context.Context, c *core.Caller, params *jsonx.Value) {
			d.Svc.RecordClient(ctx, c, core.ClientInfoFromInitialize(params))
		}
	}
	return e
}

// authenticator is what the endpoint asks of auth.Authenticator.
type authenticator interface {
	CallerWithSession(ctx context.Context, h http.Header, session string) (*core.Caller, error)
	RecordFailure(ip netip.Addr) *apierr.Error
	ClientIP(r *http.Request) netip.Addr
	Host(r *http.Request) string
}

type endpoint struct {
	svc                 *core.Service
	auth                authenticator
	origins             originPolicy
	resourceMetadataURL string
	log                 *slog.Logger
	// recordClient keeps what the params of initialize say about the client on the caller's
	// session (core.Service.RecordClient); params is nil when initialize came without any.
	recordClient func(ctx context.Context, c *core.Caller, params *jsonx.Value)
	keepAlive    time.Duration
}

func (e *endpoint) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost && r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET, POST")
		httpx.WriteError(w, apierr.MethodNotAllowed(notAllowedText))
		return
	}
	if err := e.origins.check(r.Header); err != nil {
		httpx.WriteError(w, err)
		return
	}
	q, err := readQuery(r.URL.RawQuery)
	if err != nil {
		e.fail(w, err)
		return
	}
	session, err := sessionOf(r.Header, q.session)
	if err != nil {
		e.fail(w, err)
		return
	}
	ctx := r.Context()
	if r.Method == http.MethodGet {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, setupLimit)
		defer cancel()
	}
	// The key comes first: the server reads no body from a caller without one.
	c, err := e.auth.CallerWithSession(ctx, r.Header, session)
	if err != nil {
		e.refuse(w, r, err)
		return
	}
	c.Host = e.auth.Host(r)
	if r.Method == http.MethodGet {
		e.stream(ctx, w, r, c, q.ack)
		return
	}
	body, err := httpx.ReadBody(r)
	if err != nil {
		e.fail(w, err)
		return
	}
	e.respond(ctx, w, r.Header, c, body)
}

// fail writes a failure as REST would.
func (e *endpoint) fail(w http.ResponseWriter, err error) {
	httpx.WriteError(w, apierr.Classify(err, e.log))
}

// refuse answers a caller that could not be authenticated. A 401 counts against the client's
// address, and past the limit the answer is 429 instead. A 401 also says how to authenticate,
// with RFC 9728's resource_metadata when OAuth is on.
func (e *endpoint) refuse(w http.ResponseWriter, r *http.Request, err error) {
	failure := apierr.Classify(err, e.log)
	if failure.Status == http.StatusUnauthorized {
		if limited := e.auth.RecordFailure(e.auth.ClientIP(r)); limited != nil {
			httpx.WriteError(w, limited)
			return
		}
		challenge := "Bearer"
		if e.resourceMetadataURL != "" {
			challenge = `Bearer resource_metadata="` + e.resourceMetadataURL + `"`
		}
		if isHeaderValue(challenge) {
			w.Header().Set("WWW-Authenticate", challenge)
		}
	}
	httpx.WriteError(w, failure)
}

// isHeaderValue is what http's HeaderValue::from_str takes: no control character but tab.
func isHeaderValue(s string) bool {
	for i := 0; i < len(s); i++ {
		if c := s[i]; c < 0x20 && c != '\t' || c == 0x7f {
			return false
		}
	}
	return true
}

// mcpQuery is what /mcp reads of its query string; it ignores anything else there.
type mcpQuery struct {
	session *string
	ack     bool
}

// readQuery reads session and ack, form-decoded; the last of each counts.
func readQuery(raw string) (mcpQuery, error) {
	var q mcpQuery
	raw, _, _ = strings.Cut(raw, "#") // the Rust build's request URI kept no fragment
	if raw == "" {
		return q, nil
	}
	for _, pair := range jsonx.ParseForm(raw) {
		switch name, value := pair[0], pair[1]; name {
		case "session":
			q.session = &value
		case "ack":
			switch value {
			case "true", "1":
				q.ack = true
			case "false", "0":
				q.ack = false
			default:
				return q, apierr.Invalid("The ack query parameter must be true or false.")
			}
		}
	}
	return q, nil
}

// sessionOf is the Myllra-Session header (else Myller-Session) when it holds more than spaces,
// else ?session=, else default. Either is checked as REST checks the header.
func sessionOf(h http.Header, fromQuery *string) (string, error) {
	values := h.Values(api.SessionHeader)
	if len(values) == 0 {
		values = h.Values(api.LegacySessionHeader)
	}
	if len(values) > 0 {
		label := values[0]
		if !utf8.ValidString(label) {
			return "", apierr.Invalid("The Myllra-Session header must be UTF-8 text.")
		}
		if strings.TrimSpace(label) != "" {
			return rules.Session(&label)
		}
	}
	return rules.Session(fromQuery)
}

// respond answers one JSON-RPC message from a caller that has shown its key.
func (e *endpoint) respond(ctx context.Context, w http.ResponseWriter, h http.Header, c *core.Caller, body []byte) {
	msg, envErr := parseMessage(body)
	if envErr != nil {
		e.writeJSON(w, http.StatusBadRequest, envErr.answer())
		return
	}
	// initialize is where the version is chosen, so its header is not held against it.
	initialize := msg.kind == request && msg.method == methodInitialize
	if !initialize {
		if err := checkVersionHeader(h); err != nil {
			httpx.WriteError(w, err)
			return
		}
	}
	if msg.kind != request {
		// A notification or a response wants no answer.
		w.WriteHeader(http.StatusAccepted)
		return
	}
	if initialize {
		// The one request that says what the client is; the server keeps no MCP session, so
		// it goes on the caller's session now.
		var params *jsonx.Value
		if !msg.params.IsNull() {
			params = &msg.params
		}
		if e.recordClient != nil {
			e.recordClient(ctx, c, params)
		}
	}
	result, rpcErr := answer(ctx, exchange{svc: e.svc, caller: c}, msg.method, msg.params)
	if rpcErr != nil {
		e.writeJSON(w, http.StatusOK, failureAnswer(msg.id, rpcErr))
		return
	}
	e.writeJSON(w, http.StatusOK, resultAnswer(msg.id, result))
}

// writeJSON writes a JSON-RPC answer with its keys sorted.
func (e *endpoint) writeJSON(w http.ResponseWriter, status int, v any) {
	body, err := jsonx.MarshalSorted(v)
	if err != nil {
		e.log.Error("could not turn an MCP answer into JSON", "error", err.Error())
		httpx.WriteError(w, apierr.Internal())
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

// ---- GET: the notification stream -----------------------------------------------------------

// stream opens the Streamable HTTP notification stream: for each message the caller would get,
// notifications/message with the message, notifications/resources/updated for myllra://inbox,
// and for an ask also for myllra://open. With ack, the cursor moves past each message sent.
func (e *endpoint) stream(setup context.Context, w http.ResponseWriter, r *http.Request, c *core.Caller, ack bool) {
	if !acceptsEventStream(r.Header) {
		refusal := apierr.Invalid("Send Accept: text/event-stream to open an MCP notification stream.")
		refusal.Status = http.StatusNotAcceptable
		httpx.WriteError(w, refusal)
		return
	}
	if err := c.RequireScope("read"); err != nil {
		e.fail(w, err)
		return
	}
	release, free := e.svc.Limits.Streams.Acquire(c.AgentID)
	if !free {
		httpx.WriteError(w, apierr.RateLimited(10))
		return
	}
	start, err := e.svc.OpenStream(setup, c, lastEventID(r.Header))
	if err != nil {
		release()
		e.fail(w, err)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)

	ctx, stop := context.WithCancel(r.Context())
	out := make(chan api.Message, 64)
	go func() {
		defer release()
		e.svc.RunStream(ctx, c, start, ack, out)
	}()
	pumpNotifications(ctx, w, out, e.keepAlive)
	stop()
	// Let the stream finish its last send, whatever it was doing, and close out.
	go func() {
		for range out {
		}
	}()
}

// acceptsEventStream: the first Accept header names text/event-stream.
func acceptsEventStream(h http.Header) bool {
	values := h.Values("Accept")
	return len(values) > 0 && isHeaderText(values[0]) &&
		strings.Contains(strings.ToLower(values[0]), "text/event-stream")
}

// lastEventID is the Last-Event-ID header as a number. One that is not a number is ignored, as
// if the client sent none.
func lastEventID(h http.Header) *int64 {
	values := h.Values("Last-Event-ID")
	if len(values) == 0 || !isHeaderText(values[0]) {
		return nil
	}
	id, err := strconv.ParseInt(strings.Trim(values[0], " \t"), 10, 64)
	if err != nil {
		return nil
	}
	return &id
}

// pumpNotifications writes the events of each message from out, and a keep-alive comment after
// every quiet spell, until out is closed, ctx ends or the client cannot be written to.
func pumpNotifications(ctx context.Context, w http.ResponseWriter, out <-chan api.Message, keepAlive time.Duration) {
	rc := http.NewResponseController(w)
	if rc.Flush() != nil {
		return
	}
	quiet := time.NewTimer(keepAlive)
	defer quiet.Stop()
	for {
		var frames [][]byte
		select {
		case m, open := <-out:
			if !open {
				return
			}
			frames = notificationEvents(m)
		case <-quiet.C:
			frames = [][]byte{[]byte(":\n\n")}
		case <-ctx.Done():
			return
		}
		for _, frame := range frames {
			if _, err := w.Write(frame); err != nil || rc.Flush() != nil {
				return
			}
		}
		quiet.Reset(keepAlive)
	}
}

// serverNotice is a JSON-RPC notification from the server; it is written with sorted keys.
type serverNotice struct {
	JSONRPC string `json:"jsonrpc"`
	Method  string `json:"method"`
	Params  any    `json:"params"`
}

type messageParams struct {
	Level  string      `json:"level"`
	Logger string      `json:"logger"`
	Data   api.Message `json:"data"`
}

type updatedParams struct {
	URI string `json:"uri"`
}

// notificationEvents are the events of one message, each with the message's id as its event id
// and framed as axum's Sse framed an event: id, event and data lines, then a blank line.
func notificationEvents(m api.Message) [][]byte {
	notes := []serverNotice{
		{JSONRPC: "2.0", Method: "notifications/message",
			Params: messageParams{Level: "info", Logger: ServerName, Data: m}},
		{JSONRPC: "2.0", Method: "notifications/resources/updated",
			Params: updatedParams{URI: "myllra://inbox"}},
	}
	if m.Ask {
		notes = append(notes, serverNotice{JSONRPC: "2.0", Method: "notifications/resources/updated",
			Params: updatedParams{URI: "myllra://open"}})
	}
	id := strconv.FormatInt(m.ID, 10)
	frames := make([][]byte, len(notes))
	for i, note := range notes {
		data, _ := jsonx.MarshalSorted(note) // the JSON escapes every line break, so it is one line
		frame := make([]byte, 0, len(data)+len(id)+32)
		frame = append(frame, "id: "+id+"\nevent: message\ndata: "...)
		frame = append(frame, data...)
		frames[i] = append(frame, "\n\n"...)
	}
	return frames
}
