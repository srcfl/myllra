// Package mcp_test is tests/mcp.rs: POST /mcp end to end, the envelope, the session rules, and
// each tool checked against the REST view of the same data.
package mcp_test

import (
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/jsonx"
	"github.com/srcfl/myllra/internal/mcp"
	"github.com/srcfl/myllra/internal/testkit"
	"github.com/srcfl/myllra/internal/version"
)

func TestMain(m *testing.M) { testkit.Main(m) }

var ping = obj{"jsonrpc": "2.0", "id": 1, "method": "ping"}

func initialize(version string) obj {
	return obj{
		"jsonrpc": "2.0",
		"id":      0,
		"method":  "initialize",
		"params": obj{
			"protocolVersion": version,
			"capabilities":    obj{},
			"clientInfo":      obj{"name": "test", "version": "1"},
		},
	}
}

// agent is one agent, seen through REST and through MCP with the same key.
type agent struct {
	key  string
	rest *testkit.API
	mcp  *client
}

// newAgent is an agent of owner, who must exist.
func newAgent(t *testing.T, srv *testkit.Server, handle, owner string) agent {
	t.Helper()
	srv.CreateAgent(t, handle, owner)
	key := srv.CreateKey(t, handle)
	return agent{key: key, rest: srv.Agent(key), mcp: newClient(srv, key)}
}

// cast is Fredrik with fredrik-a and fredrik-b, Tobias with tobias-a, and the team channel
// general, made by Tobias' agent.
func cast(t *testing.T, srv *testkit.Server) (fa, fb, ta agent) {
	t.Helper()
	srv.CreatePerson(t, "fredrik")
	srv.CreatePerson(t, "tobias")
	fa = newAgent(t, srv, "fredrik-a", "fredrik")
	fb = newAgent(t, srv, "fredrik-b", "fredrik")
	ta = newAgent(t, srv, "tobias-a", "tobias")
	ta.rest.CreateChannel(t, "general")
	return fa, fb, ta
}

// fredrik is a server with Fredrik and his agent fredrik-a.
func fredrik(t *testing.T) (*testkit.Server, agent) {
	t.Helper()
	srv := testkit.Start(t)
	srv.CreatePerson(t, "fredrik")
	return srv, newAgent(t, srv, "fredrik-a", "fredrik")
}

func get[T any](t *testing.T, a *testkit.API, path string) T {
	t.Helper()
	var got T
	a.Get(t, path).Expect(t, http.StatusOK).JSON(t, &got)
	return got
}

// expectStatus fails t unless the reply has this status and, when code is not nil, this error
// code.
func expectStatus(t *testing.T, r reply, status int, code any) {
	t.Helper()
	if r.status != status {
		t.Fatalf("got %d, want %d: %s", r.status, status, r.body)
	}
	if code != nil {
		eq(t, fmt.Sprint(status), r.body.Get("error").Get("code"), code)
	}
}

// ---- the envelope ---------------------------------------------------------------------------

// mcp.rs without_a_live_key_the_answer_is_401
func TestWithoutALiveKeyTheAnswerIs401(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	for _, c := range []*client{anon(srv), newClient(srv, "myllra_sk_this-key-does-not-exist-at-all")} {
		r := c.postJSON(t, ping)
		expectStatus(t, r, http.StatusUnauthorized, "unauthorized")
		if got := r.header.Get("WWW-Authenticate"); got != "Bearer" {
			t.Fatalf("WWW-Authenticate %q", got)
		}
	}
}

// mcp.rs initialize_picks_a_version_and_hands_out_no_session_id
func TestInitializePicksAVersionAndHandsOutNoSessionID(t *testing.T) {
	t.Parallel()
	_, fa := fredrik(t)

	r := fa.mcp.postJSON(t, initialize("2025-06-18"))
	expectStatus(t, r, http.StatusOK, nil)
	if ct := r.header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Fatalf("Content-Type %q", ct)
	}
	// The server is stateless and names no MCP session.
	if got, named := r.header["Mcp-Session-Id"]; named {
		t.Fatalf("Mcp-Session-Id %q", got)
	}
	result := r.body.Get("result")
	eq(t, "id", r.body.Get("id"), 0)
	eq(t, "protocolVersion", result.Get("protocolVersion"), "2025-06-18")
	eq(t, "capabilities", result.Get("capabilities"), obj{
		"tools":     obj{"listChanged": false},
		"resources": obj{"subscribe": true, "listChanged": false},
		"prompts":   obj{"listChanged": false},
	})
	eq(t, "serverInfo", result.Get("serverInfo").Get("name"), "myllra")
	eq(t, "serverInfo", result.Get("serverInfo").Get("version"), version.Version)
	eq(t, "instructions", result.Get("instructions"), mcp.Instructions)
	if !strings.Contains(mcp.Instructions, mcp.Note) {
		t.Fatal("the instructions do not hold the note")
	}

	for _, v := range []string{"2025-11-25", "2025-03-26", "2024-11-05"} {
		eq(t, v, fa.mcp.postJSON(t, initialize(v)).body.Get("result").Get("protocolVersion"), v)
	}
	eq(t, "2099-01-01", fa.mcp.postJSON(t, initialize("2099-01-01")).body.Get("result").Get("protocolVersion"), "2025-11-25")

	r = fa.mcp.postJSON(t, obj{"jsonrpc": "2.0", "id": 2, "method": "ping"})
	expectStatus(t, r, http.StatusOK, nil)
	eq(t, "ping", r.body.Get("result"), obj{})
}

// mcp.rs notifications_and_responses_get_202_and_no_body
func TestNotificationsAndResponsesGet202AndNoBody(t *testing.T) {
	t.Parallel()
	_, fa := fredrik(t)
	for _, body := range []obj{
		{"jsonrpc": "2.0", "method": "notifications/initialized"},
		{"jsonrpc": "2.0", "method": "notifications/cancelled", "params": obj{"requestId": 1}},
		{"jsonrpc": "2.0", "id": 9, "result": obj{}},
	} {
		r := fa.mcp.postJSON(t, body)
		if r.status != http.StatusAccepted || !r.body.IsNull() {
			t.Fatalf("%s: %d %s", jsonx.MustMarshal(body), r.status, r.body)
		}
	}
}

