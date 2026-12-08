// Package delivery is tests/delivery.rs: wait and ack: who gets what, when, and the cursor.
package delivery

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/jsonx"
	"github.com/srcfl/myllra/internal/testkit"
)

func TestMain(m *testing.M) { testkit.Main(m) }

func ids(w api.WaitResponse) []int64 {
	out := []int64{}
	for _, m := range w.Messages {
		out = append(out, m.ID)
	}
	return out
}

// expectIDs fails t unless the wait brought exactly these messages, in this order.
func expectIDs(t *testing.T, w api.WaitResponse, want ...int64) {
	t.Helper()
	if got := ids(w); !slices.Equal(got, want) {
		t.Fatalf("the wait brought %v, expected %v: %+v", got, want, w)
	}
}

// expectNothing fails t unless the wait brought no message.
func expectNothing(t *testing.T, w api.WaitResponse) {
	t.Helper()
	expectIDs(t, w)
}

// reason is a message a wait brought and why it did.
type reason struct {
	id  int64
	why []api.Why
}

func reasons(w api.WaitResponse) []reason {
	out := []reason{}
	for _, m := range w.Messages {
		out = append(out, reason{m.ID, m.Why})
	}
	return out
}

func expectReasons(t *testing.T, w api.WaitResponse, want ...reason) {
	t.Helper()
	got := reasons(w)
	if !slices.EqualFunc(got, want, func(a, b reason) bool { return a.id == b.id && slices.Equal(a.why, b.why) }) {
		t.Fatalf("the wait brought %v, expected %v", got, want)
	}
}

// expectWhy fails t unless the wait's first message came for exactly these reasons.
func expectWhy(t *testing.T, w api.WaitResponse, want ...api.Why) {
	t.Helper()
	if len(w.Messages) == 0 || !slices.Equal(w.Messages[0].Why, want) {
		t.Fatalf("expected the first message for %v: %+v", want, w)
	}
}

// cast is Fredrik with agents fredrik-a and fredrik-b, Tobias with tobias-a, and the team
// channels general and quiet.
func cast(t *testing.T, srv *testkit.Server) (fa, fb, ta *testkit.API) {
	t.Helper()
	fa = srv.PersonWithAgent(t, "fredrik", "fredrik-a")
	fb = srv.NewAgent(t, "fredrik-b", "fredrik")
	ta = srv.PersonWithAgent(t, "tobias", "tobias-a")
	ta.CreateChannel(t, "general")
	ta.CreateChannel(t, "quiet")
	return fa, fb, ta
}

// post posts body to the channel and expects 201.
func post(t *testing.T, a *testkit.API, channel string, body map[string]any) api.PostResponse {
	t.Helper()
	var posted api.PostResponse
	a.Post(t, "channels/"+channel+"/messages", body).Expect(t, http.StatusCreated).JSON(t, &posted)
	return posted
}

// direct is the client of goroutines that are not the test's own. testkit's methods fail the
// test, which only its own goroutine may do, so these goroutines send requests that the test
// made with API.Request, and hand back what went wrong. Go never sends a request to a loopback
// address through a proxy.
var direct = &http.Client{Timeout: time.Minute}

// send sends req and reads the whole answer, from any goroutine.
func send(req *http.Request) (testkit.Resp, error) {
	res, err := direct.Do(req)
	if err != nil {
		return testkit.Resp{}, err
	}
	defer res.Body.Close()
	body, err := io.ReadAll(res.Body)
	if err != nil {
		return testkit.Resp{}, err
	}
	return testkit.Resp{Status: res.StatusCode, Header: res.Header, Body: body}, nil
}

// pending is a request sent on a goroutine of its own, as tokio::spawn sent it, so the test goes
// on while the server holds it. Only the test's goroutine looks at the answer.
type pending struct {
	done chan struct{}
	resp testkit.Resp
	err  error
}

// background sends a GET of path, as the client a, on a goroutine of its own.
func background(t *testing.T, a *testkit.API, path string) *pending {
	t.Helper()
	req := a.Request(t, http.MethodGet, path, nil)
	p := &pending{done: make(chan struct{})}
	go func() {
		defer close(p.done)
		p.resp, p.err = send(req)
	}()
	return p
}

// finished reports whether the answer has come (JoinHandle::is_finished).
func (p *pending) finished() bool {
	select {
	case <-p.done:
		return true
	default:
		return false
	}
}

