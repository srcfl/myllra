package mcp

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/apierr"
	"github.com/srcfl/myllra/internal/core"
	"github.com/srcfl/myllra/internal/jsonx"
)

// ported runs f, and skips the test when f reaches code another unit has not ported yet: such
// stubs panic with "not ported: <unit>".
func ported(t *testing.T, f func()) {
	t.Helper()
	defer func() {
		if r := recover(); r != nil {
			if s, ok := r.(string); ok && strings.HasPrefix(s, "not ported:") {
				t.Skip(s)
			}
			panic(r)
		}
	}()
	f()
}

// rustOracle is testdata/rust_mcp.json, what the Rust build answered: testdata/rust_mcp_dump.rs
// says how it was made.
type rustOracle struct {
	Respond       map[string]rustExchange `json:"respond"`
	Version       map[string]rustExchange `json:"version"`
	Early         map[string]rustAnswer   `json:"early"`
	OriginPublics []string                `json:"origin_publics"`
	OriginAllowed [][]string              `json:"origin_allowed"`
	Origin        []rustOriginCase        `json:"origin"`
	Session       []rustSessionCase       `json:"session"`
	Query         []rustQueryCase         `json:"query"`
	Results       map[string]string       `json:"results"`
	Events        map[string]string       `json:"events"`
	Instructions  string                  `json:"instructions"`
	Note          string                  `json:"note"`
	InstallLine   string                  `json:"install_line"`
}

// rustExchange is one body sent to respond, with an MCP-Protocol-Version header when HeaderHex
// is set, and the answer.
type rustExchange struct {
	Body      string     `json:"body"`
	BodyHex   string     `json:"body_hex"`
	HeaderHex *string    `json:"header_hex"`
	Answer    rustAnswer `json:"answer"`
}

type rustAnswer struct {
	Status  int               `json:"status"`
	Headers map[string]string `json:"headers"`
	Body    string            `json:"body"`
}

type rustOriginCase struct {
	OriginHex string `json:"origin_hex"`
	Absent    bool   `json:"absent"`
	// Results has one letter for each public URL and each set of allowed origins, in that
	// order: + allowed, F "Forbidden Origin header.", N "Origin not allowed for /mcp.".
	Results string `json:"results"`
}

type rustSessionCase struct {
	Headers [][2]string `json:"headers"` // name, value in hex
	Query   *string     `json:"query"`
	OK      *string     `json:"ok"`
	Message *string     `json:"message"`
}

type rustQueryCase struct {
	Raw     string  `json:"raw"`
	Session *string `json:"session"`
	Ack     *bool   `json:"ack"`
	Message *string `json:"message"`
}

var oracle = sync.OnceValues(func() (rustOracle, error) {
	var o rustOracle
	data, err := os.ReadFile("testdata/rust_mcp.json")
	if err == nil {
		err = json.Unmarshal(data, &o)
	}
	return o, err
})

func loadOracle(t *testing.T) rustOracle {
	t.Helper()
	o, err := oracle()
	if err != nil {
		t.Fatal(err)
	}
	if len(o.Respond) < 100 || len(o.Origin) < 80 {
		t.Fatalf("the oracle is short: %d respond cases, %d origins", len(o.Respond), len(o.Origin))
	}
	return o
}

