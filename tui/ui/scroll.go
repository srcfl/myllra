package ui

import (
	"cmp"
	"math"
	"slices"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/srcfl/myllra/internal/api"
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
		if total := m.measure(s.to + height); total < s.to+height {
			s.to = max(total-height, 0)
			if n > 0 {
				m.client.Older(m.at)
			}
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

// rowIndex counts wrapped rows from the bottom. ends[0] covers just the outbox,
// ends[1] also includes the newest message, and so on. Only measure as far as
// the person scrolls. A page change resets the sums, not the measured heights.
type rowIndex struct {
	ends    []int
	outbox  []string
	heights map[blockKey]int
}

func (m *Model) resetRows() {
	m.screen.body = ""
	m.rows.ends = m.rows.ends[:0]
	m.rows.outbox = nil
}

// measure returns the number of rows known, at least enough unless at the start.
func (m *Model) measure(enough int) int {
	return m.indexRows(enough, len(m.page.Messages))
}

// indexRows stops at either the row or the message requested.
func (m *Model) indexRows(enough, messages int) int {
	r := &m.rows
	if len(r.ends) == 0 {
		for i := range m.page.Pending {
			r.outbox = append(r.outbox, m.pending(&m.page.Pending[i])...)
		}
		r.ends = append(r.ends, len(r.outbox))
	}
	n := r.ends[len(r.ends)-1]
	for n < enough && len(r.ends) <= messages {
		i := len(m.page.Messages) - len(r.ends)
		k := m.blockKey(i)
		// Selection and the text of a one-line quote do not change the height.
		h, ok := r.heights[k]
		if !ok {
			h = k.shortHeight()
			if h == 0 {
				h = len(m.block(i))
			}
			if r.heights == nil || len(r.heights) >= max(2*len(m.page.Messages), maxBlocks) {
				r.heights = make(map[blockKey]int)
			}
			r.heights[k] = h
		}
		n += h
		r.ends = append(r.ends, n)
	}
	if len(r.ends) > len(m.page.Messages) {
		n++ // the start or load-more line
	}
	return n
}

// window draws only the blocks that intersect the viewport. In particular, a
// frame deep in history never concatenates the thousands of rows below it.
func (m *Model) window(up, height int) []string {
	n := m.measure(up + height)
	up = min(up, max(n-height, 0))
	out := make([]string, height)
	put := func(lines []string, below int) {
		y := height + up - below - len(lines)
		if y < 0 {
			lines = lines[-y:]
			y = 0
		}
		copy(out[y:], lines)
	}
	if up < len(m.rows.outbox) {
		put(m.rows.outbox, 0)
	}
	ends := m.rows.ends
	first, _ := slices.BinarySearch(ends, up+1)
	for j := max(first, 1); j < len(ends) && ends[j-1] < up+height; j++ {
		put(m.block(len(m.page.Messages)-j), ends[j-1])
	}
	if len(ends) > len(m.page.Messages) && n <= up+height {
		out[up+height-n] = m.start()
	}
	return out
}

func (m *Model) messageIndex(id int64) (int, bool) {
	return slices.BinarySearchFunc(m.page.Messages, id, func(msg *api.Message, id int64) int {
		return cmp.Compare(msg.ID, id)
	})
}

// below is how many lines are below the end of message id, and whether that message is there.
func (m *Model) below(id int64) (int, bool) {
	i, ok := m.messageIndex(id)
	if !ok {
		return 0, false
	}
	j := len(m.page.Messages) - 1 - i
	m.indexRows(math.MaxInt, j)
	return m.rows.ends[j], true
}

// bottom is the message whose end is the closest at or below the view's last line, and how many lines
// are below its end.
func (m *Model) bottom() (id int64, below int) {
	if len(m.page.Messages) == 0 {
		return 0, 0
	}
	m.measure(m.scroll.to + 1)
	j, _ := slices.BinarySearch(m.rows.ends, m.scroll.to+1)
	j = min(max(j, 1), len(m.page.Messages))
	return m.page.Messages[len(m.page.Messages)-j].ID, m.rows.ends[j-1]
}

// keepStill changes what is shown through change, and moves the view so that what the person reads
// stays where it is. At the newest line the view stays there instead, and glides to what came.
func (m *Model) keepStill(change func()) {
	if m.width < minWidth || m.height < minHeight {
		change()
		m.resetRows()
		return
	}
	id, before := m.bottom()
	change()
	m.resetRows()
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
	i, _ := m.messageIndex(id)
	height := len(m.block(i))
	switch {
	case below < m.scroll.to:
		return m.scrollBy(below - m.scroll.to)
	case below+height > m.scroll.to+m.bodyHeight():
		return m.scrollBy(below + height - m.scroll.to - m.bodyHeight())
	}
	return nil
}
