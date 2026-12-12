package ui

import (
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/srcfl/myllra/tui/chat"
	"github.com/srcfl/myllra/tui/chattest"
)

// Compare every possible viewport and click target to the entire conversation
// laid out once. This includes wrapped messages and a partially visible outbox.
func TestWindowAndClicksFollowWrappedRows(t *testing.T) {
	m := benchScreen(13)
	m.page.Messages[3].Text = strings.Repeat("wide 漢字 ", 40)
	m.page.Messages[6].Text = "code\n```\nx\ny\n```"
	m.page.Messages[7].Author = m.page.Messages[6].Author
	m.page.Messages[8].Redacted = true
	m.newFrom = 10
	m.page.Pending = []chat.Pending{{Text: "first\nsecond"}, {Text: "third", Problem: "not delivered"}}
	for _, width := range []int{32, 75, 120} {
		m.width, m.height = width, 15
		m.lay()
		m.resetRows()
		var lines []string
		var ids []int64
		add := func(block []string, id int64) {
			lines = append(lines, block...)
			for range block {
				ids = append(ids, id)
			}
		}
		add([]string{m.start()}, 0)
		for i, msg := range m.page.Messages {
			add(m.block(i), msg.ID)
		}
		for i := range m.page.Pending {
			add(m.pending(&m.page.Pending[i]), 0)
		}
		height := m.bodyHeight()
		for up := 0; up <= len(lines)-height; up++ {
			from := len(lines) - up - height
			m.scroll.at = float64(up)
			if got := m.body(); !slices.Equal(got, lines[from:from+height]) {
				t.Fatalf("width %d, %d rows up: wrong lines", width, up)
			}
			for row, id := range ids[from : from+height] {
				if got := m.messageAt(row); got != id {
					t.Fatalf("width %d, %d rows up: click %d got %d, want %d", width, up, row, got, id)
				}
			}
		}
	}
}

func TestIndexDoesNotRenderOffscreenHistoryOnRefresh(t *testing.T) {
	m := benchScreen(5000)
	m.body()
	m.keepStill(func() {})
	if len(m.blocks) > m.bodyHeight() || len(m.rows.ends) > m.bodyHeight() {
		t.Fatal("following the newest message measured older messages")
	}
	m.scroll.at, m.scroll.to = 14000, 14000
	before := m.body()
	// Even a cold block cache should only need to redraw what is visible.
	clear(m.blocks)
	m.keepStill(func() {})
	if !slices.Equal(before, m.body()) || len(m.blocks) > m.bodyHeight() {
		t.Fatalf("refresh redrew %d blocks or changed the visible lines", len(m.blocks))
	}
}

func TestCachedFrameMatchesAFreshDraw(t *testing.T) {
	d := sitDown(t, chattest.Start(t, talk(40)...), 110, 30)
	check := func() {
		t.Helper()
		got := d.View()
		d.screenCacheReset()
		if want := d.View(); got.Content != want.Content || !reflect.DeepEqual(got.Cursor, want.Cursor) {
			t.Fatalf("using the cache changed the frame in %v", d.at)
		}
	}
	check()
	for _, key := range []string{"tab", "tab", "tab", "k", "r", "type", "shift+enter", "more", "esc", "esc", "pgup", "G", "shift+tab", "tab"} {
		d.press(key)
		check()
	}
	d.paint(false)
	check()
	d.srv.Say(chattest.Message(41, "random", chattest.Agent("carol-bot"), chattest.Noon, "new"))
	d.until("the sidebar changes", func() bool { return d.unread() > 0 })
	check()
}

func (d *desk) screenCacheReset() {
	d.Model.screen = screenCache{}
	clear(d.blocks)
	d.rows = rowIndex{}
}
