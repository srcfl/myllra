package ui

import (
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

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

func TestDayDividerAfterMidnight(t *testing.T) {
	d := sitDown(t, chattest.Start(t, talk(1)...), 110, 30)
	if !strings.Contains(d.screen(), " today ") {
		t.Fatal("missing divider before midnight")
	}
	d.now = func() time.Time { return chattest.Noon.AddDate(0, 0, 1) }
	d.do(clockMsg{})
	if !strings.Contains(d.screen(), " yesterday ") {
		t.Fatal("the cached divider still names the previous day")
	}
}

func TestFailedPageWaitsForAnotherScroll(t *testing.T) {
	srv := chattest.Start(t, talk(65)...)
	d := sitDown(t, srv, 110, 30)
	d.goTo("general")
	srv.SetDown(true)
	d.press("g")
	for deadline := time.Now().Add(soon); d.client.Messages(d.at).LoadingOlder; {
		if time.Now().After(deadline) {
			t.Fatal("older page did not finish")
		}
		time.Sleep(time.Millisecond)
	}
	srv.SetDown(false)
	d.run(d.refresh())
	d.shows("could not load older messages", "PgUp to retry older messages")
	d.do(clockMsg{})
	if p := d.client.Messages(d.at); p.LoadingOlder || len(p.Messages) != 50 {
		t.Fatal("a refresh retried a failed page without a new scroll")
	}
	d.press("pgup")
	d.until("a new scroll retries the page", func() bool { return len(d.page.Messages) == 65 })
}

func TestResizeBurstKeepsOnlyTheLatestSize(t *testing.T) {
	m := benchScreen(80)
	var timers []tea.Msg
	m.after = func(_ time.Duration, msg tea.Msg) tea.Cmd {
		timers = append(timers, msg)
		return func() tea.Msg { return msg }
	}
	m.Update(tea.WindowSizeMsg{Width: 95, Height: 30})
	if m.width != 95 || m.height != 30 {
		t.Fatal("first size was delayed")
	}
	for i := range 40 {
		m.Update(tea.WindowSizeMsg{Width: 100 + i, Height: 30 + i})
	}
	if len(timers) != 1 || m.width != 95 {
		t.Fatalf("the burst scheduled %d timers and reached width %d", len(timers), m.width)
	}
	m.Update(timers[0])
	if m.width != 139 || m.height != 69 || len(timers) != 2 {
		t.Fatal("lost the final size")
	}
	m.Update(timers[1])
	m.Update(tea.WindowSizeMsg{Width: 139, Height: 69})
	if len(timers) != 2 || m.resizing {
		t.Fatal("resizing continued after the burst ended")
	}
}

func TestResizeKeepsTheMessageBeingRead(t *testing.T) {
	m := benchScreen(60)
	for _, msg := range m.page.Messages {
		msg.Text += strings.Repeat(" word", 15)
	}
	m.scroll.at, m.scroll.to = 60, 60
	id, _ := m.bottom()
	m.Update(tea.WindowSizeMsg{Width: 40, Height: 25})
	if now, _ := m.bottom(); now != id {
		t.Fatalf("resize moved from message %d to %d", id, now)
	}
}

func TestShortHeightMatchesDrawnBlocks(t *testing.T) {
	m := benchScreen(6)
	m.page.Messages[1].Author = m.page.Messages[0].Author
	m.page.Messages[2].Text = "**bold** and @alice"
	m.page.Messages[3].Text = strings.Repeat("x", m.mainWidth()-gutter-1)
	m.page.Messages[4].Redacted = true
	m.newFrom = m.page.Messages[5].ID
	for i := range m.page.Messages {
		if h := m.blockKey(i).shortHeight(); h != len(m.block(i)) {
			t.Errorf("message %d measured %d rows but drew %d", i, h, len(m.block(i)))
		}
	}
	for _, s := range []string{"a\tb", "\na", "a\u2028b", "```go", "漢字", strings.Repeat("x", m.mainWidth())} {
		m.page.Messages[0].Text = s
		if m.blockKey(0).shortHeight() != 0 {
			t.Errorf("took shortcut for %q", s)
		}
	}
}