func unhex(t *testing.T, s string) string {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// sameAnswer checks status, headers and body against what the Rust build sent. The headers are
// the handler's own; the server adds Content-Length and the security headers to both builds.
func sameAnswer(t *testing.T, got *http.Response, want rustAnswer) {
	t.Helper()
	body, _ := io.ReadAll(got.Body)
	if got.StatusCode != want.Status {
		t.Errorf("status %d, want %d", got.StatusCode, want.Status)
	}
	if string(body) != want.Body {
		t.Errorf("body\n got %s\nwant %s", body, want.Body)
	}
	var names []string
	for name := range got.Header {
		names = append(names, strings.ToLower(name))
		if value := got.Header.Get(name); value != want.Headers[strings.ToLower(name)] {
			t.Errorf("header %s: %q, want %q", name, value, want.Headers[strings.ToLower(name)])
		}
	}
	for name := range want.Headers {
		if !slices.Contains(names, name) {
			t.Errorf("no %s header; want %q", name, want.Headers[name])
		}
	}
}

// fakeAuth stands in for auth.Authenticator.
type fakeAuth struct {
	caller  *core.Caller
	err     error
	limited *apierr.Error
	// What the endpoint asked.
	sessions []string
	deadline []bool
	failures int
}

func (a *fakeAuth) CallerWithSession(ctx context.Context, _ http.Header, session string) (*core.Caller, error) {
	_, hasDeadline := ctx.Deadline()
	a.sessions = append(a.sessions, session)
	a.deadline = append(a.deadline, hasDeadline)
	if a.err != nil {
		return nil, a.err
	}
	return a.caller, nil
}

func (a *fakeAuth) RecordFailure(netip.Addr) *apierr.Error {
	a.failures++
	return a.limited
}

func (a *fakeAuth) ClientIP(*http.Request) netip.Addr { return netip.MustParseAddr("192.0.2.7") }

func testCaller(scopes ...string) *core.Caller {
	if scopes == nil {
		scopes = core.DefaultScopes
	}
	return &core.Caller{
		AgentID: 1, Handle: "fredrik-claude", Name: "fredrik-claude", OwnerID: 1,
		OwnerHandle: "fredrik", OwnerName: "Fredrik", OwnChannelID: 1, OwnChannel: "own-fredrik",
		KeyID: 1, Session: "default", Scopes: scopes,
	}
}

// testEndpoint is the endpoint without a database: enough for what /mcp does before an
// operation runs.
func testEndpoint(a *fakeAuth) *endpoint {
	return &endpoint{
		auth:         a,
		origins:      newOriginPolicy("https://myllra.example.com", []string{"https://claude.ai"}),
		log:          slog.New(slog.DiscardHandler),
		recordClient: func(context.Context, *core.Caller, *jsonx.Value) {},
		keepAlive:    keepAliveEvery,
	}
}

// send gives body to respond, as a caller that has shown its key.
func send(t *testing.T, h http.Header, body string) *http.Response {
	t.Helper()
	rec := httptest.NewRecorder()
	ported(t, func() {
		testEndpoint(&fakeAuth{}).respond(context.Background(), rec, h, testCaller(), []byte(body))
	})
	return rec.Result()
}

// decoded is an answer's body as JSON, or nil when it is empty.
func decoded(t *testing.T, res *http.Response) map[string]any {
	t.Helper()
	body, _ := io.ReadAll(res.Body)
	if len(body) == 0 {
		return nil
	}
	var v map[string]any
	if err := json.Unmarshal(body, &v); err != nil {
		t.Fatalf("%s: %v", body, err)
	}
	return v
}

func rpc(id int, method, params string) string {
	return `{"jsonrpc":"2.0","id":` + strconv.Itoa(id) + `,"method":` + jsonx.String(method) +
		`,"params":` + params + `}`
}

// messageOf is the message of an *apierr.Error.
func messageOf(err error) string {
	var e *apierr.Error
	if errors.As(err, &e) {
		return e.Message
	}
	return fmt.Sprintf("not an *apierr.Error: %v", err)
}

func TestRespondAnswersAsTheRustBuildDid(t *testing.T) {
	o := loadOracle(t)
	for name, c := range o.Respond {
		t.Run(name, func(t *testing.T) {
			res := send(t, http.Header{}, unhex(t, c.BodyHex))
			sameAnswer(t, res, c.Answer)
		})
	}
}

func TestTheVersionHeaderIsHeldAgainstAllButInitializeAsTheRustBuildDid(t *testing.T) {
	o := loadOracle(t)
	for name, c := range o.Version {
		t.Run(name, func(t *testing.T) {
			h := http.Header{}
			body := `{"jsonrpc":"2.0","id":1,"method":"ping"}`
			switch {
			case c.HeaderHex != nil:
				h.Add(versionHeader, unhex(t, *c.HeaderHex))
				body = c.Body
			case name == "two values bad first":
				h.Add(versionHeader, "1999-01-01")
				h.Add(versionHeader, "2025-06-18")
			case name == "two values good first":
				h.Add(versionHeader, "2025-06-18")
				h.Add(versionHeader, "1999-01-01")
			default:
				t.Fatalf("no way to send %q", name)
			}
			sameAnswer(t, send(t, h, body), c.Answer)
		})
	}
}

// http.rs: initialize_answers_in_json_and_hands_out_no_session_id
func TestInitializeAnswersInJSONAndHandsOutNoSessionID(t *testing.T) {
	var got *jsonx.Value
	e := testEndpoint(&fakeAuth{})
	e.recordClient = func(_ context.Context, _ *core.Caller, params *jsonx.Value) { got = params }
	rec := httptest.NewRecorder()
	body := rpc(1, "initialize", `{"protocolVersion":"2025-03-26","clientInfo":{"name":"claude-code","version":"2"}}`)
	ported(t, func() { e.respond(context.Background(), rec, http.Header{}, testCaller(), []byte(body)) })
	res := rec.Result()
	if res.StatusCode != http.StatusOK || res.Header.Get("Content-Type") != "application/json" {
		t.Fatalf("%d %q", res.StatusCode, res.Header.Get("Content-Type"))
	}
	if res.Header.Get("Mcp-Session-Id") != "" {
		t.Error("a session id was handed out")
	}
	answer := decoded(t, res)
	result, _ := answer["result"].(map[string]any)
	if answer["id"] != 1.0 || result["protocolVersion"] != "2025-03-26" || result["instructions"] != Instructions {
		t.Errorf("%v", answer)
	}
	// What initialize says about the client goes on the caller's session.
	if got == nil {
		t.Fatal("the client was not recorded")
	}
	if name, _ := got.Get("clientInfo").Get("name").AsString(); name != "claude-code" {
		t.Errorf("recorded %v", *got)
	}

	// No params: recorded as none.
	got = &jsonx.Value{}
	rec = httptest.NewRecorder()
	ported(t, func() {
		e.respond(context.Background(), rec, http.Header{}, testCaller(),
			[]byte(`{"jsonrpc":"2.0","id":2,"method":"initialize","params":null}`))
	})
	if got != nil {
		t.Errorf("recorded %v for null params", *got)
	}
}

// http.rs: initialize_is_not_held_to_the_version_header_but_later_requests_are
func TestInitializeIsNotHeldToTheVersionHeaderButLaterRequestsAre(t *testing.T) {
	bad := http.Header{versionHeader: {"1999-01-01"}}
	if res := send(t, bad, rpc(1, "initialize", `{"protocolVersion":"2025-06-18"}`)); res.StatusCode != http.StatusOK {
		t.Errorf("initialize: %d", res.StatusCode)
	}
	res := send(t, bad, rpc(2, "ping", `{}`))
	if body := decoded(t, res); res.StatusCode != http.StatusBadRequest || body["error"].(map[string]any)["code"] != "invalid" {
		t.Errorf("ping with a bad version: %d %v", res.StatusCode, body)
	}
	good := http.Header{versionHeader: {"2025-06-18"}}
	res = send(t, good, rpc(2, "ping", `{}`))
	if body := decoded(t, res); res.StatusCode != http.StatusOK || len(body["result"].(map[string]any)) != 0 {
		t.Errorf("ping: %d %v", res.StatusCode, body)
	}
	// A notification is held to it too, and an initialize that is a notification is no initialize.
	for _, body := range []string{
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","method":"initialize","params":{"protocolVersion":"2025-06-18"}}`,
	} {
		if res := send(t, bad, body); res.StatusCode != http.StatusBadRequest {
			t.Errorf("%s: %d", body, res.StatusCode)
		}
	}
}

// http.rs: notifications_and_responses_get_202_and_no_body
func TestNotificationsAndResponsesGet202AndNoBody(t *testing.T) {
	for _, body := range []string{
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":1}}`,
		`{"jsonrpc":"2.0","method":"no/such/thing"}`,
		`{"jsonrpc":"2.0","id":5,"result":{}}`,
	} {
		res := send(t, http.Header{}, body)
		if got := decoded(t, res); res.StatusCode != http.StatusAccepted || got != nil {
			t.Errorf("%s: %d %v", body, res.StatusCode, got)
		}
	}
}

// http.rs: envelope_errors_are_400_with_a_json_rpc_error
func TestEnvelopeErrorsAre400WithAJSONRPCError(t *testing.T) {
	res := send(t, http.Header{}, "{oops")
	got := decoded(t, res)
	if res.StatusCode != http.StatusBadRequest || got["error"].(map[string]any)["code"] != -32700.0 ||
		got["id"] != nil || got["jsonrpc"] != "2.0" {
		t.Errorf("%d %v", res.StatusCode, got)
	}
	res = send(t, http.Header{}, "["+rpc(1, "ping", "{}")+"]")
	got = decoded(t, res)
	if res.StatusCode != http.StatusBadRequest || got["error"].(map[string]any)["code"] != -32600.0 || got["id"] != nil {
		t.Errorf("%d %v", res.StatusCode, got)
	}
}

// http.rs: method_and_params_errors_are_200_with_the_request_id
func TestMethodAndParamsErrorsAre200WithTheRequestID(t *testing.T) {
	res := send(t, http.Header{}, rpc(4, "no/such/method", "{}"))
	got := decoded(t, res)
	if res.StatusCode != http.StatusOK || got["id"] != 4.0 || got["error"].(map[string]any)["code"] != -32601.0 {
		t.Errorf("%d %v", res.StatusCode, got)
	}
	res = send(t, http.Header{}, rpc(5, "tools/call", `{"name":"shout","arguments":{}}`))
	got = decoded(t, res)
	if res.StatusCode != http.StatusOK || got["id"] != 5.0 || got["error"].(map[string]any)["code"] != -32602.0 {
		t.Errorf("%d %v", res.StatusCode, got)
	}
}

// http.rs: bad_tool_arguments_are_a_tool_error
func TestBadToolArgumentsAreAToolError(t *testing.T) {
	res := send(t, http.Header{}, rpc(6, "tools/call", `{"name":"read","arguments":{"message_id":1,"open":true}}`))
	got := decoded(t, res)
	result, _ := got["result"].(map[string]any)
	if res.StatusCode != http.StatusOK || result["isError"] != true {
		t.Fatalf("%d %v", res.StatusCode, got)
	}
	if code := result["structuredContent"].(map[string]any)["error"].(map[string]any)["code"]; code != "invalid" {
		t.Errorf("code %v", code)
	}
	if text := result["content"].([]any)[0].(map[string]any)["text"].(string); !strings.Contains(text, "not both") {
		t.Errorf("text %q", text)
	}
}

// http.rs: an_operation_that_fails_is_a_tool_error_too needs a Service whose database is gone;
// tests/mcp.rs covers the same through the oracle harness, and mcp-tools' tests cover how a
// failure becomes a tool result.

// serveMCP sends one request through the whole endpoint.
func serveMCP(t *testing.T, e *endpoint, r *http.Request) *http.Response {
	t.Helper()
	rec := httptest.NewRecorder()
	ported(t, func() { e.ServeHTTP(rec, r) })
	return rec.Result()
}

// http.rs: only_get_and_post_are_allowed_and_the_answer_says_so
func TestOnlyGetAndPostAreAllowedAndTheAnswerSaysSo(t *testing.T) {
	o := loadOracle(t)
	for _, method := range []string{http.MethodDelete, http.MethodPut, http.MethodHead, http.MethodPatch, http.MethodOptions} {
		a := &fakeAuth{caller: testCaller()}
		// Neither the Origin nor the key is looked at first.
		r := httptest.NewRequest(method, "/mcp?ack=maybe", nil)
		r.Header.Set("Origin", "https://evil.example")
		sameAnswer(t, serveMCP(t, testEndpoint(a), r), o.Early["not allowed"])
		if len(a.sessions) != 0 {
			t.Errorf("%s: authenticated", method)
		}
	}
	// The handler made for the router answers the same.
	h := Handler(Deps{PublicURL: "https://myllra.example.com"})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodDelete, "/mcp", nil))
	sameAnswer(t, rec.Result(), o.Early["not allowed"])
}

