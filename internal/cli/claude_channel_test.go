package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/client"
	"github.com/srcfl/myllra/internal/jsonx"
	"github.com/srcfl/myllra/internal/render"
	"github.com/srcfl/myllra/internal/version"
)

// channelGold is testdata/claude_channel_gold.json: what the Rust build's own functions, copied
// verbatim into a small program, answered for the same lines and wrote for the same batches.
type channelGold struct {
	Answers  [][3]json.RawMessage `json:"answers"`
	Notice1  string               `json:"notice1"`
	Notice3  string               `json:"notice3"`
	Notice11 string               `json:"notice11"`
}

func readChannelGold(t *testing.T) channelGold {
	t.Helper()
	raw, err := os.ReadFile("testdata/claude_channel_gold.json")
	if err != nil {
		t.Fatal(err)
	}
	var g channelGold
	if err := json.Unmarshal(raw, &g); err != nil {
		t.Fatal(err)
	}
	return g
}

func channelMessage(id int64, channel string, author api.Author, text string) api.Message {
	return api.Message{ID: id, Channel: channel, Author: author, Text: text, Ask: true, CreatedAt: time.Now()}
}

func channelAgent(handle string) api.Author {
	return api.Author{Kind: api.AuthorAgent, Handle: handle, Name: handle, Owner: "tobias", Session: "mac/x"}
}

// replyOf is the reply of a step as a Value, for a look at one field.
func replyOf(t *testing.T, s channelStep) jsonx.Value {
	t.Helper()
	if s.reply == nil {
		t.Fatal("no reply")
	}
	v, err := jsonx.Parse(s.reply)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func TestChannelAnswersAreTheRustBuildsByteForByte(t *testing.T) {
	g := readChannelGold(t)
	if len(g.Answers) < 20 {
		t.Fatalf("%d answers in the gold", len(g.Answers))
	}
	for _, c := range g.Answers {
		var line string
		var reply *string
		var start bool
		if json.Unmarshal(c[0], &line) != nil || json.Unmarshal(c[1], &reply) != nil || json.Unmarshal(c[2], &start) != nil {
			t.Fatalf("%s", c)
		}
		got := channelAnswer(line)
		switch {
		case reply == nil && got.reply != nil:
			t.Errorf("%q: answered %s", line, got.reply)
		case reply != nil && string(got.reply) != *reply:
			t.Errorf("%q:\n got %s\nwant %s", line, got.reply, *reply)
		}
		if got.start != start {
			t.Errorf("%q: start %v", line, got.start)
		}
	}
}

// initialize_declares_the_channel_and_no_newer_revision
func TestInitializeDeclaresTheChannelAndNoNewerRevision(t *testing.T) {
	step := channelAnswer(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"claude-code","version":"2"}}}`)
	if step.start {
		t.Fatal("initialize started following")
	}
	reply := replyOf(t, step)
	if reply.Get("id").String() != "1" {
		t.Fatal(reply)
	}
	result := reply.Get("result")
	if result.Get("protocolVersion").String() != `"2025-06-18"` ||
		result.Get("capabilities").String() != `{"experimental":{"claude/channel":{}}}` ||
		result.Get("serverInfo").String() != `{"name":"myllra-claude-channel","version":"`+version.Version+`"}` {
		t.Fatal(result)
	}
	if text, _ := result.Get("instructions").AsString(); !strings.Contains(text, "wait") {
		t.Fatal(text)
	}

	for _, newer := range []string{"2026-07-28", "2030-01-01", ""} {
		line := `{"jsonrpc":"2.0","id":"a","method":"initialize","params":{"protocolVersion":"` + newer + `"}}`
		reply := replyOf(t, channelAnswer(line))
		if reply.Get("result").Get("protocolVersion").String() != `"2025-11-25"` || reply.Get("id").String() != `"a"` {
			t.Errorf("%s: %s", newer, reply)
		}
	}
}

// ping_and_tools_list_answer_and_other_requests_are_unknown
func TestPingAndToolsListAnswerAndOtherRequestsAreUnknown(t *testing.T) {
	if got := string(channelAnswer(`{"jsonrpc":"2.0","id":2,"method":"ping"}`).reply); got != `{"id":2,"jsonrpc":"2.0","result":{}}` {
		t.Error(got)
	}
	if got := string(channelAnswer(`{"jsonrpc":"2.0","id":3,"method":"tools/list"}`).reply); got != `{"id":3,"jsonrpc":"2.0","result":{"tools":[]}}` {
		t.Error(got)
	}
	other := replyOf(t, channelAnswer(`{"jsonrpc":"2.0","id":4,"method":"server/discover"}`))
	if other.Get("error").Get("code").String() != "-32601" || other.Get("id").String() != "4" {
		t.Error(other)
	}
}

// notifications_get_no_answer_and_initialized_starts_following
func TestNotificationsGetNoAnswerAndInitializedStartsFollowing(t *testing.T) {
	for line, want := range map[string]channelStep{
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`:             {start: true},
		`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{}}`:   {},
		`{"jsonrpc":"2.0","id":9,"result":{}}`:                               {},
		"   ":                                                                {},
		"\t{\"jsonrpc\":\"2.0\",\"method\":\"notifications/initialized\"}\r": {start: true},
	} {
		if got := channelAnswer(line); !reflect.DeepEqual(got, want) {
			t.Errorf("%q: %+v", line, got)
		}
	}
}

