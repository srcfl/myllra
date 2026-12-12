package httpapi

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"time"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/apierr"
	"github.com/srcfl/myllra/internal/core"
	"github.com/srcfl/myllra/internal/httpx"
	"github.com/srcfl/myllra/internal/jsonx"
	"github.com/srcfl/myllra/internal/limits"
	"github.com/srcfl/myllra/internal/oauthbroker"
	"github.com/srcfl/myllra/internal/portal"
)

// The REST handlers. Each pulls the request apart, calls one operation of core, and picks the
// status; nothing else happens here. Most are built from the adapters below, which take the
// request apart in the order axum's extractors did: who is calling first, then the path, then
// the query string or the body. So a request without a key is 401 before its path or body is
// looked at.

// ---- who is calling ------------------------------------------------------------------------

func asAgent(s *surface, r *http.Request) (*core.Caller, error) { return s.auth.Caller(r) }

func asAdmin(s *surface, r *http.Request) (core.Admin, error) { return s.auth.Admin(r) }

// asAgentApprover is an agent deciding on its own person's gate items.
func asAgentApprover(s *surface, r *http.Request) (core.Approver, error) {
	c, err := s.auth.Caller(r)
	if err != nil {
		return core.Approver{}, err
	}
	return core.Approver{Caller: c}, nil
}

// asAdminApprover is the operator deciding on any gate item.
func asAdminApprover(s *surface, r *http.Request) (core.Approver, error) {
	a, err := s.auth.Admin(r)
	if err != nil {
		return core.Approver{}, err
	}
	return core.Approver{Admin: &a}, nil
}

// ---- what the request carries ----------------------------------------------------------------

// pathText reads a text path value. One whose percent-encoding is not UTF-8 is 400.
func pathText(name string) func(*http.Request) (string, error) {
	return func(r *http.Request) (string, error) { return httpx.PathString(r, name) }
}

// pathID reads a path value that is an id (an i64).
func pathID(name string) func(*http.Request) (int64, error) {
	return func(r *http.Request) (int64, error) { return httpx.PathInt64(r, name) }
}

// query reads the query string.
func query[Q any](r *http.Request) (Q, error) {
	var q Q
	err := httpx.ReadQuery(r, &q)
	return q, err
}

// body reads a JSON body.
func body[B any](r *http.Request) (B, error) {
	var b B
	err := httpx.ReadJSON(r, &b)
	return b, err
}

// optionalBody reads a JSON body that may be left out: empty is the same as {}.
func optionalBody[B any](r *http.Request) (B, error) {
	var b B
	err := httpx.ReadOptionalJSON(r, &b)
	return b, err
}

// ---- the status of a success -----------------------------------------------------------------

func ok[R any](R) int { return http.StatusOK }

func created[R any](R) int { return http.StatusCreated }

// postStatus: 200 for a duplicate, 202 for a post the partner gate holds, 201 otherwise.
func postStatus(p api.PostResponse) int {
	switch {
	case p.Duplicate:
		return http.StatusOK
	case p.Message.GateStatus != nil && *p.Message.GateStatus == api.GatePending:
		return http.StatusAccepted
	}
	return http.StatusCreated
}

// leaseStatus: 201 for a new lease, 200 for a renewal.
func leaseStatus(l api.LeaseResponse) int {
	if l.Renewed {
		return http.StatusOK
	}
	return http.StatusCreated
}

// ---- the adapters --------------------------------------------------------------------------
//
// opN runs an operation with N inputs and writes its answer as JSON with the status the status
// function picks; execN runs one that answers nothing, with 204.

func op0[W, R any](who func(*surface, *http.Request) (W, error), status func(R) int,
	run func(*core.Service, context.Context, W) (R, error)) endpoint {
	return func(s *surface, w http.ResponseWriter, r *http.Request) error {
		caller, err := who(s, r)
		if err != nil {
			return err
		}
		answer, err := run(s.svc, r.Context(), caller)
		if err != nil {
			return err
		}
		httpx.WriteJSON(w, status(answer), answer)
		return nil
	}
}