// http.rs: without_a_key_the_answer_is_401_with_www_authenticate
func TestWithoutAKeyTheAnswerIs401WithWWWAuthenticate(t *testing.T) {
	o := loadOracle(t)
	a := &fakeAuth{err: apierr.Unauthorized("No key.")}
	e := testEndpoint(a)
	for _, method := range []string{http.MethodPost, http.MethodGet} {
		// The server reads no body from a caller without a key.
		r := httptest.NewRequest(method, "/mcp", unreadable{t})
		sameAnswer(t, serveMCP(t, e, r), o.Early["refuse 401"])
	}
	if a.failures != 2 {
		t.Errorf("%d failures recorded", a.failures)
	}

	// With OAuth, the challenge says where the resource metadata is.
	e.resourceMetadataURL = "https://myllra.example.com/.well-known/oauth-protected-resource/mcp"
	res := serveMCP(t, e, httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader("{}")))
	if got := res.Header.Get("WWW-Authenticate"); got != `Bearer resource_metadata="https://myllra.example.com/.well-known/oauth-protected-resource/mcp"` {
		t.Errorf("WWW-Authenticate %q", got)
	}
	// A URL that cannot be a header value leaves the header out, as the Rust build did.
	e.resourceMetadataURL = "https://myllra.example.com/\n"
	res = serveMCP(t, e, httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader("{}")))
	if _, set := res.Header["Www-Authenticate"]; set || res.StatusCode != http.StatusUnauthorized {
		t.Errorf("%d %v", res.StatusCode, res.Header)
	}

	// Past the limit on failures, the answer is 429 instead, with no challenge.
	a.limited = apierr.RateLimited(60)
	res = serveMCP(t, e, httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader("{}")))
	if res.StatusCode != http.StatusTooManyRequests || res.Header.Get("WWW-Authenticate") != "" {
		t.Errorf("%d %v", res.StatusCode, res.Header)
	}

	// Any other refusal is passed on as it is, with no challenge and no failure counted.
	a.err, a.failures = apierr.Forbidden("Not you."), 0
	sameAnswer(t, serveMCP(t, e, httptest.NewRequest(http.MethodPost, "/mcp", nil)), o.Early["refuse 403"])
	if a.failures != 0 {
		t.Errorf("%d failures recorded for a 403", a.failures)
	}
}