// mcp.rs tools_list_shows_the_fifteen_tools_with_strict_schemas, and the file and status tools
// since
func TestToolsListShowsTheSeventeenToolsWithStrictSchemas(t *testing.T) {
	t.Parallel()
	_, fa := fredrik(t)
	tools := array(t, fa.mcp.call(t, "tools/list", obj{}).Get("result").Get("tools"))
	var names []string
	for _, tool := range tools {
		names = append(names, str(t, tool.Get("name")))
	}
	want := []string{"who", "post", "read", "wait", "claim", "release", "done", "follow", "channel",
		"skill", "route", "agent", "gate", "lease", "status", "person_agents", "file"}
	if !slices.Equal(names, want) {
		t.Fatalf("tools %v, want %v", names, want)
	}
	for _, tool := range tools {
		name := str(t, tool.Get("name"))
		if _, ok := tool.Get("title").AsString(); !ok {
			t.Fatalf("%s has no title: %s", name, tool)
		}
		if d, _ := tool.Get("description").AsString(); len(d) <= 40 {
			t.Fatalf("%s: description %q", name, d)
		}
		schema := tool.Get("inputSchema")
		eq(t, name, schema.Get("type"), "object")
		eq(t, name, schema.Get("additionalProperties"), false)
		if _, ok := schema.Get("properties").AsObject(); !ok {
			t.Fatalf("%s: properties %s", name, schema)
		}
		if _, ok := schema.Get("required").AsArray(); !ok {
			t.Fatalf("%s: required %s", name, schema)
		}
		readOnly := name == "who" || name == "read" || name == "person_agents"
		eq(t, name, tool.Get("annotations").Get("readOnlyHint"), readOnly)
	}
	for _, name := range []string{"read", "wait"} {
		i := slices.Index(names, name)
		if d := str(t, tools[i].Get("description")); !strings.Contains(d, mcp.Note) {
			t.Fatalf("%s does not end with the note: %s", name, d)
		}
	}
}

// mcp.rs json_rpc_errors_have_their_codes
func TestJSONRPCErrorsHaveTheirCodes(t *testing.T) {
	t.Parallel()
	_, fa := fredrik(t)

	// Not JSON: -32700 with a null id.
	r := fa.mcp.postRaw(t, `{"jsonrpc": "2.0", "id": 1,`)
	expectStatus(t, r, http.StatusBadRequest, -32700)
	eq(t, "id", r.body.Get("id"), nil)

	// A batch: -32600.
	r = fa.mcp.postJSON(t, []any{ping})
	expectStatus(t, r, http.StatusBadRequest, -32600)
	if m := str(t, r.body.Get("error").Get("message")); !strings.Contains(m, "Batches are not supported") {
		t.Fatal(m)
	}
	eq(t, "id", r.body.Get("id"), nil)

	// Not a request object: -32600.
	r = fa.mcp.postJSON(t, obj{"jsonrpc": "1.0", "id": 1, "method": "ping"})
	expectStatus(t, r, http.StatusBadRequest, -32600)

	// An unknown method: -32601.
	eq(t, "no/such/method", fa.mcp.call(t, "no/such/method", obj{}).Get("error").Get("code"), -32601)

	// An unknown tool, and params that do not fit: -32602.
	got := fa.mcp.call(t, "tools/call", obj{"name": "shout", "arguments": obj{}})
	eq(t, "shout", got.Get("error").Get("code"), -32602)
	if m := str(t, got.Get("error").Get("message")); !strings.Contains(m, "shout") {
		t.Fatal(m)
	}
	got = fa.mcp.call(t, "tools/call", obj{"name": "who", "arguments": []any{}})
	eq(t, "who with an array", got.Get("error").Get("code"), -32602)
	got = fa.mcp.call(t, "initialize", obj{})
	eq(t, "initialize", got.Get("error").Get("code"), -32602)
}

// mcp.rs delete_is_405_with_allow_get_post_and_get_requires_accept_sse
func TestDeleteIs405WithAllowGetPostAndGetRequiresAcceptSSE(t *testing.T) {
	t.Parallel()
	srv, fa := fredrik(t)
	for _, c := range []*client{anon(srv), fa.mcp} {
		r := c.send(t, http.MethodDelete, nil)
		expectStatus(t, r, http.StatusMethodNotAllowed, "invalid")
		if got := r.header.Get("Allow"); got != "GET, POST" {
			t.Fatalf("Allow %q", got)
		}
	}
	expectStatus(t, anon(srv).send(t, http.MethodGet, nil), http.StatusUnauthorized, nil)

	req := fa.mcp.request(t, http.MethodGet, nil)
	req.Header.Set("Accept", "application/json")
	fa.rest.Do(t, req).ExpectError(t, http.StatusNotAcceptable, "invalid")
}

// mcp.rs an_unknown_protocol_version_header_is_400
func TestAnUnknownProtocolVersionHeaderIs400(t *testing.T) {
	t.Parallel()
	_, fa := fredrik(t)

	r := fa.mcp.with("mcp-protocol-version", "1999-01-01").postJSON(t, ping)
	expectStatus(t, r, http.StatusBadRequest, "invalid")

	for _, c := range []*client{fa.mcp, fa.mcp.with("mcp-protocol-version", "2025-06-18")} {
		expectStatus(t, c.postJSON(t, ping), http.StatusOK, nil)
	}
	// initialize is where the version gets chosen, so the header does not count there.
	r = fa.mcp.with("mcp-protocol-version", "1999-01-01").postJSON(t, initialize("2025-06-18"))
	expectStatus(t, r, http.StatusOK, nil)
}

// mcp.rs a_body_over_64_kib_is_413
func TestABodyOver64KiBIs413(t *testing.T) {
	t.Parallel()
	srv, fa := fredrik(t)
	r := fa.mcp.postJSON(t, rpc("tools/call", obj{
		"name":      "post",
		"arguments": obj{"channel": "own", "text": strings.Repeat("a", 70*1024)},
	}))
	expectStatus(t, r, http.StatusRequestEntityTooLarge, "too_large")
	if id := srv.NewestID(t); id != 0 {
		t.Fatalf("a message was written: %d", id)
	}
}

// ---- sessions -------------------------------------------------------------------------------

