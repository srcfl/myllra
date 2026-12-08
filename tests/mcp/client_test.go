package mcp_test

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/jsonx"
	"github.com/srcfl/myllra/internal/testkit"
)

// obj is a JSON object to send, written as json! wrote it: keys sorted.
type obj = map[string]any

// client is an MCP client: one key (or none), and the headers it sends with every message. It is
// a testkit.API underneath, so the key and the server's address come from there.
type client struct {
	api     *testkit.API
	path    string
	headers [][2]string
}

func anon(srv *testkit.Server) *client { return &client{api: srv.Anon(), path: "/mcp"} }

func newClient(srv *testkit.Server, key string) *client {
	return &client{api: srv.Agent(key), path: "/mcp"}
}

// with is the same client, also sending this header.
func (c *client) with(name, value string) *client {
	next := *c
	next.headers = append(slices.Clone(c.headers), [2]string{name, value})
	return &next
}

// at is the same client, sending to another path of the server, such as /mcp?session=x.
func (c *client) at(path string) *client {
	next := *c
	next.path = path
	return &next
}

// request is a request to /mcp with this client's key and headers. A body that is not nil goes
// as JSON.
func (c *client) request(t *testing.T, method string, body []byte) *http.Request {
	t.Helper()
	req := c.api.Request(t, method, c.path, body)
	req.Header.Set("Accept", "application/json, text/event-stream")
	for _, h := range c.headers {
		req.Header.Add(h[0], h[1])
	}
	return req
}

// reply is an HTTP answer from /mcp; body is null when there is none.
type reply struct {
	status int
	header http.Header
	body   jsonx.Value
}

// replyOf reads an answer of /mcp, whose body must be JSON or nothing.
func replyOf(t *testing.T, r testkit.Resp) reply {
	t.Helper()
	got := reply{status: r.Status, header: r.Header}
	if len(r.Body) > 0 {
		got.body = r.Value(t)
	}
	return got
}

func (c *client) send(t *testing.T, method string, body []byte) reply {
	t.Helper()
	return replyOf(t, c.api.Do(t, c.request(t, method, body)))
}

func (c *client) postRaw(t *testing.T, body string) reply {
	t.Helper()
	return c.send(t, http.MethodPost, []byte(body))
}

func (c *client) postJSON(t *testing.T, body any) reply {
	t.Helper()
	return c.send(t, http.MethodPost, jsonx.MustMarshal(body))
}

// rpc is a JSON-RPC request with id 1.
func rpc(method string, params any) obj {
	return obj{"jsonrpc": "2.0", "id": 1, "method": method, "params": params}
}

// call sends a JSON-RPC request with id 1; it expects 200 and gives the whole JSON-RPC answer.
func (c *client) call(t *testing.T, method string, params any) jsonx.Value {
	t.Helper()
	return answer(t, method, c.postJSON(t, rpc(method, params)))
}

func answer(t *testing.T, method string, r reply) jsonx.Value {
	t.Helper()
	if r.status != http.StatusOK {
		t.Fatalf("%s: %d %s", method, r.status, r.body)
	}
	if ct := r.header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Fatalf("%s: Content-Type %q", method, ct)
	}
	eq(t, method, r.body.Get("jsonrpc"), "2.0")
	eq(t, method, r.body.Get("id"), 1)
	return r.body
}

// tool is tools/call, giving the tool result. It checks that the text and structuredContent
// agree.
func (c *client) tool(t *testing.T, name string, args any) jsonx.Value {
	t.Helper()
	return toolResult(t, name, c.call(t, "tools/call", obj{"name": name, "arguments": args}))
}

func toolResult(t *testing.T, name string, answer jsonx.Value) jsonx.Value {
	t.Helper()
	result := answer.Get("result")
	if _, ok := result.AsObject(); !ok {
		t.Fatalf("%s: %s", name, answer)
	}
	eq(t, name, item(result.Get("content"), 0).Get("type"), "text")
	text := textOf(t, result)
	if isFalse(result.Get("isError")) {
		reread, err := jsonx.Parse([]byte(text))
		if err != nil {
			t.Fatalf("%s: the text is no JSON: %v: %s", name, err, text)
		}
		eq(t, name, reread, result.Get("structuredContent"))
	}
	return result
}

// ok is a tool call that must succeed; it gives the structuredContent.
func (c *client) ok(t *testing.T, name string, args any) jsonx.Value {
	t.Helper()
	return okResult(t, name, args, c.tool(t, name, args))
}

func okResult(t *testing.T, name string, args any, result jsonx.Value) jsonx.Value {
	t.Helper()
	if !isFalse(result.Get("isError")) {
		t.Fatalf("%s %s: %s", name, jsonx.MustMarshal(args), result)
	}
	return result.Get("structuredContent")
}