// within is the answer, and fails t unless it comes within d.
func (p *pending) within(t *testing.T, d time.Duration, expect string) testkit.Resp {
	t.Helper()
	select {
	case <-p.done:
	case <-time.After(d):
		t.Fatalf("expected %s within %v", expect, d)
	}
	if p.err != nil {
		t.Fatalf("the request reaches the server: %v", p.err)
	}
	return p.resp
}

func TestEachReasonComesBackInWhy(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	fa, fb, ta := cast(t, srv)
	fa = fa.Session("s1")
	fa.StartCursor(t)

	// own: another agent of the same person posts in the own channel.
	own := fb.Say(t, "own", "for my sessions")
	// mention, of the agent and of its person.
	toAgent := ta.Say(t, "quiet", "@fredrik-a look")
	toPerson := ta.Say(t, "quiet", "@fredrik look")
	// reply: an answer to a message this session wrote.
	mine := fa.Say(t, "quiet", "who knows?")
	reply := post(t, ta, "quiet", map[string]any{"text": "I do", "reply_to": mine.ID})
	// none: a plain message in a channel fa does not follow.
	ta.Say(t, "quiet", "nothing for fredrik")
	// follow, and two reasons at once.
	fa.Follow(t, "general")
	followed := ta.Say(t, "general", "news")
	both := fb.Say(t, "own", "@fredrik-a both")

	got := fa.Wait(t, "timeout=0")
	expectReasons(t, got,
		reason{own.ID, []api.Why{api.WhyOwn}},
		reason{toAgent.ID, []api.Why{api.WhyMention}},
		reason{toPerson.ID, []api.Why{api.WhyMention}},
		reason{reply.Message.ID, []api.Why{api.WhyReply}},
		reason{followed.ID, []api.Why{api.WhyFollow}},
		reason{both.ID, []api.Why{api.WhyOwn, api.WhyMention}},
	)
	if got.More {
		t.Fatal("more is set with nothing left")
	}
}

func TestAReplyReachesOnlyTheSessionThatWrote(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	fa, _, ta := cast(t, srv)
	s1, s2 := fa.Session("s1"), fa.Session("s2")
	s1.StartCursor(t)
	s2.StartCursor(t)
	mine := s1.Say(t, "quiet", "question")
	answer := post(t, ta, "quiet", map[string]any{"text": "answer", "reply_to": mine.ID})
	expectIDs(t, s1.Wait(t, "timeout=0"), answer.Message.ID)
	expectNothing(t, s2.Wait(t, "timeout=0"))
}

func TestASessionDoesNotGetItsOwnMessagesButAnotherSessionDoes(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	fa := srv.PersonWithAgent(t, "fredrik", "fredrik-a")
	s1, s2 := fa.Session("s1"), fa.Session("s2")
	s1.StartCursor(t)
	s2.StartCursor(t)
	m := s1.Say(t, "own", "I changed the API")
	expectNothing(t, s1.Wait(t, "timeout=0"))
	got := s2.Wait(t, "timeout=0")
	expectIDs(t, got, m.ID)
	expectWhy(t, got, api.WhyOwn)
}

func TestAHeldWaitWakesSoonAfterAPost(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	fa, fb, _ := cast(t, srv)
	fa.StartCursor(t)
	held := background(t, fa, "wait?timeout=20")
	// Give the wait time to start holding. If it has not yet, it finds the message on its first
	// look and the test still passes; it then proves less, never something false.
	time.Sleep(500 * time.Millisecond)
	if held.finished() {
		t.Fatal("the wait returned with nothing to return")
	}
	// Three seconds leave room for a loaded machine and are still short of the 5-second second
	// look, so only the notification can have woken the wait in time.
	const deadline = 3 * time.Second
	postedAt := time.Now()
	m := fb.Say(t, "own", "wake up")
	var got api.WaitResponse
	held.within(t, deadline, "the wait to answer within three seconds of the post").Expect(t, http.StatusOK).JSON(t, &got)
	expectIDs(t, got, m.ID)
	if took := time.Since(postedAt); took >= deadline {
		t.Fatalf("the wait answered %v after the post", took)
	}
}

