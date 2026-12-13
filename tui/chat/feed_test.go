package chat

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/client"
	"github.com/srcfl/myllra/tui/chattest"
)

// scriptedFeed lets a test hold the stream behind a page read or a post response.
type scriptedFeed struct {
	Server
	feed func(context.Context, int64, func(), func(client.Event) error) error
}

func (s scriptedFeed) Feed(ctx context.Context, after int64, open func(), take func(client.Event) error) error {
	return s.feed(ctx, after, open, take)
}

// A single channel and a scripted feed let the clock advance through
// retries and live checks without a network or real sleeps.
type oneChannel struct {
	scriptedFeed
	mu         sync.Mutex
	posts      []api.Message
	lists, who int
}

func (s *oneChannel) Me(context.Context) (client.Reply[api.Me], error) {
	return client.Reply[api.Me]{}, nil
}

func (s *oneChannel) Who(context.Context, *api.WhoQuery) (client.Reply[api.Who], error) {
	s.who++
	agent := api.AgentInfo{Handle: "carol-bot"}
	if s.who > 1 {
		now := time.Now()
		agent.LastSeenAt = &now
	}
	person := api.PersonInfo{Handle: "carol", Agents: []api.AgentInfo{agent}}
	return client.Reply[api.Who]{Value: api.Who{Persons: []api.PersonInfo{person}}}, nil
}

func (s *oneChannel) Channels(context.Context) (client.Reply[api.ChannelsResponse], error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lists++
	last := s.posts[len(s.posts)-1].ID
	ch := api.ChannelInfo{Name: "general", LastMessageID: &last}
	return client.Reply[api.ChannelsResponse]{Value: api.ChannelsResponse{Channels: []api.ChannelInfo{ch}}}, nil
}

func (s *oneChannel) Read(_ context.Context, _ string, q *api.ReadQuery) (client.Reply[api.MessagesResponse], error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	page := slices.DeleteFunc(slices.Clone(s.posts), func(m api.Message) bool { return q.After != nil && m.ID <= *q.After })
	return client.Reply[api.MessagesResponse]{Value: api.MessagesResponse{Messages: page}}, nil
}

func TestRefreshDuringReconnectAndReplay(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := &oneChannel{posts: chattest.Traffic()[:1]}
		post := chattest.Message(108, "general", chattest.Agent("carol-bot"), chattest.Noon, "while away")
		var starts []int64
		s.feed = func(ctx context.Context, after int64, open func(), take func(client.Event) error) error {
			starts = append(starts, after)
			open()
			if len(starts) == 1 {
				return errors.New("broken feed")
			}
			if err := take(client.Event{ID: post.ID, Message: post}); err != nil {
				return err
			}
			<-ctx.Done()
			return ctx.Err()
		}
		c, stop := run(t, s, Options{Timing: onlyFeed})
		defer stop()
		c.Focus(general)
		synctest.Wait()
		s.mu.Lock()
		s.posts[0].Redacted, s.posts[0].Text = true, ""
		s.posts = append(s.posts, post)
		s.mu.Unlock()
		c.Refresh()
		synctest.Wait()
		if !c.Message(100).Redacted || c.Message(108) == nil {
			t.Fatal("refresh missed the redaction or the new post")
		}
		c.Seen(general, 108)
		time.Sleep(time.Second)
		synctest.Wait()
		if !slices.Equal(starts, []int64{100, 100}) || !slices.Equal(ids(c.Messages(general)), []int64{100, 108}) || unread(c, general) != 0 {
			t.Fatalf("feed starts %v, messages %v, unread %d", starts, ids(c.Messages(general)), unread(c, general))
		}
	})
}

func TestChannelReadsContinueWhenOnlyTheFeedFails(t *testing.T) {
	for _, status := range []int{429, 502, 0} {
		synctest.Test(t, func(t *testing.T) {
			s := &oneChannel{posts: chattest.Traffic()[:1]}
			s.feed = func(ctx context.Context, _ int64, _ func(), _ func(client.Event) error) error {
				if status == 0 { // no headers yet
					<-ctx.Done()
					return ctx.Err()
				}
				return &client.Error{Kind: client.ErrStatus, Status: status}
			}
			c, stop := run(t, s, Options{Timing: Timing{Reconnect: time.Minute}})
			defer stop()
			synctest.Wait()
			s.mu.Lock()
			s.posts = append(s.posts, chattest.Message(108, "general", chattest.Agent("carol-bot"), chattest.Noon, "while away"))
			s.mu.Unlock()
			time.Sleep(2 * time.Second)
			synctest.Wait()
			if c.Message(108) == nil || c.State().Link.State == Offline {
				t.Errorf("feed returned %d, messages %v, link %v", status, ids(c.Messages(general)), c.State().Link)
			}
		})
	}
}

