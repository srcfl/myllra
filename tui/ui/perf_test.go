package ui

import (
	"fmt"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/srcfl/myllra/tui/chat"
)

// Measure model construction, key to view, and rendering without terminal or network I/O.
// A fixed input keeps the number of visible lines the same across runs.
func benchScreen(n int) *Model {
	m := New(chat.New(nil, chat.Options{}), time.UTC)
	m.width, m.height = 120, 40
	m.page = chat.Page{}
	for _, msg := range talk(n) {
		m.page.Messages = append(m.page.Messages, &msg)
	}
	for i := range 100 {
		name := fmt.Sprintf("channel-%d", i)
		m.state.Conversations = append(m.state.Conversations, chat.Conversation{
			Target: chat.Target{Kind: chat.Channel, Name: name}, Label: name,
		})
	}
	m.lay()
	return m
}

func BenchmarkFirstView(b *testing.B) {
	c := chat.New(nil, chat.Options{})
	for b.Loop() {
		New(c, time.UTC).View()
	}
}

func BenchmarkTyping(b *testing.B) {
	m := benchScreen(5000)
	m.write()
	m.View()
	keys := [...]tea.KeyPressMsg{{Code: 'x', Text: "x"}, {Code: tea.KeyBackspace}}
	i := 0
	for b.Loop() {
		m.Update(keys[i%2])
		m.View()
		i++
	}
}

func BenchmarkIncomingMessage(b *testing.B) {
	m := benchScreen(5000)
	m.View()
	next := *m.page.Messages[len(m.page.Messages)-1]
	next.Author = m.page.Messages[len(m.page.Messages)-2].Author
	next.Text = "Build **finished** for @alice.\nOne job remains."
	for b.Loop() {
		next.ID++
		msg := next
		m.page.Messages = append(m.page.Messages, &msg)
		m.resetRows()
		m.View()
		m.page.Messages = m.page.Messages[:len(m.page.Messages)-1]
	}
}

func BenchmarkScroll(b *testing.B) {
	for _, up := range []int{100, 14000} {
		b.Run(fmt.Sprint(up), func(b *testing.B) {
			m := benchScreen(5000)
			m.scroll.at = float64(up)
			m.View()
			i := 0
			for b.Loop() {
				m.scroll.at = float64(up + i%30)
				m.View()
				i++
			}
		})
	}
}

// A first jump also has to find the height of previously unseen messages.
func BenchmarkJumpToStart(b *testing.B) {
	m := benchScreen(5000)
	m.after = func(time.Duration, tea.Msg) tea.Cmd { return nil }
	for b.Loop() {
		m.scroll = scroll{}
		m.rows = rowIndex{}
		clear(m.blocks)
		m.Update(tea.KeyPressMsg{Code: 'g', Text: "g"})
		m.View()
	}
}
