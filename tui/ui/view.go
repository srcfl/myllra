package ui

import (
	"fmt"
	"slices"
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

// screenCache holds the parts of the screen that stay put while typing.
// The conversation list from State is immutable. A new snapshot can still
// have identical labels and unread counts, e.g. an incoming post we wrote.
type screenCache struct {
	theme         *theme
	width, height int
	keys          [2]string

	list   []chat.Conversation
	at     chat.Target
	who    string
	side   []sideRow
	border string

	// resetRows invalidates the body on every new page or theme.
	body     string
	selected int64
	up, rows int
	scrolled bool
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

	cache := &m.screen
	if cache.theme != m.theme || cache.width != m.width || cache.height != m.height {
		*cache = screenCache{theme: m.theme, width: m.width, height: m.height, border: m.theme.rule.Render("│")}
	}
	up, height, scrolled := m.scroll.lines(), m.bodyHeight(), m.scroll.to > 0
	if cache.body == "" || cache.selected != m.selected || cache.up != up || cache.rows != height || cache.scrolled != scrolled {
		cache.selected, cache.up, cache.rows, cache.scrolled = m.selected, up, height, scrolled
		cache.side = m.side()
		var body strings.Builder
		body.Grow((height + headRows) * (m.width + len(cache.border)))
		cache.writeRow(&body, 0, m.title())
		cache.writeRow(&body, 1, "  "+m.theme.rule.Render(strings.Repeat("─", m.mainWidth()-3))+" ")
		for i, line := range m.body() {
			cache.writeRow(&body, i+headRows, fit(line, m.mainWidth()))
		}
		cache.body = body.String()
	}
	box, cursor := m.box()
	var content strings.Builder
	footer := m.footer()
	size := len(cache.body) + len(footer)
	for i, line := range box {
		size += len(line) + 2
		if cache.side != nil {
			size += len(cache.side[headRows+height+i].text) + len(cache.border)
		}
	}
	content.Grow(size)
	content.WriteString(cache.body)
	for i, line := range box {
		cache.writeRow(&content, headRows+height+i, fit(line, m.mainWidth()))
	}
	content.WriteString(footer)
	v.Content = content.String()
	if cursor != nil {
		cursor.X += m.sideWidth() + 3
		cursor.Y += headRows + height + 1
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

func (c *screenCache) writeRow(dst *strings.Builder, i int, main string) {
	if c.side != nil {
		dst.WriteString(c.side[i].text)
		dst.WriteString(c.border)
	}
	dst.WriteString(main)
	dst.WriteByte('\n')
}

func (m *Model) unread() int { return m.state.Conversations[0].Unread }

func overlayPosition(width, height, w, h int) (x, y int) {
	return max((width-w)/2, 0), max((height-h)/3, 0)
}

// Both lists have two header lines, a border and horizontal padding.
// Clicks outside close the box. Clicks on its frame leave it open.
func (m *Model) overlayRow(at tea.Mouse, width, rows int) (row int, outside bool) {
	w, h := width+4, rows+4
	x, y := overlayPosition(m.width, m.height, w, h)
	if at.X < x || at.X >= x+w || at.Y < y || at.Y >= y+h {
		return -1, true
	}
	if at.X == x || at.X == x+w-1 {
		return -1, false
	}
	return at.Y - y - 3, false
}

// over draws box on top of the screen, in its middle, and puts the cursor in it.
func (m *Model) over(v *tea.View, box string) {
	w, h := lipgloss.Size(box)
	x, y := overlayPosition(m.width, m.height, w, h)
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
	case chat.Reconnecting:
		return th.waiting.Render("◐ reconnecting")
	case chat.Polling:
		return th.waiting.Render("◐ every 2 s")
	case chat.Offline:
		return th.trouble.Bold(true).Render("○ offline")
	}
	return th.dim.Render("◌ connecting")
}

// footer is a note, else why the server does not answer, else the keys.
func (m *Model) footer() string {
	if m.toast == "" && m.state.Link.State != chat.Offline && m.state.Failed > 0 {
		where := "see All traffic"
		for _, p := range m.page.Pending {
			if p.Problem != "" {
				where = "ctrl+x edit   ctrl+r retry"
				break
			}
		}
		return fit(" "+m.theme.trouble.Render(fmt.Sprintf("%d unsent", m.state.Failed))+"   "+where, m.width)
	}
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
	if keys := m.screen.keys[m.mode]; keys != "" {
		return keys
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
	m.screen.keys[m.mode] = fit(line, m.width)
	return m.screen.keys[m.mode]
}

// ---- the list of conversations ----

// sideRow is one row of the list: how it looks and where a click on it goes.
type sideRow struct {
	text  string
	to    chat.Target
	goes  bool
	index int
}

// side draws the list, moved so that the picked conversation shows; nil when there is no room.
func (m *Model) side() []sideRow {
	if m.sideWidth() == 0 || m.height < minHeight {
		return nil
	}
	th, width, height := m.theme, sideCells-1, m.height-1
	who := ""
	if m.state.Me != nil {
		who = cleanLine(m.state.Me.Agent.Handle)
	}
	cache := &m.screen
	if cache.who == who && cache.at == m.at && cache.height == m.height && cache.theme == m.theme {
		list := m.state.Conversations
		if len(cache.list) > 0 && &cache.list[0] == &list[0] || slices.Equal(cache.list, list) {
			cache.list = list
			return cache.side
		}
	}
	head := []sideRow{{text: fit("  "+th.brand.Render("myllra")+"  "+th.dim.Render(who), width)}, {text: fit("", width)}}
	headings := map[chat.Kind]string{chat.Channel: "CHANNELS", chat.Agent: "YOUR AGENTS", chat.Person: "PEOPLE"}
	rows := make([]sideRow, 0, len(m.state.Conversations)+6)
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
		rows = append(rows, sideRow{index: i, to: c.Target, goes: true})
	}
	room := height - len(head)
	first := max(min(at-room/2, len(rows)-room), 0)
	rows = append(head, rows[first:min(first+room, len(rows))]...)
	for i := range rows {
		if rows[i].goes {
			rows[i].text = m.sideLine(&m.state.Conversations[rows[i].index], width)
		}
	}
	for len(rows) < height {
		rows = append(rows, sideRow{text: fit("", width)})
	}
	cache.who, cache.at, cache.list, cache.side = who, m.at, m.state.Conversations, rows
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
	out := m.window(up, height)
	if n := m.current().Unread; n > 0 && m.scroll.to > 0 {
		out[height-1] = lipgloss.PlaceHorizontal(m.mainWidth(), lipgloss.Center, m.theme.pill.Render(fmt.Sprintf(" ↓ %d new ", n)))
	}
	return out
}

func (m *Model) empty() string {
	switch {
	case m.state.Link.State == chat.Offline:
		return "offline · still trying"
	case m.page.LoadingOlder:
		return "◌ loading older messages"
	case m.page.Loading:
		return "◌ loading"
	case m.page.More:
		return "PgUp loads older messages"
	case m.at.Kind == chat.All:
		return "no posts yet · Tab to browse"
	}
	return "no posts yet · Enter to write"
}

// start is the line above the oldest message.
func (m *Model) start() string {
	text := "the start"
	switch {
	case m.page.LoadingOlder:
		text = "◌ loading older messages"
	case m.page.Loading:
		text = "◌ loading"
	case m.page.OlderFailed:
		text = "PgUp to retry older messages"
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
	start, end := m.jumpRange()
	for i := start; i < end; i++ {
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
