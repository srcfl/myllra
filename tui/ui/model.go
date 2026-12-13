package ui

import (
	"slices"
	"strings"
	"time"

	"charm.land/bubbles/v2/key"
	"charm.land/bubbles/v2/textarea"
	tea "charm.land/bubbletea/v2"

	"github.com/srcfl/myllra/tui/chat"
)

// mode is what the keys do.
type mode int

const (
	browsing mode = iota // keys are commands: q quits
	writing              // keys are text
)

const (
	// toastFor is how long a note stays in the last row.
	toastFor = 8 * time.Second
	// wheelLines is how far one notch of the wheel scrolls.
	wheelLines = 3
	// inputRows is how many rows the text being written may take.
	inputRows = 8
	// clockEvery is how often the screen is drawn again for what only time changes, such as who was
	// here lately.
	clockEvery = 30 * time.Second
)

// draft is what is being written in one conversation.
type draft struct {
	text    string
	replyTo int64 // the message it answers, 0 for none
}

// Model is the state of the screen.
type Model struct {
	client *chat.Client
	zone   *time.Location
	now    func() time.Time
	// after gives msg once d has passed.
	after func(d time.Duration, msg tea.Msg) tea.Cmd
	theme *theme

	width, height int
	// While the terminal is being dragged only the latest size in a frame matters.
	resizing bool
	nextSize *tea.WindowSizeMsg
	// away: the terminal says that its window is not the one in use.
	away bool

	// state and page are what the client said last, page for the conversation at.
	state chat.State
	page  chat.Page
	at    chat.Target
	// newFrom is the first message that was unread when the person came to the conversation.
	newFrom  int64
	selected int64
	scroll   scroll
	rows     rowIndex
	screen   screenCache
	blocks   map[blockKey][]string
	blockDay time.Time

	mode   mode
	input  textarea.Model
	drafts map[chat.Target]draft
	reply  int64 // the message that what is written answers

	help       bool
	helpOffset int
	jump       *jump
	thread     *thread
	mouse      bool
	toast      string
	bad        bool
	toasts     int // the number of the toast that shows, so that an old timer does not end a newer one
}

type (
	resizeMsg   struct{}
	changedMsg  struct{}
	clockMsg    struct{}
	toastEndMsg int
)

// New is the screen for client, with its times in zone.
func New(client *chat.Client, zone *time.Location) *Model {
	in := textarea.New()
	in.Prompt, in.ShowLineNumbers, in.CharLimit = "", false, 0
	in.DynamicHeight, in.MinHeight, in.MaxHeight, in.MaxContentHeight = true, 1, inputRows, 10_000
	in.SetVirtualCursor(false)
	in.KeyMap.InsertNewline = key.NewBinding(key.WithKeys("shift+enter", "alt+enter", "ctrl+j"))
	m := &Model{
		client: client, zone: zone, now: time.Now, after: after, width: 80, height: 24, mouse: true, input: in,
		drafts: map[chat.Target]draft{}, blocks: map[blockKey][]string{},
	}
	m.paint(true)
	m.state, m.page = client.State(), client.Messages(m.at)
	m.newFrom = m.page.FirstUnseen
	m.lay()
	return m
}

// paint picks the colours for a dark or a light background.
func (m *Model) paint(dark bool) {
	m.theme = newTheme(dark)
	clear(m.blocks)
	m.resetRows()
	st := textarea.DefaultStyles(dark)
	for _, s := range []*textarea.StyleState{&st.Focused, &st.Blurred} {
		*s = textarea.StyleState{Placeholder: m.theme.dim, Selection: m.theme.mentionMe}
	}
	st.Cursor.Shape, st.Cursor.Color, st.Cursor.Blink = tea.CursorBar, m.theme.accent, true
	m.input.SetStyles(st)
}

// Init asks for the background colour and starts to listen to the client.
func (m *Model) Init() tea.Cmd {
	return tea.Batch(tea.RequestBackgroundColor, m.listen, m.after(clockEvery, clockMsg{}))
}

