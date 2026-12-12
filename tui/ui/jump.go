package ui

import (
	"cmp"
	"slices"
	"strings"
	"unicode"

	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"

	"github.com/srcfl/myllra/tui/chat"
)

// jumpRows is how many conversations the jump box shows.
const jumpRows = 10

// jump is the box that finds a conversation by a few letters of its name.
type jump struct {
	input textinput.Model
	found []chat.Conversation
	at    int
}

func (m *Model) openJump() tea.Cmd {
	in := textinput.New()
	in.Prompt, in.Placeholder = "", "go to a channel, an agent or a person"
	in.SetVirtualCursor(false)
	st := textinput.DefaultStyles(true)
	st.Focused = textinput.StyleState{Placeholder: m.theme.dim}
	st.Cursor.Shape, st.Cursor.Color, st.Cursor.Blink = tea.CursorBar, m.theme.accent, true
	in.SetStyles(st)
	m.jump = &jump{input: in}
	m.jump.find(m.state.Conversations)
	return m.jump.input.Focus()
}

func (m *Model) jumpKey(k tea.KeyPressMsg) tea.Cmd {
	j := m.jump
	switch k.String() {
	case "esc", "ctrl+k":
		m.jump = nil
		m.look()
	case "enter":
		m.chooseJump()
	case "up", "ctrl+p", "shift+tab":
		j.at = max(j.at-1, 0)
	case "down", "ctrl+n", "tab":
		j.at = min(j.at+1, max(len(j.found)-1, 0))
	default:
		return m.editJump(k)
	}
	return nil
}

func (m *Model) editJump(msg tea.Msg) tea.Cmd {
	var cmd tea.Cmd
	m.jump.input, cmd = m.jump.input.Update(msg)
	m.jump.find(m.state.Conversations)
	return cmd
}

func (m *Model) chooseJump() {
	j := m.jump
	m.jump = nil
	if len(j.found) > 0 {
		m.open(j.found[j.at].Target)
	}
	m.look()
}

// Keep the highlighted target when a new message changes the unread order.
func (j *jump) refresh(list []chat.Conversation) {
	old, at := j.found, j.at
	j.find(list)
	if len(old) > 0 {
		for i, c := range j.found {
			if c.Target == old[at].Target {
				j.at = i
				break
			}
		}
	}
}

// jumpRange is shared by drawing and mouse hit testing.
func (m *Model) jumpRange() (int, int) {
	return visibleRange(m.jump.at, len(m.jump.found), max(1, min(jumpRows, m.height-4)))
}

func (m *Model) jumpClick(at tea.Mouse) {
	start, end := m.jumpRange()
	width := min(56, m.width-6) + 4 // border and padding
	x, y := overlayPosition(m.width, m.height, width, 4+max(end-start, 1))
	row := at.Y - y - 3
	if at.X > x && at.X < x+width-1 && row >= 0 && row < end-start {
		m.jump.at = start + row
		m.chooseJump()
	} else if at.X < x || at.X >= x+width || at.Y < y || at.Y >= y+4+max(end-start, 1) {
		m.jump = nil
		m.look()
	}
}

// find fills the box with the conversations that fit what is typed, the best first: one that starts
// with it, then one that has it, then one that has its letters in order. Those with something unread
// come before others that fit as well.
func (j *jump) find(list []chat.Conversation) {
	typed := strings.ToLower(strings.TrimLeft(strings.TrimSpace(j.input.Value()), "#@"))
	type hit struct {
		c    chat.Conversation
		rank int
	}
	var hits []hit
	for _, c := range list {
		rank := fits(strings.ToLower(c.Label), typed)
		if rank < 0 && strings.Contains(strings.ToLower(c.About), typed) {
			rank = 3
		}
		if rank >= 0 {
			hits = append(hits, hit{c, rank})
		}
	}
	slices.SortStableFunc(hits, func(a, b hit) int {
		return cmp.Or(cmp.Compare(a.rank, b.rank), -cmp.Compare(min(a.c.Unread, 1), min(b.c.Unread, 1)))
	})
	j.found, j.at = nil, 0
	for _, h := range hits {
		j.found = append(j.found, h.c)
	}
}

// fits is how well name fits typed: 0 it starts with it, 1 it has it, 2 it has its letters in order, -1
// it does not.
func fits(name, typed string) int {
	switch {
	case strings.HasPrefix(name, typed):
		return 0
	case strings.Contains(name, typed):
		return 1
	}
	rest := []rune(name)
	for _, r := range typed {
		if unicode.IsSpace(r) {
			continue
		}
		i := slices.Index(rest, r)
		if i < 0 {
			return -1
		}
		rest = rest[i+1:]
	}
	return 2
}