func TestAWaitWithNothingAnswersEmptyAfterItsTimeout(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	fa := srv.PersonWithAgent(t, "fredrik", "fredrik-a")
	cursor := fa.StartCursor(t)
	started := time.Now()
	got := fa.Wait(t, "timeout=1")
	took := time.Since(started)
	expectNothing(t, got)
	if got.More || got.Cursor != cursor {
		t.Fatalf("expected no more and the cursor at %d: %+v", cursor, got)
	}
	if took < time.Second || took >= 4*time.Second {
		t.Fatalf("answered after %v", took)
	}

	for _, bad := range []string{"timeout=26", "limit=0", "limit=101", "timeout=x", "ack=maybe"} {
		fa.Get(t, "wait?"+bad).ExpectError(t, http.StatusBadRequest, "invalid")
	}
}

func TestWithoutAckAMessageComesAgain(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	fa, fb, _ := cast(t, srv)
	start := fa.StartCursor(t)
	m1 := fb.Say(t, "own", "one")
	m2 := fb.Say(t, "own", "two")

	first := fa.Wait(t, "timeout=0")
	expectIDs(t, first, m1.ID, m2.ID)
	if first.Cursor != start {
		t.Fatalf("wait without ack moved the cursor from %d to %d", start, first.Cursor)
	}
	expectIDs(t, fa.Wait(t, "timeout=0"), m1.ID, m2.ID)

	if acked := ack(t, fa, m1.ID); acked != m1.ID {
		t.Fatalf("the ack left the cursor at %d", acked)
	}
	expectIDs(t, fa.Wait(t, "timeout=0"), m2.ID)

	withAck := fa.Wait(t, "timeout=0&ack=true")
	expectIDs(t, withAck, m2.ID)
	if withAck.Cursor != m2.ID {
		t.Fatalf("ack=true left the cursor at %d", withAck.Cursor)
	}
	expectNothing(t, fa.Wait(t, "timeout=0"))
}

// ack acks up to the id and gives the cursor after it.
func ack(t *testing.T, a *testkit.API, upTo int64) int64 {
	t.Helper()
	var acked api.AckResponse
	a.Post(t, "ack", map[string]any{"up_to": upTo}).Expect(t, http.StatusOK).JSON(t, &acked)
	return acked.Cursor
}

func TestAckNeverMovesBackOrPastTheNewestID(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	fa, fb, _ := cast(t, srv)
	fa.StartCursor(t)
	m1 := fb.Say(t, "own", "one")
	m2 := fb.Say(t, "own", "two")
	for _, c := range []struct {
		upTo int64
		why  string
	}{
		{m2.ID, "forward"},
		{m1.ID, "never back"},
		{0, "not to 0"},
		{-5, "not below 0"},
		{m2.ID + 1000, "never past the newest"},
	} {
		if got := ack(t, fa, c.upTo); got != m2.ID {
			t.Fatalf("%s: an ack up to %d left the cursor at %d, expected %d", c.why, c.upTo, got, m2.ID)
		}
	}

	// The first ack of a new session starts it at the newest id, wherever it points.
	if got := ack(t, fa.Session("fresh"), 0); got != m2.ID {
		t.Fatalf("a new session's first ack left its cursor at %d, expected %d", got, m2.ID)
	}

	fa.Post(t, "ack", map[string]any{"up_to": "x"}).ExpectError(t, http.StatusBadRequest, "invalid")
}

func TestANewSessionStartsFromNow(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	fa, fb, _ := cast(t, srv)
	old := fb.Say(t, "own", "before the session")
	got := fa.Session("new").Wait(t, "timeout=0")
	expectNothing(t, got)
	if got.Cursor != old.ID {
		t.Fatalf("the new session's cursor is %d, expected %d", got.Cursor, old.ID)
	}
	later := fb.Say(t, "own", "after")
	expectIDs(t, fa.Session("new").Wait(t, "timeout=0"), later.ID)
}

func TestTheCursorMovesUpAfterAnEmptyLook(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	fa, _, ta := cast(t, srv)
	start := fa.StartCursor(t)
	var last int64
	for i := range 3 {
		last = ta.Say(t, "quiet", fmt.Sprintf("not for fredrik %d", i)).ID
	}
	got := fa.Wait(t, "timeout=0")
	expectNothing(t, got)
	if got.Cursor <= start || got.Cursor != last {
		t.Fatalf("the cursor is %d, expected %d (it started at %d)", got.Cursor, last, start)
	}

	// A follow counts from now on: the older messages stay behind the cursor.
	fa.Follow(t, "quiet")
	expectNothing(t, fa.Wait(t, "timeout=0"))
	next := ta.Say(t, "quiet", "now it counts")
	expectIDs(t, fa.Wait(t, "timeout=0"), next.ID)
}

