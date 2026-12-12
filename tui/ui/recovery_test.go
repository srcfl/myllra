package ui

import (
	"net/http"
	"slices"
	"testing"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/tui/chat"
	"github.com/srcfl/myllra/tui/chattest"
)

func TestRefreshLeavesFailedPostsAlone(t *testing.T) {
	t.Parallel()
	srv := chattest.Start(t, chattest.Traffic()...)
	srv.OnPost = func(w http.ResponseWriter, n int) bool {
		w.WriteHeader(http.StatusForbidden)
		return true
	}
	d := sitDown(t, srv, 110, 30)
	d.goTo("general")
	d.press("enter", "unsent", "enter")
	d.until("the post failed", func() bool { return d.state.Failed == 1 })
	srv.SetChannels(func(ch []api.ChannelInfo) []api.ChannelInfo {
		return append(slices.Clone(ch), api.ChannelInfo{Name: "new-room", Kind: api.ChannelTeam})
	})
	d.press("draft", "ctrl+l")
	d.until("refreshed channel list", func() bool {
		return slices.ContainsFunc(d.state.Conversations, func(c chat.Conversation) bool { return c.Name == "new-room" })
	})
	if len(srv.Posts()) != 1 || d.state.Failed != 1 || d.input.Value() != "draft" {
		t.Fatal("refresh retried a failed post or changed the draft")
	}
}

func TestTakeBackKeepsTheOriginalRecipientAndBothDrafts(t *testing.T) {
	t.Parallel()
	srv := chattest.Start(t, chattest.Traffic()...)
	srv.OnPost = func(w http.ResponseWriter, n int) bool {
		if n == 1 {
			w.WriteHeader(http.StatusForbidden)
			return true
		}
		return false
	}
	d := sitDown(t, srv, 110, 30)
	d.goTo("bob")
	d.press("enter", "are you free?", "enter")
	d.until("the first post failed", func() bool { return d.state.Failed == 1 })
	d.press("different draft", "esc")
	d.goTo("own")
	d.press("enter", "for everyone", "esc", "ctrl+x")
	d.shows("already a draft")
	if d.input.Value() != "for everyone" || d.client.State().Failed != 1 {
		t.Fatal("taking back overwrote the current draft or lost the failed post")
	}
	d.goTo("bob")
	if d.input.Value() != "different draft" {
		t.Fatal("lost the original conversation's draft")
	}
	d.input.Reset()
	d.goTo("own")
	d.press("ctrl+x")
	if d.at.Kind != chat.Person || d.at.Name != "bob" || d.input.Value() != "are you free?" || d.mode != writing {
		t.Fatalf("restored the wrong message or conversation: %v", d.at)
	}
	d.press("enter")
	d.until("the edited message went out", func() bool { return len(srv.Posts()) == 2 })
	if text := srv.Posts()[1].Text; text != "@bob are you free?" {
		t.Errorf("wrong recipient: %q", text)
	}
	d.goTo("own")
	if d.input.Value() != "for everyone" {
		t.Fatal("the current draft was lost")
	}
}