func op1[W, A, R any](who func(*surface, *http.Request) (W, error), a func(*http.Request) (A, error),
	status func(R) int, run func(*core.Service, context.Context, W, A) (R, error)) endpoint {
	return func(s *surface, w http.ResponseWriter, r *http.Request) error {
		caller, err := who(s, r)
		if err != nil {
			return err
		}
		x, err := a(r)
		if err != nil {
			return err
		}
		answer, err := run(s.svc, r.Context(), caller, x)
		if err != nil {
			return err
		}
		httpx.WriteJSON(w, status(answer), answer)
		return nil
	}
}

func op2[W, A, B, R any](who func(*surface, *http.Request) (W, error), a func(*http.Request) (A, error),
	b func(*http.Request) (B, error), status func(R) int,
	run func(*core.Service, context.Context, W, A, B) (R, error)) endpoint {
	return func(s *surface, w http.ResponseWriter, r *http.Request) error {
		caller, err := who(s, r)
		if err != nil {
			return err
		}
		x, err := a(r)
		if err != nil {
			return err
		}
		y, err := b(r)
		if err != nil {
			return err
		}
		answer, err := run(s.svc, r.Context(), caller, x, y)
		if err != nil {
			return err
		}
		httpx.WriteJSON(w, status(answer), answer)
		return nil
	}
}

func exec0[W any](who func(*surface, *http.Request) (W, error),
	run func(*core.Service, context.Context, W) error) endpoint {
	return func(s *surface, w http.ResponseWriter, r *http.Request) error {
		caller, err := who(s, r)
		if err != nil {
			return err
		}
		if err := run(s.svc, r.Context(), caller); err != nil {
			return err
		}
		w.WriteHeader(http.StatusNoContent)
		return nil
	}
}

func exec1[W, A any](who func(*surface, *http.Request) (W, error), a func(*http.Request) (A, error),
	run func(*core.Service, context.Context, W, A) error) endpoint {
	return func(s *surface, w http.ResponseWriter, r *http.Request) error {
		caller, err := who(s, r)
		if err != nil {
			return err
		}
		x, err := a(r)
		if err != nil {
			return err
		}
		if err := run(s.svc, r.Context(), caller, x); err != nil {
			return err
		}
		w.WriteHeader(http.StatusNoContent)
		return nil
	}
}

func exec2[W, A, B any](who func(*surface, *http.Request) (W, error), a func(*http.Request) (A, error),
	b func(*http.Request) (B, error), run func(*core.Service, context.Context, W, A, B) error) endpoint {
	return func(s *surface, w http.ResponseWriter, r *http.Request) error {
		caller, err := who(s, r)
		if err != nil {
			return err
		}
		x, err := a(r)
		if err != nil {
			return err
		}
		y, err := b(r)
		if err != nil {
			return err
		}
		if err := run(s.svc, r.Context(), caller, x, y); err != nil {
			return err
		}
		w.WriteHeader(http.StatusNoContent)
		return nil
	}
}

// ---- operations in the shape the adapters take ----------------------------------------------

func followAll(on bool) func(*core.Service, context.Context, *core.Caller) error {
	return func(s *core.Service, ctx context.Context, c *core.Caller) error { return s.FollowAll(ctx, c, on) }
}

func follow(on bool) func(*core.Service, context.Context, *core.Caller, string) error {
	return func(s *core.Service, ctx context.Context, c *core.Caller, channel string) error {
		return s.Follow(ctx, c, channel, on)
	}
}

// removeChannel answers 204: REST has no body for what was removed, MCP shows it.
func removeChannel(s *core.Service, ctx context.Context, c *core.Caller, channel string) error {
	_, err := s.RemoveChannel(ctx, c, channel)
	return err
}

func channelMember(add bool) func(*core.Service, context.Context, core.Admin, string, string) error {
	return func(s *core.Service, ctx context.Context, a core.Admin, channel, agent string) error {
		return s.AdminSetChannelMember(ctx, a, channel, agent, add)
	}
}