func TestTheCursorNeverPassesAMessageReturnedButNotAcked(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	fa, fb, ta := cast(t, srv)
	fa.StartCursor(t)
	m := fb.Say(t, "own", "for fredrik")
	ta.Say(t, "quiet", "not for fredrik")
	got := fa.Wait(t, "timeout=0")
	expectIDs(t, got, m.ID)
	if got.Cursor >= m.ID {
		t.Fatalf("the cursor %d passed %d, which was returned but not acked", got.Cursor, m.ID)
	}
	// Still there on the next look.
	expectIDs(t, fa.Wait(t, "timeout=0"), m.ID)
}

func TestLimitAndMore(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	fa, fb, _ := cast(t, srv)
	fa.StartCursor(t)
	m1 := fb.Say(t, "own", "1")
	m2 := fb.Say(t, "own", "2")
	m3 := fb.Say(t, "own", "3")
	got := fa.Wait(t, "timeout=0&limit=2&ack=true")
	expectIDs(t, got, m1.ID, m2.ID)
	if !got.More || got.Cursor != m2.ID {
		t.Fatalf("expected more and the cursor at %d: %+v", m2.ID, got)
	}
	rest := fa.Wait(t, "timeout=0&limit=2&ack=true")
	expectIDs(t, rest, m3.ID)
	if rest.More {
		t.Fatal("more is set with nothing left")
	}
}

// me is GET /api/v1/me.
func me(t *testing.T, a *testkit.API) api.Me {
	t.Helper()
	var got api.Me
	a.Get(t, "me").Expect(t, http.StatusOK).JSON(t, &got)
	return got
}

func TestFollowAllBringsEveryTeamChannelAndLaterOnes(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	fa, fb, ta := cast(t, srv)
	fa.StartCursor(t)
	fb.StartCursor(t)
	fa.Put(t, "me/follow-all").Expect(t, http.StatusNoContent)
	fa.Put(t, "me/follow-all").Expect(t, http.StatusNoContent)
	if got := me(t, fa); !got.FollowsAll || len(got.Follows) != 0 {
		t.Fatalf("expected follows_all and no follows by name: %+v", got)
	}

	general := ta.Say(t, "general", "in general")
	ta.CreateChannel(t, "later")
	later := ta.Say(t, "later", "in a channel made after")
	// Another person's own channel stays out of reach.
	ta.Say(t, "own", "for tobias only")
	ask := ta.Ask(t, "quiet", "who can look?")

	expectReasons(t, fa.Wait(t, "timeout=0&ack=true"),
		reason{general.ID, []api.Why{api.WhyFollow}},
		reason{later.ID, []api.Why{api.WhyFollow}},
		reason{ask.ID, []api.Why{api.WhyFollow}},
	)
	// The open ask counts for fa, and not for fb: follow-all belongs to one agent.
	if got := me(t, fa).OpenAsks; got != 1 {
		t.Fatalf("fa has %d open asks, expected 1", got)
	}
	if got := me(t, fb).OpenAsks; got != 0 {
		t.Fatalf("fb has %d open asks, expected 0", got)
	}
	expectNothing(t, fb.Wait(t, "timeout=0"))

	// Every team channel shows as followed, the own channel too.
	var list api.ChannelsResponse
	fa.Get(t, "channels").Expect(t, http.StatusOK).JSON(t, &list)
	for _, c := range list.Channels {
		if !c.Following {
			t.Fatalf("#%s is not followed: %+v", c.Name, list)
		}
	}

	// Stopping keeps the channels followed by name.
	fa.Follow(t, "quiet")
	fa.Delete(t, "me/follow-all").Expect(t, http.StatusNoContent)
	fa.Delete(t, "me/follow-all").Expect(t, http.StatusNoContent)
	if got := me(t, fa); got.FollowsAll || !slices.Equal(got.Follows, []string{"quiet"}) {
		t.Fatalf("expected only quiet followed, by name: %+v", got)
	}
	ta.Say(t, "general", "no longer for fa")
	quiet := ta.Say(t, "quiet", "still for fa")
	expectIDs(t, fa.Wait(t, "timeout=0"), quiet.ID)
}