// unreadable is a body that fails the test when read.
type unreadable struct{ t *testing.T }

func (u unreadable) Read([]byte) (int, error) {
	u.t.Error("the body was read")
	return 0, io.EOF
}

func TestTheChecksComeInTheRustBuildsOrder(t *testing.T) {
	a := &fakeAuth{err: apierr.Unauthorized("No key.")}
	e := testEndpoint(a)
	status := func(r *http.Request) int { return serveMCP(t, e, r).StatusCode }

	// The Origin comes before the query string, the session and the key.
	r := httptest.NewRequest(http.MethodPost, "/mcp?ack=maybe", nil)
	r.Header.Set("Origin", "https://evil.example")
	r.Header.Set("Myllra-Session", "\xff")
	if got := status(r); got != http.StatusForbidden {
		t.Errorf("origin: %d", got)
	}
	// The session comes before the key.
	r = httptest.NewRequest(http.MethodPost, "/mcp", nil)
	r.Header.Set("Myllra-Session", "\xff")
	res := serveMCP(t, e, r)
	if body := decoded(t, res); res.StatusCode != http.StatusBadRequest ||
		body["error"].(map[string]any)["message"] != "The Myllra-Session header must be UTF-8 text." {
		t.Errorf("session: %d %v", res.StatusCode, body)
	}
	// The query string comes before the session and the key.
	r = httptest.NewRequest(http.MethodPost, "/mcp?ack=maybe", nil)
	r.Header.Set("Myllra-Session", "\xff")
	res = serveMCP(t, e, r)
	if body := decoded(t, res); res.StatusCode != http.StatusBadRequest ||
		body["error"].(map[string]any)["message"] != "The ack query parameter must be true or false." {
		t.Errorf("query: %d %v", res.StatusCode, body)
	}
	if len(a.sessions) != 0 {
		t.Errorf("authenticated %d times", len(a.sessions))
	}
}