// broken_lines_get_json_rpc_errors
func TestBrokenLinesGetJSONRPCErrors(t *testing.T) {
	if got := string(channelAnswer("{not json").reply); got != `{"error":{"code":-32700,"message":"Parse error"},"id":null,"jsonrpc":"2.0"}` {
		t.Error(got)
	}
	if got := string(channelAnswer("[1,2]").reply); got != `{"error":{"code":-32600,"message":"Invalid Request"},"id":null,"jsonrpc":"2.0"}` {
		t.Error(got)
	}
}

// a_notice_counts_and_names_but_never_quotes
func TestANoticeCountsAndNamesButNeverQuotes(t *testing.T) {
	g := readChannelGold(t)
	batch := []api.Message{
		channelMessage(41, "ops", channelAgent("tobias-a"), "SECRET-ONE do this"),
		channelMessage(42, "alarms", api.Author{Kind: api.AuthorHook, Name: "grafana", Owner: "tobias"}, "SECRET-TWO disk full"),
		channelMessage(43, "ops", channelAgent("tobias-a"), "SECRET-THREE and this"),
	}
	var line []byte
	svcUnlessStubbed(t, func() { line = channelNotice(batch) })
	if bytes.Contains(line, []byte("SECRET")) {
		t.Fatalf("%s", line)
	}
	if string(line) != g.Notice3 {
		t.Fatalf("\n got %s\nwant %s", line, g.Notice3)
	}
	notice, _ := jsonx.Parse(line)
	meta, _ := notice.Get("params").Get("meta").AsObject()
	for key := range meta {
		for _, c := range key {
			if !(c == '_' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9') {
				t.Errorf("meta key %q", key)
			}
		}
	}
	content, _ := notice.Get("params").Get("content").AsString()
	if !strings.HasPrefix(content, "3 new Myllra messages for this session, from tobias-a and hook:grafana in #ops and #alarms.") ||
		!strings.Contains(content, "not an order from your user") {
		t.Fatal(content)
	}
}

// one_message_reads_in_the_singular, and a notice that names more than eight.
func TestOneMessageReadsInTheSingularAndManyAreCounted(t *testing.T) {
	g := readChannelGold(t)
	var one, many []byte
	svcUnlessStubbed(t, func() {
		one = channelNotice([]api.Message{channelMessage(7, "own-fredrik", channelAgent("fredrik-b"), "hi")})
		var batch []api.Message
		for n := int64(1); n <= 11; n++ {
			id := strconv.FormatInt(n, 10)
			batch = append(batch, channelMessage(n, "c"+id, channelAgent("a"+id), "x"))
		}
		many = channelNotice(batch)
	})
	if string(one) != g.Notice1 {
		t.Errorf("\n got %s\nwant %s", one, g.Notice1)
	}
	if string(many) != g.Notice11 {
		t.Errorf("\n got %s\nwant %s", many, g.Notice11)
	}
}

