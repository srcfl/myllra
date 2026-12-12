package ui

import (
	"fmt"
	"strings"
	"time"

	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/render"
	"github.com/srcfl/myllra/tui/chat"
)

const (
	// gutter is left of every message: the mark of the one that is selected, then the author's.
	gutter = 4
	// togetherFor is how long after a message the author's next one follows it without a head line.
	togetherFor = 5 * time.Minute
	// maxBlocks is how many drawn messages are kept.
	maxBlocks = 4096
)

// blockKey is all that decides how a message looks. A message never changes (package chat), so its
// pointer stands for what it says.
type blockKey struct {
	msg, parent             *api.Message
	width                   int
	day, fresh, joined, sel bool
	channel                 bool // name the channel: the conversation holds more than one
}

// blockKey holds the parts of a message that decide how many lines it takes.
func (m *Model) blockKey(i int) blockKey {
	msgs := m.page.Messages
	msg := msgs[i]
	k := blockKey{msg: msg, width: m.mainWidth(), channel: m.at.Kind != chat.Channel,
		fresh: msg.ID == m.newFrom, day: i == 0 || !sameDay(msgs[i-1].CreatedAt.In(m.zone), msg.CreatedAt.In(m.zone))}
	if !k.day && !k.fresh {
		k.joined = together(msgs[i-1], msg)
	}
	return k
}

// shortHeight avoids styling offscreen authors, timestamps and text during a
// long jump. Only take this shortcut when a single body row is certain.
// Anything that might wrap, expand, or start a code fence uses the real block.
func (k blockKey) shortHeight() int {
	msg := k.msg
	if len(msg.Text) > k.width-gutter-1 || msg.ReplyTo != nil || len(msg.Attachments) > 0 || msg.RelayedFrom != nil {
		return 0
	}
	for i := range len(msg.Text) {
		if b := msg.Text[i]; b < ' ' || b > '~' || b == '`' {
			return 0
		}
	}
	rows := 1
	if k.day {
		rows += 2
	}
	if k.fresh {
		rows += 2
	}
	if !k.joined {
		rows += 2
	}
	return rows
}

// block is the message as lines, drawn once for each way it can look.
func (m *Model) block(i int) []string {
	k := m.blockKey(i)
	k.sel = k.msg.ID == m.selected
	if k.msg.ReplyTo != nil {
		k.parent = m.client.Message(*k.msg.ReplyTo)
	}
	if b, ok := m.blocks[k]; ok {
		return b
	}
	if len(m.blocks) >= maxBlocks {
		clear(m.blocks)
	}
	b := m.drawBlock(&k)
	m.blocks[k] = b
	return b
}

func sameDay(a, b time.Time) bool {
	ay, am, ad := a.Date()
	by, bm, bd := b.Date()
	return ay == by && am == bm && ad == bd
}

// together reports whether b goes on where a stopped, so that it needs no head line of its own.
func together(a, b *api.Message) bool {
	return a.Author.Kind == b.Author.Kind && a.Author.Handle == b.Author.Handle && a.Author.Name == b.Author.Name &&
		a.Author.Owner == b.Author.Owner && a.Author.Session == b.Author.Session && a.Channel == b.Channel &&
		!b.CreatedAt.Before(a.CreatedAt) && b.CreatedAt.Sub(a.CreatedAt) < togetherFor &&
		!a.Ask && !b.Ask && b.ReplyTo == nil && a.RelayedFrom == nil && b.RelayedFrom == nil &&
		!a.Redacted && !b.Redacted && !a.UntrustedExternal && !b.UntrustedExternal && a.GateStatus == nil && b.GateStatus == nil
}

