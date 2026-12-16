package cli

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/cli/cmdenv"
	"github.com/srcfl/myllra/internal/client"
	"github.com/srcfl/myllra/internal/jsonx"
	"github.com/srcfl/myllra/internal/render"
)

// The helpers here carry a prefix of this unit's (svc, wait) so they cannot clash with the test
// helpers of the other units in package cli.

func svcRun(json bool) (*cmdenv.Run, *bytes.Buffer, *bytes.Buffer) {
	var out, errOut bytes.Buffer
	return &cmdenv.Run{
		Global: cmdenv.Global{JSON: json},
		Env:    func(string) (string, bool) { return "", false },
		Stdin:  strings.NewReader(""),
		Stdout: &out,
		Stderr: &errOut,
	}, &out, &errOut
}

func waitMessage(id int64, text string) api.Message {
	return api.Message{
		ID:        id,
		Channel:   "alarms",
		Author:    api.Author{Kind: api.AuthorAgent, Handle: "tobias-claude", Name: "Tobias", Owner: "tobias", Session: "macbook/infra"},
		Text:      text,
		CreatedAt: time.Date(2026, 12, 3, 10, 6, 0, 0, time.UTC),
	}
}

func waitReply(more bool, messages ...api.Message) client.Reply[api.WaitResponse] {
	var cursor int64
	if messages == nil {
		messages = []api.Message{}
	}
	for _, m := range messages {
		cursor = max(cursor, m.ID)
	}
	value := api.WaitResponse{Messages: messages, Cursor: cursor, More: more}
	return client.Reply[api.WaitResponse]{Value: value, Body: string(jsonx.MustMarshal(value)) + "\n"}
}

// svcClock is a clock that does not wait: sleeping moves it on at once.
type svcClock struct {
	at    time.Time
	slept []time.Duration
}

func newSvcClock() *svcClock { return &svcClock{at: time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)} }

func (f *svcClock) now() time.Time { return f.at }

func (f *svcClock) sleep(ctx context.Context, d time.Duration) error {
	f.slept = append(f.slept, d)
	f.at = f.at.Add(d)
	return ctx.Err()
}

// waitAnswer is one answer of the fake to a wait: a reply or an error.
type waitAnswer struct {
	reply client.Reply[api.WaitResponse]
	err   error
	// took is how long the server took to answer.
	took time.Duration
}

// svcWaits answers waits with its queue, and once that is empty holds each wait for the time
// asked and answers with nothing, as the server does. It records what was printed when each ack
// came.
type svcWaits struct {
	clock   *svcClock
	out     *bytes.Buffer
	answers []waitAnswer
	queries []api.WaitQuery
	acks    []int64
	printed []string
	ackErr  error
	// ackErrs fail the first acks, in turn, before ackErr counts.
	ackErrs []error
}

func (f *svcWaits) Wait(_ context.Context, q *api.WaitQuery) (client.Reply[api.WaitResponse], error) {
	f.queries = append(f.queries, *q)
	if len(f.answers) == 0 {
		f.clock.at = f.clock.at.Add(time.Duration(*q.Timeout) * time.Second)
		return waitReply(false), nil
	}
	a := f.answers[0]
	f.answers = f.answers[1:]
	f.clock.at = f.clock.at.Add(a.took)
	return a.reply, a.err
}

func (f *svcWaits) Ack(_ context.Context, upTo int64) (client.Reply[api.AckResponse], error) {
	f.acks = append(f.acks, upTo)
	f.printed = append(f.printed, f.out.String())
	if len(f.ackErrs) > 0 {
		err := f.ackErrs[0]
		f.ackErrs = f.ackErrs[1:]
		return client.Reply[api.AckResponse]{}, err
	}
	if f.ackErr != nil {
		return client.Reply[api.AckResponse]{}, f.ackErr
	}
	return client.Reply[api.AckResponse]{Value: api.AckResponse{Cursor: upTo}}, nil
}

func svcU64(v uint64) *uint64 { return &v }
func svcU32(v uint32) *uint32 { return &v }

