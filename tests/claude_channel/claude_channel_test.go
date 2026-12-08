// Package claudechannel is tests/claude_channel.rs: myllra claude-channel against a real
// server: the MCP handshake over standard input and output, one channel notice per batch that
// never holds the text, nothing acked, and no notice twice for one message when the stream comes
// back.
package claudechannel

import (
	"bufio"
	"io"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/srcfl/myllra/internal/jsonx"
	"github.com/srcfl/myllra/internal/testkit"
)

func TestMain(m *testing.M) { testkit.Main(m) }

const (
	session = "laptop/wake"
	soon    = 15 * time.Second
)

// channel is the binary running as Claude Code would start it, with an empty environment but
// for the server, the key and the session. Its standard output is read on a goroutine of its
// own, so the test never blocks on it.
type channel struct {
	t     *testing.T
	child *testkit.Spawned
	lines chan string
}

func startChannel(t *testing.T, url, key string) *channel {
	t.Helper()
	child := testkit.Myllra(t, testkit.Home(t)).
		Env("MYLLRA_URL", url).
		Env("MYLLRA_KEY", key).
		Env("MYLLRA_SESSION", session).
		Args("claude-channel").
		OpenStdin().
		Spawn()
	lines := make(chan string)
	ended := make(chan struct{})
	t.Cleanup(func() { close(ended) })
	go func() {
		defer close(lines)
		read := bufio.NewScanner(child.Stdout)
		for read.Scan() {
			select {
			case lines <- read.Text():
			case <-ended:
				return
			}
		}
	}()
	// Nobody reads what it says on standard error, as Rust's harness sent it to /dev/null; it
	// still must never fill the pipe and stall the binary.
	go func() { _, _ = io.Copy(io.Discard, child.Stderr) }()
	return &channel{t: t, child: child, lines: lines}
}

// send writes one JSON-RPC message as a line, with its keys sorted as serde_json writes a Value.
func (c *channel) send(message map[string]any) {
	c.t.Helper()
	line, err := jsonx.MarshalSorted(message)
	if err != nil {
		c.t.Fatal(err)
	}
	if _, err := c.child.Stdin.Write(append(line, '\n')); err != nil {
		c.t.Fatalf("write to the channel's standard input: %v", err)
	}
}

// next is the next line on standard output, as JSON; ok is false when nothing comes within
// within.
func (c *channel) next(within time.Duration) (line string, value jsonx.Value, ok bool) {
	c.t.Helper()
	select {
	case line, open := <-c.lines:
		if !open {
			return "", jsonx.Value{}, false
		}
		value, err := jsonx.Parse([]byte(line))
		if err != nil {
			c.t.Fatalf("each line is JSON: %v: %s", err, line)
		}
		return line, value, true
	case <-time.After(within):
		return "", jsonx.Value{}, false
	}
}

// expect is next, which must come.
func (c *channel) expect(what string) (string, jsonx.Value) {
	c.t.Helper()
	line, value, ok := c.next(soon)
	if !ok {
		c.t.Fatalf("expected %s within %v", what, soon)
	}
	return line, value
}

// close closes standard input and gives the exit status.
func (c *channel) close(within time.Duration) int {
	c.t.Helper()
	_ = c.child.Stdin.Close()
	return c.child.Wait(within)
}

// expectJSON fails t unless got is the same JSON as want, as serde_json::Value compares them.
func expectJSON(t *testing.T, got jsonx.Value, want string) {
	t.Helper()
	w, err := jsonx.Parse([]byte(want))
	if err != nil {
		t.Fatalf("the expected JSON %s: %v", want, err)
	}
	if got.String() != w.String() {
		t.Fatalf("got %s, expected %s", got, w)
	}
}