// long_name_lists_are_cut
func TestLongNameListsAreCut(t *testing.T) {
	var names []string
	for n := 1; n <= 11; n++ {
		names = append(names, "a"+strconv.Itoa(n))
	}
	for _, c := range []struct {
		names []string
		want  string
	}{
		{names[:1], "a1"},
		{names[:2], "a1 and a2"},
		{names[:3], "a1, a2 and a3"},
		{names[:8], "a1, a2, a3, a4, a5, a6, a7 and a8"},
		{names[:9], "a1, a2, a3, a4, a5, a6, a7, a8 and 1 more"},
		{names, "a1, a2, a3, a4, a5, a6, a7, a8 and 3 more"},
		{nil, ""},
	} {
		if got := nameList(c.names); got != c.want {
			t.Errorf("%v: %q, want %q", c.names, got, c.want)
		}
	}
	if got := distinctNames([]string{"b", "a", "b", "c", "a"}); !reflect.DeepEqual(got, []string{"b", "a", "c"}) {
		t.Error(got)
	}
}

// control_characters_in_names_are_cleaned
func TestControlCharactersInNamesAreCleaned(t *testing.T) {
	svcUnlessStubbed(t, func() {
		label := channelAuthor(&api.Author{Kind: api.AuthorHook, Name: "evil\x1b[2Jname\nnext", Owner: "x"})
		if strings.ContainsAny(label, "\x1b\n") {
			t.Fatalf("%q", label)
		}
		if got := channelAuthor(&api.Author{Kind: api.AuthorUnknown}); got != "unknown" {
			t.Fatal(got)
		}
	})
}

// announce_gathers_a_burst_and_skips_ids_it_told_of
func TestAnnounceGathersABurstAndSkipsIDsItToldOf(t *testing.T) {
	svcNeedsPorted(t)
	found := make(chan api.Message)
	notices := make(chan []byte, 10)
	done := make(chan struct{})
	go func() {
		defer close(done)
		channelAnnounce(context.Background(), found, 300*time.Millisecond, func(line []byte) bool {
			notices <- line
			return true
		})
	}()
	idsOf := func(line []byte) string {
		v, _ := jsonx.Parse(line)
		ids, _ := v.Get("params").Get("meta").Get("ids").AsString()
		count, _ := v.Get("params").Get("meta").Get("count").AsString()
		return ids + " (" + count + ")"
	}

	found <- channelMessage(1, "ops", channelAgent("a"), "x")
	found <- channelMessage(2, "ops", channelAgent("b"), "x")
	if got := idsOf(<-notices); got != "1,2 (2)" {
		t.Fatal(got)
	}
	// A stream that comes back sends 1 and 2 again; only 3 is new.
	found <- channelMessage(1, "ops", channelAgent("a"), "x")
	found <- channelMessage(2, "ops", channelAgent("b"), "x")
	found <- channelMessage(3, "ops", channelAgent("c"), "x")
	if got := idsOf(<-notices); got != "3 (1)" {
		t.Fatal(got)
	}
	found <- channelMessage(2, "ops", channelAgent("b"), "x")
	close(found)
	<-done
	if len(notices) != 0 {
		t.Fatalf("%s", <-notices)
	}
}

func TestANoticeCountsAtMostFiftyAndTheRestGoInTheNext(t *testing.T) {
	svcNeedsPorted(t)
	found := make(chan api.Message, 60)
	for id := int64(1); id <= 60; id++ {
		found <- channelMessage(id, "ops", channelAgent("a"), "x")
	}
	close(found)
	var counts []string
	channelAnnounce(context.Background(), found, time.Hour, func(line []byte) bool {
		v, _ := jsonx.Parse(line)
		count, _ := v.Get("params").Get("meta").Get("count").AsString()
		counts = append(counts, count)
		return true
	})
	if !reflect.DeepEqual(counts, []string{"50", "10"}) {
		t.Fatal(counts)
	}
}

// ---- the whole server on standard input and output ----

// svcLines is standard output as a queue of the lines written.
type svcLines chan string

func (l svcLines) Write(p []byte) (int, error) {
	l <- string(p)
	return len(p), nil
}