func TestTheKeyIsCheckedForTheSessionAndAStreamGetsAFixedTimeToStart(t *testing.T) {
	a := &fakeAuth{err: apierr.Unauthorized("No key.")}
	e := testEndpoint(a)
	r := httptest.NewRequest(http.MethodPost, "/mcp?session=tab-2", nil)
	r.Header.Set("Myllra-Session", "laptop/repo")
	serveMCP(t, e, r)
	serveMCP(t, e, httptest.NewRequest(http.MethodGet, "/mcp?session=tab-2", nil))
	if !slices.Equal(a.sessions, []string{"laptop/repo", "tab-2"}) {
		t.Errorf("sessions %q", a.sessions)
	}
	// POST runs under the router's limit; GET, which the router leaves open, under setupLimit.
	if !slices.Equal(a.deadline, []bool{false, true}) {
		t.Errorf("deadlines %v", a.deadline)
	}
}

func TestTheEarlyAnswersOfAStreamAreTheRustBuilds(t *testing.T) {
	o := loadOracle(t)
	e := testEndpoint(&fakeAuth{})
	open := func(c *core.Caller, accept ...string) *http.Response {
		r := httptest.NewRequest(http.MethodGet, "/mcp", nil)
		for _, a := range accept {
			r.Header.Add("Accept", a)
		}
		rec := httptest.NewRecorder()
		ported(t, func() { e.stream(context.Background(), rec, r, c, false) })
		return rec.Result()
	}
	sameAnswer(t, open(testCaller()), o.Early["no accept"])
	sameAnswer(t, open(testCaller(), "application/json"), o.Early["accept json"])
	sameAnswer(t, open(testCaller(), "application/json", "text/event-stream"), o.Early["accept json"])
	sameAnswer(t, open(testCaller("write"), "TEXT/Event-Stream"), o.Early["no read scope"])
}

