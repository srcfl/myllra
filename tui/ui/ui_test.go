package ui

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/srcfl/myllra/tui/chat"
	"github.com/srcfl/myllra/tui/chattest"
)

// soon bounds how long a test waits for what must come.
const soon = 10 * time.Second

// quick has the client say what is new only through the feed, and retry without long pauses.
var quick = chat.Timing{List: 10 * time.Millisecond, ListLive: time.Hour, Refresh: time.Hour, SendPause: time.Millisecond}

// desk is a person at the screen of a client that runs against a fake server. The test is the program:
// it hands the model its messages one by one.
type desk struct {
	*Model
	t      *testing.T
	srv    *chattest.Server
	client *chat.Client
	did    []tea.Msg // what commands gave that the desk does not act on, such as tea.QuitMsg
}

func sitDown(t *testing.T, srv *chattest.Server, width, height int) *desk {
	t.Helper()
	c := chat.New(srv.Client(t), chat.Options{Session: chattest.Session, Timing: quick})
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- c.Run(ctx) }()
	t.Cleanup(func() {
		stop()
		if err := <-done; err != nil {
			t.Error(err)
		}
	})
	d := &desk{Model: New(c, time.UTC), t: t, srv: srv, client: c}
	d.now = func() time.Time { return chattest.Noon }
	// Frames come one after the other at once; what takes seconds never comes by itself.
	d.after = func(_ time.Duration, msg tea.Msg) tea.Cmd {
		if _, ok := msg.(frameMsg); !ok {
			return nil
		}
		return func() tea.Msg { return msg }
	}
	d.do(tea.WindowSizeMsg{Width: width, Height: height})
	d.until("everything is loaded", func() bool { return !d.page.Loading && d.state.Link.State == chat.Live })
	return d
}

// do hands the model msg and then whatever its commands give, until the view stands still.
func (d *desk) do(msg tea.Msg) {
	d.t.Helper()
	_, cmd := d.Update(msg)
	d.run(cmd)
}

func (d *desk) run(cmd tea.Cmd) {
	if cmd == nil {
		return
	}
	msg := cmd()
	// Batches and sequences are lists of commands, the latter of a type that has no name.
	if v := reflect.ValueOf(msg); v.IsValid() && v.Kind() == reflect.Slice && v.Type().ConvertibleTo(reflect.TypeFor[[]tea.Cmd]()) {
		for _, c := range v.Convert(reflect.TypeFor[[]tea.Cmd]()).Interface().([]tea.Cmd) {
			d.run(c)
		}
		return
	}
	if _, ok := msg.(frameMsg); ok {
		d.do(msg)
	} else if msg != nil {
		d.did = append(d.did, msg)
	}
}

// until lets the client's changes in until ok holds.
func (d *desk) until(what string, ok func() bool) {
	d.t.Helper()
	for end := time.Now().Add(soon); ; time.Sleep(2 * time.Millisecond) {
		d.run(d.refresh())
		if ok() {
			return
		}
		if time.Now().After(end) {
			d.t.Fatalf("it never comes to this: %s. The screen:\n%s", what, d.screen())
		}
	}
}

// screen is what is drawn, without its styles.
func (d *desk) screen() string {
	lines := strings.Split(ansi.Strip(d.View().Content), "\n")
	for i := range lines {
		lines[i] = strings.TrimRight(lines[i], " ")
	}
	return strings.Join(lines, "\n") + "\n"
}

func (d *desk) shows(want ...string) {
	d.t.Helper()
	for _, w := range want {
		if !strings.Contains(d.screen(), w) {
			d.t.Fatalf("no %q on the screen:\n%s", w, d.screen())
		}
	}
}

func (d *desk) hides(not ...string) {
	d.t.Helper()
	for _, w := range not {
		if strings.Contains(d.screen(), w) {
			d.t.Fatalf("%q is on the screen:\n%s", w, d.screen())
		}
	}
}

var named = map[string]tea.KeyPressMsg{
	"tab": {Code: tea.KeyTab}, "shift+tab": {Code: tea.KeyTab, Mod: tea.ModShift}, "enter": {Code: tea.KeyEnter},
	"esc": {Code: tea.KeyEscape}, "up": {Code: tea.KeyUp}, "down": {Code: tea.KeyDown}, "pgup": {Code: tea.KeyPgUp},
	"pgdown": {Code: tea.KeyPgDown}, "alt+enter": {Code: tea.KeyEnter, Mod: tea.ModAlt}, "shift+enter": {Code: tea.KeyEnter, Mod: tea.ModShift},
	"ctrl+c": {Code: 'c', Mod: tea.ModCtrl}, "ctrl+j": {Code: 'j', Mod: tea.ModCtrl}, "ctrl+k": {Code: 'k', Mod: tea.ModCtrl},
	"ctrl+n": {Code: 'n', Mod: tea.ModCtrl}, "ctrl+p": {Code: 'p', Mod: tea.ModCtrl}, "ctrl+r": {Code: 'r', Mod: tea.ModCtrl},
	"ctrl+x": {Code: 'x', Mod: tea.ModCtrl}, "ctrl+l": {Code: 'l', Mod: tea.ModCtrl}, "f1": {Code: tea.KeyF1},
}

// press presses keys: one that has a name, or each character of a text.
func (d *desk) press(keys ...string) {
	d.t.Helper()
	for _, k := range keys {
		if msg, ok := named[k]; ok {
			d.do(msg)
			continue
		}
		for _, r := range k {
			d.do(tea.KeyPressMsg{Code: r, Text: string(r)})
		}
	}
}

// goTo picks the conversation labelled label.
func (d *desk) goTo(label string) {
	d.t.Helper()
	for _, c := range d.state.Conversations {
		if c.Label == label {
			d.open(c.Target)
			return
		}
	}
	d.t.Fatalf("no conversation is called %q", label)
}

// golden compares got with a file, and writes it when MYLLRA_WRITE_SCREENS is set.
func golden(t *testing.T, name, got string) {
	t.Helper()
	path := filepath.Join("testdata", name+".txt")
	if os.Getenv("MYLLRA_WRITE_SCREENS") != "" {
		if err := os.WriteFile(path, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if got != string(want) {
		t.Errorf("the screen is\n%s\nwant\n%s", got, want)
	}
}
