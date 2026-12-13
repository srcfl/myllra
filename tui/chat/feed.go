package chat

import (
	"context"
	"time"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/client"
)

// follow resumes only from an event it took. A post response can arrive ahead of the
// feed, and message ids in other channels need not be consecutive.
func (c *Client) follow(ctx context.Context, after int64) {
	var pause time.Duration
	// Start fallback reads even if the first request hangs before its headers.
	slow := time.AfterFunc(c.timing.List, func() { wake(c.listNow) })
	defer slow.Stop()
	for ctx.Err() == nil {
		var opened time.Time
		// The stream reader watches for silence after the response headers. Bound
		// the wait for the headers separately, without limiting a live stream.
		attempt, cancel := context.WithCancel(ctx)
		timer := time.AfterFunc(client.RequestTimeout, cancel)
		err := c.srv.Feed(attempt, after, func() {
			timer.Stop()
			opened = time.Now()
			c.mu.Lock()
			c.legacy = false
			c.setLink(Link{State: Live})
			c.mu.Unlock()
			// A prompt first connection already has a fresh list.
			if !slow.Stop() {
				wake(c.listNow)
			}
		}, func(e client.Event) error {
			if e.ID > after {
				c.fromFeed(e.Message)
				after = e.ID
			}
			return nil
		})
		timer.Stop()
		cancel()
		if ctx.Err() != nil {
			return
		}
		slow.Stop()
		lasted := !opened.IsZero() && time.Since(opened) >= feedLasted
		if lasted {
			pause = 0
		}
		link := Link{State: Reconnecting}
		if hasNoFeed(err) {
			link.State = Polling
		}
		c.mu.Lock()
		c.legacy = link.State == Polling
		// The feed alone may be unavailable. Wake the list on the first
		// failure, then let its own retries decide when we are offline.
		if c.link.State == Live || c.link.State == Connecting {
			wake(c.listNow)
		}
		if c.link.State != Offline {
			c.setLink(link)
		}
		c.mu.Unlock()
		switch {
		case link.State == Polling:
			pause = 0
			rest(ctx, c.timing.FeedAgain, nil)
		case err == nil && lasted:
			// The server rotates healthy connections. Reopen immediately.
		default:
			pause = min(max(c.timing.Reconnect, 2*pause), c.timing.LastPause)
			rest(ctx, pause, nil)
		}
	}
}

func (c *Client) fromFeed(m api.Message) {
	c.mu.Lock()
	defer c.mu.Unlock()
	sp := c.store.spans[m.Channel]
	if sp == nil {
		// Check the channel list before showing anything from a new channel.
		wake(c.listNow)
		return
	}
	if m.ID <= sp.Newest {
		// Already covered by a page read. Replaying a stale event must not undo
		// a redaction or put a trimmed message back into scrollback.
		return
	}
	c.confirm(&m)
	if c.store.add([]api.Message{m}) {
		c.changed()
	}
	if sp.fresh {
		// The ordered feed extends a contiguous page just like an "after" read.
		if sp.Oldest == 0 {
			sp.Oldest = m.ID
		}
		sp.Newest = m.ID
		sp.pushed++
		if sp.pushed == pageSize {
			sp.pushed = 0
			c.store.trim(m.Channel)
		}
	}
}
