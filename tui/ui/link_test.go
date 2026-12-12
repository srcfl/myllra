package ui

import (
	"strings"
	"testing"
	"time"

	"github.com/charmbracelet/x/ansi"
	"github.com/srcfl/myllra/tui/chat"
)

func TestConnectionStateFitsTheNarrowestTitle(t *testing.T) {
	m := New(chat.New(nil, chat.Options{}), time.UTC)
	m.width = minWidth
	for state, want := range map[chat.LinkState]string{
		chat.Connecting: "connecting", chat.Live: "live", chat.Reconnecting: "reconnecting",
		chat.Polling: "every 2 s", chat.Offline: "offline",
	} {
		m.state.Link.State = state
		if title := ansi.Strip(m.title()); !strings.Contains(title, want) || ansi.StringWidth(title) != minWidth {
			t.Errorf("title %q should show %q within %d cells", title, want, minWidth)
		}
	}
}
