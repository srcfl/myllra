package ui

import (
	"testing"

	"github.com/srcfl/myllra/tui/chattest"
)

func TestTheScreen(t *testing.T) {
	t.Parallel()
	for _, s := range []struct {
		name          string
		width, height int
		keys          []string
	}{
		{"all_traffic", 110, 38, nil},
		{"answering", 110, 30, []string{"down", "down", "k", "r", "On it.", "shift+enter", "Give me ten minutes"}},
		{"jump", 110, 30, []string{"ctrl+k", "al"}},
		{"help", 110, 34, []string{"?"}},
		{"narrow", 56, 24, []string{"down", "down"}},
	} {
		t.Run(s.name, func(t *testing.T) {
			t.Parallel()
			d := sitDown(t, chattest.Start(t, chattest.Traffic()...), s.width, s.height)
			d.press(s.keys...)
			golden(t, s.name, d.screen())
		})
	}
}