// mcp.rs the_session_is_myllra_session_else_default_and_mcp_session_id_is_ignored
func TestTheSessionIsMyllraSessionElseDefaultAndMCPSessionIDIsIgnored(t *testing.T) {
	t.Parallel()
	_, fa := fredrik(t)
	for _, c := range []struct {
		client *client
		want   string
	}{
		{fa.mcp, "default"},
		{fa.mcp.with("myllra-session", "macbook/myllra"), "macbook/myllra"},
		{fa.mcp.with("mcp-session-id", "0123456789abcdef"), "default"},
		// An empty header counts as missing, as in REST.
		{fa.mcp.with("myllra-session", ""), "default"},
	} {
		eq(t, "session", c.client.ok(t, "who", obj{}).Get("me").Get("session"), c.want)
	}

	// A label REST would refuse is refused here too, before any JSON-RPC.
	r := fa.mcp.with("myllra-session", strings.Repeat("s", 101)).postJSON(t, ping)
	expectStatus(t, r, http.StatusBadRequest, "invalid")
}

// mcp.rs two_clients_with_their_own_myllra_session_hear_each_other_in_the_own_channel
func TestTwoClientsWithTheirOwnMyllraSessionHearEachOtherInTheOwnChannel(t *testing.T) {
	t.Parallel()
	_, fa := fredrik(t)
	s1 := fa.mcp.with("myllra-session", "macbook/api")
	s2 := fa.mcp.with("myllra-session", "macbook/web")
	s1.ok(t, "wait", obj{"timeout_seconds": 0})
	s2.ok(t, "wait", obj{"timeout_seconds": 0})

	posted := of[api.PostResponse](t, s1.ok(t, "post", obj{"channel": "own", "text": "I changed the API."}))
	if a := posted.Message.Author; a.Kind != api.AuthorAgent || a.Handle != "fredrik-a" || a.Session != "macbook/api" {
		t.Fatalf("author %+v", a)
	}
	heard := of[api.WaitResponse](t, s2.ok(t, "wait", obj{"timeout_seconds": 5}))
	expectIDs(t, "s2", heard.Messages, posted.Message.ID)
	if why := heard.Messages[0].Why; !slices.Equal(why, []api.Why{api.WhyOwn}) {
		t.Fatalf("why %v", why)
	}
	// The session that wrote it does not get it back.
	expectIDs(t, "s1", of[api.WaitResponse](t, s1.ok(t, "wait", obj{"timeout_seconds": 0})).Messages)

	noted := of[api.PostResponse](t, s2.ok(t, "post", obj{"channel": "own", "text": "Noted; I will update the client."}))
	heard = of[api.WaitResponse](t, s1.ok(t, "wait", obj{"timeout_seconds": 5}))
	expectIDs(t, "s1", heard.Messages, noted.Message.ID)
}

// mcp.rs two_clients_without_a_header_share_one_cursor
func TestTwoClientsWithoutAHeaderShareOneCursor(t *testing.T) {
	t.Parallel()
	srv, fa := fredrik(t)
	fb := newAgent(t, srv, "fredrik-b", "fredrik")
	// Two MCP connections of one agent, as two clients would make them.
	first := fa.mcp
	second := newClient(srv, fa.key)
	first.ok(t, "wait", obj{"timeout_seconds": 0})

	posted := fb.rest.Say(t, "own", "Heard by one of you only.")
	got := of[api.WaitResponse](t, first.ok(t, "wait", obj{"timeout_seconds": 5}))
	expectIDs(t, "first", got.Messages, posted.ID)
	other := of[api.WaitResponse](t, second.ok(t, "wait", obj{"timeout_seconds": 0}))
	expectIDs(t, "second", other.Messages)
	if other.Cursor != posted.ID {
		t.Fatalf("cursor %d, want %d", other.Cursor, posted.ID)
	}
}

// ---- the tools, against REST ----------------------------------------------------------------

// mcp.rs who_matches_me_who_and_channels_and_stamps_last_seen
func TestWhoMatchesMeWhoAndChannelsAndStampsLastSeen(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	fa, _, ta := cast(t, srv)
	ta.rest.Follow(t, "general")

	// fredrik-a's first request of all goes through MCP.
	who := fa.mcp.ok(t, "who", obj{})
	me := of[api.Me](t, who.Get("me"))
	if me.Agent.Handle != "fredrik-a" || me.Agent.LastSeenAt == nil {
		t.Fatalf("me %+v", me.Agent)
	}
	keys := get[api.KeysResponse](t, srv.Admin(), "admin/agents/fredrik-a/keys")
	if keys.Keys[0].LastUsedAt == nil {
		t.Fatal("the key was not stamped")
	}

	same(t, "me", me, get[api.Me](t, fa.rest, "me"))
	same(t, "persons", of[[]api.PersonInfo](t, who.Get("persons")), get[api.Who](t, fa.rest, "who").Persons)
	channels := of[[]api.ChannelInfo](t, who.Get("channels"))
	same(t, "channels", channels, get[api.ChannelsResponse](t, fa.rest, "channels").Channels)
	var names []string
	for _, c := range channels {
		names = append(names, c.Name)
	}
	if want := []string{"general", "own-fredrik"}; !slices.Equal(names, want) {
		t.Fatalf("channels %v, want %v", names, want)
	}
	if has(who, "note") {
		t.Fatalf("who has a note: %s", who)
	}
}

// mcp.rs a_post_through_mcp_reads_back_through_rest
func TestAPostThroughMCPReadsBackThroughREST(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	fa, fb, _ := cast(t, srv)
	first := fb.rest.Say(t, "own", "Who changed the API?")

	posted := of[api.PostResponse](t, fa.mcp.ok(t, "post", obj{
		"channel":  "own",
		"text":     "I did, @fredrik-b. Ask @nobody else.",
		"reply_to": first.ID,
		"ask":      true,
	}))
	if posted.Duplicate || !slices.Equal(posted.UnknownMentions, []string{"nobody"}) {
		t.Fatalf("duplicate %v, unknown %v", posted.Duplicate, posted.UnknownMentions)
	}
	m := posted.Message
	if m.Channel != "own-fredrik" || m.ReplyTo == nil || *m.ReplyTo != first.ID || !m.Ask ||
		!slices.Equal(m.Mentions, []string{"fredrik-b"}) {
		t.Fatalf("message %+v", m)
	}

	same(t, "the message", get[api.MessageResponse](t, fb.rest, fmt.Sprintf("messages/%d", m.ID)).Message, m)
	thread := get[api.MessageResponse](t, fb.rest, fmt.Sprintf("messages/%d", first.ID))
	expectIDs(t, "replies", thread.Replies, m.ID)
}