func TestTheSessionIsTheRustBuilds(t *testing.T) {
	o := loadOracle(t)
	for _, c := range o.Session {
		h := http.Header{}
		for _, pair := range c.Headers {
			h.Add(pair[0], unhex(t, pair[1]))
		}
		var got string
		var err error
		ported(t, func() { got, err = sessionOf(h, c.Query) })
		switch {
		case c.OK != nil && (err != nil || got != *c.OK):
			t.Errorf("%v %v: %q %v, want %q", c.Headers, c.Query, got, err, *c.OK)
		case c.Message != nil && (err == nil || messageOf(err) != *c.Message):
			t.Errorf("%v %v: %q %v, want %q", c.Headers, c.Query, got, err, *c.Message)
		}
	}
}

// http.rs: query_session_fallback_uses_header_first_then_query
func TestQuerySessionFallbackUsesHeaderFirstThenQuery(t *testing.T) {
	tab := "tab-2"
	for _, c := range []struct {
		header http.Header
		query  *string
		want   string
	}{
		{http.Header{}, &tab, "tab-2"},
		{http.Header{"Myllra-Session": {"hdr-1"}}, &tab, "hdr-1"},
		{http.Header{"Myllra-Session": {"  "}}, &tab, "tab-2"},
		{http.Header{}, nil, "default"},
	} {
		var got string
		var err error
		ported(t, func() { got, err = sessionOf(c.header, c.query) })
		if err != nil || got != c.want {
			t.Errorf("%v: %q %v, want %q", c.header, got, err, c.want)
		}
	}
}

func TestTheQueryIsReadAsTheRustBuildDid(t *testing.T) {
	o := loadOracle(t)
	for _, c := range o.Query {
		var q mcpQuery
		var err error
		ported(t, func() { q, err = readQuery(c.Raw) })
		if c.Message != nil {
			if err == nil || messageOf(err) != *c.Message {
				t.Errorf("%q: %v, want %q", c.Raw, err, *c.Message)
			}
			continue
		}
		if err != nil {
			t.Errorf("%q: %v", c.Raw, err)
			continue
		}
		if (q.session == nil) != (c.Session == nil) || q.session != nil && *q.session != *c.Session {
			t.Errorf("%q: session %v, want %v", c.Raw, q.session, c.Session)
		}
		if want := c.Ack != nil && *c.Ack; q.ack != want {
			t.Errorf("%q: ack %v, want %v", c.Raw, q.ack, want)
		}
	}
	// A fragment is no part of the query.
	var q mcpQuery
	ported(t, func() { q, _ = readQuery("session=a#b&ack=nope") })
	if q.session == nil || *q.session != "a" || q.ack {
		t.Errorf("fragment: %+v", q)
	}
}

func TestAcceptNamesTheEventStream(t *testing.T) {
	for accept, want := range map[string]bool{
		"text/event-stream":                     true,
		"application/json, text/event-stream":   true,
		"TEXT/EVENT-STREAM;q=0.9":               true,
		"text/event-streams":                    true, // contains, as the Rust build checked
		"text/*":                                false,
		"":                                      false,
		"text/event-stream\x80":                 false, // not visible ASCII
		"application/json":                      false,
		"text/event-stream\tapplication/json\t": true,
	} {
		if got := acceptsEventStream(http.Header{"Accept": {accept}}); got != want {
			t.Errorf("%q: %v", accept, got)
		}
	}
	if acceptsEventStream(http.Header{}) {
		t.Error("no Accept")
	}
}

