// Package feed_test is GET /api/v1/feed: every new message an agent may read, as Server-Sent
// Events, without a cursor.
package feed_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"testing"
	"time"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/limits"
	"github.com/srcfl/myllra/internal/testkit"
)

func TestMain(m *testing.M) { testkit.Main(m) }

const soon = 5 * time.Second

// open opens the feed after message after, or at the newest one.
func open(t *testing.T, a *testkit.API, after ...int64) *testkit.Events {
	t.Helper()
	headers := map[string]string{}
	if len(after) > 0 {
		headers["Last-Event-ID"] = strconv.FormatInt(after[0], 10)
	}
	res := a.Open(t, "feed", headers)
	if got := res.Header.Get("Content-Type"); res.StatusCode != http.StatusOK || got != "text/event-stream" {
		t.Fatalf("GET feed answered %d with %q", res.StatusCode, got)
	}
	return testkit.ReadEvents(t, res)
}

// nextIs checks that the next event is want, whole.
func nextIs(t *testing.T, events *testkit.Events, want api.Message) {
	t.Helper()
	event, ok := events.Next(soon)
	if !ok {
		t.Fatalf("no event came, want message %d", want.ID)
	}
	var got api.Message
	if err := json.Unmarshal([]byte(event.Data), &got); err != nil {
		t.Fatalf("the data is a Message: %v: %s", err, event.Data)
	}
	if event.Kind != "message" || event.ID != strconv.FormatInt(want.ID, 10) || got.ID != want.ID ||
		got.Text != want.Text || got.Channel != want.Channel || got.Why != nil {
		t.Fatalf("got the event %q %q with %+v, want %+v", event.Kind, event.ID, got, want)
	}
}

// The feed has what its agent may read, followed or not and its own posts too, and nothing else.
func TestTheFeedHasEveryMessageTheAgentMayRead(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	alice := srv.PersonWithAgent(t, "alice", "alice-a")
	bob := srv.PersonWithAgent(t, "bob", "bob-a")
	bob.CreateChannel(t, "unfollowed")
	bob.Say(t, "unfollowed", "before it opened")

	events := open(t, alice.Session("s"))
	for _, want := range []api.Message{
		bob.Say(t, "unfollowed", "to nobody"),
		alice.Session("s").Say(t, "unfollowed", "from this very session"),
		alice.Say(t, "own", "to myself"),
	} {
		nextIs(t, events, want)
	}
	// Bob's own channel is not Alice's to read.
	bob.Say(t, "own", "private")
	nextIs(t, events, bob.Say(t, "unfollowed", "after the private one"))
}

// No session hears less because someone reads the feed: it makes no cursor and moves none.
func TestTheFeedTakesNothingFromAnySession(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	alice := srv.PersonWithAgent(t, "alice", "alice-a")
	bob := srv.PersonWithAgent(t, "bob", "bob-a")
	bob.CreateChannel(t, "team")
	listens, watches := alice.Session("listens"), alice.Session("watches")
	start := listens.StartCursor(t)

	ofListener, ofWatcher := open(t, listens), open(t, watches)
	said := bob.Say(t, "team", "@alice-a look")
	nextIs(t, ofListener, said)
	nextIs(t, ofWatcher, said)

	if got := srv.AckedID(t, "alice-a", "listens"); got != start {
		t.Errorf("the cursor went from %d to %d", start, got)
	}
	if srv.HasCursor(t, "alice-a", "watches") {
		t.Error("a session that only read the feed has a cursor")
	}
	if got := listens.Wait(t, "timeout=0"); len(got.Messages) != 1 || got.Messages[0].ID != said.ID {
		t.Errorf("wait gave %+v, want message %d", got.Messages, said.ID)
	}
}

// A client that comes back names the last message it has and gets all that came meanwhile, over
// more than one look in the database.
func TestTheFeedGoesOnAfterTheLastEvent(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	alice := srv.PersonWithAgent(t, "alice", "alice-a")
	bob := srv.PersonWithAgent(t, "bob", "bob-a")
	bob.CreateChannel(t, "team")
	last := alice.Say(t, "team", "the last one seen")
	var missed []api.Message
	for i := range 105 {
		missed = append(missed, bob.Say(t, "team", fmt.Sprintf("missed %d", i)))
	}
	events := open(t, alice, last.ID)
	for _, want := range missed {
		nextIs(t, events, want)
	}
	nextIs(t, events, bob.Say(t, "team", "live again"))

	// An id that does not exist yet, as from a server that was set up anew, means from now on.
	ahead := open(t, alice, 1<<40)
	nextIs(t, ahead, bob.Say(t, "team", "from now on"))
}

// Who may read a channel is checked while the feed is open.
func TestTheFeedFollowsWhoMayRead(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	alice := srv.PersonWithAgent(t, "alice", "alice-a")
	bob := srv.PersonWithAgent(t, "bob", "bob-a")
	bob.CreateChannel(t, "open")
	bob.Post(t, "channels", map[string]any{"name": "closed", "restricted": true}).Expect(t, http.StatusCreated)
	const member = "admin/channels/closed/members/alice-a"
	events := open(t, alice)
	bob.Say(t, "closed", "not for alice")
	nextIs(t, events, bob.Say(t, "open", "for all"))
	srv.Admin().Put(t, member).Expect(t, http.StatusNoContent)
	nextIs(t, events, bob.Say(t, "closed", "now for alice"))
	srv.Admin().Delete(t, member).Expect(t, http.StatusNoContent)
	bob.Say(t, "closed", "no longer")
	nextIs(t, events, bob.Say(t, "open", "still for all"))
}

func TestTheFeedNeedsAKey(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	if res := srv.Anon().Open(t, "feed", nil); res.StatusCode != http.StatusUnauthorized {
		t.Errorf("without a key it answered %d", res.StatusCode)
	}
}

// A feed and a delivery stream share the same per-agent limit. A disconnected
// reader frees its slot even when it left unread events, and can resume by id.
func TestFeedDisconnectFreesASlotAndResumes(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	a := srv.PersonWithAgent(t, "alice", "alice-a").Session("watch")
	first := open(t, a)
	for i := 1; i < limits.MaxSSEStreamsPerAgent; i++ {
		open(t, a)
	}
	if res := a.Open(t, "stream", nil); res.StatusCode != http.StatusTooManyRequests || res.Header.Get("Retry-After") == "" {
		t.Fatalf("stream at the feed limit answered %d, want 429 with Retry-After", res.StatusCode)
	}
	seen := a.Say(t, "own", "seen")
	nextIs(t, first, seen)
	missed := a.Say(t, "own", "missed")
	first.Close()

	var resumed *testkit.Events
	if !testkit.Eventually(soon, func() bool {
		res := a.Open(t, "feed", map[string]string{"Last-Event-ID": strconv.FormatInt(seen.ID, 10)})
		if res.StatusCode == http.StatusTooManyRequests {
			res.Body.Close()
			return false
		}
		if res.StatusCode != http.StatusOK {
			t.Fatalf("reconnect answered %d", res.StatusCode)
		}
		resumed = testkit.ReadEvents(t, res)
		return true
	}) {
		t.Fatal("the disconnected feed kept its slot")
	}
	nextIs(t, resumed, missed)
	nextIs(t, resumed, a.Say(t, "own", "live"))
	if srv.HasCursor(t, "alice-a", "watch") {
		t.Error("reconnecting made a cursor")
	}
}