func (m *Model) listen() tea.Msg {
	select {
	case <-m.client.Changes():
		return changedMsg{}
	case <-m.client.Done():
		return nil
	}
}

func after(d time.Duration, msg tea.Msg) tea.Cmd {
	return tea.Tick(d, func(time.Time) tea.Msg { return msg })
}

// Update takes what happened and gives what is to be done.
func (m *Model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	var cmd tea.Cmd
	switch msg := msg.(type) {
	case changedMsg:
		cmd = tea.Batch(m.refresh(), m.listen)
	case clockMsg:
		cmd = tea.Batch(m.refresh(), m.after(clockEvery, clockMsg{}))
	case frameMsg:
		cmd = m.onFrame()
	case tea.WindowSizeMsg:
		if m.resizing {
			m.nextSize = &msg
		} else {
			cmd = m.resize(msg)
		}
	case resizeMsg:
		m.resizing = false
		if m.nextSize != nil {
			size := *m.nextSize
			m.nextSize = nil
			cmd = m.resize(size)
		}
	case tea.BackgroundColorMsg:
		m.paint(msg.IsDark())
	case tea.FocusMsg:
		if m.away {
			m.client.Refresh()
		}
		m.away = false
		m.look()
	case tea.BlurMsg:
		m.away = true
	case toastEndMsg:
		if int(msg) == m.toasts {
			m.toast = ""
		}
	case tea.MouseWheelMsg:
		cmd = m.onWheel(msg.Mouse())
	case tea.MouseClickMsg:
		cmd = m.onClick(msg.Mouse())
	case tea.PasteMsg:
		cmd = m.onPaste(msg)
	case tea.KeyPressMsg:
		cmd = m.onKey(msg)
	default:
		if m.jump == nil {
			m.input, cmd = m.input.Update(msg)
		}
	}
	return m, cmd
}

// resize applies the first size at once, then coalesces a burst behind a
// single frame timer. Keep the same message in view as its lines rewrap.
func (m *Model) resize(size tea.WindowSizeMsg) tea.Cmd {
	if m.width == size.Width && m.height == size.Height {
		return nil
	}
	tick := m.after(frameEvery, resizeMsg{})
	m.resizing = tick != nil
	if size.Width < minWidth || size.Height < minHeight {
		m.width, m.height = size.Width, size.Height
		return tick
	}
	change := func() {
		width := m.mainWidth()
		m.width, m.height = size.Width, size.Height
		if width != m.mainWidth() {
			clear(m.blocks)
		}
		m.lay()
	}
	if m.width >= minWidth && m.height >= minHeight && m.scroll.to > 0 {
		m.keepStill(change)
	} else {
		change()
		m.resetRows()
	}
	return tea.Batch(tick, m.scrollBy(0))
}

// refresh takes what the client says now.
func (m *Model) refresh() tea.Cmd {
	seq, me := m.state.Notice.Seq, m.state.Me
	m.keepStill(func() {
		m.state, m.page = m.client.State(), m.client.Messages(m.at)
		if m.page.FirstUnseen != 0 && (m.obscured() || m.scroll.to > 0) {
			m.newFrom = m.page.FirstUnseen
		}
	})
	// Relative dates, own-channel labels and highlighted mentions can change
	// even when all the messages are unchanged. Their heights stay the same.
	if now := m.now().In(m.zone); !sameDay(m.blockDay, now) || me != m.state.Me {
		clear(m.blocks)
		m.blockDay = now
	}
	if !slices.ContainsFunc(m.state.Conversations, func(c chat.Conversation) bool { return c.Target == m.at }) {
		m.open(chat.Target{})
	}
	if m.jump != nil {
		m.jump.refresh(m.state.Conversations)
	}
	if t := m.thread; t != nil {
		m.thread = m.threadFor(t.items[t.at].ID)
	}
	var said tea.Cmd
	if n := m.state.Notice; n.Seq != seq {
		said = m.say(n.Bad, n.Text)
	}
	m.look()
	// Keep loading while the top is in view, so that scrolling back meets no wall.
	height := m.scroll.to + m.bodyHeight()
	if m.page.More && !m.page.LoadingOlder && !m.page.OlderFailed && m.scroll.to > 0 && m.measure(height+1) <= height {
		m.client.Older(m.at)
	}
	return tea.Batch(said, m.glide())
}