// raw_batch_takes_the_highest_id
func TestRawBatchTakesTheHighestID(t *testing.T) {
	body := `{"messages":[{"id":4,"new":true},{"id":9}],"cursor":9,"more":false}`
	if got := rawBatch(body); got == nil || *got != (printBatch{body + "\n", 9}) {
		t.Fatalf("%+v", got)
	}
	for _, none := range []string{`{"messages":[],"cursor":0}`, "<html>", `{"messages":[{"id":"7"},{"id":1.5}]}`, `[]`} {
		if got := rawBatch(none); got != nil {
			t.Errorf("%s: %+v", none, got)
		}
	}
	if got := rawBatch("{\"messages\":[{\"id\":-3},{\"id\":-8}]}\n \t"); got == nil || got.upTo != -3 || got.text != `{"messages":[{"id":-3},{"id":-8}]}`+"\n" {
		t.Fatalf("%+v", got)
	}
}

// hold_is_capped_and_rounded_up
func TestHoldIsCappedAndRoundedUp(t *testing.T) {
	now := time.Now()
	at := func(d time.Duration) *time.Time { t := now.Add(d); return &t }
	for _, c := range []struct {
		deadline *time.Time
		now      time.Time
		want     uint64
	}{
		{nil, now, 25},
		{at(600 * time.Second), now, 25},
		{at(10 * time.Second), now, 10},
		{at(9200 * time.Millisecond), now, 10},
		{at(time.Millisecond), now, 1},
		{at(0), now, 0},
		{at(0), now.Add(3 * time.Second), 0},
	} {
		if got := holdSeconds(c.deadline, c.now); got != c.want {
			t.Errorf("%v from %v: %d, want %d", c.deadline, c.now, got, c.want)
		}
	}
}

func TestThePauseDoublesFromOneSecondToThirty(t *testing.T) {
	p := newRetryPause()
	var got []time.Duration
	for range 7 {
		got = append(got, p.take())
	}
	want := []time.Duration{1, 2, 4, 8, 16, 30, 30}
	for i := range want {
		want[i] *= time.Second
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("%v", got)
	}
	p.reset()
	if p.seconds() != 1 || p.take() != time.Second || p.seconds() != 2 {
		t.Fatal("reset")
	}
}

// messages_on_the_second_poll_are_printed_then_acked, in --json so that it needs no render.
func TestMessagesOnTheSecondPollArePrintedThenAcked(t *testing.T) {
	r, out, errOut := svcRun(true)
	clock := newSvcClock()
	second := waitReply(false, waitMessage(7, "Disk on db-1 is 91 % full."), waitMessage(8, "Cleared 40 GB."))
	second.Body = "  " + second.Body + "\n\n"
	f := &svcWaits{clock: clock, out: out, answers: []waitAnswer{{reply: waitReply(false)}, {reply: second}}}
	outcome, err := waitLoop(context.Background(), r, f, WaitArgs{Limit: svcU32(5)}, clock)
	if err != nil || outcome != cmdenv.Done {
		t.Fatalf("%v %v", outcome, err)
	}
	want := strings.TrimRight(second.Body, " \n") + "\n"
	if out.String() != want || errOut.Len() != 0 {
		t.Fatalf("stdout %q, stderr %q", out, errOut)
	}
	if len(f.queries) != 2 {
		t.Fatalf("%+v", f.queries)
	}
	for _, q := range f.queries {
		if *q.Timeout != 25 || *q.Limit != 5 || q.Ack != nil {
			t.Errorf("%+v", q)
		}
	}
	if !reflect.DeepEqual(f.acks, []int64{8}) || f.printed[0] != want {
		t.Fatalf("acks %v, printed by then %q", f.acks, f.printed)
	}
}

func TestMessagesAsTextGoThroughRender(t *testing.T) {
	r, out, _ := svcRun(false)
	clock := newSvcClock()
	reply := waitReply(true, waitMessage(3, "hi"))
	f := &svcWaits{clock: clock, out: out, answers: []waitAnswer{{reply: reply}}}
	if _, err := waitLoop(context.Background(), r, f, WaitArgs{}, clock); err != nil {
		t.Fatal(err)
	}
	want := render.WaitHeader(1, true) + render.Messages(reply.Value.Messages)
	if out.String() != want || !reflect.DeepEqual(f.printed, []string{want}) {
		t.Fatalf("%q", out)
	}
	if !strings.HasPrefix(want, "myllra: 1 message, and more are waiting.") {
		t.Fatalf("%q", want)
	}
}

