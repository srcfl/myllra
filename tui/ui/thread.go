package ui

import (
	"fmt"
	"strings"

	tea "charm.land/bubbletea/v2"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/tui/chat"
)

// thread is a temporary view of the replies loaded in one channel. It has no
// read position or draft of its own. Esc returns to the original viewport.
type thread struct {
	items []*api.Message
	at    int
}

func (m *Model) openThread() tea.Cmd {
	id := m.selected
	if id == 0 {
		id, _ = m.bottom()
	}
	m.thread = m.threadFor(id)
	if m.thread == nil {
		return m.say(false, "select a message to see its thread")
	}
	return nil
}

// Follow parents as far as the loaded history reaches, then collect all
// descendants in one pass. A reply is always newer than its parent.
func (m *Model) threadFor(id int64) *thread {
	root := m.client.Message(id)
	if root == nil {
		return nil
	}
	for root.ReplyTo != nil {
		parent := m.client.Message(*root.ReplyTo)
		if parent == nil || parent.ID >= root.ID || parent.Channel != root.Channel {
			break
		}
		root = parent
	}
	page := m.client.Messages(chat.Target{Kind: chat.Channel, Name: root.Channel})
	in := map[int64]bool{}
	t := &thread{at: -1}
	for _, msg := range page.Messages {
		if msg.ID != root.ID && (msg.ReplyTo == nil || !in[*msg.ReplyTo]) {
			continue
		}
		in[msg.ID] = true
		if msg.ID == id {
			t.at = len(t.items)
		}
		t.items = append(t.items, msg)
	}
	if t.at < 0 {
		return nil
	}
	return t
}

func (m *Model) threadKey(key string) tea.Cmd {
	t := m.thread
	switch key {
	case "esc", "t":
		m.thread = nil
		m.look()
	case "up", "k", "shift+tab":
		t.at = max(0, t.at-1)
	case "down", "j", "tab":
		t.at = min(len(t.items)-1, t.at+1)
	case "home", "g":
		t.at = 0
	case "end", "G":
		t.at = len(t.items) - 1
	case "enter", "r":
		item := t.items[t.at]
		// Keep the overlay up through open, so the bottom of the destination
		// channel does not count as seen before we reveal the selected post.
		m.open(chat.Target{Kind: chat.Channel, Name: item.Channel})
		m.thread = nil
		m.selected = item.ID
		show := m.reveal(item.ID)
		m.look()
		if key == "r" {
			if m.input.Value() != "" || m.reply != 0 {
				return tea.Batch(show, m.say(true, "this channel already has a draft"))
			}
			return tea.Batch(show, m.answer())
		}
		return show
	}
	return nil
}

// visibleRange centers a selection in the available rows without leaving a gap at the ends.
func visibleRange(at, total, room int) (start, end int) {
	start = max(0, min(at-room/2, total-room))
	return start, min(total, start+room)
}

func (m *Model) threadWindow() (width, start, end int) {
	start, end = visibleRange(m.thread.at, len(m.thread.items), max(1, m.height-6))
	return min(80, m.width-6), start, end
}

func (m *Model) threadClick(at tea.Mouse) tea.Cmd {
	width, start, end := m.threadWindow()
	row, outside := m.overlayRow(at, width, end-start+1) // one row for the key hints
	if outside {
		return m.threadKey("esc")
	}
	if row >= 0 && row < end-start {
		m.thread.at = start + row
		return m.threadKey("enter")
	}
	return nil
}

func (m *Model) threadBox() string {
	t, th := m.thread, m.theme
	width, start, end := m.threadWindow()
	root := t.items[0]
	title := fmt.Sprintf("Thread %d  ·  #%s", root.ID, m.channelName(root.Channel))
	rows := []string{th.title.Render(title), th.dim.Render(fmt.Sprintf("%d of %d loaded  ·  ↑ ↓ move", t.at+1, len(t.items)))}
	for i := start; i < end; i++ {
		msg := t.items[i]
		name := msg.Author.Handle
		if msg.Author.Kind == api.AuthorHook {
			name = msg.Author.Name
		}
		mark := "  "
		if i == t.at {
			mark = th.selected.Render("▌ ")
		}
		who := th.name(name).Render(cleanLine(name))
		if msg.UntrustedExternal {
			who = th.trouble.Render("external ") + who
		}
		text := strings.Join(strings.Fields(clean(said(msg))), " ")
		if msg.Redacted {
			text = th.dim.Render("[redacted]")
		}
		rows = append(rows, mark+th.dim.Render(msg.CreatedAt.In(m.zone).Format("15:04"))+" "+who+"  "+text)
	}
	rows = append(rows, th.dim.Render("enter open  r reply  esc"))
	return m.frame(rows, width)
}