func (m *Model) obscured() bool {
	return m.away || m.help || m.jump != nil || m.thread != nil || m.width < minWidth || m.height < minHeight
}

// look tells the client that the person has seen the conversation, when its newest line is in view.
func (m *Model) look() {
	if m.obscured() || m.scroll.to > 0 || m.scroll.lines() > 0 || len(m.page.Messages) == 0 || m.page.FirstUnseen == 0 {
		return
	}
	m.client.Seen(m.at, m.page.Messages[len(m.page.Messages)-1].ID)
}

func (m *Model) say(bad bool, text string) tea.Cmd {
	m.toast, m.bad = cleanLine(text), bad
	m.toasts++
	return m.after(toastFor, toastEndMsg(m.toasts))
}

// open goes to the conversation t. What was being written in the one before stays there.
func (m *Model) open(t chat.Target) {
	if t == m.at {
		return
	}
	m.drafts[m.at] = draft{m.input.Value(), m.reply}
	m.at, m.selected, m.scroll = t, 0, scroll{gliding: m.scroll.gliding}
	d := m.drafts[t]
	m.input.SetValue(d.text)
	m.reply = d.replyTo
	m.client.Focus(t)
	m.page = m.client.Messages(t)
	m.resetRows()
	m.newFrom = m.page.FirstUnseen
	m.lay()
	m.look()
}

// move goes step places down the list of conversations, around its ends.
func (m *Model) move(step int) {
	n := len(m.state.Conversations)
	m.open(m.state.Conversations[((m.index()+step)%n+n)%n].Target)
}

func (m *Model) index() int {
	return max(slices.IndexFunc(m.state.Conversations, func(c chat.Conversation) bool { return c.Target == m.at }), 0)
}

func (m *Model) current() *chat.Conversation { return &m.state.Conversations[m.index()] }

// nextUnread goes to the next conversation below that has something unread. All traffic has
// everything, so it does not count.
func (m *Model) nextUnread() tea.Cmd {
	list, at := m.state.Conversations, m.index()
	for i := 1; i <= len(list); i++ {
		if c := &list[(at+i)%len(list)]; c.Kind != chat.All && c.Unread > 0 {
			if c.Target == m.at {
				return m.scrollBy(-m.scroll.to)
			}
			m.open(c.Target)
			return nil
		}
	}
	return m.say(false, "no unread conversations")
}

// ---- keys ----

func (m *Model) onKey(k tea.KeyPressMsg) tea.Cmd {
	pressed := k.String()
	if pressed == "ctrl+c" {
		return tea.Quit
	}
	if m.thread != nil {
		return m.threadKey(pressed)
	}
	if m.jump != nil {
		return m.jumpKey(k)
	}
	if m.help {
		return m.helpKey(pressed)
	}
	page := max(m.bodyHeight()-2, 1)
	// In a longer text the arrows move in it; everywhere else they move between conversations.
	inText := m.mode == writing && m.input.Height() > 1
	switch pressed {
	case "up", "down":
		if inText {
			break
		}
		m.move(map[string]int{"up": -1, "down": 1}[pressed])
		return nil
	case "tab", "ctrl+n":
		m.move(1)
		return nil
	case "shift+tab", "ctrl+p":
		m.move(-1)
		return nil
	case "pgup":
		return m.scrollBy(page)
	case "pgdown":
		return m.scrollBy(-page)
	case "ctrl+k":
		return m.openJump()
	case "ctrl+l":
		m.client.Refresh()
		return nil
	case "ctrl+r":
		m.client.Retry(m.at)
		m.client.Refresh()
		return nil
	case "ctrl+x":
		return m.takeBack()
	case "f1":
		m.help = true
		return nil
	case "esc":
		m.escape()
		return nil
	}
	if m.mode == browsing {
		return m.browse(pressed)
	}
	if pressed == "enter" {
		return m.send()
	}
	return m.edit(k)
}