// no_ack_leaves_the_cursor_alone
func TestNoAckLeavesTheCursorAlone(t *testing.T) {
	r, out, _ := svcRun(true)
	clock := newSvcClock()
	f := &svcWaits{clock: clock, out: out, answers: []waitAnswer{{reply: waitReply(false, waitMessage(3, "hi"))}}}
	if outcome, err := waitLoop(context.Background(), r, f, WaitArgs{NoAck: true}, clock); err != nil || outcome != cmdenv.Done {
		t.Fatalf("%v %v", outcome, err)
	}
	if !strings.Contains(out.String(), `"text":"hi"`) || len(f.acks) != 0 || len(f.queries) != 1 {
		t.Fatalf("%q %v", out, f.acks)
	}
}

// A server can accept the connection and then never answer, even with timeout=1.
type stalledWait struct{ svcWaits }

func (f *stalledWait) Wait(ctx context.Context, q *api.WaitQuery) (client.Reply[api.WaitResponse], error) {
	select {
	case <-ctx.Done():
		return client.Reply[api.WaitResponse]{}, &client.Error{Kind: client.ErrNetwork, Cause: ctx.Err()}
	case <-time.After(client.WaitTimeout):
		return waitReply(false), nil
	}
}

func TestWaitTimeoutStopsAnOutstandingPoll(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r, out, notes := svcRun(true)
		start := time.Now()
		result, err := waitLoop(t.Context(), r, &stalledWait{}, WaitArgs{Timeout: svcU64(1)}, realTiming{})
		if err != nil || result != cmdenv.TimedOut || time.Since(start) != time.Second || out.Len()+notes.Len() != 0 {
			t.Fatalf("after %v: %v, %v, stdout %q, stderr %q", time.Since(start), result, err, out, notes)
		}
	})
}

// timeout_exits_2_with_no_output, each_poll_asks_for_no_more_than_the_time_left and
// timeout_zero_polls_once
func TestATimeoutExits2AndEachPollAsksNoMoreThanTheTimeLeft(t *testing.T) {
	for _, c := range []struct {
		timeout uint64
		// took is how long the first poll took to come back empty.
		took  time.Duration
		holds []uint64
	}{
		{1, 0, []uint64{1, 1, 1}}, // the fake answers at once until the time is used up
		{0, 0, []uint64{0}},
		{3, 400 * time.Millisecond, []uint64{3, 3}},
		{600, 25 * time.Second, []uint64{25, 25, 25}},
	} {
		r, out, errOut := svcRun(false)
		clock := newSvcClock()
		answers := []waitAnswer{{reply: waitReply(false), took: c.took}}
		if c.timeout == 1 {
			answers = []waitAnswer{{reply: waitReply(false), took: 300 * time.Millisecond}, {reply: waitReply(false), took: 300 * time.Millisecond}}
		}
		f := &svcWaits{clock: clock, out: out, answers: answers}
		if c.timeout == 600 {
			f.answers = nil
		}
		start := clock.now()
		outcome, err := waitLoop(context.Background(), r, f, WaitArgs{Timeout: svcU64(c.timeout)}, clock)
		if err != nil || outcome != cmdenv.TimedOut || out.Len() != 0 || errOut.Len() != 0 {
			t.Fatalf("%d: %v %v %q %q", c.timeout, outcome, err, out, errOut)
		}
		var holds []uint64
		for _, q := range f.queries {
			holds = append(holds, *q.Timeout)
		}
		if c.timeout == 600 {
			holds = holds[:3]
		}
		if !reflect.DeepEqual(holds, c.holds) {
			t.Errorf("%d: holds %v, want %v", c.timeout, holds, c.holds)
		}
		if spent := clock.now().Sub(start); spent < time.Duration(c.timeout)*time.Second {
			t.Errorf("%d: gave up after %v", c.timeout, spent)
		}
	}
}

func TestATimeoutPastWhatADurationHoldsWaitsForGood(t *testing.T) {
	r, out, _ := svcRun(true)
	clock := newSvcClock()
	f := &svcWaits{clock: clock, out: out, answers: []waitAnswer{{reply: waitReply(false)}, {reply: waitReply(false, waitMessage(1, "x"))}}}
	if outcome, err := waitLoop(context.Background(), r, f, WaitArgs{Timeout: svcU64(1 << 63)}, clock); err != nil || outcome != cmdenv.Done {
		t.Fatalf("%v %v", outcome, err)
	}
	if *f.queries[0].Timeout != 25 {
		t.Fatalf("%+v", f.queries)
	}
}

