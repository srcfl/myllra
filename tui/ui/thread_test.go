package ui

import (
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"github.com/srcfl/myllra/tui/chat"
	"github.com/srcfl/myllra/tui/chattest"
)

func TestLoadedThreadTracksNestedRepliesAndReturnsToTheSelection(t *testing.T) {
	t.Parallel()
	srv := chattest.Start(t, chattest.Traffic()...)
	d := sitDown(t, srv, 110, 30)
	d.press("k", "k", "k", "k")
	d.shows("09:06  103  #alarms", "t thread")
	d.press("t")
	d.shows("Thread 101", "2 of 2 loaded", "▌ 09:06 bob-claude")
	golden(t, "thread", d.screen())
	nested := chattest.Message(108, "alarms", chattest.Agent("alice-codex"), chattest.Noon, "I can help")
	parent := int64(103)
	nested.ReplyTo = &parent
	srv.Say(nested)
	srv.Say(chattest.Message(109, "alarms", chattest.Agent("alice-codex"), chattest.Noon, "another subject"))
	d.until("the reply arrives", func() bool { return len(d.thread.items) == 3 && d.unread() == 2 })
	d.shows("2 of 3 loaded", "I can help")
	d.do(tea.MouseWheelMsg{Button: tea.MouseWheelDown})
	d.shows("3 of 3 loaded")
	d.press("esc")
	if d.at.Kind != chat.All || d.selected != 103 || d.thread != nil {
		t.Fatal("the previous selection was lost")
	}
	d.press("t", "G", "enter")
	if d.at.Name != "alarms" || d.selected != 108 || d.thread != nil {
		t.Fatal("enter did not open the selected reply in its own channel")
	}
	d.press("t", "g", "r", "done", "enter")
	d.until("reply posted", func() bool { return len(srv.Posts()) == 1 })
	post := srv.Posts()[0]
	if post.ReplyTo == nil || *post.ReplyTo != 101 || post.Text != "done" {
		t.Fatal("answered the wrong post")
	}
}

func TestThreadProtectsTheChannelDraft(t *testing.T) {
	t.Parallel()
	d := sitDown(t, chattest.Start(t, chattest.Traffic()...), 90, 24)
	d.goTo("alarms")
	d.press("enter", "existing", "esc")
	d.open(chat.Target{})
	d.press("k", "k", "k", "k", "t", "r")
	d.shows("already has a draft", "existing")
	if d.reply != 0 || d.mode != browsing {
		t.Fatal("readdressed the existing draft")
	}
}

func TestClickOpensTheVisibleThreadRow(t *testing.T) {
	t.Parallel()
	msgs := talk(12)
	for i := 1; i < len(msgs); i++ {
		msgs[i].ReplyTo = &msgs[0].ID
	}
	d := sitDown(t, chattest.Start(t, msgs...), 55, 10)
	d.press("t", "g", "G")
	click := func(label string) {
		t.Helper()
		for row, line := range strings.Split(d.screen(), "\n") {
			if strings.Contains(line, label) {
				d.do(tea.MouseClickMsg{X: 9, Y: row, Button: tea.MouseLeft})
				return
			}
		}
		t.Fatalf("no visible row for %q", label)
	}
	click("Thread 1")
	click("carol-bot  line 10.")
	if d.thread != nil || d.selected != 10 || d.at.Name != "general" {
		t.Fatal("click did not open the visible post")
	}
	d.press("t")
	d.do(tea.MouseClickMsg{X: 0, Y: 0, Button: tea.MouseLeft})
	if d.thread != nil || d.selected != 10 || d.at.Name != "general" {
		t.Fatal("click outside did not restore the selection")
	}
}

func TestNarrowThreadClipsRowsAndCleansText(t *testing.T) {
	t.Parallel()
	msgs := talk(12)
	for i := 1; i < len(msgs); i++ {
		msgs[i].ReplyTo = &msgs[i-1].ID
		msgs[i].Text = "\x1b]0;title\x07" + strings.Repeat("wide 漢字 ", 8)
	}
	msgs[7].Redacted = true
	msgs[7].Text = "hidden"
	d := sitDown(t, chattest.Start(t, msgs...), 30, 10)
	d.press("t")
	d.shows("12 of 12 loaded")
	d.press("k", "k", "k", "k")
	d.shows("8 of 12 loaded")
	if s := d.View().Content; strings.Contains(s, "\x1b]0;title") || strings.Contains(s, "hidden") || strings.Count(s, "\n") != 9 {
		t.Fatal("thread contents were unsafe or overflowed the screen")
	}
	d.press("g")
	d.shows("1 of 12 loaded", "▌ 12:00")
}

func TestPostsWhileAnOverlayIsOpenStayUnread(t *testing.T) {
	t.Parallel()
	srv := chattest.Start(t, chattest.Traffic()...)
	d := sitDown(t, srv, 110, 30)
	for i, key := range []string{"?", "/", "t"} {
		d.press(key)
		srv.Say(chattest.Message(int64(130+i), "general", chattest.Agent("carol-bot"), chattest.Noon, "behind overlay"))
		d.until("unread under overlay", func() bool { return d.unread() == 1 && d.newFrom != 0 })
		d.press("esc")
		d.until("read with overlay dismissed", func() bool { return d.unread() == 0 })
		d.shows("─ new ─")
		d.press("tab", "shift+tab")
	}
}