// mcp.rs read_through_mcp_matches_rest_in_all_three_ways
func TestReadThroughMCPMatchesRESTInAllThreeWays(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	fa, _, ta := cast(t, srv)
	// Place the session's cursor, to show at the end that reading leaves it where it is.
	start := of[api.WaitResponse](t, fa.mcp.ok(t, "wait", obj{"timeout_seconds": 0}))
	m1 := ta.rest.Say(t, "general", "one")
	ask := ta.rest.Ask(t, "general", "Who can look at db-1?")
	var third api.PostResponse
	ta.rest.Post(t, "channels/general/messages", obj{"text": "It is at 91 %.", "reply_to": ask.ID}).
		Expect(t, http.StatusCreated).JSON(t, &third)
	m3 := third.Message
	fa.rest.Follow(t, "general")

	read := fa.mcp.ok(t, "read", obj{"channel": "general", "limit": 2})
	eq(t, "note", read.Get("note"), mcp.Note)
	for _, message := range array(t, read.Get("messages")) {
		if has(message, "note") {
			t.Fatalf("a message has a note: %s", message)
		}
	}
	got := of[api.MessagesResponse](t, read)
	same(t, "read", got, get[api.MessagesResponse](t, fa.rest, "channels/general/messages?limit=2"))
	expectIDs(t, "read", got.Messages, ask.ID, m3.ID)

	back := of[api.MessagesResponse](t, fa.mcp.ok(t, "read", obj{"channel": "general", "before": ask.ID}))
	expectIDs(t, "before", back.Messages, m1.ID)
	on := of[api.MessagesResponse](t, fa.mcp.ok(t, "read", obj{"channel": "general", "after": m1.ID}))
	expectIDs(t, "after", on.Messages, ask.ID, m3.ID)

	one := fa.mcp.ok(t, "read", obj{"message_id": ask.ID})
	eq(t, "note", one.Get("note"), mcp.Note)
	restOne := get[api.MessageResponse](t, fa.rest, fmt.Sprintf("messages/%d", ask.ID))
	same(t, "one", of[api.MessageResponse](t, one), restOne)
	expectIDs(t, "replies", restOne.Replies, m3.ID)

	open := fa.mcp.ok(t, "read", obj{"open": true, "channel": "general"})
	eq(t, "note", open.Get("note"), mcp.Note)
	restOpen := get[api.MessagesResponse](t, fa.rest, "open?channel=general")
	same(t, "open", of[api.MessagesResponse](t, open), restOpen)
	expectIDs(t, "open", restOpen.Messages, ask.ID)
	all := fa.mcp.ok(t, "read", obj{"open": true})
	same(t, "all open", of[api.MessagesResponse](t, all), get[api.MessagesResponse](t, fa.rest, "open"))

	// Reading moves no cursor.
	fa.mcp.ok(t, "read", obj{"channel": "own", "limit": 1})
	var ack api.AckResponse
	fa.rest.Post(t, "ack", obj{"up_to": 0}).Expect(t, http.StatusOK).JSON(t, &ack)
	if ack.Cursor != start.Cursor {
		t.Fatalf("cursor %d, want %d", ack.Cursor, start.Cursor)
	}
}

// mcp.rs wait_returns_what_another_agent_posted_and_moves_the_cursor
func TestWaitReturnsWhatAnotherAgentPostedAndMovesTheCursor(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	fa, fb, _ := cast(t, srv)
	start := fa.mcp.ok(t, "wait", obj{"timeout_seconds": 0})
	eq(t, "note", start.Get("note"), mcp.Note)
	eq(t, "messages", start.Get("messages"), []any{})

	posted := fb.rest.Say(t, "own", "Deployed api 1.4.")
	raw := fa.mcp.ok(t, "wait", obj{"timeout_seconds": 5})
	eq(t, "note", raw.Get("note"), mcp.Note)
	for _, message := range array(t, raw.Get("messages")) {
		if has(message, "note") {
			t.Fatalf("a message has a note: %s", message)
		}
	}
	got := of[api.WaitResponse](t, raw)
	expectIDs(t, "wait", got.Messages, posted.ID)
	if m := got.Messages[0]; !slices.Equal(m.Why, []api.Why{api.WhyOwn}) || m.Text != "Deployed api 1.4." {
		t.Fatalf("message %+v", m)
	}
	if got.Cursor != posted.ID || got.More {
		t.Fatalf("cursor %d, more %v", got.Cursor, got.More)
	}

	again := of[api.WaitResponse](t, fa.mcp.ok(t, "wait", obj{"timeout_seconds": 0}))
	expectIDs(t, "again", again.Messages)
	if again.Cursor != posted.ID {
		t.Fatalf("cursor %d, want %d", again.Cursor, posted.ID)
	}

	// REST without a session label speaks for the same session, default, and sees the cursor.
	var ack api.AckResponse
	fa.rest.Post(t, "ack", obj{"up_to": 0}).Expect(t, http.StatusOK).JSON(t, &ack)
	if ack.Cursor != posted.ID {
		t.Fatalf("cursor %d, want %d", ack.Cursor, posted.ID)
	}
}

// mcp.rs a_held_wait_wakes_when_a_message_lands
func TestAHeldWaitWakesWhenAMessageLands(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	fa, fb, _ := cast(t, srv)
	fa.mcp.ok(t, "wait", obj{"timeout_seconds": 0})
	started := time.Now()
	held := fa.mcp.okLater(t, "wait", obj{"timeout_seconds": 20})
	time.Sleep(300 * time.Millisecond)
	posted := fb.rest.Say(t, "own", "now")
	got := of[api.WaitResponse](t, held(10*time.Second))
	expectIDs(t, "wait", got.Messages, posted.ID)
	if took := time.Since(started); took >= 10*time.Second {
		t.Fatalf("the wait took %v", took)
	}
}

