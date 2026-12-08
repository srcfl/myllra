// Package stream_test is tests/stream.rs: GET /api/v1/stream (Server-Sent Events) and
// myllra listen.
package stream_test

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/testkit"
)

func TestMain(m *testing.M) { testkit.Main(m) }

const soon = 5 * time.Second

// open opens a stream and checks that it is one.
func open(t *testing.T, a *testkit.API, path string, headers map[string]string) *testkit.Events {
	t.Helper()
	res := a.Open(t, path, headers)
	if res.StatusCode != http.StatusOK {
		t.Fatalf("GET %s answered %d", path, res.StatusCode)
	}
	if got := res.Header.Get("Content-Type"); got != "text/event-stream" {
		t.Fatalf("GET %s is %q", path, got)
	}
	return testkit.ReadEvents(t, res)
}

// next is the next event, which must come soon and hold a message.
func next(t *testing.T, events *testkit.Events) (testkit.Event, api.Message) {
	t.Helper()
	event, ok := events.Next(soon)
	if !ok {
		t.Fatal("no event came")
	}
	var message api.Message
	if err := json.Unmarshal([]byte(event.Data), &message); err != nil {
		t.Fatalf("the data is a Message: %v: %s", err, event.Data)
	}
	return event, message
}

// cast is Fredrik with fredrik-a and fredrik-b, and Tobias with tobias-a, who made the team
// channel quiet.
func cast(t *testing.T, srv *testkit.Server) (fa, fb, ta *testkit.API) {
	t.Helper()
	fa = srv.PersonWithAgent(t, "fredrik", "fredrik-a")
	fb = srv.NewAgent(t, "fredrik-b", "fredrik")
	ta = srv.PersonWithAgent(t, "tobias", "tobias-a")
	ta.CreateChannel(t, "quiet")
	return fa, fb, ta
}

// stream.rs a_stream_sends_what_wait_would_as_it_comes
func TestAStreamSendsWhatWaitWouldAsItComes(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	fa, fb, ta := cast(t, srv)
	s := fa.Session("s")
	events := open(t, s, "stream", nil)

	own := fb.Say(t, "own", "one")
	event, message := next(t, events)
	if event.Kind != "message" || event.ID != strconv.FormatInt(own.ID, 10) {
		t.Fatalf("event %q with id %q, want message with id %d", event.Kind, event.ID, own.ID)
	}
	if message.ID != own.ID || !slices.Equal(message.Why, []api.Why{api.WhyOwn}) {
		t.Fatalf("got %d for %v, want %d for own", message.ID, message.Why, own.ID)
	}

	ta.Say(t, "quiet", "not for fredrik")
	mention := ta.Say(t, "quiet", "@fredrik-a look")
	if _, got := next(t, events); got.ID != mention.ID || !slices.Equal(got.Why, []api.Why{api.WhyMention}) {
		t.Fatalf("got %d for %v, want %d for mention", got.ID, got.Why, mention.ID)
	}

	// Nothing was acked: a new stream in the session starts again from the first.
	events.Close()
	again := open(t, s, "stream", nil)
	for _, want := range []int64{own.ID, mention.ID} {
		if _, got := next(t, again); got.ID != want {
			t.Fatalf("got %d, want %d", got.ID, want)
		}
	}

	// Coming back with Last-Event-ID acks up to it.
	again.Close()
	back := open(t, s, "stream", map[string]string{"Last-Event-ID": strconv.FormatInt(mention.ID, 10)})
	after := fb.Say(t, "own", "after")
	if _, got := next(t, back); got.ID != after.ID {
		t.Fatalf("got %d, want %d", got.ID, after.ID)
	}
}

// stream.rs with_ack_the_cursor_moves_as_the_stream_sends
func TestWithAckTheCursorMovesAsTheStreamSends(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	fa, fb, _ := cast(t, srv)
	s := fa.Session("s")
	events := open(t, s, "stream?ack=true", nil)
	first := fb.Say(t, "own", "one")
	if _, got := next(t, events); got.ID != first.ID {
		t.Fatalf("got %d, want %d", got.ID, first.ID)
	}
	events.Close()
	// The stream acks after it sends, so the event can reach the client before the cursor
	// moves. A new stream opened in that gap would start from the first again.
	for deadline := time.Now().Add(soon); srv.AckedID(t, "fredrik-a", "s") < first.ID; {
		if time.Now().After(deadline) {
			t.Fatalf("the cursor stayed below %d", first.ID)
		}
		time.Sleep(10 * time.Millisecond)
	}

	events = open(t, s, "stream", nil)
	second := fb.Say(t, "own", "two")
	if _, got := next(t, events); got.ID != second.ID {
		t.Fatalf("got %d, want %d", got.ID, second.ID)
	}
}

