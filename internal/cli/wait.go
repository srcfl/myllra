package cli

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"
	"unicode"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/cli/cmdenv"
	"github.com/srcfl/myllra/internal/client"
	"github.com/srcfl/myllra/internal/jsonx"
	"github.com/srcfl/myllra/internal/render"
)

// myllra wait: long-poll until messages come, print them, then ack. myllra listen: the stream,
// one message at a time, printed and acked, until stopped (src/cli/wait.rs).
//
// The order matters. The messages are written and flushed to standard output before the ack, so
// a session that never got the output (a closed pipe, a crash) gets the same messages again.
//
// Refactor: the Rust build had the growing pause three times over and parsed the stream twice.
// Here retryPause is the pause, followStream is the one reconnecting loop that listen and
// claude-channel share over client.Follow, and the client and the clock come in through small
// interfaces, so the loops are tested without a server and without waiting.

// Wait is myllra wait (cli/wait.rs).
func Wait(ctx context.Context, r *cmdenv.Run, a WaitArgs) (cmdenv.Outcome, error) {
	c, err := AgentClient(r)
	if err != nil {
		return cmdenv.Done, err
	}
	return waitLoop(ctx, r, c, a, realTiming{})
}

// Listen is myllra listen: the stream, one message at a time, until stopped.
func Listen(ctx context.Context, r *cmdenv.Run) (cmdenv.Outcome, error) {
	c, err := AgentClient(r)
	if err != nil {
		return cmdenv.Done, err
	}
	return listenLoop(ctx, r, c, realTiming{})
}

// What wait, listen and claude-channel need of a client; *client.Client has it all.
type (
	acker interface {
		Ack(ctx context.Context, upTo int64) (client.Reply[api.AckResponse], error)
	}
	waitClient interface {
		acker
		Wait(ctx context.Context, q *api.WaitQuery) (client.Reply[api.WaitResponse], error)
	}
	followClient interface {
		Follow(ctx context.Context, lastEventID *int64, fn func(client.Event) error) error
	}
	listenClient interface {
		acker
		followClient
	}
)

// timing is the clock the loops go by.
type timing interface {
	now() time.Time
	// sleep waits d, or less when ctx ends, and then says why.
	sleep(ctx context.Context, d time.Duration) error
}

type realTiming struct{}

func (realTiming) now() time.Time { return time.Now() }

func (realTiming) sleep(ctx context.Context, d time.Duration) error {
	return pause(ctx, d)
}

const (
	firstRetryPause = time.Second
	lastRetryPause  = 30 * time.Second
)

// retryPause is the growing pause between tries when the server cannot be reached: 1 second,
// doubling up to 30.
type retryPause struct{ next time.Duration }

func newRetryPause() retryPause { return retryPause{next: firstRetryPause} }

// reset starts again from the first pause.
func (p *retryPause) reset() { p.next = firstRetryPause }

// take is the pause to make now; the one after is twice as long, up to the last.
func (p *retryPause) take() time.Duration {
	d := p.next
	p.next = min(2*d, lastRetryPause)
	return d
}

// seconds is the pause take gives next, in whole seconds.
func (p *retryPause) seconds() int64 { return int64(p.next / time.Second) }

