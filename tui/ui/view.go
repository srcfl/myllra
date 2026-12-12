package ui

import (
	"fmt"
	"strconv"
	"strings"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/srcfl/myllra/tui/chat"
)

const (
	// headRows are the title and the line under it.
	headRows = 2
	// sideCells is how wide the list of conversations is, with the line beside it, and sideFrom the
	// narrowest window that has room for it.
	sideCells = 27
	sideFrom  = 76
	// The smallest window there is something to see in.
	minWidth, minHeight = 30, 10
)

func (m *Model) sideWidth() int {
	if m.width < sideFrom {
		return 0
	}
	return sideCells
}

func (m *Model) mainWidth() int { return max(m.width-m.sideWidth(), 1) }

// inputWidth is the room for text in the box at the bottom: its border and padding take four cells,
// and one is left beside it on each side.
func (m *Model) inputWidth() int { return max(m.mainWidth()-6, 1) }

// boxRows is how many rows the box at the bottom takes.
func (m *Model) boxRows() int {
	rows := m.input.Height() + 2
	if m.reply != 0 {
		rows++
	}
	return rows
}

func (m *Model) bodyHeight() int { return max(m.height-headRows-m.boxRows()-1, 1) }

// lay gives the text box its size.
func (m *Model) lay() {
	m.input.MaxHeight = max(min(inputRows, m.height/3), 1)
	m.input.SetWidth(m.inputWidth())
	m.input.Placeholder = ansi.Truncate(m.placeholder(), m.inputWidth(), "…")
}

// View draws the screen.
func (m *Model) View() tea.View {
	v := tea.NewView("")
	v.AltScreen, v.ReportFocus, v.WindowTitle = true, true, "myllra"
	if n := m.unread(); n > 0 {
		v.WindowTitle = fmt.Sprintf("(%d) myllra", n)
	}
	if m.mouse {
		v.MouseMode = tea.MouseModeCellMotion
	}
	if m.width < minWidth || m.height < minHeight {
		v.Content = ansi.Truncate("the window is too small", m.width, "…")
		return v
	}

	body := m.body()
	main := append([]string{m.title(), "  " + m.theme.rule.Render(strings.Repeat("─", m.mainWidth()-3))}, body...)
	box, cursor := m.box()
	main = append(main, box...)
	rows := make([]string, 0, m.height)
	side := m.side()
	for i, l := range main {
		l = fit(l, m.mainWidth())
		if side != nil {
			l = side[i].text + m.theme.rule.Render("│") + l
		}
		rows = append(rows, l)
	}
	rows = append(rows, m.footer())
	v.Content = strings.Join(rows, "\n")
	if cursor != nil {
		cursor.X += m.sideWidth() + 3
		cursor.Y += headRows + len(body) + 1
		v.Cursor = cursor
	}
	switch {
	case m.jump != nil:
		m.over(&v, m.jumpBox())
	case m.help:
		m.over(&v, m.helpBox())
	case m.thread != nil:
		m.over(&v, m.threadBox())
	}
	return v
}

func (m *Model) unread() int { return m.state.Conversations[0].Unread }

// over draws box on top of the screen, in its middle, and puts the cursor in it.
func (m *Model) over(v *tea.View, box string) {
	w, h := lipgloss.Size(box)
	x, y := max((m.width-w)/2, 0), max((m.height-h)/3, 0)
	canvas := lipgloss.NewCanvas(m.width, m.height)
	canvas.Compose(lipgloss.NewCompositor(lipgloss.NewLayer(v.Content), lipgloss.NewLayer(box).X(x).Y(y).Z(1)))
	v.Content, v.Cursor = canvas.Render(), nil
	if m.jump != nil {
		if c := m.jump.input.Cursor(); c != nil {
			c.X += x + 2
			c.Y += y + 1
			v.Cursor = c
		}
	}
}

// ---- the first and the last row ----