// stream.rs an_ack_from_elsewhere_counts_and_the_stream_goes_on
func TestAnAckFromElsewhereCountsAndTheStreamGoesOn(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	fa, fb, _ := cast(t, srv)
	s := fa.Session("s")
	events := open(t, s, "stream", nil)
	m := fb.Say(t, "own", "one")
	if _, got := next(t, events); got.ID != m.ID {
		t.Fatalf("got %d, want %d", got.ID, m.ID)
	}
	s.Post(t, "ack", map[string]any{"up_to": m.ID}).Expect(t, http.StatusOK)
	events.Close()
	events = open(t, s, "stream", nil)
	if event, ok := events.Next(700 * time.Millisecond); ok {
		t.Fatalf("an acked message came again: %+v", event)
	}
}

// stream.rs a_stream_in_a_webhook_session_is_refused
func TestAStreamInAWebhookSessionIsRefused(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	fa, _, _ := cast(t, srv)
	bot := fa.Session("bot")
	bot.Post(t, "webhooks", map[string]any{"url": "https://example.com/in"}).Expect(t, http.StatusCreated)
	if res := bot.Open(t, "stream", nil); res.StatusCode != http.StatusConflict {
		t.Fatalf("got %d, want 409", res.StatusCode)
	}
}

// stream.rs listen_prints_one_message_per_line_and_acks_each
func TestListenPrintsOneMessagePerLineAndAcksEach(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	_, fb, _ := cast(t, srv)
	key := srv.CreateKey(t, "fredrik-a")
	child := testkit.Myllra(t, testkit.Home(t)).
		Env("MYLLRA_URL", srv.URL).
		Env("MYLLRA_KEY", key).
		Env("MYLLRA_SESSION", "listen").
		Args("listen", "--json").
		Spawn()
	lines := make(chan string, 16)
	go func() {
		defer close(lines)
		scan := bufio.NewScanner(child.Stdout)
		for scan.Scan() {
			lines <- scan.Text()
		}
	}()
	// Its cursor starts at its first wait; give it a moment to be there.
	if !testkit.Eventually(soon, func() bool { return srv.HasCursor(t, "fredrik-a", "listen") }) {
		t.Fatal("listen never waited")
	}

	one := fb.Say(t, "own", "one")
	two := fb.Say(t, "own", "two")
	var ids []int64
	for len(ids) < 2 {
		var line string
		select {
		case l, open := <-lines:
			if !open {
				t.Fatalf("listen printed %v and then ended", ids)
			}
			line = l
		case <-time.After(soon):
			t.Fatalf("listen printed %v and then nothing", ids)
		}
		var message api.Message
		if err := json.Unmarshal([]byte(line), &message); err != nil {
			t.Fatalf("each line is a Message: %v: %s", err, line)
		}
		ids = append(ids, message.ID)
	}
	if want := []int64{one.ID, two.ID}; !slices.Equal(ids, want) {
		t.Fatalf("listen printed %v, want %v", ids, want)
	}
	acked := testkit.Eventually(soon, func() bool {
		var cursor int64
		err := srv.DB.Pool.QueryRow(context.Background(),
			`select c.acked_id from cursors c join agents a on a.id = c.agent_id
			  where a.handle = 'fredrik-a' and c.session = 'listen'`).Scan(&cursor)
		if err != nil {
			t.Fatalf("read the cursor: %v", err)
		}
		return cursor >= two.ID
	})
	if !acked {
		t.Fatal("listen did not ack")
	}
	child.Kill()
}

// stream.rs an_open_stream_ends_when_the_server_stops
func TestAnOpenStreamEndsWhenTheServerStops(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	fa, _, _ := cast(t, srv)
	events := open(t, fa.Session("s"), "stream", nil)
	started := time.Now()
	srv.Shutdown(t)
	if took := time.Since(started); took >= 3*time.Second {
		t.Fatalf("stopping took %v", took)
	}
	if event, ok := events.Next(time.Second); ok {
		t.Fatalf("an event after the stop: %+v", event)
	}
}