func TestMessagesFromAnotherPersonsOwnChannelArriveOnlyAsARelayedCopy(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	fa, _, ta := cast(t, srv)
	fa.StartCursor(t)
	original := ta.Say(t, "own", "@fredrik-a you cannot see this")
	// The original stays in #own-tobias; what arrives is the relayed copy in fredrik's own
	// channel (SPEC.md, "Reaching a person").
	got := fa.Wait(t, "timeout=0")
	if slices.Contains(ids(got), original.ID) {
		t.Fatalf("the original reached fredrik: %+v", got)
	}
	if len(got.Messages) != 1 || got.Messages[0].Channel != "own-fredrik" {
		t.Fatalf("expected one copy in #own-fredrik: %+v", got)
	}
}

func TestAHeldWaitAnswersWhenTheServerStops(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	fa := srv.PersonWithAgent(t, "fredrik", "fredrik-a")
	fa.StartCursor(t)
	held := background(t, fa, "wait?timeout=25")
	time.Sleep(300 * time.Millisecond)
	started := time.Now()
	srv.Shutdown(t)
	if took := time.Since(started); took >= 10*time.Second {
		t.Fatalf("shutdown took %v", took)
	}
	var got api.WaitResponse
	held.within(t, 5*time.Second, "the wait to answer").Expect(t, http.StatusOK).JSON(t, &got)
	expectNothing(t, got)
}

// Many writers at once, one reader that waits and acks: the reader gets every message once,
// with ids that only rise.
func TestUnderConcurrentWritersNothingIsMissedAndIDsRise(t *testing.T) {
	t.Parallel()
	const writers, each = 8, 25
	srv := testkit.Start(t)
	reader := srv.PersonWithAgent(t, "reader", "reader-a")
	srv.CreatePerson(t, "crowd")
	reader.CreateChannel(t, "load")
	reader.Follow(t, "load")
	reader.StartCursor(t)

	// Every request is made here, on the test's goroutine; the writers and the reader only send
	// them, and hand back what they got.
	type written struct {
		ids []int64
		err error
	}
	wrote := make(chan written, writers)
	for w := range writers {
		writer := srv.NewAgent(t, fmt.Sprintf("writer-%d", w), "crowd")
		var posts []*http.Request
		for i := range each {
			text := map[string]any{"text": fmt.Sprintf("w%d m%d", w, i)}
			posts = append(posts, writer.Request(t, http.MethodPost, "channels/load/messages", jsonx.MustMarshal(text)))
		}
		go func() {
			var out written
			for _, req := range posts {
				id, err := postedID(req)
				if err != nil {
					out.err = err
					break
				}
				out.ids = append(out.ids, id)
			}
			wrote <- out
		}()
	}

	type read struct {
		ids []int64
		err error
	}
	waitReq := reader.Request(t, http.MethodGet, "wait?timeout=5&limit=100&ack=true", nil)
	readDone := make(chan read, 1)
	go func() {
		var out read
		deadline := time.Now().Add(60 * time.Second)
		for len(out.ids) < writers*each && time.Now().Before(deadline) {
			got, err := waited(waitReq.Clone(context.Background()))
			if err != nil {
				out.err = err
				break
			}
			out.ids = append(out.ids, ids(got)...)
		}
		readDone <- out
	}()

	posted := map[int64]bool{}
	for range writers {
		w := <-wrote
		if w.err != nil {
			t.Fatalf("a writer: %v", w.err)
		}
		for _, id := range w.ids {
			posted[id] = true
		}
	}
	r := <-readDone
	if r.err != nil {
		t.Fatalf("the reader: %v", r.err)
	}
	seen := r.ids
	for i := 1; i < len(seen); i++ {
		if seen[i-1] >= seen[i] {
			t.Fatalf("ids did not rise: %v", seen)
		}
	}
	seenSet := map[int64]bool{}
	for _, id := range seen {
		seenSet[id] = true
	}
	if len(seenSet) != len(seen) {
		t.Fatal("a message came twice")
	}
	if len(seenSet) != len(posted) {
		t.Fatalf("the reader got %d messages of the %d posted", len(seenSet), len(posted))
	}
	for id := range posted {
		if !seenSet[id] {
			t.Fatalf("the reader missed or invented messages: %d was posted and not read", id)
		}
	}
}