// a_5xx_is_retried, with the growing pause.
func TestAServerThatIsNotThereIsTriedAgainWithAGrowingPause(t *testing.T) {
	r, out, errOut := svcRun(true)
	clock := newSvcClock()
	down := &client.Error{Kind: client.ErrStatus, Status: 502}
	f := &svcWaits{clock: clock, out: out, answers: []waitAnswer{
		{err: &client.Error{Kind: client.ErrNetwork, Message: "connection refused"}},
		{err: down}, {err: down},
		{reply: waitReply(false)}, // an answer starts the pause again
		{err: down},
		{reply: waitReply(false, waitMessage(9, "back"))},
	}}
	if _, err := waitLoop(context.Background(), r, f, WaitArgs{}, clock); err != nil {
		t.Fatal(err)
	}
	want := []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, time.Second}
	if !reflect.DeepEqual(clock.slept, want) {
		t.Fatalf("slept %v", clock.slept)
	}
	if !reflect.DeepEqual(f.acks, []int64{9}) || errOut.Len() != 0 {
		t.Fatalf("%v %q", f.acks, errOut)
	}
}

// unauthorized_and_forbidden_end_at_once
func TestUnauthorizedAndForbiddenEndAtOnce(t *testing.T) {
	for _, status := range []int{401, 403} {
		r, out, _ := svcRun(false)
		clock := newSvcClock()
		refused := &client.Error{Kind: client.ErrAPI, Status: status, Detail: &api.ErrorDetail{Code: "unauthorized", Message: "No."}}
		f := &svcWaits{clock: clock, out: out, answers: []waitAnswer{{err: refused}, {reply: waitReply(false, waitMessage(1, "x"))}}}
		_, err := waitLoop(context.Background(), r, f, WaitArgs{}, clock)
		if !errors.Is(err, refused) || out.Len() != 0 || len(f.queries) != 1 {
			t.Fatalf("%d: %v %q", status, err, out)
		}
	}
}

// an_unreachable_server_until_the_timeout_exits_2
func TestAnUnreachableServerUntilTheTimeoutExits2AndSaysWhy(t *testing.T) {
	r, out, errOut := svcRun(false)
	clock := newSvcClock()
	unreachable := &client.Error{Kind: client.ErrNetwork, Message: "could not reach\nthe server"}
	var answers []waitAnswer
	for range 10 {
		answers = append(answers, waitAnswer{err: unreachable})
	}
	f := &svcWaits{clock: clock, out: out, answers: answers}
	start := clock.now()
	outcome, err := waitLoop(context.Background(), r, f, WaitArgs{Timeout: svcU64(2)}, clock)
	if err != nil || outcome != cmdenv.TimedOut || out.Len() != 0 {
		t.Fatalf("%v %v %q", outcome, err, out)
	}
	if want := "myllra: gave up waiting; the last try failed: " + render.CleanLine(unreachable.Error()) + "\n"; errOut.String() != want {
		t.Fatalf("%q, want %q", errOut, want)
	}
	// It tried at 0 and 1 s, and then waited out the deadline instead of a pause past it.
	if len(f.queries) != 2 || clock.now().Sub(start) != 2*time.Second {
		t.Fatalf("%d tries, %v", len(f.queries), clock.now().Sub(start))
	}
}

// a_failed_ack_is_an_error_after_the_output
func TestAFailedAckIsAnErrorAfterTheOutput(t *testing.T) {
	r, out, _ := svcRun(true)
	clock := newSvcClock()
	f := &svcWaits{clock: clock, out: out, answers: []waitAnswer{{reply: waitReply(false, waitMessage(4, "hi"))}}, ackErr: errors.New("Bad cursor. (invalid)")}
	_, err := waitLoop(context.Background(), r, f, WaitArgs{}, clock)
	if err == nil || err.Error() != "printed the messages but could not ack up to 4, so they will come again: Bad cursor. (invalid)" {
		t.Fatalf("%v", err)
	}
	if _, ok := err.(*cmdenv.Fail); !ok || !strings.Contains(out.String(), `"text":"hi"`) {
		t.Fatalf("%T %q", err, out)
	}
}