func TestAChannelTellsOfNewMessagesWithoutTheirTextAndAcksNone(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	srv.CreatePerson(t, "fredrik")
	srv.CreateAgent(t, "fredrik-a", "fredrik")
	key := srv.CreateKey(t, "fredrik-a")
	me := srv.Agent(key).Session(session)
	tobias := srv.PersonWithAgent(t, "tobias", "tobias-a")
	tobias.CreateChannel(t, "ops")
	// The session's cursor, as its first wait makes it: what comes later is for it.
	me.StartCursor(t)

	ch := startChannel(t, srv.URL, key)
	ch.send(map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "initialize",
		"params": map[string]any{
			"protocolVersion": "2026-07-28",
			"capabilities":    map[string]any{},
			"clientInfo":      map[string]any{"name": "test", "version": "1"},
		},
	})
	_, init := ch.expect("an answer to initialize")
	expectJSON(t, init.Get("id"), `1`)
	expectJSON(t, init.Get("result").Get("protocolVersion"), `"2025-11-25"`)
	expectJSON(t, init.Get("result").Get("capabilities").Get("experimental").Get("claude/channel"), `{}`)
	ch.send(map[string]any{"jsonrpc": "2.0", "method": "notifications/initialized"})
	ch.send(map[string]any{"jsonrpc": "2.0", "id": 2, "method": "tools/list"})
	_, tools := ch.expect("an answer to tools/list")
	expectJSON(t, tools, `{"jsonrpc": "2.0", "id": 2, "result": {"tools": []}}`)

	first := tobias.Ask(t, "ops", "@fredrik-a SECRET-ONE please look at the build")
	line, notice := ch.expect("a channel notice")
	if strings.Contains(line, "SECRET") {
		t.Fatalf("the notice holds the text: %s", line)
	}
	expectJSON(t, notice.Get("method"), `"notifications/claude/channel"`)
	if members, _ := notice.AsObject(); members == nil {
		t.Fatalf("the notice is no object: %s", line)
	} else if _, has := members["id"]; has {
		t.Fatalf("a notice is a notification, without an id: %s", line)
	}
	meta := notice.Get("params").Get("meta")
	expectJSON(t, meta.Get("count"), `"1"`)
	expectJSON(t, meta.Get("authors"), `"tobias-a"`)
	expectJSON(t, meta.Get("channels"), `"ops"`)
	expectJSON(t, meta.Get("ids"), jsonx.String(strconv.FormatInt(first.ID, 10)))
	content, _ := notice.Get("params").Get("content").AsString()
	if !strings.Contains(content, "from tobias-a in #ops") {
		t.Fatalf("the notice does not say who wrote where: %q", content)
	}

	// The stream drops and comes back. It starts again at the cursor, which still stands before
	// the first message, and the channel must not tell of it twice.
	srv.Restart(t)
	second := tobias.Ask(t, "ops", "@fredrik-a SECRET-TWO and this")
	line, notice = ch.expect("a second notice")
	if strings.Contains(line, "SECRET") {
		t.Fatalf("the notice holds the text: %s", line)
	}
	expectJSON(t, notice.Get("params").Get("meta").Get("ids"), jsonx.String(strconv.FormatInt(second.ID, 10)))
	expectJSON(t, notice.Get("params").Get("meta").Get("count"), `"1"`)
	if line, _, ok := ch.next(2 * time.Second); ok {
		t.Fatalf("no more notices, got %s", line)
	}

	// Nothing was acked: the session's own wait still gets both.
	waited := me.Wait(t, "timeout=1")
	var ids []int64
	for _, m := range waited.Messages {
		ids = append(ids, m.ID)
	}
	if !slices.Equal(ids, []int64{first.ID, second.ID}) {
		t.Fatalf("the wait brought %v, expected %d and %d", ids, first.ID, second.ID)
	}
	if !strings.Contains(waited.Messages[0].Text, "SECRET-ONE") {
		t.Fatal("the first message lost its text")
	}

	// The end of standard input ends the server.
	if code := ch.close(soon); code != 0 {
		t.Fatalf("the channel exited %d at the end of its input", code)
	}
}