func waitLoop(ctx context.Context, r *cmdenv.Run, c waitClient, a WaitArgs, clock timing) (cmdenv.Outcome, error) {
	poll := ctx
	var deadline *time.Time
	// A timeout past what a time.Duration holds, some 292 years, waits for good. (The Rust build
	// panicked there.)
	if a.Timeout != nil && *a.Timeout <= math.MaxInt64/uint64(time.Second) {
		limit := time.Duration(*a.Timeout) * time.Second
		end := clock.now().Add(limit)
		deadline = &end
		// Zero still asks once. A positive timeout bounds the polls, never the ack.
		if limit > 0 {
			var cancel context.CancelFunc
			poll, cancel = context.WithTimeout(ctx, limit)
			defer cancel()
		}
	}
	pause := newRetryPause()
	for {
		hold := holdSeconds(deadline, clock.now())
		reply, err := c.Wait(poll, &api.WaitQuery{Timeout: &hold, Limit: a.Limit})
		var (
			b       *printBatch
			problem *client.Error
		)
		switch {
		case err == nil && reply.Value.Messages != nil && len(reply.Value.Messages) == 0:
			pause.reset()
			if deadline != nil && !clock.now().Before(*deadline) {
				return cmdenv.TimedOut, nil
			}
			continue
		case err == nil:
			b = batchFrom(&reply, r.JSON)
		case ctx.Err() != nil:
			return cmdenv.Done, ctx.Err()
		case poll.Err() != nil:
			return cmdenv.TimedOut, nil
		// A newer server may send what this client cannot fully read. With --json the body still
		// goes out as it came; the ids are all the ack needs.
		case r.JSON && errors.As(err, &problem) && problem.Kind == client.ErrAnswer && problem.JSON != nil:
			b = rawBatch(*problem.JSON)
		case errors.As(err, &problem) && problem.IsTransient():
			wake := clock.now().Add(pause.next)
			if deadline != nil && !wake.Before(*deadline) {
				if stopped := clock.sleep(ctx, deadline.Sub(clock.now())); stopped != nil {
					return cmdenv.Done, stopped
				}
				// Still exit 2, but say why nothing came: the server was not there.
				r.Note("myllra: gave up waiting; the last try failed: " + render.CleanLine(err.Error()))
				return cmdenv.TimedOut, nil
			}
			if stopped := clock.sleep(ctx, pause.take()); stopped != nil {
				return cmdenv.Done, stopped
			}
			continue
		default:
			return cmdenv.Done, err
		}
		if b == nil {
			return cmdenv.Done, cmdenv.Failf("the wait response needs a messages list with an id for each message; nothing was acked")
		}
		return deliver(ctx, r, c, b.text, b.upTo, a.NoAck, clock)
	}
}

// holdSeconds is how long to ask the server to hold: 25 seconds, or less when the deadline is
// nearer. Rounded up, so that a fraction of a second left does not turn into a burst of calls
// that return at once.
func holdSeconds(deadline *time.Time, now time.Time) uint64 {
	if deadline == nil {
		return api.MaxWaitSeconds
	}
	left := max(deadline.Sub(now), 0)
	return min(uint64(math.Ceil(left.Seconds())), api.MaxWaitSeconds)
}

// printBatch is what to print and the id to ack up to.
type printBatch struct {
	text string
	upTo int64
}

// batchFrom is the batch of a wait's answer, or nil if the ids are missing.
func batchFrom(reply *client.Reply[api.WaitResponse], json bool) *printBatch {
	messages := reply.Value.Messages
	if len(messages) == 0 {
		return nil
	}
	upTo := messages[0].ID
	for i := range messages {
		if messages[i].ID == 0 {
			return nil
		}
		upTo = max(upTo, messages[i].ID)
	}
	if json {
		return &printBatch{text: trimEnd(reply.Body) + "\n", upTo: upTo}
	}
	return &printBatch{text: render.WaitHeader(len(messages), reply.Value.More) + render.Messages(messages), upTo: upTo}
}

// rawBatch is batchFrom for a body that only parses as JSON: the ids come from messages[].id.
func rawBatch(body string) *printBatch {
	value, err := jsonx.Parse([]byte(body))
	if err != nil {
		return nil
	}
	messages, _ := value.Get("messages").AsArray()
	if len(messages) == 0 {
		return nil
	}
	upTo := int64(math.MinInt64)
	for _, m := range messages {
		id, ok := m.Get("id").AsI64()
		if !ok || id == 0 {
			return nil
		}
		upTo = max(upTo, id)
	}
	return &printBatch{text: trimEnd(body) + "\n", upTo: upTo}
}

// trimEnd is Rust's str::trim_end.
func trimEnd(s string) string { return strings.TrimRightFunc(s, unicode.IsSpace) }

// deliver prints, flushes, and only then acks. An ack that fails because the server was not there is
// tried once more after a pause: the messages are out, and without the ack they would come again.
func deliver(ctx context.Context, r *cmdenv.Run, c acker, text string, upTo int64, noAck bool, clock timing) (cmdenv.Outcome, error) {
	if err := printed(r, text); err != nil {
		return cmdenv.Done, err
	}
	if noAck {
		return cmdenv.Done, nil
	}
	_, err := c.Ack(ctx, upTo)
	if transient(err) && clock.sleep(ctx, firstRetryPause) == nil {
		_, err = c.Ack(ctx, upTo)
	}
	if err != nil {
		return cmdenv.Done, ackFailed(upTo, err)
	}
	return cmdenv.Done, nil
}