func (m *Model) title() string {
	th, c := m.theme, m.current()
	name := cleanLine(c.Label)
	if c.Kind == chat.Channel {
		name = "#" + name
	}
	left := "  " + th.title.Render(name)
	if m.sideWidth() == 0 {
		left = " " + th.brand.Render("myllra") + left
	}
	if c.About != "" {
		left += "  " + th.dim.Render(cleanLine(c.About))
	}
	return spread(left, m.link(), m.mainWidth()-1) + " "
}

func (m *Model) link() string {
	th := m.theme
	switch m.state.Link.State {
	case chat.Live:
		return th.ok.Render("● live")
	case chat.Polling:
		return th.waiting.Render("◐ every 2 s")
	case chat.Offline:
		return th.trouble.Bold(true).Render("○ offline")
	}
	return th.dim.Render("◌ connecting")
}

// footer is a note, else why the server does not answer, else the keys.
func (m *Model) footer() string {
	if m.toast == "" && m.state.Link.State != chat.Offline && m.mode == browsing && m.selected != 0 && m.thread == nil && m.jump == nil && !m.help {
		if msg := m.client.Message(m.selected); msg != nil {
			// A grouped message has no timestamp or id of its own on screen.
			info := fmt.Sprintf(" %s  %d  #%s", msg.CreatedAt.In(m.zone).Format("15:04"), msg.ID, m.channelName(msg.Channel))
			return fit(m.theme.mention.Render(info)+m.theme.dim.Render("   t thread   r reply   y copy   esc clear"), m.width)
		}
	}
	th := m.theme
	switch {
	case m.toast != "" && m.bad:
		return fit(" "+th.trouble.Render(m.toast), m.width)
	case m.toast != "":
		return fit(" "+m.toast, m.width)
	case m.state.Link.State == chat.Offline:
		return fit(" "+th.trouble.Render("cannot reach Myllra, still trying: "+cleanLine(m.state.Link.Problem)), m.width)
	}
	keys := []string{"enter", "write", "tab", "next", "n", "next unread", "ctrl+k", "jump", "j k", "select", "r", "reply", "?", "help", "q", "quit"}
	if m.mode == writing {
		keys = []string{"enter", "send", "shift+enter", "new line", "tab", "next", "ctrl+k", "jump", "esc", "keys", "ctrl+c", "quit"}
	}
	line := " "
	for i := 0; i < len(keys); i += 2 {
		next := th.key.Render(keys[i]) + " " + th.dim.Render(keys[i+1])
		if ansi.StringWidth(line+next) > m.width {
			break
		}
		line += next + "   "
	}
	return fit(line, m.width)
}

// ---- the list of conversations ----

// sideRow is one row of the list: how it looks and where a click on it goes.
type sideRow struct {
	text string
	to   chat.Target
	goes bool
}

// side draws the list, moved so that the picked conversation shows; nil when there is no room.
func (m *Model) side() []sideRow {
	if m.sideWidth() == 0 {
		return nil
	}
	th, width, height := m.theme, sideCells-1, m.height-1
	who := ""
	if m.state.Me != nil {
		who = cleanLine(m.state.Me.Agent.Handle)
	}
	head := []sideRow{{text: fit("  "+th.brand.Render("myllra")+"  "+th.dim.Render(who), width)}, {text: fit("", width)}}
	headings := map[chat.Kind]string{chat.Channel: "CHANNELS", chat.Agent: "YOUR AGENTS", chat.Person: "PEOPLE"}
	var rows []sideRow
	at, last := 0, chat.All
	for i := range m.state.Conversations {
		c := &m.state.Conversations[i]
		if c.Kind != last {
			rows = append(rows, sideRow{text: fit("", width)}, sideRow{text: fit("  "+th.heading.Render(headings[c.Kind]), width)})
			last = c.Kind
		}
		if c.Target == m.at {
			at = len(rows)
		}
		rows = append(rows, sideRow{text: m.sideLine(c, width), to: c.Target, goes: true})
	}
	room := height - len(head)
	first := max(min(at-room/2, len(rows)-room), 0)
	rows = append(head, rows[first:min(first+room, len(rows))]...)
	for len(rows) < height {
		rows = append(rows, sideRow{text: fit("", width)})
	}
	return rows
}