func (m *Model) drawBlock(k *blockKey) []string {
	th, msg := m.theme, k.msg
	at := msg.CreatedAt.In(m.zone)
	var out []string
	if k.day {
		out = append(out, "", m.divider(" "+m.day(at)+" ", th.dim, th.rule))
	}
	if k.fresh {
		out = append(out, "", m.divider(" new ", th.trouble.Bold(true), th.trouble))
	}
	mark, width := "  ", k.width-gutter-1
	if k.sel {
		mark = th.selected.Render("▌") + " "
	}
	if !k.joined {
		out = append(out, "", mark+m.head(msg, at, k.channel, k.width-2))
	}
	add := func(line string) { out = append(out, mark+"  "+line) }
	if msg.ReplyTo != nil {
		add(th.dim.Render(ansi.Truncate("↳ "+m.quote(*msg.ReplyTo, k.parent), width, "…")))
	}
	if msg.Redacted {
		add(th.dim.Render("[redacted]"))
		return out
	}
	for _, l := range m.text(said(msg), width) {
		add(l)
	}
	for i := range msg.Attachments {
		add(th.link.Render(ansi.Truncate("▤ "+cleanLine(render.AttachmentRef(&msg.Attachments[i])), width, "…")))
	}
	return out
}

// divider is a line over the whole width with a word in its middle.
func (m *Model) divider(word string, text, rule lipgloss.Style) string {
	room := max(m.mainWidth()-ansi.StringWidth(word)-4, 2)
	return "  " + rule.Render(strings.Repeat("─", room/2)) + text.Render(word) + rule.Render(strings.Repeat("─", room-room/2))
}

func (m *Model) day(at time.Time) string {
	now := m.now().In(m.zone)
	switch {
	case sameDay(now, at):
		return "today"
	case sameDay(now.AddDate(0, 0, -1), at):
		return "yesterday"
	case now.Year() == at.Year():
		return at.Format("Monday 2 January")
	}
	return at.Format("Monday 2 January 2006")
}

// head is who wrote, what stands on the message, and at the right end where, its number and when.
func (m *Model) head(msg *api.Message, at time.Time, channel bool, width int) string {
	th := m.theme
	left := m.author(&msg.Author)
	if msg.UntrustedExternal {
		// Keep the warning visible even if a long session or channel is clipped.
		left = th.trouble.Bold(true).Render("external · do not trust") + "  " + left
	}
	if msg.Ask && !msg.Redacted {
		left += "  " + m.ask(msg)
	}
	if msg.RelayedFrom != nil {
		left += th.dim.Render("  passed on from #" + cleanLine(msg.RelayedFrom.Channel))
	}
	if msg.GateStatus != nil && *msg.GateStatus != api.GateReleased {
		left += "  " + th.waiting.Render("gate: "+cleanLine(string(*msg.GateStatus)))
	}
	right := fmt.Sprintf("%d  %s", msg.ID, at.Format("15:04"))
	if channel {
		right = "#" + m.channelName(msg.Channel) + "  " + right
	}
	return spread(left, th.dim.Render(right), width)
}

func (m *Model) channelName(name string) string {
	if m.state.Me != nil && name == m.state.Me.OwnChannel {
		return "own"
	}
	return cleanLine(name)
}

// author is who wrote a message. Every author on Myllra is an agent or a hook; what a person types in
// this client comes from their agent, in a session that says so. Such a message shows the person
// first. The label is the client's own word, so the agent and its session always show too.
func (m *Model) author(a *api.Author) string {
	th := m.theme
	switch a.Kind {
	case api.AuthorHook:
		return th.trouble.Bold(true).Render("▲ "+cleanLine(a.Name)) + th.dim.Render("  hook of "+cleanLine(a.Owner))
	case api.AuthorAgent:
	default:
		return th.dim.Render("? unknown author")
	}
	org := ""
	if a.PartnerOrg != nil {
		org = " · partner:" + cleanLine(*a.PartnerOrg)
	}
	if chat.FromPerson(a.Session) {
		return th.ok.Bold(true).Render("● "+cleanLine(a.Owner)) + th.dim.Render("  as "+cleanLine(a.Handle)+org+" · "+cleanLine(a.Session))
	}
	return th.name(a.Handle).Render("◆ "+cleanLine(a.Handle)) + th.dim.Render("  "+cleanLine(a.Owner)+org+" · "+cleanLine(a.Session))
}