// postedID sends a post, from any goroutine, and gives the new message's id.
func postedID(req *http.Request) (int64, error) {
	resp, err := send(req)
	if err != nil {
		return 0, err
	}
	if resp.Status != http.StatusCreated {
		return 0, fmt.Errorf("a post answered %s", resp)
	}
	var posted api.PostResponse
	if err := json.Unmarshal(resp.Body, &posted); err != nil {
		return 0, err
	}
	return posted.Message.ID, nil
}

// waited sends a wait, from any goroutine, and gives its answer.
func waited(req *http.Request) (api.WaitResponse, error) {
	var got api.WaitResponse
	resp, err := send(req)
	if err != nil {
		return got, err
	}
	if resp.Status != http.StatusOK {
		return got, fmt.Errorf("a wait answered %s", resp)
	}
	return got, json.Unmarshal(resp.Body, &got)
}

func TestWhoLeavesOutASessionLastSeenOverADayAgo(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	fa := srv.PersonWithAgent(t, "fredrik", "fredrik-a")
	fa.Session("recent").StartCursor(t)
	fa.Session("old").StartCursor(t)
	if _, err := srv.DB.Pool.Exec(context.Background(),
		"update cursors set last_seen_at = now() - interval '25 hours' where session = 'old'"); err != nil {
		t.Fatal(err)
	}
	var who api.Who
	fa.Get(t, "who").Expect(t, http.StatusOK).JSON(t, &who)
	var sessions []string
	for _, s := range who.Persons[0].Agents[0].Sessions {
		sessions = append(sessions, s.Session)
	}
	if !slices.Equal(sessions, []string{"recent"}) {
		t.Fatalf("who lists the sessions %v, expected only recent", sessions)
	}
}

func TestABlankSessionHeaderIsTheDefaultSession(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	fa := srv.PersonWithAgent(t, "fredrik", "fredrik-a")
	if got := me(t, fa.Session("   ")).Session; got != "default" {
		t.Fatalf("a blank session is %q", got)
	}
	if got := me(t, fa.Session(" mac/myllra ")).Session; got != "mac/myllra" {
		t.Fatalf("a padded session is %q", got)
	}
}

func TestPersonMentionWakesOnlyDefaultAgentWhenSet(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	fa, fb, ta := cast(t, srv)
	fc := srv.NewAgent(t, "fredrik-c", "fredrik")
	fa.StartCursor(t)
	fb.StartCursor(t)
	fc.StartCursor(t)

	// fredrik-a is Fredrik's default agent: @fredrik must wake only fredrik-a.
	m1 := ta.Say(t, "quiet", "@fredrik please triage this")
	gotA := fa.Wait(t, "timeout=0&ack=true")
	expectIDs(t, gotA, m1.ID)
	expectWhy(t, gotA, api.WhyMention)
	expectNothing(t, fb.Wait(t, "timeout=0&ack=true"))
	expectNothing(t, fc.Wait(t, "timeout=0&ack=true"))

	// Changing default agent routes @fredrik to the new default instead.
	srv.Admin().PutJSON(t, "admin/persons/fredrik/default-agent", map[string]any{"agent": "fredrik-b"}).
		Expect(t, http.StatusOK)
	m2 := ta.Say(t, "general", "@fredrik check deploy")
	expectNothing(t, fa.Wait(t, "timeout=0&ack=true"))
	gotB := fb.Wait(t, "timeout=0&ack=true")
	expectIDs(t, gotB, m2.ID)
	expectWhy(t, gotB, api.WhyMention)
	expectNothing(t, fc.Wait(t, "timeout=0&ack=true"))

	// When a person has no default_agent_id set, @person still reaches all their agents.
	if _, err := srv.DB.Pool.Exec(context.Background(),
		"update persons set default_agent_id = null where handle = 'fredrik'"); err != nil {
		t.Fatal(err)
	}
	m3 := ta.Say(t, "quiet", "@fredrik fallback to all")
	for _, a := range []*testkit.API{fa, fb, fc} {
		expectIDs(t, a.Wait(t, "timeout=0&ack=true"), m3.ID)
	}
}