func (m *Model) sideAt(row int) (chat.Target, bool) {
	rows := m.side()
	if row < 0 || row >= len(rows) {
		return chat.Target{}, false
	}
	return rows[row].to, rows[row].goes
}

// mark stands before a conversation's name, in its style.
func (m *Model) mark(c *chat.Conversation) (string, lipgloss.Style) {
	th := m.theme
	st := th.dim
	switch c.Kind {
	case chat.Channel:
		return "#", st
	case chat.Agent:
		if !c.Quiet {
			st = th.name(c.Name)
		}
		return "◆", st
	case chat.Person:
		if c.Quiet {
			return "○", st
		}
		return "●", th.ok
	}
	return "≡", st
}

func (m *Model) sideLine(c *chat.Conversation, width int) string {
	th := m.theme
	mark, markStyle := m.mark(c)
	name, count, bar := lipgloss.NewStyle(), th.unread, lipgloss.NewStyle()
	if c.Quiet {
		name = th.dim
	}
	if c.Unread > 0 {
		name = th.title
	}
	if c.Target == m.at {
		bg := th.picked.GetBackground()
		name, count, markStyle, bar = th.picked, count.Background(bg), markStyle.Background(bg), th.selected.Background(bg)
	}
	number := ""
	if c.Unread > 0 {
		number = strconv.Itoa(min(c.Unread, 999)) + " "
	}
	lead := "  "
	if c.Target == m.at {
		lead = "▌ "
	}
	label := fit(cleanLine(c.Label), width-5-len(number))
	return bar.Render(lead) + markStyle.Render(mark+" ") + name.Render(label+" ") + count.Render(number)
}

// ---- the messages ----

// body is the part of the conversation in view, at the bottom when it is shorter.
func (m *Model) body() []string {
	height, up := m.bodyHeight(), m.scroll.lines()
	if len(m.page.Messages)+len(m.page.Pending) == 0 {
		out := make([]string, height)
		out[height/2] = lipgloss.PlaceHorizontal(m.mainWidth(), lipgloss.Center, m.theme.dim.Render(m.empty()))
		return out
	}
	lines, _ := m.content(up + height)
	end := max(len(lines)-up, min(height, len(lines)))
	lines = lines[max(end-height, 0):end]
	out := append(make([]string, height-len(lines), height), lines...)
	if n := m.current().Unread; n > 0 && m.scroll.to > 0 {
		out[height-1] = lipgloss.PlaceHorizontal(m.mainWidth(), lipgloss.Center, m.theme.pill.Render(fmt.Sprintf(" ↓ %d new ", n)))
	}
	return out
}

func (m *Model) empty() string {
	switch {
	case m.page.Loading:
		return "◌ loading"
	case m.page.More:
		return "nothing here in what is loaded; PgUp loads older messages"
	}
	return "nothing here yet"
}

// start is the line above the oldest message.
func (m *Model) start() string {
	text := "the start"
	switch {
	case m.page.LoadingOlder:
		text = "◌ loading older messages"
	case m.page.Loading:
		text = "◌ loading"
	case m.page.More:
		text = "PgUp loads older messages"
	}
	return lipgloss.PlaceHorizontal(m.mainWidth(), lipgloss.Center, m.theme.dim.Render(text))
}

// ---- the text being written ----

// placeholder says where a message would go.
func (m *Model) placeholder() string {
	c := m.current()
	name := cleanLine(c.Label)
	switch {
	case c.Kind == chat.All:
		return "Pick a conversation to write in, or select a message and press r"
	case c.Kind == chat.Agent:
		return "Message your agent " + name
	case c.Kind == chat.Person:
		return "Message " + name + ", through their agent"
	case c.Own:
		return "Message all your agents"
	}
	return "Message everyone in #" + name
}