func TestLiveFeedRechecksPresenceAndRedactions(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := &oneChannel{posts: chattest.Traffic()[:1]}
		s.feed = func(ctx context.Context, _ int64, open func(), _ func(client.Event) error) error {
			open()
			<-ctx.Done()
			return ctx.Err()
		}
		c, stop := run(t, s, Options{})
		defer stop()
		c.Focus(general)
		online := func() bool {
			return slices.ContainsFunc(c.State().Conversations, func(conv Conversation) bool {
				return conv.Kind == Person && conv.Name == "carol" && !conv.Quiet
			})
		}
		synctest.Wait()
		if online() {
			t.Fatal("presence changed before the second check")
		}
		s.mu.Lock()
		s.posts[0].Redacted, s.posts[0].Text = true, ""
		s.mu.Unlock()
		time.Sleep(time.Minute)
		synctest.Wait()
		if !online() || !c.Message(100).Redacted || s.lists > 3 {
			t.Errorf("one live minute: %d lists, %d presence checks, redacted %v", s.lists, s.who, c.Message(100).Redacted)
		}
	})
}

func TestFeedResumesFromEventsEvenWhenPostsAreAhead(t *testing.T) {
	t.Parallel()
	srv := chattest.Start(t, chattest.Traffic()...)
	cut, replayed := make(chan struct{}), make(chan struct{})
	var starts []int64
	s := scriptedFeed{Server: srv.Client(t)}
	s.feed = func(ctx context.Context, after int64, open func(), take func(client.Event) error) error {
		starts = append(starts, after)
		open()
		if after == 107 {
			msg := chattest.Message(110, "general", chattest.Agent("carol-bot"), chattest.Noon, "seen once")
			srv.Say(msg)
			if err := take(client.Event{ID: msg.ID, Message: msg}); err != nil {
				return err
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-cut:
				return nil
			}
		}
		// Include a replay of the last event, then continue over real HTTP.
		return s.Server.Feed(ctx, after-1, func() {}, func(e client.Event) error {
			err := take(e)
			if e.ID == 112+newSize {
				close(replayed)
			}
			return err
		})
	}
	c, stop := run(t, s, Options{Timing: Timing{Reconnect: time.Millisecond}})
	until(t, "the first event arrives", func() bool { return c.Message(110) != nil })
	// More than one page comes in before the post. Neither that higher id nor
	// an intervening refresh may fast-forward past any of these messages.
	for i := range int64(newSize + 1) {
		srv.Say(chattest.Message(111+i, "general", chattest.Agent("carol-bot"), chattest.Noon, "while away"))
	}
	if err := c.Send(general, "my post"); err != nil {
		t.Fatal(err)
	}
	until(t, "the post has overtaken the feed", func() bool { return c.Message(112+newSize) != nil })
	c.Focus(general)
	c.Refresh()
	until(t, "refresh reaches the last page", func() bool { return c.Message(111+newSize) != nil })
	close(cut)
	select {
	case <-replayed:
	case <-time.After(soon):
		t.Fatal("the replay did not finish")
	}
	stop()
	if !slices.Equal(starts, []int64{107, 110}) {
		t.Errorf("opened after %v, want 107 and 110", starts)
	}
	want := []int64{100, 106}
	for i := range int64(newSize + 3) {
		want = append(want, 110+i)
	}
	if got := ids(c.Messages(general)); !slices.Equal(got, want) {
		t.Fatalf("replayed %v, want %v", got, want)
	}
	if n := unread(c, general); n != newSize+2 {
		t.Errorf("%d unread after replay", n)
	}
	srv.CheckOnlyReads(t)
}

func TestFeedBackoffRotationAndCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var starts []time.Duration
		start := time.Now()
		s := scriptedFeed{}
		s.feed = func(ctx context.Context, _ int64, open func(), _ func(client.Event) error) error {
			starts = append(starts, time.Since(start))
			open()
			if len(starts) == 5 {
				time.Sleep(feedLasted)
				return nil // normal rotation
			}
			return errors.New("short stream")
		}
		c := New(s, Options{Timing: Timing{LastPause: 4 * time.Second}})
		ctx, cancel := context.WithCancel(t.Context())
		go c.follow(ctx, 0)
		time.Sleep(16*time.Second + time.Millisecond)
		synctest.Wait()
		if c.State().Link.State != Reconnecting {
			t.Fatal("the broken feed still looks live")
		}
		cancel()
		synctest.Wait()
		want := []time.Duration{0, time.Second, 3 * time.Second, 7 * time.Second, 11 * time.Second, 16 * time.Second}
		if !slices.Equal(starts, want) {
			t.Fatalf("feed opened at %v, want %v", starts, want)
		}
	})
}

func TestFeedThatNeverOpensTimesOut(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		attempts := 0
		s := scriptedFeed{}
		s.feed = func(ctx context.Context, _ int64, _ func(), _ func(client.Event) error) error {
			attempts++
			<-ctx.Done()
			return ctx.Err()
		}
		c := New(s, Options{})
		ctx, cancel := context.WithCancel(t.Context())
		go c.follow(ctx, 0)
		time.Sleep(client.RequestTimeout + 2*time.Second)
		cancel()
		synctest.Wait()
		if attempts != 2 {
			t.Errorf("%d attempts, want 2", attempts)
		}
	})
}

func TestLivePushNeedsNoExtraRequests(t *testing.T) {
	t.Parallel()
	srv := chattest.Start(t, chattest.Traffic()...)
	c, stop := run(t, srv.Client(t), Options{})
	until(t, "live", func() bool { return c.State().Link.State == Live })
	before := srv.Requests()
	c.Focus(general)
	srv.Say(chattest.Message(108, "general", chattest.Agent("carol-bot"), chattest.Noon, "by push"))
	until(t, "push", func() bool { return c.Message(108) != nil })
	if !slices.Equal(before, srv.Requests()) {
		t.Errorf("unexpected periodic reads or extra requests: %v", srv.Requests())
	}
	redacted := chattest.Traffic()[0]
	redacted.Redacted, redacted.Text = true, ""
	srv.Change(redacted)
	c.Refresh()
	until(t, "manual refresh sees redaction", func() bool { return c.Message(100).Redacted })
	stop()
	select {
	case <-c.Done():
	default:
		t.Fatal("a listener can still be waiting after Run")
	}
}

// A pushed message can arrive while a different channel is still loading.
// If that second read sees an even newer message, the feed must still start at the list.
func TestFeedStartsAtTheListNotTheLastPage(t *testing.T) {
	t.Parallel()
	srv := chattest.Start(t, chattest.Traffic()...)
	s := scriptedFeed{Server: srv.Client(t)}
	s.feed = func(ctx context.Context, after int64, open func(), take func(client.Event) error) error {
		if after != 107 {
			t.Errorf("feed started at %d, want 107", after)
		}
		return s.Server.Feed(ctx, after, open, take)
	}
	srv.SetChannels(func(ch []api.ChannelInfo) []api.ChannelInfo {
		return append(slices.Clone(ch), api.ChannelInfo{Name: "empty"})
	})
	c, _ := run(t, pageAhead{s, srv}, Options{})
	until(t, "the push between the list and the last read", func() bool {
		return c.Message(108) != nil && c.Message(109) != nil
	})
}

type pageAhead struct {
	Server
	srv *chattest.Server
}

func (s pageAhead) Read(ctx context.Context, channel string, q *api.ReadQuery) (client.Reply[api.MessagesResponse], error) {
	if channel == "general" {
		s.srv.Say(chattest.Message(108, "empty", chattest.Agent("carol-bot"), chattest.Noon, "first"))
		s.srv.Say(chattest.Message(109, "general", chattest.Agent("carol-bot"), chattest.Noon, "second"))
	}
	return s.Server.Read(ctx, channel, q)
}