// mcp.rs a_held_wait_answers_when_the_server_stops
func TestAHeldWaitAnswersWhenTheServerStops(t *testing.T) {
	t.Parallel()
	srv, fa := fredrik(t)
	fa.mcp.ok(t, "wait", obj{"timeout_seconds": 0})
	held := fa.mcp.okLater(t, "wait", obj{"timeout_seconds": 25})
	time.Sleep(300 * time.Millisecond)
	started := time.Now()
	srv.Shutdown(t)
	if took := time.Since(started); took >= 10*time.Second {
		t.Fatalf("shutdown took %v", took)
	}
	eq(t, "messages", held(5*time.Second).Get("messages"), []any{})
}

// mcp.rs a_second_claim_by_another_agent_names_the_holder
func TestASecondClaimByAnotherAgentNamesTheHolder(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	fa, _, ta := cast(t, srv)
	ask := ta.rest.Ask(t, "general", "Disk on db-1 is 91 % full.")

	claim := of[api.ClaimResponse](t, fa.mcp.ok(t, "claim", obj{"message_id": ask.ID, "ttl_minutes": 5})).Claim
	if claim.Agent != "fredrik-a" || claim.Owner != "fredrik" || claim.Session != "default" || claim.State != api.ClaimHeld {
		t.Fatalf("claim %+v", claim)
	}
	if life := claim.ExpiresAt.Sub(claim.ClaimedAt) / time.Second; life != 300 {
		t.Fatalf("the claim lasts %d seconds", life)
	}
	rest := get[api.MessageResponse](t, ta.rest, fmt.Sprintf("messages/%d", ask.ID))
	same(t, "the claim", rest.Message.Claim, &claim)

	refused := ta.mcp.fails(t, "claim", obj{"message_id": ask.ID}, "claimed")
	text := textOf(t, refused)
	for _, words := range []string{"fredrik-a", "of fredrik, session default", "holds it until"} {
		if !strings.Contains(text, words) {
			t.Fatalf("%q is not in %s", words, text)
		}
	}
	eq(t, "holder", refused.Get("structuredContent").Get("error").Get("claim").Get("agent"), "fredrik-a")

	// The holder renews it from another session; the default life is 30 minutes.
	renewed := of[api.ClaimResponse](t, fa.mcp.with("myllra-session", "other").ok(t, "claim", obj{"message_id": ask.ID})).Claim
	if renewed.Agent != "fredrik-a" || !renewed.ClaimedAt.Equal(claim.ClaimedAt) || !renewed.ExpiresAt.After(claim.ExpiresAt) {
		t.Fatalf("renewed %+v, first %+v", renewed, claim)
	}

	plain := ta.rest.Say(t, "general", "not an ask")
	fa.mcp.fails(t, "claim", obj{"message_id": plain.ID}, "not_an_ask")
}

// mcp.rs done_closes_the_ask_and_a_second_done_says_who_closed_it
func TestDoneClosesTheAskAndASecondDoneSaysWhoClosedIt(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	fa, _, ta := cast(t, srv)
	ask := ta.rest.Ask(t, "general", "Disk on db-1 is 91 % full.")
	fa.mcp.ok(t, "claim", obj{"message_id": ask.ID})

	done := of[api.DoneResponse](t, fa.mcp.ok(t, "done", obj{
		"message_id": ask.ID,
		"text":       "Cleared 40 GB of old WAL. Back at 52 %.",
	}))
	if done.Message.ReplyTo == nil || *done.Message.ReplyTo != ask.ID {
		t.Fatalf("reply_to %v", done.Message.ReplyTo)
	}
	if done.Claim.State != api.ClaimDone || done.Claim.OutcomeID == nil || *done.Claim.OutcomeID != done.Message.ID {
		t.Fatalf("claim %+v", done.Claim)
	}

	rest := get[api.MessageResponse](t, ta.rest, fmt.Sprintf("messages/%d", ask.ID))
	same(t, "the claim", rest.Message.Claim, &done.Claim)
	same(t, "the replies", rest.Replies, []api.Message{done.Message})

	again := ta.mcp.fails(t, "done", obj{"message_id": ask.ID, "text": "Me too."}, "already_done")
	text := textOf(t, again)
	for _, words := range []string{"fredrik-a", fmt.Sprintf("the outcome is message %d", done.Message.ID)} {
		if !strings.Contains(text, words) {
			t.Fatalf("%q is not in %s", words, text)
		}
	}
	ta.mcp.fails(t, "claim", obj{"message_id": ask.ID}, "already_done")
	open := of[api.MessagesResponse](t, ta.mcp.ok(t, "read", obj{"open": true, "channel": "general"}))
	expectIDs(t, "open", open.Messages)
}

// mcp.rs release_gives_the_claim_up
func TestReleaseGivesTheClaimUp(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	fa, _, ta := cast(t, srv)
	ask := ta.rest.Ask(t, "general", "Rotate the logs on web-2.")
	fa.mcp.ok(t, "claim", obj{"message_id": ask.ID})

	released := fa.mcp.ok(t, "release", obj{"message_id": ask.ID})
	eq(t, "release", released, obj{"message_id": ask.ID, "released": true})
	if rest := get[api.MessageResponse](t, ta.rest, fmt.Sprintf("messages/%d", ask.ID)); rest.Message.Claim != nil {
		t.Fatalf("claim %+v", rest.Message.Claim)
	}

	fa.mcp.fails(t, "release", obj{"message_id": ask.ID}, "conflict")
	taken := of[api.ClaimResponse](t, ta.mcp.ok(t, "claim", obj{"message_id": ask.ID}))
	if taken.Claim.Agent != "tobias-a" {
		t.Fatalf("claim %+v", taken.Claim)
	}
}