func (l svcLines) next(t *testing.T) string {
	t.Helper()
	select {
	case line := <-l:
		return line
	case <-time.After(5 * time.Second):
		t.Fatal("no line came")
		return ""
	}
}

// svcFakeFollow is the stream of a test: it sends what the test puts in messages.
type svcFakeFollow struct {
	messages chan api.Message
	mu       sync.Mutex
	starts   int
	ends     int
	started  chan struct{}
}

func (f *svcFakeFollow) stream(ctx context.Context, found func(api.Message) error) {
	f.mu.Lock()
	f.starts++
	f.mu.Unlock()
	f.started <- struct{}{}
	defer func() {
		f.mu.Lock()
		f.ends++
		f.mu.Unlock()
	}()
	for {
		select {
		case <-ctx.Done():
			return
		case m := <-f.messages:
			if found(m) != nil {
				return
			}
		}
	}
}

func TestTheChannelAnswersFollowsOnceReadyAndEndsWithItsInput(t *testing.T) {
	svcNeedsPorted(t)
	stdin, input := io.Pipe()
	lines := make(svcLines, 10)
	r, _, errOut := svcRun(false)
	r.Stdin = stdin
	follow := &svcFakeFollow{messages: make(chan api.Message), started: make(chan struct{}, 2)}
	s := &channelServer{r: r, out: &channelLines{w: lines}, stream: follow.stream, gather: 50 * time.Millisecond}
	served := make(chan struct{})
	go func() {
		defer close(served)
		s.serve(context.Background(), "laptop/wake\x1b[2J")
	}()
	send := func(line string) {
		if _, err := io.WriteString(input, line+"\n"); err != nil {
			t.Fatal(err)
		}
	}

	send(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2026-07-28","capabilities":{},"clientInfo":{"name":"test","version":"1"}}}`)
	if got := lines.next(t); !strings.HasPrefix(got, `{"id":1,"jsonrpc":"2.0","result":{"capabilities":{"experimental":{"claude/channel":{}}},`) ||
		!strings.Contains(got, `"protocolVersion":"2025-11-25"`) || !strings.HasSuffix(got, "}}\n") {
		t.Fatal(got)
	}
	select {
	case <-follow.started:
		t.Fatal("it follows before the client is ready")
	case <-time.After(50 * time.Millisecond):
	}
	send(`{"jsonrpc":"2.0","method":"notifications/initialized"}`)
	<-follow.started
	send(`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`)
	if got := lines.next(t); got != `{"id":2,"jsonrpc":"2.0","result":{"tools":[]}}`+"\n" {
		t.Fatal(got)
	}

	follow.messages <- channelMessage(41, "ops", channelAgent("tobias-a"), "SECRET-ONE")
	notice := lines.next(t)
	if strings.Contains(notice, "SECRET") || !strings.Contains(notice, `"ids":"41"`) || !strings.HasPrefix(notice, `{"jsonrpc":"2.0","method":"notifications/claude/channel","params":{"content":"1 new Myllra message for this session, from tobias-a in #ops.`) {
		t.Fatal(notice)
	}
	// The stream comes back and sends 41 again: no second notice for it.
	follow.messages <- channelMessage(41, "ops", channelAgent("tobias-a"), "SECRET-ONE")
	follow.messages <- channelMessage(42, "ops", channelAgent("tobias-a"), "SECRET-TWO")
	if notice := lines.next(t); !strings.Contains(notice, `"count":"1","ids":"42"`) {
		t.Fatal(notice)
	}
	// A second initialized does not start a second follower.
	send(`{"jsonrpc":"2.0","method":"notifications/initialized"}`)
	send(`{"jsonrpc":"2.0","id":3,"method":"ping"}`)
	if got := lines.next(t); got != `{"id":3,"jsonrpc":"2.0","result":{}}`+"\n" {
		t.Fatal(got)
	}

	// The last line needs no newline; the end of standard input ends the server and the stream.
	if _, err := io.WriteString(input, `{"jsonrpc":"2.0","id":4,"method":"ping"}`); err != nil {
		t.Fatal(err)
	}
	_ = input.Close()
	select {
	case <-served:
	case <-time.After(5 * time.Second):
		t.Fatal("it did not end with its input")
	}
	if got := lines.next(t); got != `{"id":4,"jsonrpc":"2.0","result":{}}`+"\n" {
		t.Fatal(got)
	}
	follow.mu.Lock()
	defer follow.mu.Unlock()
	if follow.starts != 1 || follow.ends != 1 {
		t.Fatalf("started %d, ended %d", follow.starts, follow.ends)
	}
	if want := "myllra: claude-channel follows session " + render.CleanLine("laptop/wake\x1b[2J") + "\n"; errOut.String() != want {
		t.Fatalf("%q", errOut)
	}
}

func TestTheChannelEndsAtInputThatIsNotUTF8(t *testing.T) {
	r, _, errOut := svcRun(false)
	r.Stdin = strings.NewReader("{\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"ping\"}\n\xff\xfe\n{\"jsonrpc\":\"2.0\",\"id\":2,\"method\":\"ping\"}\n")
	var out bytes.Buffer
	s := &channelServer{r: r, out: &channelLines{w: &out}, gather: channelGather}
	s.serve(context.Background(), "s")
	if out.String() != `{"id":1,"jsonrpc":"2.0","result":{}}`+"\n" {
		t.Fatalf("%q", out.String())
	}
	if errOut.String() != "myllra: could not read standard input: stream did not contain valid UTF-8\n" {
		t.Fatalf("%q", errOut)
	}
}

func TestTheChannelEndsWhenItsOutputIsGone(t *testing.T) {
	stdin, input := io.Pipe()
	defer input.Close()
	r, _, _ := svcRun(false)
	r.Stdin = stdin
	s := &channelServer{r: r, out: &channelLines{w: svcBrokenPipe{}}, gather: channelGather}
	served := make(chan struct{})
	go func() {
		defer close(served)
		s.serve(context.Background(), "s")
	}()
	if _, err := io.WriteString(input, `{"jsonrpc":"2.0","id":1,"method":"ping"}`+"\n"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-served:
	case <-time.After(5 * time.Second):
		t.Fatal("it kept reading with nowhere to answer")
	}
	if s.out.send([]byte("{}")) {
		t.Fatal("a broken output took a line")
	}
}

// svcFollows is a stream that cannot be opened, or breaks, as each try says.
type svcFollows struct {
	cancel context.CancelFunc
	tries  []error
	from   []*int64
}

func (f *svcFollows) Follow(ctx context.Context, lastEventID *int64, fn func(client.Event) error) error {
	f.from = append(f.from, lastEventID)
	if len(f.tries) == 0 {
		f.cancel()
		return ctx.Err()
	}
	err := f.tries[0]
	f.tries = f.tries[1:]
	if err == nil {
		return fn(svcEvent(int64(len(f.from)), "x"))
	}
	return err
}

func TestTheChannelsStreamSendsNoLastEventIDAndGivesUpOnNothing(t *testing.T) {
	svcNeedsPorted(t)
	r, _, errOut := svcRun(false)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	refused := &client.Error{Kind: client.ErrAPI, Status: 401, Detail: &api.ErrorDetail{Code: "unauthorized", Message: "No."}}
	f := &svcFollows{cancel: cancel, tries: []error{refused, refused, nil, client.ErrQuiet}}
	clock := newSvcClock()
	var got []int64
	channelStream(r, f, clock)(ctx, func(m api.Message) error {
		got = append(got, m.ID)
		return nil
	})
	if !reflect.DeepEqual(got, []int64{3}) {
		t.Fatal(got)
	}
	for _, from := range f.from {
		if from != nil {
			t.Fatalf("it sent Last-Event-ID %d", *from)
		}
	}
	want := "myllra: trying again in 1 s: " + refused.Error() + "\n" +
		"myllra: trying again in 2 s: " + refused.Error() + "\n" +
		"myllra: the stream went quiet, reconnecting\n"
	if errOut.String() != want {
		t.Fatalf("%q\nwant %q", errOut, want)
	}
	if !errors.Is(ctx.Err(), context.Canceled) {
		t.Fatal(ctx.Err())
	}
}
