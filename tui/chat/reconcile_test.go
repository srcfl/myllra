package chat

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/tui/chattest"
)

// An older server may return a post in a history read before the POST itself
// answers. This applies to both an incremental read and the first post in a channel.
func TestHistoryCanConfirmAPostBeforeItsResponse(t *testing.T) {
	for _, name := range []string{"general", "empty"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			srv := chattest.Start(t, chattest.Traffic()...)
			srv.NoFeed = true
			srv.SetChannels(func(ch []api.ChannelInfo) []api.ChannelInfo {
				return append(ch, api.ChannelInfo{Name: "empty", Kind: api.ChannelTeam})
			})
			posted, release := make(chan struct{}), make(chan struct{})
			defer close(release)
			srv.OnPost = func(w http.ResponseWriter, n int) bool {
				msg := chattest.Message(108, name, chattest.FromAlice(), chattest.Noon, "same")
				srv.Say(msg)
				close(posted)
				<-release
				w.WriteHeader(201)
				_ = json.NewEncoder(w).Encode(api.PostResponse{Message: msg})
				return true
			}
			c, _ := run(t, srv.Client(t), Options{Timing: onlyFeed})
			until(t, "legacy mode", func() bool { return c.State().Link.State == Polling })
			target := Target{Channel, name}
			if err := c.Send(target, "same"); err != nil {
				t.Fatal(err)
			}
			select {
			case <-posted:
			case <-time.After(soon):
				t.Fatal("no post")
			}
			c.Refresh()
			until(t, "the history read sees the post", func() bool { return c.Message(108) != nil })
			if p := c.Messages(target); len(p.Pending) != 0 || c.State().Sending != 0 {
				t.Fatal("history shows the post alongside its pending copy")
			}
		})
	}
}

func TestHistoryCannotConfirmAnOlderOrQueuedCopy(t *testing.T) {
	c := New(nil, Options{})
	c.store.me = &api.Me{Agent: api.AgentInfo{Handle: "alice-claude"}, Session: chattest.Session}
	c.posting = &Pending{Channel: "general", Text: "same", after: 100}
	queued := &Pending{Channel: "general", Text: "later"}
	c.outbox = []*Pending{c.posting, queued}
	c.confirmPage([]api.Message{
		chattest.Message(99, "general", chattest.FromAlice(), chattest.Noon, "same"),
		chattest.Message(101, "general", chattest.FromAlice(), chattest.Noon, "later"),
	})
	if c.posting.confirmed != 0 || queued.confirmed != 0 {
		t.Fatal("matched an earlier message or a post that has not gone out yet")
	}
}
