package ui

import (
	"fmt"
	"image/color"
	"slices"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/tui/chattest"
)

func TestJumpScrollsPastTenAndClicksTheVisibleResult(t *testing.T) {
	t.Parallel()
	srv := chattest.Start(t, chattest.Traffic()...)
	srv.SetChannels(func(ch []api.ChannelInfo) []api.ChannelInfo {
		for i := range 18 {
			ch = append(ch, api.ChannelInfo{Name: fmt.Sprintf("room-%02d", i), Kind: api.ChannelTeam})
		}
		return ch
	})
	d := sitDown(t, srv, 35, 10)
	d.press("ctrl+k")
	d.do(tea.PasteMsg{Content: "#room-"})
	for range 16 {
		d.press("down")
	}
	d.shows("▌ # room-16")
	d.do(tea.MouseWheelMsg{Button: tea.MouseWheelDown})
	d.shows("▌ # room-17")
	d.hides("room-00")
	row := slices.IndexFunc(strings.Split(d.screen(), "\n"), func(s string) bool { return strings.Contains(s, "room-15") })
	if row < 0 {
		t.Fatal("missing visible result")
	}
	d.do(tea.MouseClickMsg{X: 8, Y: row, Button: tea.MouseLeft})
	if d.jump != nil || d.at.Name != "room-15" || d.input.Value() != "" {
		t.Fatalf("clicked the wrong row or pasted in the composer: %v", d.at)
	}
}

func TestJumpKeepsSelectionWhenUnreadOrderChanges(t *testing.T) {
	t.Parallel()
	srv := chattest.Start(t, chattest.Traffic()...)
	d := sitDown(t, srv, 90, 25)
	d.press("/", "down", "down")
	selected := d.jump.found[d.jump.at].Target
	srv.Say(chattest.Message(108, "random", chattest.Agent("carol-bot"), chattest.Noon, "latest"))
	d.until("unread moved to the top", func() bool { return d.jump.found[0].Unread > 0 })
	d.press("enter")
	if d.at != selected {
		t.Fatalf("jump moved from %v to %v", selected, d.at)
	}
}

func TestHelpFitsAndScrollsInAShortWindow(t *testing.T) {
	t.Parallel()
	d := sitDown(t, chattest.Start(t), 30, 10)
	d.press("?")
	d.shows("Moving", "esc close")
	for i := 0; i < 20; i++ {
		rows := strings.Split(d.View().Content, "\n")
		if len(rows) != 10 {
			t.Fatal("help overflowed the window")
		}
		for _, row := range rows {
			if ansi.StringWidth(row) > 30 {
				t.Fatalf("wide row %q", ansi.Strip(row))
			}
		}
		d.press("pgdown")
	}
	d.shows("q  ctrl+c", "quit")
	d.press("esc", "?")
	d.shows("Moving")
}

func TestUnreadBadgeReturnsToLatestWithoutSelecting(t *testing.T) {
	t.Parallel()
	srv := chattest.Start(t, talk(35)...)
	d := sitDown(t, srv, 100, 24)
	d.goTo("general")
	for i := range 2 {
		d.press("pgup")
		srv.Say(chattest.Message(36+int64(i), "general", chattest.Agent("carol-bot"), chattest.Noon, "latest"))
		d.until("an unread post", func() bool { return d.unread() == 1 })
		d.shows("↓ 1 new")
		if d.newFrom != 36+int64(i) {
			t.Fatalf("divider still on post %d after the next burst of messages", d.newFrom)
		}
		if i == 0 {
			d.do(tea.MouseClickMsg{Button: tea.MouseLeft, X: 62, Y: headRows + d.bodyHeight() - 1})
		} else {
			d.press("n")
		}
		d.until("the newest line was read", func() bool { return d.unread() == 0 })
		if d.selected != 0 || d.scroll.lines() != 0 {
			t.Fatal("selected a hidden message or stayed behind")
		}
	}
}

func TestEmptyChannelAndReadabilityOnBothBackgrounds(t *testing.T) {
	t.Parallel()
	d := sitDown(t, chattest.Start(t), 30, 12)
	d.shows("Tab to browse")
	d.press("tab")
	d.shows("Enter to write")
	author := chattest.Agent("carol-bot")
	author.Session = strings.Repeat("long", 24)
	post := chattest.Message(1, d.at.Name, author, chattest.Noon, "note")
	post.UntrustedExternal = true
	d.srv.Say(post)
	d.until("external post", func() bool { return len(d.page.Messages) == 1 })
	d.do(tea.BackgroundColorMsg{Color: color.White})
	d.shows("external", "note")
	light := d.View().Content
	d.do(tea.BackgroundColorMsg{Color: color.Black})
	dark := d.View().Content
	if light == dark || ansi.Strip(light) != ansi.Strip(dark) {
		t.Fatal("the theme should change colors and keep text intact")
	}
}

func TestGroupingSeparatesDistinctAuthorsAndWarnings(t *testing.T) {
	a := chattest.Message(1, "general", chattest.Agent("alice-claude"), chattest.Noon, "first")
	b := a
	b.ID++
	if !together(&a, &b) {
		t.Fatal("consecutive posts did not group")
	}
	for _, change := range []func(*api.Message){
		func(m *api.Message) { m.Author.Owner = "bob" },
		func(m *api.Message) { m.Redacted = true },
		func(m *api.Message) { m.UntrustedExternal = true },
		func(m *api.Message) { m.CreatedAt = m.CreatedAt.Add(togetherFor) },
	} {
		other := b
		change(&other)
		if together(&a, &other) || together(&other, &a) {
			t.Fatal("hid a separate message header")
		}
	}
}