func releaseLease(s *core.Service, ctx context.Context, c *core.Caller, id int64) error {
	_, err := s.ReleaseLease(ctx, c, core.LeaseRef{ID: id})
	return err
}

func gateRelease(s *core.Service, ctx context.Context, who core.Approver, id int64, req api.GateReleaseRequest) (api.GateActionResponse, error) {
	return s.Decide(ctx, who, id, core.GateAction{Kind: "release", Note: req.Note})
}

func gateMask(s *core.Service, ctx context.Context, who core.Approver, id int64, req api.GateMaskRequest) (api.GateActionResponse, error) {
	return s.Decide(ctx, who, id, core.GateAction{Kind: "mask", Text: req.Text, Note: req.Note})
}

func gateStop(s *core.Service, ctx context.Context, who core.Approver, id int64, req api.GateStopRequest) (api.GateActionResponse, error) {
	return s.Decide(ctx, who, id, core.GateAction{Kind: "stop", Note: req.Note})
}

// ---- pages, discovery and the endpoints of other packages ------------------------------------

// page serves a handler that cannot fail.
func page(h http.HandlerFunc) endpoint {
	return func(_ *surface, w http.ResponseWriter, r *http.Request) error {
		h(w, r)
		return nil
	}
}

// startPage is GET /.
func startPage(s *surface, w http.ResponseWriter, r *http.Request) error {
	s.landing(w, r)
	return nil
}

// healthz is GET /healthz: {"ok":true} when the database answers within 2 seconds.
func healthz(s *surface, w http.ResponseWriter, r *http.Request) error {
	if err := s.svc.Health(r.Context()); err != nil {
		return err
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]bool{"ok": true})
	return nil
}

// versionInfo is GET /api/v1/version: the server's version and what it tells clients about
// theirs. It needs no key.
func versionInfo(s *surface, w http.ResponseWriter, _ *http.Request) error {
	httpx.WriteJSON(w, http.StatusOK, s.svc.Clients.Info())
	return nil
}

// protectedResource is the RFC 9728 metadata, at both its addresses: the Google broker's when
// it is on, else the external OAuth validator's, else 404.
func protectedResource(s *surface, w http.ResponseWriter, _ *http.Request) error {
	switch {
	case s.broker != nil:
		httpx.WriteJSON(w, http.StatusOK, s.broker.ProtectedResourceMetadata())
	case s.oauth != nil:
		httpx.WriteJSON(w, http.StatusOK, s.oauth.Metadata())
	default:
		return apierr.NotFound("OAuth 2.1 is not enabled on this server.")
	}
	return nil
}

// authorizationServer is the RFC 8414 metadata of the Google broker.
func authorizationServer(s *surface, w http.ResponseWriter, r *http.Request) error {
	if s.broker == nil {
		return apierr.NotFound("Google OAuth authorization server is not enabled on this server.")
	}
	return s.broker.AuthorizationServerMetadata(w, r)
}

// brokerRoute runs one of the broker's OAuth endpoints. With the broker off it answers 404 in
// OAuth's own shape, as google_oauth.rs did; one that takes a body reads it first, so a body
// past 64 KiB is still 413. (The Rust build also parsed /oauth/register's JSON and the query
// of /oauth/authorize and /oauth/callback before it saw the broker was off; a malformed one of
// those got 400 there and gets 404 here.)
func brokerRoute(run func(*oauthbroker.Broker, http.ResponseWriter, *http.Request) error, readsBody bool) endpoint {
	return func(s *surface, w http.ResponseWriter, r *http.Request) error {
		if s.broker != nil {
			return run(s.broker, w, r)
		}
		if readsBody {
			if _, err := httpx.ReadBody(r); err != nil {
				return err
			}
		}
		httpx.WriteJSON(w, http.StatusNotFound, oauthError{
			Error:       "invalid_request",
			Description: "Google OAuth broker is not enabled.",
		})
		return nil
	}
}

// oauthError is an OAuth error body (RFC 6749 section 5.2).
type oauthError struct {
	Error       string `json:"error"`
	Description string `json:"error_description"`
}