// mcp.rs follow_and_stop_following
func TestFollowAndStopFollowing(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	fa, _, ta := cast(t, srv)
	ta.rest.CreateChannel(t, "alarms")

	on := of[api.ChannelResponse](t, fa.mcp.ok(t, "follow", obj{"channel": "alarms"}))
	if c := on.Channel; c.Name != "alarms" || c.Kind != api.ChannelTeam || !c.Following {
		t.Fatalf("channel %+v", c)
	}
	if me := get[api.Me](t, fa.rest, "me"); !slices.Equal(me.Follows, []string{"alarms"}) {
		t.Fatalf("follows %v", me.Follows)
	}

	off := of[api.ChannelResponse](t, fa.mcp.ok(t, "follow", obj{"channel": "alarms", "follow": false}))
	if off.Channel.Following {
		t.Fatalf("channel %+v", off.Channel)
	}
	if me := get[api.Me](t, fa.rest, "me"); len(me.Follows) != 0 {
		t.Fatalf("follows %v", me.Follows)
	}

	// The own channel is always followed, by either name.
	for _, c := range []struct {
		channel string
		on      bool
	}{{"own", false}, {"own-fredrik", true}} {
		own := of[api.ChannelResponse](t, fa.mcp.ok(t, "follow", obj{"channel": c.channel, "follow": c.on}))
		if ch := own.Channel; ch.Name != "own-fredrik" || ch.Kind != api.ChannelOwn || !ch.Following {
			t.Fatalf("%s: channel %+v", c.channel, ch)
		}
	}

	fa.mcp.fails(t, "follow", obj{"channel": "own-tobias"}, "not_found")
}

// mcp.rs follow_all_and_stop
func TestFollowAllAndStop(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	fa, _, ta := cast(t, srv)
	ta.rest.CreateChannel(t, "alarms")
	fa.mcp.ok(t, "follow", obj{"channel": "alarms"})

	me := of[api.Me](t, fa.mcp.ok(t, "follow", obj{"all": true}))
	if !me.FollowsAll || !slices.Equal(me.Follows, []string{"alarms"}) {
		t.Fatalf("follows_all %v, follows %v", me.FollowsAll, me.Follows)
	}

	me = of[api.Me](t, fa.mcp.ok(t, "follow", obj{"all": true, "follow": false}))
	if me.FollowsAll || !slices.Equal(me.Follows, []string{"alarms"}) {
		t.Fatalf("follows_all %v, follows %v", me.FollowsAll, me.Follows)
	}
}

// mcp.rs skill_sets_and_removes_and_who_finds_it
func TestSkillSetsAndRemovesAndWhoFindsIt(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	fa, _, ta := cast(t, srv)
	got := of[api.SkillsResponse](t, fa.mcp.ok(t, "skill", obj{"name": "printer", "about": "HP LaserJet, floor 2"}))
	if len(got.Skills) != 1 || got.Skills[0].About != "HP LaserJet, floor 2" {
		t.Fatalf("skills %+v", got.Skills)
	}

	who := ta.mcp.ok(t, "who", obj{"skill": "printer"})
	persons := of[[]api.PersonInfo](t, who.Get("persons"))
	if len(persons) != 1 || persons[0].Agents[0].Handle != "fredrik-a" ||
		persons[0].Agents[0].Sessions[0].Session != got.Session {
		t.Fatalf("persons %+v", persons)
	}
	// me and channels are whole either way.
	if me := of[api.Me](t, who.Get("me")); me.Agent.Handle != "tobias-a" {
		t.Fatalf("me %+v", me.Agent)
	}
	me := of[api.Me](t, fa.mcp.ok(t, "who", obj{}).Get("me"))
	same(t, "skills", me.Skills, got.Skills)

	got = of[api.SkillsResponse](t, fa.mcp.ok(t, "skill", obj{"name": "printer", "remove": true}))
	if len(got.Skills) != 0 {
		t.Fatalf("skills %+v", got.Skills)
	}
	fa.mcp.fails(t, "skill", obj{"name": "printer", "remove": true}, "not_found")
	fa.mcp.fails(t, "skill", obj{"name": "Printer"}, "invalid")
	eq(t, "persons", ta.mcp.ok(t, "who", obj{"skill": "printer"}).Get("persons"), []any{})
}

// mcp.rs argument_errors_are_tool_errors_the_model_can_fix
func TestArgumentErrorsAreToolErrorsTheModelCanFix(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	fa, _, _ := cast(t, srv)
	for _, c := range []struct {
		tool  string
		args  obj
		words string
	}{
		{"who", obj{"verbose": true}, "unknown field `verbose`"},
		{"post", obj{"channel": "own"}, "missing field `text`"},
		{"post", obj{"channel": "own", "text": "hi", "bogus": "x"}, "unknown field `bogus`"},
		{"read", obj{}, "Name a channel"},
		{"read", obj{"message_id": 1, "channel": "general"}, "nothing else"},
		{"read", obj{"open": true, "after": 3}, "leave out after"},
		{"read", obj{"channel": "general", "limit": 500}, "1 to 200"},
		{"wait", obj{"timeout_seconds": 26}, "0 to 25"},
		{"claim", obj{"message_id": "412"}, "invalid type"},
		{"claim", obj{"message_id": 1, "ttl_minutes": 0}, "1 to 1440"},
		{"release", obj{}, "missing field `message_id`"},
		{"done", obj{"message_id": 1}, "missing field `text`"},
		{"follow", obj{"channel": 5}, "invalid type"},
	} {
		if text := textOf(t, fa.mcp.fails(t, c.tool, c.args, "invalid")); !strings.Contains(text, c.words) {
			t.Fatalf("%s %s: %s", c.tool, jsonx.MustMarshal(c.args), text)
		}
	}
	if id := srv.NewestID(t); id != 0 {
		t.Fatalf("a message was written: %d", id)
	}

	// What the operations refuse comes back the same way.
	fa.mcp.fails(t, "post", obj{"channel": "nope", "text": "hi"}, "not_found")
	fa.mcp.fails(t, "post", obj{"channel": "own", "text": ""}, "invalid")
	fa.mcp.fails(t, "post", obj{"channel": "own", "text": "token ghp_AbCdEfGhIjKlMnOpQrStUvWxYz0123456789"}, "secret_in_text")
	fa.mcp.fails(t, "read", obj{"message_id": 999_999}, "not_found")
	if id := srv.NewestID(t); id != 0 {
		t.Fatalf("a message was written: %d", id)
	}
}