// printed writes text and flushes it. Its failure says that no ack went out.
func printed(r *cmdenv.Run, text string) error {
	if err := r.Emit(text); err != nil {
		return cmdenv.Failf("%s; nothing was acked", err)
	}
	return nil
}

func ackFailed(upTo int64, err error) error {
	return cmdenv.Failf("printed the messages but could not ack up to %d, so they will come again: %s", upTo, err)
}

// listenLoop prints each message the stream sends, and acks it. When the stream breaks, or the
// server is not there for an ack, it opens the stream again from the last message it printed
// (Last-Event-ID, which acks up to there).
func listenLoop(ctx context.Context, r *cmdenv.Run, c listenClient, clock timing) (cmdenv.Outcome, error) {
	var last *int64
	err := followStream(ctx, r, c, clock, streamPolicy{
		from:   func() *int64 { return last },
		giveUp: func(e *client.Error) bool { return !e.IsTransient() },
	}, func(ev client.Event) error {
		var out string
		if r.JSON {
			// Keep fields this build does not know. A newline between SSE
			// data lines is whitespace in the validated JSON.
			out = strings.ReplaceAll(ev.Body, "\n", " ") + "\n"
		} else {
			out = render.WaitHeader(1, false) + render.Message(&ev.Message)
		}
		if err := printed(r, out); err != nil {
			return err
		}
		id := ev.ID
		last = &id
		_, err := c.Ack(ctx, id)
		switch {
		case err == nil:
			return nil
		case transient(err):
			return &reopenStream{fmt.Sprintf("could not ack up to %d: %s", id, err)}
		}
		return ackFailed(id, err)
	})
	return cmdenv.Done, err
}

// streamPolicy is what tells listen and claude-channel apart.
type streamPolicy struct {
	// from is the Last-Event-ID to open the stream with; sending one acks up to it.
	from func() *int64
	// giveUp says which failures to open the stream end the loop; the rest are tried again.
	giveUp func(*client.Error) bool
}

// stopFollowing carries an error of each's out of client.Follow.
type stopFollowing struct{ err error }

func (s *stopFollowing) Error() string { return s.err.Error() }

// reopenStream is what each returns to have the stream opened again, and why.
type reopenStream struct{ why string }

func (s *reopenStream) Error() string { return s.why }

// followStream follows the stream until ctx ends, each fails, or the stream cannot be opened for
// a reason policy gives up on. It opens the stream again when it ends or breaks, or each returns a
// reopenStream, after a pause that grows while it fails to open. Each try that fails says so on
// standard error.
func followStream(ctx context.Context, r *cmdenv.Run, c followClient, clock timing, policy streamPolicy, each func(client.Event) error) error {
	pause := newRetryPause()
	for {
		err := c.Follow(ctx, policy.from(), func(ev client.Event) error {
			err := each(ev)
			var reopen *reopenStream
			if err == nil || errors.As(err, &reopen) {
				return err
			}
			return &stopFollowing{err}
		})
		var (
			stop    *stopFollowing
			problem *client.Error
		)
		switch {
		case errors.As(err, &stop):
			return stop.err
		case ctx.Err() != nil:
			return ctx.Err()
		case errors.As(err, &problem):
			// The stream did not open.
			if policy.giveUp(problem) {
				return err
			}
			r.Note(fmt.Sprintf("myllra: trying again in %d s: %s", pause.seconds(), render.CleanLine(err.Error())))
		case errors.Is(err, client.ErrQuiet):
			pause.reset()
			r.Note("myllra: the stream went quiet, reconnecting")
		case err != nil:
			pause.reset()
			r.Note("myllra: stream closed, reconnecting: " + render.CleanLine(err.Error()))
		default:
			// The server ended the stream.
			pause.reset()
		}
		if err := clock.sleep(ctx, pause.take()); err != nil {
			return err
		}
	}
}
