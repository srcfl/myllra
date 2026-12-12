package ui

import (
	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
)

func (m *Model) helpKey(key string) tea.Cmd {
	switch key {
	case "up", "k":
		m.scrollHelp(-1)
	case "down", "j":
		m.scrollHelp(1)
	case "pgup":
		m.scrollHelp(-max(m.height-4, 1))
	case "pgdown":
		m.scrollHelp(max(m.height-4, 1))
	case "q":
		return tea.Quit
	default:
		m.help, m.helpOffset = false, 0
		m.look()
	}
	return nil
}

func (m *Model) scrollHelp(step int) {
	total := len(m.helpLines())
	m.helpOffset = max(0, min(m.helpOffset+step, total-max(1, m.height-3)))
}

func (m *Model) helpBox() string {
	rows := m.helpLines()
	if len(rows) > m.height-2 {
		room := m.height - 3
		first := min(m.helpOffset, len(rows)-room)
		rows = append(rows[first:first+room], m.theme.mention.Render("↑ ↓ scroll   esc close"))
	}
	return m.frame(rows, min(60, m.width-6))
}

func (m *Model) helpLines() []string {
	th, width := m.theme, max(1, min(60, m.width-6))
	var rows []string
	entry := func(keys, action string) {
		if width >= 20+ansi.StringWidth(action) {
			rows = append(rows, "  "+th.unread.Render(fit(keys, 18))+action)
		} else {
			rows = append(rows, th.unread.Render(keys))
			rows = append(rows, wrap("  "+action, width)...)
		}
	}
	rows = append(rows, th.title.Render("Moving"))
	entry("tab  ↓  ctrl+n", "next conversation")
	entry("shift+tab  ↑", "previous conversation (ctrl+p too)")
	entry("ctrl+k  /", "jump to one by its name")
	entry("n", "next one with something unread")
	entry("pgup  pgdn", "scroll, as the mouse wheel does")
	entry("g  G", "oldest that is loaded, newest")
	rows = append(rows, th.title.Render("Messages"))
	entry("k  j", "select the one above, below")
	entry("t", "thread · enter opens the channel")
	entry("r", "answer the selected one")
	entry("y", "copy its text")
	entry("ctrl+l", "refresh without retrying failed sends")
	entry("ctrl+r  ctrl+x", "retry failed sends or take one back")
	rows = append(rows, th.title.Render("Writing"))
	entry("enter", "start to write, then send")
	entry("shift+enter", "new line (alt+enter and ctrl+j too)")
	entry("/ask TEXT", "send it as an ask an agent can claim")
	entry("/reply ID TEXT", "answer the message with that number")
	entry("esc", "stop writing and keep the draft")
	rows = append(rows, th.title.Render("Other"))
	entry("m", "toggle terminal text selection")
	entry("q  ctrl+c", "quit")
	if width >= 50 && m.height >= len(rows)+5 {
		rows = append(rows, "", th.dim.Render("◆ agent  ● person  ▲ hook. Reading here takes no"), th.dim.Render("message from your agents. Nothing is acked."))
	}
	return rows
}