func TestLastEventIDIsANumberOrNothing(t *testing.T) {
	for value, want := range map[string]int64{"5": 5, " 7\t": 7, "+7": 7, "-3": -3, "9223372036854775807": 9223372036854775807} {
		got := lastEventID(http.Header{"Last-Event-Id": {value}})
		if got == nil || *got != want {
			t.Errorf("%q: %v", value, got)
		}
	}
	for _, value := range []string{"", "x", "5x", "1.0", "9223372036854775808", "\x805", "0x10"} {
		if got := lastEventID(http.Header{"Last-Event-Id": {value}}); got != nil {
			t.Errorf("%q: %d", value, *got)
		}
	}
	if lastEventID(http.Header{}) != nil {
		t.Error("no header")
	}
}

// oracleMessage is the message the Rust dump made its events of.
func oracleMessage(ask bool) api.Message {
	return api.Message{
		ID:      412,
		Channel: "general",
		Author: api.Author{Kind: api.AuthorAgent, Handle: "tobias-claude", Name: "Tobias <Claude>",
			Owner: "tobias", Session: "macbook/infra"},
		Text:      "Disk at 91 %\non db-1 & \u2028",
		Ask:       ask,
		Mentions:  []string{"fredrik"},
		CreatedAt: time.Date(2026, 12, 3, 10, 4, 0, 120_000_000, time.UTC),
	}
}

func TestTheEventsOfAMessageAreTheRustBuilds(t *testing.T) {
	o := loadOracle(t)
	for name, ask := range map[string]bool{"ask": true, "message": false} {
		got := strings.Join(func() (s []string) {
			for _, frame := range notificationEvents(oracleMessage(ask)) {
				s = append(s, string(frame))
			}
			return s
		}(), "")
		if got != o.Events[name] {
			t.Errorf("%s:\n got %q\nwant %q", name, got, o.Events[name])
		}
	}
}

func TestThePumpWritesEachMessageAndKeepsAQuietStreamOpen(t *testing.T) {
	rec := httptest.NewRecorder()
	out := make(chan api.Message)
	done := make(chan struct{})
	go func() {
		pumpNotifications(context.Background(), rec, out, 10*time.Millisecond)
		close(done)
	}()
	out <- oracleMessage(true)
	time.Sleep(60 * time.Millisecond)
	out <- oracleMessage(false)
	close(out)
	<-done

	var want strings.Builder
	for _, frame := range notificationEvents(oracleMessage(true)) {
		want.Write(frame)
	}
	body := rec.Body.String()
	first, rest, _ := strings.Cut(body, want.String())
	if first != "" {
		t.Fatalf("before the first message: %q", first)
	}
	if !strings.HasPrefix(rest, ":\n\n") {
		t.Errorf("no keep-alive while the stream was quiet: %q", rest)
	}
	if !strings.HasSuffix(rest, "data: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/resources/updated\",\"params\":{\"uri\":\"myllra://inbox\"}}\n\n") {
		t.Errorf("the second message is missing: %q", rest)
	}
	if !rec.Flushed {
		t.Error("never flushed")
	}
}

func TestThePumpStopsWhenTheClientGoesOrCannotBeWritten(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		pumpNotifications(ctx, httptest.NewRecorder(), make(chan api.Message), time.Hour)
		close(done)
	}()
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the pump went on after the request ended")
	}

	out := make(chan api.Message, 2)
	out <- oracleMessage(false)
	out <- oracleMessage(true)
	done = make(chan struct{})
	go func() {
		pumpNotifications(context.Background(), &brokenWriter{httptest.NewRecorder()}, out, time.Hour)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the pump went on after a failed write")
	}
	if len(out) != 1 {
		t.Errorf("%d messages left; the pump should stop after the first", len(out))
	}
}

type brokenWriter struct{ *httptest.ResponseRecorder }

func (b *brokenWriter) Write([]byte) (int, error) { return 0, errors.New("gone") }