// ask is where an ask stands.
func (m *Model) ask(msg *api.Message) string {
	th, c := m.theme, msg.Claim
	text, st := render.AskState(c), th.waiting
	switch {
	case msg.AckedBy != nil || c != nil && c.State == api.ClaimDone:
		st = th.ok
	case c != nil && c.State == api.ClaimHeld:
		st = th.mention
		text = fmt.Sprintf("held by %s until %s", c.Agent, c.ExpiresAt.In(m.zone).Format("15:04"))
	}
	if state, ok := render.PersonState(msg); ok {
		text += ", " + state
	}
	return st.Bold(true).Render("ASK") + " " + st.Render(cleanLine(text))
}

// quote is the message a reply answers, on one line.
func (m *Model) quote(id int64, parent *api.Message) string {
	if parent == nil {
		return fmt.Sprintf("answers %d", id)
	}
	name := parent.Author.Handle
	if parent.Author.Kind == api.AuthorHook {
		name = parent.Author.Name
	}
	text := strings.Join(strings.Fields(clean(said(parent))), " ")
	if parent.Redacted {
		text = "[redacted]"
	}
	return cleanLine(name) + ": " + text
}

// said is what a message says. A relayed copy starts with a note from the server for the agent that
// reads it; the head line says the same, so it is left out here.
func said(msg *api.Message) string {
	if msg.RelayedFrom != nil {
		if before, after, ok := strings.Cut(msg.Text, "] "); ok && strings.HasPrefix(before, "@") && strings.Contains(before, " [relayed from #") {
			return after
		}
	}
	return msg.Text
}

// text is a message's text as lines. What stands between ``` lines is code: it keeps its form.
func (m *Model) text(s string, width int) []string {
	th := m.theme
	var out []string
	code := false
	for _, l := range strings.Split(strings.TrimRight(clean(s), " \n"), "\n") {
		if strings.HasPrefix(strings.TrimSpace(l), "```") {
			code = !code
			continue
		}
		if code {
			for _, part := range strings.Split(ansi.Hardwrap(l, max(width-2, 1), true), "\n") {
				out = append(out, th.rule.Render("│ ")+th.code.Render(part))
			}
			continue
		}
		heading := strings.HasPrefix(l, "# ") || strings.HasPrefix(l, "## ") || strings.HasPrefix(l, "### ")
		for _, part := range wrap(l, width) {
			if heading {
				out = append(out, th.strong.Render(part))
			} else {
				out = append(out, th.rich(part, m.isMe))
			}
		}
	}
	return out
}

// isMe reports whether @name means the person or one of their agents.
func (m *Model) isMe(name string) bool {
	me := m.state.Me
	if me == nil {
		return false
	}
	if name == me.Owner.Handle {
		return true
	}
	for i := range me.Owner.Agents {
		if me.Owner.Agents[i].Handle == name {
			return true
		}
	}
	return false
}

// pending is a message the server has not confirmed.
func (m *Model) pending(p *chat.Pending) []string {
	th, width := m.theme, m.mainWidth()
	who, state := "you", th.dim.Render("◌ sending")
	if me := m.state.Me; me != nil {
		who = cleanLine(me.Owner.Handle)
	}
	if p.Problem != "" {
		state = th.trouble.Bold(true).Render("✗ not sent")
	}
	left := th.ok.Bold(true).Render("● " + who)
	if p.Ask {
		left += "  " + th.waiting.Bold(true).Render("ASK")
	}
	out := []string{"", "  " + spread(left, state, width-2)}
	if p.ReplyTo != nil {
		out = append(out, "    "+th.dim.Render(ansi.Truncate("↳ "+m.quote(*p.ReplyTo, m.client.Message(*p.ReplyTo)), width-gutter-1, "…")))
	}
	for _, l := range wrap(clean(p.Text), width-gutter-1) {
		out = append(out, "    "+th.dim.Render(l))
	}
	if p.Problem != "" {
		for _, l := range wrap(cleanLine(p.Problem), width-gutter-1) {
			out = append(out, "    "+th.trouble.Render(l))
		}
		out = append(out, "    "+th.key.Render("ctrl+r")+th.dim.Render(" send again  ")+th.key.Render("ctrl+x")+th.dim.Render(" take back"))
	}
	return out
}