// fails is a tool call that must fail with this error code; it gives the whole tool result.
func (c *client) fails(t *testing.T, name string, args any, code string) jsonx.Value {
	t.Helper()
	result := c.tool(t, name, args)
	what := fmt.Sprintf("%s %s: %s", name, jsonx.MustMarshal(args), result)
	eq(t, what, result.Get("isError"), true)
	eq(t, what, result.Get("structuredContent").Get("error").Get("code"), code)
	if text := textOf(t, result); !strings.HasPrefix(text, code+": ") {
		t.Fatalf("%s: the text does not start with the code: %s", name, text)
	}
	return result
}

// okLater sends a tool call that must succeed on a goroutine of its own, as a client does that
// holds a wait while the test goes on. The func it gives waits up to within for the answer, on
// the test's goroutine, and gives the structuredContent as ok does.
func (c *client) okLater(t *testing.T, name string, args any) func(within time.Duration) jsonx.Value {
	t.Helper()
	req := c.request(t, http.MethodPost, jsonx.MustMarshal(rpc("tools/call", obj{"name": name, "arguments": args})))
	type sent struct {
		resp testkit.Resp
		err  error
	}
	done := make(chan sent, 1)
	go func() {
		res, err := heldClient.Do(req)
		if err != nil {
			done <- sent{err: err}
			return
		}
		defer res.Body.Close()
		body, err := io.ReadAll(res.Body)
		done <- sent{testkit.Resp{Status: res.StatusCode, Header: res.Header, Body: body}, err}
	}()
	return func(within time.Duration) jsonx.Value {
		t.Helper()
		select {
		case got := <-done:
			if got.err != nil {
				t.Fatalf("%s: the call reaches the server and is answered: %v", name, got.err)
			}
			return okResult(t, name, args, toolResult(t, name, answer(t, "tools/call", replyOf(t, got.resp))))
		case <-time.After(within):
			t.Fatalf("%s: no answer within %v", name, within)
			return jsonx.Value{}
		}
	}
}

// heldClient sends the calls of okLater. The servers under test are on this machine, so it
// needs no proxy.
var heldClient = &http.Client{Timeout: time.Minute, Transport: &http.Transport{}}

// ---- reading JSON ---------------------------------------------------------------------------

// eq fails t unless got is the JSON want stands for, as serde_json::Value compares.
func eq(t *testing.T, what string, got jsonx.Value, want any) {
	t.Helper()
	w, err := jsonx.ValueOf(want)
	if err != nil {
		t.Fatalf("%s: %v", what, err)
	}
	if got.String() != w.String() {
		t.Fatalf("%s: got %s, want %s", what, got, w)
	}
}

// same fails t unless got and want are equal as the api types compare: field by field, which is
// what their JSON shows.
func same(t *testing.T, what string, got, want any) {
	t.Helper()
	g, w := jsonx.MustMarshal(got), jsonx.MustMarshal(want)
	if string(g) != string(w) {
		t.Fatalf("%s:\n got %s\nwant %s", what, g, w)
	}
}

// of reads a Value into a type, as serde_json::from_value does.
func of[T any](t *testing.T, v jsonx.Value) T {
	t.Helper()
	var x T
	if err := json.Unmarshal([]byte(v.String()), &x); err != nil {
		t.Fatalf("the value does not fit the type: %v: %s", err, v)
	}
	return x
}

func isFalse(v jsonx.Value) bool {
	b, ok := v.AsBool()
	return ok && !b
}

// item is the i-th item of an array, or null.
func item(v jsonx.Value, i int) jsonx.Value {
	if items, ok := v.AsArray(); ok && i < len(items) {
		return items[i]
	}
	return jsonx.Null()
}

func array(t *testing.T, v jsonx.Value) []jsonx.Value {
	t.Helper()
	items, ok := v.AsArray()
	if !ok {
		t.Fatalf("no array: %s", v)
	}
	return items
}

func str(t *testing.T, v jsonx.Value) string {
	t.Helper()
	s, ok := v.AsString()
	if !ok {
		t.Fatalf("no string: %s", v)
	}
	return s
}

// has reports whether v is an object with this key, null or not.
func has(v jsonx.Value, key string) bool {
	m, _ := v.AsObject()
	_, ok := m[key]
	return ok
}

// textOf is the text of a tool result.
func textOf(t *testing.T, result jsonx.Value) string {
	t.Helper()
	return str(t, item(result.Get("content"), 0).Get("text"))
}

func ids(messages []api.Message) []int64 {
	out := make([]int64, 0, len(messages))
	for _, m := range messages {
		out = append(out, m.ID)
	}
	return out
}

// expectIDs fails t unless the messages are these, in order.
func expectIDs(t *testing.T, what string, messages []api.Message, want ...int64) {
	t.Helper()
	if got := ids(messages); !slices.Equal(got, want) {
		t.Fatalf("%s: messages %v, want %v", what, got, want)
	}
}