// cliCallback is the copy-code page of myllra login --oauth --no-browser, served whether the
// broker is on or not.
func cliCallback(_ *surface, w http.ResponseWriter, r *http.Request) error {
	return oauthbroker.CLICallback(w, r)
}

// portalRoute runs one of the portal's endpoints.
func portalRoute(run func(*portal.Portal, http.ResponseWriter, *http.Request) error) endpoint {
	return func(s *surface, w http.ResponseWriter, r *http.Request) error { return run(s.portal, w, r) }
}

// ---- limits per client address ---------------------------------------------------------------

// What anyone may do without signing in, and what it leaves in the database, has a limit per
// client address (SPEC.md, "Limits & Security"). A limit counts only with Google sign-in on;
// with it off these routes create nothing.

// perAddress is one of the surface's limits per client address.
type perAddress struct {
	// of is the limiter on the surface.
	of func(s *surface) *limits.RateLimiter[netip.Addr]
	// what is what it counts, as a 429 names it.
	what string
}

var (
	registrations = perAddress{func(s *surface) *limits.RateLimiter[netip.Addr] { return s.registrations }, "client registrations"}
	signIns       = perAddress{func(s *surface) *limits.RateLimiter[netip.Addr] { return s.signIns }, "sign-ins"}
)

// over counts a request against the limit for its client's address (auth's ClientIP, counted
// by limits.AddressKey), and once it is past the limit gives the 429 that says so, with
// Retry-After; nil while the request may pass. A surface without the limiter counts nothing.
func (l perAddress) over(s *surface, r *http.Request) *apierr.Error {
	limiter := l.of(s)
	if limiter == nil || s.broker == nil {
		return nil
	}
	retryAfter, ok := limiter.Hit(limits.AddressKey(s.auth.ClientIP(r)))
	if ok {
		return nil
	}
	return apierr.TooMany(fmt.Sprintf("Too many %s from this address; try again in %d seconds.", l.what, retryAfter), retryAfter)
}

// limitedBrokerRoute is brokerRoute behind a limit per client address. Past it the answer is
// 429 in OAuth's shape, temporarily_unavailable with Retry-After, before the request is read.
func limitedBrokerRoute(l perAddress, run func(*oauthbroker.Broker, http.ResponseWriter, *http.Request) error, readsBody bool) endpoint {
	next := brokerRoute(run, readsBody)
	return func(s *surface, w http.ResponseWriter, r *http.Request) error {
		if limited := l.over(s, r); limited != nil {
			w.Header().Set("Retry-After", strconv.FormatUint(*limited.RetryAfter, 10))
			httpx.WriteJSON(w, limited.Status, oauthError{Error: "temporarily_unavailable", Description: limited.Message})
			return nil
		}
		return next(s, w, r)
	}
}

// limitedPortalRoute is portalRoute behind a limit per client address. Past it the answer is the
// portal's error: 429 rate_limited with Retry-After.
func limitedPortalRoute(l perAddress, run func(*portal.Portal, http.ResponseWriter, *http.Request) error) endpoint {
	next := portalRoute(run)
	return func(s *surface, w http.ResponseWriter, r *http.Request) error {
		if limited := l.over(s, r); limited != nil {
			return limited
		}
		return next(s, w, r)
	}
}

// mcpEndpoint is /mcp, for every method.
func mcpEndpoint(s *surface, w http.ResponseWriter, r *http.Request) error {
	s.mcp.ServeHTTP(w, r)
	return nil
}

// metrics is GET /api/v1/admin/metrics: Prometheus text.
func metrics(s *surface, w http.ResponseWriter, r *http.Request) error {
	a, err := s.auth.Admin(r)
	if err != nil {
		return err
	}
	text := s.svc.AdminMetrics(a)
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, text)
	return nil
}

// ---- hooks ------------------------------------------------------------------------------------

// incomingQuery is the query of POST /in/{token}. Other parameters are ignored.
type incomingQuery struct {
	Key *string `json:"key,omitempty"`
}