// An ack that met a server that was not there goes once more, after a pause; the messages are
// printed once. A refusal is final at once.
func TestAnAckTheServerWasNotThereForIsTriedOnceMore(t *testing.T) {
	down := &client.Error{Kind: client.ErrStatus, Status: 502}
	refused := &client.Error{Kind: client.ErrStatus, Status: 403}
	for _, c := range []struct {
		name   string
		fails  []error
		acks   int
		failed error
	}{
		{"back for the second", []error{down}, 2, nil},
		{"not back", []error{down, down}, 2, down},
		{"refused", []error{refused}, 1, refused},
	} {
		t.Run(c.name, func(t *testing.T) {
			r, out, _ := svcRun(true)
			clock := newSvcClock()
			reply := waitReply(false, waitMessage(4, "hi"))
			f := &svcWaits{clock: clock, out: out, answers: []waitAnswer{{reply: reply}}, ackErrs: c.fails}
			_, err := waitLoop(context.Background(), r, f, WaitArgs{}, clock)
			if c.failed == nil && err != nil {
				t.Errorf("%v", err)
			}
			if c.failed != nil && (err == nil || err.Error() != "printed the messages but could not ack up to 4, so they will come again: "+c.failed.Error()) {
				t.Errorf("%v", err)
			}
			if len(f.acks) != c.acks || len(clock.slept) != c.acks-1 {
				t.Errorf("acks %v, slept %v", f.acks, clock.slept)
			}
			if out.String() != reply.Body {
				t.Errorf("printed %q", out)
			}
		})
	}
}

// svcBrokenPipe is standard output with nobody reading it.
type svcBrokenPipe struct{}

func (svcBrokenPipe) Write([]byte) (int, error) { return 0, errors.New("Broken pipe (os error 32)") }

// closed_standard_output_means_no_ack
func TestClosedStandardOutputMeansNoAck(t *testing.T) {
	r, _, _ := svcRun(false)
	r.JSON = true
	r.Stdout = svcBrokenPipe{}
	clock := newSvcClock()
	f := &svcWaits{clock: clock, out: &bytes.Buffer{}, answers: []waitAnswer{{reply: waitReply(false, waitMessage(6, "nobody reads this"))}}}
	_, err := waitLoop(context.Background(), r, f, WaitArgs{}, clock)
	if err == nil || !strings.HasPrefix(err.Error(), "could not write to standard output") || !strings.HasSuffix(err.Error(), "; nothing was acked") {
		t.Fatalf("%v", err)
	}
	if len(f.acks) != 0 {
		t.Fatalf("acked %v", f.acks)
	}
}

// json_wait_passes_on_what_it_cannot_read_and_acks
func TestJSONWaitPassesOnWhatItCannotReadAndAcks(t *testing.T) {
	r, out, _ := svcRun(true)
	clock := newSvcClock()
	body := `{"messages":[{"id":12,"claim":{"state":"paused"}}],"cursor":12,"more":false}`
	unreadable := &client.Error{Kind: client.ErrAnswer, Message: "unknown variant", JSON: &body}
	f := &svcWaits{clock: clock, out: out, answers: []waitAnswer{{err: unreadable}}}
	if outcome, err := waitLoop(context.Background(), r, f, WaitArgs{}, clock); err != nil || outcome != cmdenv.Done {
		t.Fatalf("%v %v", outcome, err)
	}
	if out.String() != body+"\n" || !reflect.DeepEqual(f.acks, []int64{12}) {
		t.Fatalf("%q %v", out, f.acks)
	}
}

func TestWaitNeverSkipsPastAnUnreadableID(t *testing.T) {
	for _, body := range []string{
		`{}`, `{"messages":null}`, `{"messages":[{},{"id":2}]}`,
		`{"messages":[{"id":"one"},{"id":2}]}`, `{"messages":[{"id":"one"}]}`,
	} {
		t.Run(body, func(t *testing.T) {
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				if req.URL.Path != "/api/v1/wait" {
					t.Errorf("unexpected request to %s", req.URL.Path)
				}
				_, _ = io.WriteString(w, body)
			}))
			defer s.Close()
			c, _ := client.New(s.URL, "k", "s")
			r, out, _ := svcRun(true)
			_, err := waitLoop(t.Context(), r, c, WaitArgs{Timeout: svcU64(0)}, newSvcClock())
			if err == nil || !strings.Contains(err.Error(), "nothing was acked") || out.Len() != 0 {
				t.Fatalf("got %v, stdout %q", err, out)
			}
		})
	}
}

// ---- listen ----

