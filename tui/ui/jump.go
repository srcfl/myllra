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
		m.jump = nil
		if len(j.found) > 0 {
			m.open(j.found[j.at].Target)
		}
		m.look()
	case "up", "ctrl+p", "shift+tab":
		j.at = max(j.at-1, 0)
	case "down", "ctrl+n", "tab":
		j.at = min(j.at+1, max(len(j.found)-1, 0))
	default:
		var cmd tea.Cmd
		j.input, cmd = j.input.Update(k)
		j.find(m.state.Conversations)
		return cmd
	}
	return nil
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
		if r := fits(strings.ToLower(c.About), typed); rank < 0 && r >= 0 && r < 2 {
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
	for _, h := range hits[:min(len(hits), jumpRows)] {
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