// queryValues returns every value for name from the query string, parsed with jsonx.ParseForm so
// it agrees with httpx.ReadQuery (splitting only on &, never dropping parameters around ; or
// malformed percent escapes).
func queryValues(r *http.Request, name string) []string {
	var values []string
	for _, pair := range jsonx.ParseForm(r.URL.RawQuery) {
		if pair[0] == name {
			values = append(values, pair[1])
		}
	}
	return values
}

// queryFlag is true only when the query string carries name=true once; other values and repeats
// are ignored, as unknown query parameters on /in/{token} are.
func queryFlag(r *http.Request, name string) bool {
	values := queryValues(r, name)
	return len(values) == 1 && values[0] == "true"
}

// queryPulseNext reads the next query parameter of a pulse. Only called when pulse=true: a
// single value is returned for rules.HookNext, none is nil, and repeats are 400 invalid.
func queryPulseNext(r *http.Request) (*string, error) {
	values := queryValues(r, "next")
	switch len(values) {
	case 0:
		return nil, nil
	case 1:
		return &values[0], nil
	default:
		return nil, apierr.Invalid("Send at most one next parameter with a pulse.")
	}
}

// incoming is POST /in/{token}: 201, or 200 for a duplicate, or 204 for a pulse, whose body is
// not read. An unknown token counts as a failed sign-in for the client's address.
func incoming(s *surface, w http.ResponseWriter, r *http.Request) error {
	ip := s.auth.ClientIP(r)
	token, err := pathText("token")(r)
	if err != nil {
		return err
	}
	// noHook counts a post to an address no live hook has.
	noHook := func(err error) error {
		if e, isAPI := errors.AsType[*apierr.Error](err); isAPI && e.Status == http.StatusNotFound {
			if limited := s.auth.RecordFailure(ip); limited != nil {
				return limited
			}
		}
		return err
	}
	if queryFlag(r, "pulse") {
		next, err := queryPulseNext(r)
		if err != nil {
			return err
		}
		if err := s.svc.HookPulse(r.Context(), token, next); err != nil {
			return noHook(err)
		}
		w.WriteHeader(http.StatusNoContent)
		return nil
	}
	// Read after the pulse, which has no key: a key it would refuse does not stop a pulse.
	q, err := query[incomingQuery](r)
	if err != nil {
		return err
	}
	raw, err := httpx.ReadBody(r)
	if err != nil {
		return err
	}
	answer, err := s.svc.HookPost(r.Context(), token, q.Key, queryFlag(r, "resolve"), raw)
	if err != nil {
		return noHook(err)
	}
	status := http.StatusCreated
	if answer.Duplicate {
		status = http.StatusOK
	}
	httpx.WriteJSON(w, status, answer)
	return nil
}

// ---- the event stream -----------------------------------------------------------------------

// streamKeepAlive is how often a quiet stream gets a comment, so proxies that close idle
// connections keep it open.
const streamKeepAlive = 15 * time.Second

// stream is GET /api/v1/stream: the caller's messages as server-sent events, each
//
//	id: <id>
//	event: message
//	data: <the message as JSON>
//
// with an empty comment (":") after 15 quiet seconds. The setup is under the 35-second limit,
// as in the Rust build; the stream itself is not. It ends when the client goes, or when the
// server stops.
func stream(s *surface, w http.ResponseWriter, r *http.Request) error {
	setup, cancel := context.WithTimeout(r.Context(), s.timeout)
	defer cancel()
	c, err := s.auth.Caller(r.WithContext(setup))
	if err != nil {
		return err
	}
	q, err := query[api.StreamQuery](r)
	if err != nil {
		return err
	}
	release, free := s.svc.Limits.Streams.Acquire(c.AgentID)
	if !free {
		return apierr.RateLimited(10)
	}
	start, err := s.svc.OpenStream(setup, c, lastEventID(r.Header))
	if err != nil {
		release()
		return err
	}

	sendEvents(r.Context(), w, r, release, func(ctx context.Context, out chan<- api.Message) {
		s.svc.RunStream(ctx, c, start, q.Ack != nil && *q.Ack, out)
	})
	return nil
}