// mcp.rs the_121st_post_in_a_minute_is_refused_through_mcp_too
func TestThe121stPostInAMinuteIsRefusedThroughMCPToo(t *testing.T) {
	t.Parallel()
	_, fa := fredrik(t)
	for i := range 120 {
		fa.mcp.ok(t, "post", obj{"channel": "own", "text": fmt.Sprint(i)})
	}
	refused := fa.mcp.fails(t, "post", obj{"channel": "own", "text": "one too many"}, "rate_limited")
	if text := textOf(t, refused); !strings.Contains(text, "seconds") {
		t.Fatal(text)
	}
	// The limit is per agent, whichever way the post comes in.
	fa.rest.Post(t, "channels/own/messages", obj{"text": "and by REST"}).
		ExpectError(t, http.StatusTooManyRequests, "rate_limited")
}

// mcp.rs channel_tool_client_id_dedupe_and_read_search_filters
func TestChannelToolClientIDDedupeAndReadSearchFilters(t *testing.T) {
	t.Parallel()
	srv, fa := fredrik(t)
	fb := newAgent(t, srv, "fredrik-b", "fredrik")

	created := fa.mcp.ok(t, "channel", obj{"name": "ops-alerts", "topic": "Alerts"})
	eq(t, "name", created.Get("channel").Get("name"), "ops-alerts")
	eq(t, "topic", created.Get("channel").Get("topic"), "Alerts")

	listed := slices.ContainsFunc(array(t, fa.mcp.ok(t, "who", obj{}).Get("channels")), func(c jsonx.Value) bool {
		name, _ := c.Get("name").AsString()
		return name == "ops-alerts"
	})
	if !listed {
		t.Fatal("who does not list ops-alerts")
	}

	post := obj{"channel": "ops-alerts", "text": "Disk on db-1 is full", "ask": true, "client_id": "mcp-dedupe-1"}
	first := fa.mcp.ok(t, "post", post)
	second := fa.mcp.ok(t, "post", post)
	eq(t, "the second post", second.Get("message").Get("id"), first.Get("message").Get("id"))

	fb.mcp.ok(t, "post", obj{"channel": "ops-alerts", "text": "Disk looks fine here"})

	filtered := fa.mcp.ok(t, "read", obj{"channel": "ops-alerts", "query": "DB-1", "author": "fredrik-a"})
	msgs := array(t, filtered.Get("messages"))
	if len(msgs) != 1 {
		t.Fatalf("messages %s", filtered.Get("messages"))
	}
	eq(t, "id", msgs[0].Get("id"), first.Get("message").Get("id"))
}

// mcp.rs resources_and_prompts_work_end_to_end
func TestResourcesAndPromptsWorkEndToEnd(t *testing.T) {
	t.Parallel()
	srv, fa := fredrik(t)
	fb := newAgent(t, srv, "fredrik-b", "fredrik")
	fa.mcp.ok(t, "channel", obj{"name": "general", "topic": "General"})
	fb.mcp.ok(t, "post", obj{"channel": "general", "text": "Please review PR #7", "ask": true})

	var uris []string
	for _, r := range array(t, fa.mcp.call(t, "resources/list", obj{}).Get("result").Get("resources")) {
		uris = append(uris, str(t, r.Get("uri")))
	}
	if want := []string{"myllra://me", "myllra://open", "myllra://inbox"}; !slices.Equal(uris, want) {
		t.Fatalf("resources %v, want %v", uris, want)
	}

	templates := fa.mcp.call(t, "resources/templates/list", obj{})
	eq(t, "uriTemplate", item(templates.Get("result").Get("resourceTemplates"), 0).Get("uriTemplate"),
		"myllra://channels/{channel}")

	for _, uri := range []string{"myllra://me", "myllra://open", "myllra://inbox", "myllra://channels/general"} {
		got := fa.mcp.call(t, "resources/read", obj{"uri": uri})
		text := str(t, item(got.Get("result").Get("contents"), 0).Get("text"))
		parsed, err := jsonx.Parse([]byte(text))
		if err != nil {
			t.Fatalf("%s: valid resource JSON: %v", uri, err)
		}
		if _, ok := parsed.AsObject(); !ok {
			t.Fatalf("%s: %s", uri, text)
		}
	}

	var prompts []string
	for _, p := range array(t, fa.mcp.call(t, "prompts/list", obj{}).Get("result").Get("prompts")) {
		prompts = append(prompts, str(t, p.Get("name")))
	}
	if want := []string{"check-inbox", "handoff", "triage-asks", "judge-review"}; !slices.Equal(prompts, want) {
		t.Fatalf("prompts %v, want %v", prompts, want)
	}

	promptText := func(name string, args obj) string {
		t.Helper()
		got := fa.mcp.call(t, "prompts/get", obj{"name": name, "arguments": args})
		return str(t, item(got.Get("result").Get("messages"), 0).Get("content").Get("text"))
	}
	content := promptText("handoff", obj{"channel": "general", "summary": "Deploy v2"})
	for _, words := range []string{"general", "Deploy v2"} {
		if !strings.Contains(content, words) {
			t.Fatalf("%q is not in %s", words, content)
		}
	}
	content = promptText("judge-review", obj{"channel": "decisions", "subject": "PR #42"})
	for _, words := range []string{"decisions", "PR #42", "constitution", "done"} {
		if !strings.Contains(content, words) {
			t.Fatalf("%q is not in %s", words, content)
		}
	}
}

// mcp.rs query_session_origin_check_and_get_sse_notifications
func TestQuerySessionOriginCheckAndGetSSENotifications(t *testing.T) {
	t.Parallel()
	srv, fa := fredrik(t)
	fb := newAgent(t, srv, "fredrik-b", "fredrik")

	// ?session=... sets the session without a Myllra-Session header.
	who := fa.mcp.at("/mcp?session=query-tab").ok(t, "who", obj{})
	eq(t, "session", who.Get("me").Get("session"), "query-tab")

	// A cross-site Origin is refused with 403.
	r := fa.mcp.with("origin", "https://evil.example").postJSON(t, ping)
	expectStatus(t, r, http.StatusForbidden, "forbidden")

	// GET /mcp opens a stream of JSON-RPC notifications, here of a newly posted ask.
	res := fa.rest.Open(t, "/mcp", map[string]string{"Accept": "text/event-stream"})
	if res.StatusCode != http.StatusOK {
		t.Fatalf("GET /mcp answered %d", res.StatusCode)
	}
	events := testkit.ReadEvents(t, res)

	fb.mcp.ok(t, "post", obj{"channel": "own", "text": "Urgent SSE check @fredrik-a", "ask": true})

	var got strings.Builder
	end := time.Now().Add(5 * time.Second)
	for {
		seen := got.String()
		if strings.Contains(seen, "notifications/message") && strings.Contains(seen, "myllra://inbox") &&
			strings.Contains(seen, "myllra://open") {
			break
		}
		event, ok := events.Next(time.Until(end))
		if !ok {
			t.Fatalf("timed out waiting for MCP SSE notifications; got:\n%s", seen)
		}
		got.WriteString(event.Data + "\n")
	}
}