// svcStream is a stream that sends each of its sessions in turn, then ends the run.
type svcStream struct {
	cancel   context.CancelFunc
	out      *bytes.Buffer
	sessions []svcStreamSession
	from     []*int64
	acks     []int64
	printed  []string
	// ackErrs fail the first acks, in turn.
	ackErrs []error
}

// svcStreamSession is one opening of the stream: the events it sends, then how it ends.
type svcStreamSession struct {
	events []client.Event
	end    error
}

func (f *svcStream) Follow(ctx context.Context, lastEventID *int64, fn func(client.Event) error) error {
	f.from = append(f.from, lastEventID)
	if len(f.sessions) == 0 {
		f.cancel()
		return ctx.Err()
	}
	s := f.sessions[0]
	f.sessions = f.sessions[1:]
	for _, ev := range s.events {
		if err := fn(ev); err != nil {
			return err
		}
	}
	return s.end
}

func (f *svcStream) Ack(_ context.Context, upTo int64) (client.Reply[api.AckResponse], error) {
	f.acks = append(f.acks, upTo)
	f.printed = append(f.printed, f.out.String())
	if len(f.ackErrs) > 0 {
		err := f.ackErrs[0]
		f.ackErrs = f.ackErrs[1:]
		return client.Reply[api.AckResponse]{}, err
	}
	return client.Reply[api.AckResponse]{Value: api.AckResponse{Cursor: upTo}}, nil
}

func svcEvent(id int64, text string) client.Event {
	m := waitMessage(id, text)
	return client.Event{ID: id, Message: m, Body: string(jsonx.MustMarshal(&m))}
}

func TestListenPrintsAndAcksEachMessageAndComesBackFromTheLastOne(t *testing.T) {
	r, out, errOut := svcRun(true)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	clock := newSvcClock()
	f := &svcStream{cancel: cancel, out: out, sessions: []svcStreamSession{
		{events: []client.Event{svcEvent(5, "one"), svcEvent(6, "two")}},
		{},
		{events: []client.Event{svcEvent(9, "three")}},
	}}
	_, err := listenLoop(ctx, r, f, clock)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("%v", err)
	}
	var lines []string
	for _, id := range []int64{5, 6, 9} {
		text := map[int64]string{5: "one", 6: "two", 9: "three"}[id]
		m := waitMessage(id, text)
		lines = append(lines, string(jsonx.MustMarshal(&m))+"\n")
	}
	if out.String() != strings.Join(lines, "") || errOut.Len() != 0 {
		t.Fatalf("%q %q", out, errOut)
	}
	if !reflect.DeepEqual(f.acks, []int64{5, 6, 9}) {
		t.Fatalf("acks %v", f.acks)
	}
	for i, printed := range f.printed {
		if printed != strings.Join(lines[:i+1], "") {
			t.Fatalf("ack %d came before its message was out: %q", i, printed)
		}
	}
	var from []any
	for _, id := range f.from {
		if id == nil {
			from = append(from, nil)
		} else {
			from = append(from, *id)
		}
	}
	if !reflect.DeepEqual(from, []any{nil, int64(6), int64(6), int64(9)}) {
		t.Fatalf("Last-Event-ID %v", from)
	}
	// Each time the stream ended after it opened, the pause started again from a second.
	if !reflect.DeepEqual(clock.slept, []time.Duration{time.Second, time.Second, time.Second}) {
		t.Fatalf("slept %v", clock.slept)
	}
}

func TestListenSaysWhyItReconnectsAndGivesUpOnARefusal(t *testing.T) {
	r, out, errOut := svcRun(true)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	clock := newSvcClock()
	refused := &client.Error{Kind: client.ErrAPI, Status: 401, Detail: &api.ErrorDetail{Code: "unauthorized", Message: "No."}}
	down := &client.Error{Kind: client.ErrStatus, Status: 503}
	f := &svcStream{cancel: cancel, out: out, sessions: []svcStreamSession{
		{end: down},
		{end: down},
		{events: []client.Event{svcEvent(1, "x")}, end: errors.New("connection reset")},
		{end: client.ErrQuiet},
		{end: refused},
	}}
	_, err := listenLoop(ctx, r, f, clock)
	if !errors.Is(err, refused) {
		t.Fatalf("%v", err)
	}
	want := "myllra: trying again in 1 s: " + down.Error() + "\n" +
		"myllra: trying again in 2 s: " + down.Error() + "\n" +
		"myllra: stream closed, reconnecting: connection reset\n" +
		"myllra: the stream went quiet, reconnecting\n"
	if errOut.String() != want {
		t.Fatalf("%q\nwant %q", errOut, want)
	}
	if !reflect.DeepEqual(clock.slept, []time.Duration{time.Second, 2 * time.Second, time.Second, time.Second}) {
		t.Fatalf("slept %v", clock.slept)
	}
}