// edit gives a key or a paste to the text being written. The view keeps its place while the box grows.
func (m *Model) edit(msg tea.Msg) tea.Cmd {
	var cmd tea.Cmd
	m.input, cmd = m.input.Update(msg)
	return cmd
}

func (m *Model) onPaste(msg tea.PasteMsg) tea.Cmd {
	if m.jump != nil {
		msg.Content = cleanLine(msg.Content)
		return m.editJump(msg)
	}
	if m.thread != nil || m.help {
		return nil
	}
	return tea.Batch(m.write(), m.edit(msg))
}

// escape goes one step back: from an answer to a plain message, from writing to the keys, from a
// selected message to none.
func (m *Model) escape() {
	switch {
	case m.mode == writing && m.reply != 0:
		m.reply = 0
	case m.mode == writing:
		m.mode = browsing
		m.input.Blur()
	default:
		m.selected, m.toast = 0, ""
	}
}

func (m *Model) write() tea.Cmd {
	m.mode = writing
	return m.input.Focus()
}

func (m *Model) browse(pressed string) tea.Cmd {
	switch pressed {
	case "enter", "i":
		return m.write()
	case "q":
		return tea.Quit
	case "?":
		m.help = true
	case "/":
		return m.openJump()
	case "n":
		return m.nextUnread()
	case "j":
		return m.sel(1)
	case "k":
		return m.sel(-1)
	case "t":
		return m.openThread()
	case "r":
		return m.answer()
	case "y":
		if msg := m.client.Message(m.selected); msg != nil && !msg.Redacted {
			return tea.Batch(tea.SetClipboard(clean(said(msg))), m.say(false, "copied"))
		}
	case "g", "home":
		return m.scrollBy(1 << 20)
	case "G", "end":
		return m.scrollBy(-m.scroll.to)
	case "m":
		m.mouse = !m.mouse
		if m.mouse {
			return m.say(false, "the mouse scrolls and picks")
		}
		return m.say(false, "the mouse is the terminal's: drag to select text; m takes it back")
	}
	return nil
}

// sel selects the message step places down from the one that is selected, at first the newest in view.
func (m *Model) sel(step int) tea.Cmd {
	msgs := m.page.Messages
	if len(msgs) == 0 {
		return nil
	}
	i, found := m.messageIndex(m.selected)
	if !found {
		id, _ := m.bottom()
		i, _ = m.messageIndex(id)
	} else {
		i = min(max(i+step, 0), len(msgs)-1)
	}
	m.selected = msgs[i].ID
	if i == 0 {
		m.client.Older(m.at)
	}
	return m.reveal(m.selected)
}

// answer starts an answer to the selected message, or the newest when none is.
func (m *Model) answer() tea.Cmd {
	var show tea.Cmd
	if m.selected == 0 {
		show = m.sel(0)
		if m.selected == 0 {
			return m.say(false, "select a message to reply")
		}
	}
	m.reply = m.selected
	return tea.Batch(show, m.write())
}

func (m *Model) send() tea.Cmd {
	typed := m.input.Value()
	if strings.TrimSpace(typed) == "" {
		return nil
	}
	var err error
	if m.reply != 0 {
		err = m.client.Reply(m.at, m.reply, typed)
	} else {
		err = m.client.Send(m.at, typed)
	}
	if err != nil {
		return m.say(true, err.Error())
	}
	m.input.Reset()
	m.reply, m.selected, m.newFrom, m.toast = 0, 0, 0, ""
	// What the person wrote shows at once, without a glide.
	m.state, m.page = m.client.State(), m.client.Messages(m.at)
	m.resetRows()
	m.scroll.to, m.scroll.at = 0, 0
	m.look()
	return nil
}