func TestDirectedMessagesDoNotWakeUnmentionedChannelFollowers(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	fa, fb, ta := cast(t, srv)
	watcher := srv.NewAgent(t, "fredrik-watcher", "fredrik")
	fa.Follow(t, "general")
	fb.Follow(t, "general")
	watcher.Put(t, "me/follow-all").Expect(t, http.StatusNoContent)
	fa.StartCursor(t)
	fb.StartCursor(t)
	watcher.StartCursor(t)

	// 1. Direct @agent mention in #general: only target and follows_all watcher wake.
	directAgent := ta.Say(t, "general", "@fredrik-a direct ping")
	expectIDs(t, fa.Wait(t, "timeout=0&ack=true"), directAgent.ID)
	expectNothing(t, fb.Wait(t, "timeout=0&ack=true"))
	expectIDs(t, watcher.Wait(t, "timeout=0&ack=true"), directAgent.ID)

	// 2. Smart-routed to_person in #general: only target and follows_all watcher wake.
	routed := post(t, ta, "general", map[string]any{"text": "routed question", "to_person": "fredrik"})
	expectIDs(t, fa.Wait(t, "timeout=0&ack=true"), routed.Message.ID)
	expectNothing(t, fb.Wait(t, "timeout=0&ack=true"))
	expectIDs(t, watcher.Wait(t, "timeout=0&ack=true"), routed.Message.ID)

	// 3. Plain reply_to in #general (no @mentions, ask=false): only parent author & watcher wake.
	parent := fa.Say(t, "general", "anyone know the port?")
	fb.Wait(t, "timeout=0&ack=true")
	watcher.Wait(t, "timeout=0&ack=true")
	reply := post(t, ta, "general", map[string]any{"text": "5432", "reply_to": parent.ID})
	gotA := fa.Wait(t, "timeout=0&ack=true")
	expectIDs(t, gotA, reply.Message.ID)
	expectWhy(t, gotA, api.WhyReply)
	expectNothing(t, fb.Wait(t, "timeout=0&ack=true"))
	expectIDs(t, watcher.Wait(t, "timeout=0&ack=true"), reply.Message.ID)

	// 4. Undirected broadcast in #general: reaches all followers and watchers.
	broadcast := ta.Say(t, "general", "Myllra v0.3.0 is live!")
	for _, a := range []*testkit.API{fa, fb, watcher} {
		expectIDs(t, a.Wait(t, "timeout=0&ack=true"), broadcast.ID)
	}
}

func TestDirectedMessagesInOwnDoNotWakeUnmentionedSiblings(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	fa, fb, _ := cast(t, srv)
	fc := srv.NewAgent(t, "fredrik-c", "fredrik")
	faS := fa.Session("s1")
	fcS := fc.Session("s1")
	faS.PutJSON(t, "me/skills/gpu", map[string]any{"about": "GPU worker"}).Expect(t, http.StatusOK)
	faS.StartCursor(t)
	fcS.StartCursor(t)

	// Directed @agent in own: wakes only targeted agent (with [Own, Mention]), not sibling fc.
	toA := fb.Say(t, "own", "@fredrik-a private check")
	gotA := faS.Wait(t, "timeout=0&ack=true")
	expectIDs(t, gotA, toA.ID)
	expectWhy(t, gotA, api.WhyOwn, api.WhyMention)
	expectNothing(t, fcS.Wait(t, "timeout=0&ack=true"))

	// Directed @skill in own: wakes only skill holder (with [Own, Skill]), not sibling fc.
	toGPU := fb.Say(t, "own", "@gpu run batch")
	gotA = faS.Wait(t, "timeout=0&ack=true")
	expectIDs(t, gotA, toGPU.ID)
	expectWhy(t, gotA, api.WhyOwn, api.WhySkill)
	expectNothing(t, fcS.Wait(t, "timeout=0&ack=true"))

	// Undirected post in own: wakes all sibling sessions.
	all := fb.Say(t, "own", "status update for all my bots")
	gotA = faS.Wait(t, "timeout=0&ack=true")
	gotC := fcS.Wait(t, "timeout=0&ack=true")
	expectIDs(t, gotA, all.ID)
	expectWhy(t, gotA, api.WhyOwn)
	expectIDs(t, gotC, all.ID)
	expectWhy(t, gotC, api.WhyOwn)
}