// The server goes away between a message and its ack: listen opens the stream again from that
// message, which acks it, and goes on. An ack the server refuses still ends it.
func TestListenGoesOnAfterAnAckTheServerWasNotThereFor(t *testing.T) {
	r, out, errOut := svcRun(true)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	clock := newSvcClock()
	down := &client.Error{Kind: client.ErrStatus, Status: 502}
	refused := &client.Error{Kind: client.ErrStatus, Status: 403}
	one, two := svcEvent(5, "one"), svcEvent(6, "two")
	f := &svcStream{cancel: cancel, out: out, ackErrs: []error{down, refused}, sessions: []svcStreamSession{
		{events: []client.Event{one}},
		{events: []client.Event{two}},
	}}
	_, err := listenLoop(ctx, r, f, clock)
	if err == nil || err.Error() != "printed the messages but could not ack up to 6, so they will come again: "+refused.Error() {
		t.Errorf("%v", err)
	}
	if want := one.Body + "\n" + two.Body + "\n"; out.String() != want {
		t.Errorf("printed %q, want %q", out, want)
	}
	if len(f.from) != 2 || f.from[0] != nil || f.from[1] == nil || *f.from[1] != 5 {
		t.Errorf("opened %d streams: %v", len(f.from), f.from)
	}
	if want := "myllra: stream closed, reconnecting: could not ack up to 5: " + down.Error() + "\n"; errOut.String() != want {
		t.Errorf("%q, want %q", errOut, want)
	}
	if !reflect.DeepEqual(clock.slept, []time.Duration{time.Second}) {
		t.Errorf("slept %v", clock.slept)
	}
}