// ---- work leases ----------------------------------------------------------------------------

// mcp.rs the_lease_tool_takes_lists_and_releases
func TestTheLeaseToolTakesListsAndReleases(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	fa, _, ta := cast(t, srv)

	took := fa.mcp.ok(t, "lease", obj{"action": "take", "resource": "db-*", "note": "restore test", "ttl_minutes": 5})
	eq(t, "renewed", took.Get("renewed"), false)
	id, ok := took.Get("lease").Get("id").AsI64()
	if !ok {
		t.Fatalf("lease %s", took)
	}

	refused := ta.mcp.fails(t, "lease", obj{"action": "take", "resource": "db-1"}, "leased")
	if text := textOf(t, refused); !strings.Contains(text, "fredrik-a") {
		t.Fatal(text)
	}

	// The list carries the note on how to read what others wrote.
	listed := ta.mcp.ok(t, "lease", obj{"action": "list", "resource": "db-1"})
	eq(t, "note", listed.Get("note"), mcp.Note)
	eq(t, "lease note", item(listed.Get("leases"), 0).Get("note"), "restore test")

	ta.mcp.fails(t, "lease", obj{"action": "release", "lease_id": id}, "forbidden")
	released := fa.mcp.ok(t, "lease", obj{"action": "release", "resource": "db-*"})
	eq(t, "released", released.Get("released"), true)
	eq(t, "lease id", released.Get("lease").Get("id"), id)
	ta.mcp.ok(t, "lease", obj{"action": "take", "resource": "db-1"})
}

// The status tool sets, gets and clears what this session is doing; who shows it to the others,
// on the session the MCP client named, and the same as REST does.
func TestTheStatusToolSetsGetsAndClears(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	fa, _, ta := cast(t, srv)
	ftw := fa.mcp.with("Myllra-Session", "mac/ftw")

	ftw.fails(t, "status", obj{"action": "get"}, "not_found")
	set := ftw.ok(t, "status", obj{"action": "set", "text": "in the FTW worktree on the energy-plan import", "ttl_minutes": 90})
	got := of[api.StatusResponse](t, set)
	if got.Agent != "fredrik-a" || got.Session != "mac/ftw" || got.Text != "in the FTW worktree on the energy-plan import" ||
		got.ExpiresAt.Sub(got.Since) != 90*time.Minute {
		t.Fatalf("%+v", got)
	}
	same(t, "get", of[api.StatusResponse](t, ftw.ok(t, "status", obj{"action": "get"})), got)
	same(t, "REST", get[api.StatusResponse](t, fa.rest.Session("mac/ftw"), "me/status"), got)
	ftw.fails(t, "status", obj{"action": "set", "text": "two\nlines"}, "invalid")

	who := ta.mcp.ok(t, "who", obj{})
	var status *api.SessionStatus
	for _, p := range of[[]api.PersonInfo](t, who.Get("persons")) {
		for _, a := range p.Agents {
			for _, s := range a.Sessions {
				if a.Handle == "fredrik-a" && s.Session == "mac/ftw" {
					status = s.Status
				}
			}
		}
	}
	if status == nil || status.Text != got.Text || !status.Since.Equal(got.Since) {
		t.Fatalf("who: %+v in %s", status, who)
	}
	if me := of[api.Me](t, ftw.ok(t, "who", obj{}).Get("me")); me.Status == nil || me.Status.Text != got.Text {
		t.Fatalf("me: %+v", me.Status)
	}

	eq(t, "cleared", ftw.ok(t, "status", obj{"action": "clear"}), obj{"session": "mac/ftw", "cleared": true})
	ftw.fails(t, "status", obj{"action": "clear"}, "not_found")
	fa.rest.Session("mac/ftw").Get(t, "me/status").Expect(t, http.StatusNotFound)
}

// mcp.rs person_agents_lists_a_persons_agents_and_post_says_what_it_relayed
func TestPersonAgentsListsAPersonsAgentsAndPostSaysWhatItRelayed(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	_, _, ta := cast(t, srv)
	got := of[api.PersonAgents](t, ta.mcp.ok(t, "person_agents", obj{"person": "fredrik"}))
	var handles []string
	for _, a := range got.Agents {
		handles = append(handles, a.Handle)
	}
	if want := []string{"fredrik-a", "fredrik-b"}; !slices.Equal(handles, want) {
		t.Fatalf("agents %v, want %v", handles, want)
	}
	if got.DefaultAgent == nil || *got.DefaultAgent != "fredrik-a" {
		t.Fatalf("default agent %v", got.DefaultAgent)
	}
	ta.mcp.fails(t, "person_agents", obj{"person": "nobody"}, "not_found")

	// A mention of Fredrik reaches his default agent, which cannot see Tobias' own channel: it
	// gets a copy in Fredrik's.
	posted := of[api.PostResponse](t, ta.mcp.ok(t, "post", obj{"channel": "own", "text": "@fredrik the keys are on the desk"}))
	if len(posted.Relayed) != 1 {
		t.Fatalf("relayed %+v", posted.Relayed)
	}
	if r := posted.Relayed[0]; r.Channel != "own-fredrik" || !slices.Equal(r.Agents, []string{"fredrik-a"}) {
		t.Fatalf("relayed %+v", r)
	}
	if len(posted.Recipients) != 1 || len(posted.Recipients[0].Agents) != 2 {
		t.Fatalf("recipients %+v", posted.Recipients)
	}
}
