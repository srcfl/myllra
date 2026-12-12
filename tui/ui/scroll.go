package ui

import (
	"slices"
	"time"

	tea "charm.land/bubbletea/v2"
)

// frameEvery is the pause between two frames while the view glides.
const frameEvery = time.Second / 60

// scroll is how far the view is above the newest line. to is where it is going and at where it is;
// while they differ the view glides, fast at first and slower at the end.
type scroll struct {
	to      int
	at      float64
	gliding bool // a frame is on its way
}

type frameMsg struct{}

// lines is where the view is, in whole lines.
func (s *scroll) lines() int { return int(s.at + 0.5) }

// step moves the view one frame on.
func (s *scroll) step() {
	left := float64(s.to) - s.at
	if left < 0.6 && left > -0.6 {
		s.at = float64(s.to)
		return
	}
	s.at += left * 0.3
}

// glide starts the frames if the view is not where it should be.
func (m *Model) glide() tea.Cmd {
	if m.scroll.gliding || m.scroll.at == float64(m.scroll.to) {
		return nil
	}
	m.scroll.gliding = true
	return m.after(frameEvery, frameMsg{})
}

func (m *Model) onFrame() tea.Cmd {
	m.scroll.gliding = false
	m.scroll.step()
	m.look()
	return m.glide()
}

// scrollBy sends the view up by n lines, or down when n is negative. Where it starts far away it
// first jumps close: a glide shows where the view goes, and no one reads what flies past.
func (m *Model) scrollBy(n int) tea.Cmd {
	s, height := &m.scroll, m.bodyHeight()
	s.to = max(s.to+n, 0)
	if s.to > 0 {
		if lines, top := m.content(s.to + height); top && len(lines) < s.to+height {
			s.to = max(len(lines)-height, 0)
			m.client.Older(m.at)
		}
	}
	if far := float64(2 * height); s.at < float64(s.to)-far {
		s.at = float64(s.to) - far
	} else if s.at > float64(s.to)+far {
		s.at = float64(s.to) + far
	}
	m.look()
	return m.glide()
}

// content is the newest lines of the conversation: at least enough, or all that is loaded, which top
// tells.
func (m *Model) content(enough int) (lines []string, top bool) {
	blocks, n := [][]string{}, 0
	for i := range slices.Backward(m.page.Pending) {
		b := m.pending(&m.page.Pending[i])
		blocks, n = append(blocks, b), n+len(b)
	}
	i := len(m.page.Messages)
	for i > 0 && n < enough {
		i--
		b := m.block(i)
		blocks, n = append(blocks, b), n+len(b)
	}
	if top = i == 0; top {
		blocks = append(blocks, []string{m.start()})
	}
	slices.Reverse(blocks)
	return slices.Concat(blocks...), top
}

// below is how many lines are below the end of message id, and whether that message is there.
func (m *Model) below(id int64) (int, bool) {
	n := 0
	for i := range m.page.Pending {
		n += len(m.pending(&m.page.Pending[i]))
	}
	for i := len(m.page.Messages) - 1; i >= 0; i-- {
		if m.page.Messages[i].ID == id {
			return n, true
		}
		n += len(m.block(i))
	}
	return n, false
}

// bottom is the message whose end is the closest at or below the view's last line, and how many lines
// are below its end.
func (m *Model) bottom() (id int64, below int) {
	n, at := 0, m.scroll.to
	for i := range m.page.Pending {
		n += len(m.pending(&m.page.Pending[i]))
	}
	for i := len(m.page.Messages) - 1; i >= 0; i-- {
		id, below = m.page.Messages[i].ID, n
		if n += len(m.block(i)); n > at {
			break
		}
	}
	return id, below
}

// keepStill changes what is shown through change, and moves the view so that what the person reads
// stays where it is. At the newest line the view stays there instead, and glides to what came.
func (m *Model) keepStill(change func()) {
	id, before := m.bottom()
	change()
	if id == 0 {
		return
	}
	after, there := m.below(id)
	if !there {
		return
	}
	moved := after - before
	if m.scroll.to > 0 {
		m.scroll.to = max(m.scroll.to+moved, 0)
		m.scroll.at = max(m.scroll.at+float64(moved), 0)
	} else if moved > 0 {
		m.scroll.at = min(m.scroll.at+float64(moved), float64(m.bodyHeight()))
	}
}

// reveal scrolls no further than it takes to have message id in view.
func (m *Model) reveal(id int64) tea.Cmd {
	below, there := m.below(id)
	if !there {
		return nil
	}
	height := 0
	for i, msg := range m.page.Messages {
		if msg.ID == id {
			height = len(m.block(i))
		}
	}
	switch {
	case below < m.scroll.to:
		return m.scrollBy(below - m.scroll.to)
	case below+height > m.scroll.to+m.bodyHeight():
		return m.scrollBy(below + height - m.scroll.to - m.bodyHeight())
	}
	return nil
}