func TestListenEndsWhenItCannotPrint(t *testing.T) {
	r, _, _ := svcRun(true)
	r.Stdout = svcBrokenPipe{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f := &svcStream{cancel: cancel, out: &bytes.Buffer{}, sessions: []svcStreamSession{{events: []client.Event{svcEvent(1, "x"), svcEvent(2, "y")}}}}
	_, err := listenLoop(ctx, r, f, newSvcClock())
	if err == nil || !strings.HasSuffix(err.Error(), "; nothing was acked") || len(f.acks) != 0 {
		t.Fatalf("%v %v", err, f.acks)
	}
}

// ---- against an HTTP server, through the real client ----

// waitServer answers GET /api/v1/wait with its queue, then with nothing, and POST /api/v1/ack
// only once release is closed. An ack that came before the output would wait for that in vain.
type waitServer struct {
	mu       sync.Mutex
	waits    []string
	seen     []*http.Request
	acked    []string
	release  chan struct{}
	gateShut bool
}

func (s *waitServer) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	body, _ := io.ReadAll(req.Body)
	s.mu.Lock()
	s.seen = append(s.seen, req)
	var next string
	if req.URL.Path == "/api/v1/wait" && len(s.waits) > 0 {
		next, s.waits = s.waits[0], s.waits[1:]
	}
	s.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	switch req.URL.Path {
	case "/api/v1/wait":
		if next == "" {
			next = `{"messages":[],"cursor":0,"more":false}`
		}
		_, _ = io.WriteString(w, next)
	case "/api/v1/ack":
		shut := false
		select {
		case <-s.release:
		case <-time.After(5 * time.Second):
			shut = true
		}
		s.mu.Lock()
		s.gateShut = s.gateShut || shut
		s.acked = append(s.acked, string(body))
		s.mu.Unlock()
		_, _ = io.WriteString(w, `{"cursor":8}`)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

// svcGatedOut is standard output that lets the ack through once it has been written to. Only
// Write: a WriteString would let io.WriteString pass the gate by.
type svcGatedOut struct {
	written bytes.Buffer
	release chan struct{}
	once    sync.Once
}

func (g *svcGatedOut) Write(p []byte) (int, error) {
	n, err := g.written.Write(p)
	g.once.Do(func() { close(g.release) })
	return n, err
}

func TestWaitThroughTheClientAsksAsTheRustBuildDid(t *testing.T) {
	second := waitReply(false, waitMessage(7, "Disk on db-1 is 91 % full."), waitMessage(8, "Cleared 40 GB."))
	srv := &waitServer{waits: []string{`{"messages":[],"cursor":0,"more":false}`, second.Body}, release: make(chan struct{})}
	ts := httptest.NewServer(srv)
	defer ts.Close()

	c, err := client.New(ts.URL, "myllra_sk_test-key-for-wait", "laptop/wait")
	if err != nil {
		t.Fatal(err)
	}
	r, _, _ := svcRun(false)
	out := &svcGatedOut{release: srv.release}
	r.Stdout = out
	outcome, err := waitLoop(context.Background(), r, c, WaitArgs{Limit: svcU32(5)}, newSvcClock())
	if err != nil || outcome != cmdenv.Done {
		t.Fatalf("%v %v", outcome, err)
	}
	if want := render.WaitHeader(2, false) + render.Messages(second.Value.Messages); out.written.String() != want {
		t.Fatalf("%q", out.written.String())
	}
	if srv.gateShut {
		t.Fatal("the ack came before the output")
	}
	if len(srv.seen) != 3 {
		t.Fatalf("%d requests", len(srv.seen))
	}
	for _, poll := range srv.seen[:2] {
		q := poll.URL.Query()
		if poll.Method != "GET" || q.Get("timeout") != "25" || q.Get("limit") != "5" || q.Has("ack") {
			t.Errorf("%s %s", poll.Method, poll.URL)
		}
	}
	ack := srv.seen[2]
	if ack.Method != "POST" || ack.URL.Path != "/api/v1/ack" || !reflect.DeepEqual(srv.acked, []string{`{"up_to":8}`}) {
		t.Fatalf("%s %s %v", ack.Method, ack.URL, srv.acked)
	}
	for _, req := range srv.seen {
		if req.Header.Get("Authorization") != "Bearer myllra_sk_test-key-for-wait" || req.Header.Get("Myllra-Session") != "laptop/wait" {
			t.Errorf("%v", req.Header)
		}
	}
}

func TestListenThroughTheClientComesBackFromTheLastMessage(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var (
		mu        sync.Mutex
		lastIDs   []string
		acked     []string
		connected int
	)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		body, _ := io.ReadAll(req.Body)
		mu.Lock()
		defer mu.Unlock()
		switch req.URL.Path {
		case "/api/v1/stream":
			connected++
			lastIDs = append(lastIDs, req.Header.Get("Last-Event-ID"))
			w.Header().Set("Content-Type", "text/event-stream")
			if connected > 1 {
				cancel()
				return
			}
			for _, id := range []int64{5, 6} {
				m := waitMessage(id, "first\nsecond")
				// New fields and enum values must survive a round trip through listen.
				raw := strings.TrimSuffix(string(jsonx.MustMarshal(&m)), "}") +
					",\n" + `"why":["future"],"extra":9007199254740993}`
				_, _ = io.WriteString(w, ": keep-alive\r\n\r\nid: "+strconv.FormatInt(id, 10)+
					"\r\nevent: message\r\ndata: "+strings.ReplaceAll(raw, "\n", "\r\ndata: ")+"\r\n\r\n")
			}
		case "/api/v1/ack":
			acked = append(acked, string(body))
			_, _ = io.WriteString(w, `{"cursor":6}`)
		}
	}))
	defer ts.Close()
	c, err := client.New(ts.URL, "myllra_sk_test-key-for-listen", "laptop/listen")
	if err != nil {
		t.Fatal(err)
	}
	r, out, errOut := svcRun(true)
	if _, err := listenLoop(ctx, r, c, newSvcClock()); !errors.Is(err, context.Canceled) {
		t.Fatalf("%v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if !reflect.DeepEqual(lastIDs, []string{"", "6"}) || !reflect.DeepEqual(acked, []string{`{"up_to":5}`, `{"up_to":6}`}) {
		t.Fatalf("Last-Event-ID %q, acks %q", lastIDs, acked)
	}
	if strings.Count(out.String(), "\n") != 2 || errOut.Len() != 0 ||
		strings.Count(out.String(), `"why":["future"],"extra":9007199254740993}`) != 2 ||
		strings.Count(out.String(), `"text":"first\nsecond"`) != 2 {
		t.Fatalf("%q %q", out, errOut)
	}
}