// box draws the text being written in a frame, and says where the cursor stands in it.
func (m *Model) box() ([]string, *tea.Cursor) {
	th := m.theme
	edge := th.rule
	if m.mode == writing {
		edge = lipgloss.NewStyle().Foreground(th.accent)
	}
	width := m.inputWidth()
	var rows []string
	if m.reply != 0 {
		parent := m.client.Message(m.reply)
		quote := "↳ " + m.quote(m.reply, parent)
		if parent != nil && m.at.Kind != chat.Channel {
			channel := "#" + m.channelName(parent.Channel)
			if width-ansi.StringWidth(channel) < 13 {
				quote = channel + " " + quote
			} else {
				quote = spread(quote, channel, width)
			}
		}
		rows = append(rows, th.mention.Render(ansi.Truncate(quote, width, "…")))
	}
	rows = append(rows, strings.Split(m.input.View(), "\n")...)
	across := strings.Repeat("─", width+2)
	out := []string{" " + edge.Render("╭"+across+"╮")}
	for _, r := range rows {
		out = append(out, " "+edge.Render("│")+" "+fit(r, width)+" "+edge.Render("│"))
	}
	out = append(out, " "+edge.Render("╰"+across+"╯"))
	cursor := m.input.Cursor()
	if cursor != nil && m.reply != 0 {
		cursor.Y++
	}
	return out, cursor
}

// ---- boxes over the screen ----

func (m *Model) frame(rows []string, width int) string {
	for i := range rows {
		rows[i] = fit(rows[i], width)
	}
	return lipgloss.NewStyle().Border(lipgloss.RoundedBorder()).BorderForeground(m.theme.accent).Padding(0, 1).Render(strings.Join(rows, "\n"))
}

func (m *Model) jumpBox() string {
	th, width := m.theme, min(56, m.width-6)
	m.jump.input.SetWidth(width - 1)
	rows := []string{m.jump.input.View(), th.rule.Render(strings.Repeat("─", width))}
	for i := range m.jump.found {
		c := &m.jump.found[i]
		mark, st := m.mark(c)
		lead, name := "  ", lipgloss.NewStyle()
		if i == m.jump.at {
			lead, name = th.selected.Render("▌ "), th.title
		}
		line := lead + st.Render(mark) + " " + name.Render(cleanLine(c.Label))
		if c.Unread > 0 {
			line += " " + th.unread.Render(strconv.Itoa(c.Unread))
		}
		rows = append(rows, line+"  "+th.dim.Render(cleanLine(c.About)))
	}
	if len(m.jump.found) == 0 {
		rows = append(rows, th.dim.Render("  nothing has that name"))
	}
	return m.frame(rows, width)
}

func (m *Model) helpBox() string {
	th := m.theme
	entry := func(keys, does string) string { return "  " + th.unread.Render(fit(keys, 18)) + does }
	rows := []string{
		th.title.Render("Moving"),
		entry("tab  ↓  ctrl+n", "next conversation"),
		entry("shift+tab  ↑", "the one before (ctrl+p too)"),
		entry("ctrl+k  /", "jump to one by its name"),
		entry("n", "next one with something unread"),
		entry("pgup  pgdn", "scroll, as the mouse wheel does"),
		entry("g  G", "oldest that is loaded, newest"),
		th.title.Render("Messages"),
		entry("k  j", "select the one above, below"),
		entry("t", "thread · enter opens the channel"),
		entry("r", "answer the selected one"),
		entry("y", "copy its text"),
		entry("ctrl+r  ctrl+x", "send what failed again, take it back"),
		th.title.Render("Writing"),
		entry("enter", "start to write, then send"),
		entry("shift+enter", "new line (alt+enter and ctrl+j too)"),
		entry("/ask TEXT", "send it as an ask an agent can claim"),
		entry("/reply ID TEXT", "answer the message with that number"),
		entry("esc", "stop writing; what you wrote stays"),
		th.title.Render("Other"),
		entry("m", "let the mouse select text, or take it back"),
		entry("q  ctrl+c", "quit"),
	}
	if m.height >= len(rows)+5 {
		rows = append(rows, "", th.dim.Render("◆ agent  ● person  ▲ hook. Reading here takes no"), th.dim.Render("message from your agents: nothing is acked."))
	}
	// On a low window the end is cut rather than the screen broken.
	return m.frame(rows[:min(len(rows), m.height-3)], min(60, m.width-6))
}