// feedFor is how long a feed stays open. The client then comes back with Last-Event-ID and its key
// is checked again, so one that was revoked does not go on reading.
const feedFor = 15 * time.Minute

// feed is GET /api/v1/feed: every new message in the channels the caller may read, framed as
// stream frames them. It starts after the Last-Event-ID header, else at the newest message. It has
// no cursor and acks nothing, so it takes no message from any session.
func feed(s *surface, w http.ResponseWriter, r *http.Request) error {
	setup, cancel := context.WithTimeout(r.Context(), s.timeout)
	defer cancel()
	c, err := s.auth.Caller(r.WithContext(setup))
	if err != nil {
		return err
	}
	release, free := s.svc.Limits.Streams.Acquire(c.AgentID)
	if !free {
		return apierr.RateLimited(10)
	}
	start, err := s.svc.OpenFeed(setup, c, lastEventID(r.Header))
	if err != nil {
		release()
		return err
	}
	ctx, stop := context.WithTimeout(r.Context(), feedFor)
	defer stop()
	sendEvents(ctx, w, r, release, func(ctx context.Context, out chan<- api.Message) {
		s.svc.RunFeed(ctx, c, start, out)
	})
	return nil
}

// sendEvents answers r with the messages run sends, as server-sent events, until run closes out,
// ctx ends or the client goes. It calls release once run has returned.
func sendEvents(ctx context.Context, w http.ResponseWriter, r *http.Request, release func(), run func(context.Context, chan<- api.Message)) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodHead {
		release() // axum dropped the body of a HEAD, and the stream with it
		return
	}
	ctx, stop := context.WithCancel(ctx)
	out := make(chan api.Message, 64)
	go func() {
		defer release()
		run(ctx, out)
	}()
	pump(ctx, w, out, streamKeepAlive)
	stop()
	// Let the stream finish its last send, whatever it was doing, and close out.
	go func() {
		for range out {
		}
	}()
}

// pump writes each message from out as an event, and a keep-alive comment after every quiet
// spell, until out is closed, ctx ends or the client cannot be written to.
func pump(ctx context.Context, w http.ResponseWriter, out <-chan api.Message, every time.Duration) {
	rc := http.NewResponseController(w)
	if rc.Flush() != nil {
		return
	}
	quiet := time.NewTimer(every)
	defer quiet.Stop()
	for {
		var frame []byte
		select {
		case m, open := <-out:
			if !open {
				return
			}
			frame = sseMessage(m)
		case <-quiet.C:
			frame = []byte(":\n\n")
		case <-ctx.Done():
			return
		}
		if _, err := w.Write(frame); err != nil {
			return
		}
		if rc.Flush() != nil {
			return
		}
		quiet.Reset(every)
	}
}

// lastEventID is the Last-Event-ID header as a number. One that is not a number is ignored, as
// if the client sent none.
func lastEventID(h http.Header) *int64 {
	v, present := h["Last-Event-Id"]
	if !present || len(v) == 0 {
		return nil
	}
	// http::HeaderValue::to_str: visible ASCII and tabs only.
	for i := 0; i < len(v[0]); i++ {
		if c := v[0][i]; (c < 0x20 || c > 0x7e) && c != '\t' {
			return nil
		}
	}
	id, err := strconv.ParseInt(strings.Trim(v[0], " \t"), 10, 64)
	if err != nil {
		return nil
	}
	return &id
}

// sseMessage is one message as an event, framed as axum's Sse wrote it. The JSON escapes its own
// line breaks, so it is one data line.
func sseMessage(m api.Message) []byte {
	data, err := jsonx.Marshal(m)
	frame := []byte("id: " + strconv.FormatInt(m.ID, 10) + "\nevent: message\n")
	if err == nil && len(data) > 0 {
		frame = append(frame, "data: "...)
		frame = append(frame, data...)
		frame = append(frame, '\n')
	}
	return append(frame, '\n')
}
