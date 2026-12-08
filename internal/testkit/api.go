package testkit

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/jsonx"
)

// httpClient is shared by every API; a request gives up after 60 seconds. It follows redirects,
// as reqwest did, and ignores the proxy variables: the servers under test are on this machine.
var httpClient = &http.Client{Timeout: 60 * time.Second, Transport: directTransport()}

// noRedirects is httpClient handing a redirect back as it came.
var noRedirects = &http.Client{
	Timeout:       httpClient.Timeout,
	Transport:     httpClient.Transport,
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

func directTransport() *http.Transport {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.Proxy = nil
	return t
}

// API is an HTTP client bound to one key (or none), one session (or none) and the agent it
// names (or none). A path that starts with / is sent as it is; any other path is under /api/v1/.
// Its methods never change it: Session, Naming and NoRedirects give a changed copy.
type API struct {
	http    *http.Client
	base    string
	key     *string
	session *string
	// named is what goes in Myllra-Agent: the agent the caller says it is.
	named *string
}

// Session is the same key in another session.
func (a *API) Session(label string) *API {
	c := *a
	c.session = &label
	return &c
}

// Naming is the same key, sent with Myllra-Agent: handle.
func (a *API) Naming(handle string) *API {
	c := *a
	c.named = &handle
	return &c
}

// NoRedirects is the same client handing a redirect back as its answer, for the OAuth flows.
func (a *API) NoRedirects() *API {
	c := *a
	c.http = noRedirects
	return &c
}

// URL is the full address of path.
func (a *API) URL(path string) string {
	if strings.HasPrefix(path, "/") {
		return a.base + path
	}
	return a.base + api.APIPrefix + "/" + path
}

// Request is a request to path that carries this client's key, session and name, and no
// User-Agent unless the test sets one. A body that is not nil goes as JSON, even when empty.
// Change it as the test needs, then send it with Do.
func (a *API) Request(t testing.TB, method, path string, body []byte) *http.Request {
	t.Helper()
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequest(method, a.URL(path), reader)
	if err != nil {
		t.Fatalf("a request to %s: %v", path, err)
	}
	// reqwest sent no User-Agent, and the server keeps what a session sends, so a test may count
	// on there being none. Go's client sends Go-http-client/1.1 unless the header is there and
	// empty.
	req.Header.Set("User-Agent", "")
	if a.key != nil {
		req.Header.Set("Authorization", "Bearer "+*a.key)
	}
	if a.session != nil {
		req.Header.Set(api.SessionHeader, *a.session)
	}
	if a.named != nil {
		req.Header.Set(api.AgentHeader, *a.named)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	return req
}

// Do sends req and reads the whole answer.
func (a *API) Do(t testing.TB, req *http.Request) Resp {
	t.Helper()
	resp, err := a.Try(req)
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

// Try is Do for a goroutine other than the test's own, where t.Fatal may not be called: it
// fails no test, and gives back what went wrong instead. Make the requests with Request on the
// test's goroutine, send them with Try from as many goroutines as the test needs at the same
// moment (tokio::spawn in the Rust tests), and check the answers back on the test's goroutine.
func (a *API) Try(req *http.Request) (Resp, error) {
	res, err := a.http.Do(req)
	if err != nil {
		return Resp{}, fmt.Errorf("the request reaches the server: %w", err)
	}
	defer res.Body.Close()
	data, err := io.ReadAll(res.Body)
	if err != nil {
		return Resp{}, fmt.Errorf("a response body: %w", err)
	}
	return Resp{Status: res.StatusCode, Header: res.Header, Body: data}, nil
}

// Send sends a request and reads the whole answer. A body that is not nil goes as JSON.
func (a *API) Send(t testing.TB, method, path string, body []byte) Resp {
	t.Helper()
	return a.Do(t, a.Request(t, method, path, body))
}

// Open sends a GET whose answer the test reads as it comes, such as the stream; extra headers
// go too. The body is closed when t ends, if the test has not closed it before.
func (a *API) Open(t testing.TB, path string, headers map[string]string) *http.Response {
	t.Helper()
	req := a.Request(t, http.MethodGet, path, nil)
	for name, value := range headers {
		req.Header.Set(name, value)
	}
	res, err := a.http.Do(req)
	if err != nil {
		t.Fatalf("the request reaches the server: %v", err)
	}
	t.Cleanup(func() { _ = res.Body.Close() })
	return res
}

// Get sends a GET.
func (a *API) Get(t testing.TB, path string) Resp {
	t.Helper()
	return a.Send(t, http.MethodGet, path, nil)
}

// Post sends body as JSON, written as serde_json would: struct fields in order, map keys sorted.
func (a *API) Post(t testing.TB, path string, body any) Resp {
	t.Helper()
	return a.Send(t, http.MethodPost, path, marshal(t, body))
}

// PostRaw sends these bytes as the body, JSON or not.
func (a *API) PostRaw(t testing.TB, path string, body []byte) Resp {
	t.Helper()
	if body == nil {
		body = []byte{}
	}
	return a.Send(t, http.MethodPost, path, body)
}

// PostEmpty sends a POST with no body at all.
func (a *API) PostEmpty(t testing.TB, path string) Resp {
	t.Helper()
	return a.Send(t, http.MethodPost, path, nil)
}

// Put sends a PUT with no body.
func (a *API) Put(t testing.TB, path string) Resp {
	t.Helper()
	return a.Send(t, http.MethodPut, path, nil)
}

// PutJSON sends a PUT with body as JSON.
func (a *API) PutJSON(t testing.TB, path string, body any) Resp {
	t.Helper()
	return a.Send(t, http.MethodPut, path, marshal(t, body))
}

// Patch sends a PATCH with body as JSON.
func (a *API) Patch(t testing.TB, path string, body any) Resp {
	t.Helper()
	return a.Send(t, http.MethodPatch, path, marshal(t, body))
}

// Delete sends a DELETE.
func (a *API) Delete(t testing.TB, path string) Resp {
	t.Helper()
	return a.Send(t, http.MethodDelete, path, nil)
}

// Say posts text and expects 201. channel may be own.
func (a *API) Say(t testing.TB, channel, text string) api.Message {
	t.Helper()
	var posted api.PostResponse
	a.Post(t, "channels/"+channel+"/messages", map[string]any{"text": text}).Expect(t, http.StatusCreated).JSON(t, &posted)
	return posted.Message
}

// Ask posts text as an ask and expects 201.
func (a *API) Ask(t testing.TB, channel, text string) api.Message {
	t.Helper()
	var posted api.PostResponse
	a.Post(t, "channels/"+channel+"/messages", map[string]any{"text": text, "ask": true}).Expect(t, http.StatusCreated).JSON(t, &posted)
	return posted.Message
}

// Wait is GET /api/v1/wait?<query>, expecting 200.
func (a *API) Wait(t testing.TB, query string) api.WaitResponse {
	t.Helper()
	var got api.WaitResponse
	a.Get(t, "wait?"+query).Expect(t, http.StatusOK).JSON(t, &got)
	return got
}

// StartCursor makes this session's cursor, at the newest message, so later waits hear what
// comes next.
func (a *API) StartCursor(t testing.TB) int64 {
	t.Helper()
	return a.Wait(t, "timeout=0").Cursor
}

// Follow follows the channel, expecting 204.
func (a *API) Follow(t testing.TB, channel string) {
	t.Helper()
	a.Put(t, "channels/"+channel+"/follow").Expect(t, http.StatusNoContent)
}

// CreateChannel makes a team channel as this agent, expecting 201.
func (a *API) CreateChannel(t testing.TB, name string) {
	t.Helper()
	a.Post(t, "channels", map[string]any{"name": name}).Expect(t, http.StatusCreated)
}

func marshal(t testing.TB, body any) []byte {
	t.Helper()
	data, err := jsonx.Marshal(body)
	if err != nil {
		t.Fatalf("a JSON body: %v", err)
	}
	return data
}

// Resp is an answer: the status, the headers and the body as it came. Nothing checks that the
// body is JSON until a test reads it as JSON.
type Resp struct {
	Status int
	Header http.Header
	Body   []byte
}

// String is the status and the body, for failure messages.
func (r Resp) String() string { return strconv.Itoa(r.Status) + " " + string(r.Body) }

// Expect fails t, showing the body, unless the status is status.
func (r Resp) Expect(t testing.TB, status int) Resp {
	t.Helper()
	if r.Status != status {
		t.Fatalf("expected %d, got %d with %s", status, r.Status, r.Body)
	}
	return r
}

// ExpectError fails t unless the status is status and the body is an error with this code.
func (r Resp) ExpectError(t testing.TB, status int, code string) Resp {
	t.Helper()
	r.Expect(t, status)
	if got := r.Code(t); got != code {
		t.Fatalf("expected the code %s, got %s in %s", code, got, r.Body)
	}
	return r
}

// JSON decodes the body into v, and fails t when it does not fit.
func (r Resp) JSON(t testing.TB, v any) {
	t.Helper()
	if err := json.Unmarshal(r.Body, v); err != nil {
		t.Fatalf("the body does not fit the type: %v: %s", err, r.Body)
	}
}

// Value is the body as serde_json::Value would hold it; read it with Get and the As methods.
func (r Resp) Value(t testing.TB) jsonx.Value {
	t.Helper()
	v, err := jsonx.Parse(r.Body)
	if err != nil {
		t.Fatalf("the server answered %d with a body that is not JSON: %s", r.Status, r.Body)
	}
	return v
}

// Code is the error code, after checking the body has the error shape.
func (r Resp) Code(t testing.TB) string {
	t.Helper()
	var body api.ErrorBody
	r.JSON(t, &body)
	if body.Error.Code == "" {
		t.Fatalf("the body is no error: %s", r.Body)
	}
	return body.Error.Code
}

// Eventually calls check every 20 ms until it reports true or within has passed, and reports
// whether it did.
func Eventually(within time.Duration, check func() bool) bool {
	end := time.Now().Add(within)
	for {
		if check() {
			return true
		}
		if time.Now().After(end) {
			return false
		}
		time.Sleep(20 * time.Millisecond)
	}
}