// takeBack puts a message that was not sent back where it was written.
func (m *Model) takeBack() tea.Cmd {
	var failed *chat.Pending
	for i := range slices.Backward(m.page.Pending) {
		if m.page.Pending[i].Problem != "" {
			failed = &m.page.Pending[i]
			break
		}
	}
	if failed == nil {
		return nil
	}
	// All traffic and the underlying channel can both show a message
	// addressed to a person. Editing it here could change who receives it.
	to := failed.To
	if !slices.ContainsFunc(m.state.Conversations, func(c chat.Conversation) bool { return c.Target == to }) {
		return m.say(true, "the original conversation is no longer available")
	}
	if to == m.at && (m.input.Value() != "" || m.reply != 0) {
		return m.say(true, "send or delete what you are writing first")
	}
	if d := m.drafts[to]; to != m.at && (d.text != "" || d.replyTo != 0) {
		return m.say(true, "there is already a draft in the original conversation")
	}
	p, ok := m.client.TakeBackID(failed.ClientID)
	if !ok {
		return nil
	}
	m.open(to)
	m.toast = ""
	m.input.SetValue(p.Typed)
	m.reply = 0
	if p.ReplyTo != nil && !strings.HasPrefix(strings.TrimSpace(p.Typed), "/reply") {
		m.reply = *p.ReplyTo
	}
	m.page = m.client.Messages(m.at)
	m.resetRows()
	return m.write()
}

// ---- the mouse ----

func (m *Model) onWheel(at tea.Mouse) tea.Cmd {
	if m.thread != nil {
		switch at.Button {
		case tea.MouseWheelUp:
			return m.threadKey("up")
		case tea.MouseWheelDown:
			return m.threadKey("down")
		}
		return nil
	}
	if m.jump != nil || m.help {
		step := 0
		switch at.Button {
		case tea.MouseWheelUp:
			step = -1
		case tea.MouseWheelDown:
			step = 1
		}
		if m.help {
			m.scrollHelp(step * wheelLines)
		} else {
			m.jump.at = max(0, min(m.jump.at+step, len(m.jump.found)-1))
		}
		return nil
	}
	switch at.Button {
	case tea.MouseWheelUp:
		return m.scrollBy(wheelLines)
	case tea.MouseWheelDown:
		return m.scrollBy(-wheelLines)
	}
	return nil
}

func (m *Model) onClick(at tea.Mouse) tea.Cmd {
	if at.Button != tea.MouseLeft {
		return nil
	}
	if m.thread != nil {
		return m.threadClick(at)
	}
	if m.jump != nil {
		m.jumpClick(at)
		return nil
	}
	if m.help {
		return m.helpKey("esc")
	}
	if at.X < m.sideWidth() {
		if t, ok := m.sideAt(at.Y); ok {
			m.open(t)
		}
		return nil
	}
	switch row := at.Y - headRows; {
	case row >= m.bodyHeight():
		return m.write()
	case row >= 0:
		if row == m.bodyHeight()-1 && m.scroll.to > 0 && m.current().Unread > 0 {
			return m.scrollBy(-m.scroll.to)
		}
		m.selected = m.messageAt(row)
	}
	return nil
}

// messageAt is the message drawn in row of the body, 0 when there is none.
func (m *Model) messageAt(row int) int64 {
	below := m.scroll.lines() + m.bodyHeight() - 1 - row
	m.measure(below + 1)
	j, _ := slices.BinarySearch(m.rows.ends, below+1)
	if j > 0 && j <= len(m.page.Messages) {
		return m.page.Messages[len(m.page.Messages)-j].ID
	}
	return 0
}
