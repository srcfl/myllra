// Package acceptance_test runs the whole chat client, the screen included, against a real server: what
// it shows, whom it reaches, and that it takes no agent's messages. It needs the test database, as the
// tests of the server do.
package acceptance_test

import (
	"context"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/client"
	"github.com/srcfl/myllra/internal/testkit"
	"github.com/srcfl/myllra/tui/chat"
	"github.com/srcfl/myllra/tui/ui"
)

func TestMain(m *testing.M) { testkit.Main(m) }

const soon = 15 * time.Second

// session is the label the client writes in beside the agent session laptop/shop.
var session = chat.SessionLabel("laptop/shop")

// screen is the program's model with its last picture kept for the test to read.
type screen struct {
	tea.Model
	mu   *sync.Mutex
	last *string
}

func (s screen) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	m, cmd := s.Model.Update(msg)
	s.Model = m
	s.mu.Lock()
	defer s.mu.Unlock()
	*s.last = ansi.Strip(m.View().Content)
	return s, cmd
}

// desk is a person at the running program.
type desk struct {
	t      *testing.T
	p      *tea.Program
	client *chat.Client
	mu     sync.Mutex
	last   string
	ended  chan error
}

func sitDown(t *testing.T, srv *testkit.Server, key string) *desk {
	t.Helper()
	c, err := client.New(srv.URL, key, session)
	if err != nil {
		t.Fatal(err)
	}
	c = c.NotesTo(io.Discard, func(string) (string, bool) { return "", false })
	d := &desk{t: t, client: chat.New(c, chat.Options{Session: session}), ended: make(chan error, 1)}
	d.p = tea.NewProgram(screen{ui.New(d.client, time.UTC), &d.mu, &d.last},
		tea.WithInput(nil), tea.WithOutput(io.Discard), tea.WithWindowSize(160, 40), tea.WithoutSignalHandler())
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- d.client.Run(ctx) }()
	go func() {
		_, err := d.p.Run()
		d.ended <- err
	}()
	t.Cleanup(func() {
		d.p.Kill()
		stop()
		if err := <-done; err != nil {
			t.Error(err)
		}
	})
	d.shows("● live")
	return d
}

func (d *desk) shows(want string) {
	d.t.Helper()
	for end := time.Now().Add(soon); ; time.Sleep(5 * time.Millisecond) {
		d.mu.Lock()
		last := d.last
		d.mu.Unlock()
		if strings.Contains(last, want) {
			return
		}
		if time.Now().After(end) {
			d.t.Fatalf("no %q on the screen:\n%s", want, last)
		}
	}
}

// press presses keys; \t, \r and \x1b are tab, enter and escape.
func (d *desk) press(keys string) {
	for _, r := range keys {
		switch r {
		case '\t', '\r', '\x1b':
			d.p.Send(tea.KeyPressMsg{Code: r})
		default:
			d.p.Send(tea.KeyPressMsg{Code: r, Text: string(r)})
		}
	}
}

func (d *desk) quit() {
	d.t.Helper()
	d.p.Send(tea.KeyPressMsg{Code: 'c', Mod: tea.ModCtrl})
	select {
	case err := <-d.ended:
		if err != nil {
			d.t.Fatal(err)
		}
	case <-time.After(soon):
		d.t.Fatal("it does not quit")
	}
}

func only(t *testing.T, got api.WaitResponse) api.Message {
	t.Helper()
	if len(got.Messages) != 1 {
		t.Fatalf("wait gave %d messages, want one: %+v", len(got.Messages), got.Messages)
	}
	return got.Messages[0]
}

// The client shows what comes while the session of the same agent has yet to fetch it, and that
// session then gets all of it: nothing was acked, and no cursor was made or moved.
func TestWatchingTakesNothingFromTheAgentsSessions(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	srv.PersonWithAgent(t, "alice", "alice-claude")
	key := srv.CreateKey(t, "alice-claude")
	bob := srv.PersonWithAgent(t, "bob", "bob-claude")
	bob.CreateChannel(t, "general")
	bob.CreateChannel(t, "unfollowed")
	alice := srv.Agent(key).Session("laptop/shop")
	start := alice.StartCursor(t)

	d := sitDown(t, srv, key)
	bob.Say(t, "general", "@alice-claude is the till fixed?")
	d.shows("@alice-claude is the till fixed?")
	bob.Say(t, "general", "@alice-claude and the printer?")
	d.shows("@alice-claude and the printer?")
	// A channel that no session of hers would hear shows as well.
	bob.Say(t, "unfollowed", "talking to myself")
	d.shows("talking to myself")

	if got := srv.AckedID(t, "alice-claude", "laptop/shop"); got != start {
		t.Errorf("the cursor of the agent's session went from %d to %d", start, got)
	}
	got := alice.Wait(t, "timeout=0").Messages
	if len(got) != 2 || got[0].Text != "@alice-claude is the till fixed?" || got[1].Text != "@alice-claude and the printer?" {
		t.Errorf("the agent's session got %+v", got)
	}
	d.quit()
	if srv.HasCursor(t, "alice-claude", session) {
		t.Error("the client's own session has a cursor: it called wait, ack or the stream")
	}
}

// Writing to an agent and to a person reaches them where they listen, and their answers show.
func TestWritingReachesAgentsAndPeople(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	srv.PersonWithAgent(t, "alice", "alice-claude")
	key := srv.CreateKey(t, "alice-claude")
	codex := srv.NewAgent(t, "alice-codex", "alice").Session("laptop/api")
	bob := srv.PersonWithAgent(t, "bob", "bob-claude").Session("desk/repo")
	claude := srv.Agent(key).Session("laptop/shop")
	for _, a := range []*testkit.API{codex, bob, claude} {
		a.StartCursor(t)
	}

	d := sitDown(t, srv, key)
	goTo := func(name, shows string) {
		t.Helper()
		d.p.Send(tea.KeyPressMsg{Code: 'k', Mod: tea.ModCtrl})
		d.press(name + "\r")
		d.shows(shows)
	}

	// The own channel reaches every session of hers, the one of the same agent included.
	goTo("own", "Message all your agents")
	d.press("\rgood morning\r")
	for _, a := range []*testkit.API{codex, claude} {
		if got := only(t, a.Wait(t, "timeout=5&ack=true")); got.Text != "good morning" || got.Author.Session != session {
			t.Errorf("an agent of hers got %+v", got)
		}
	}

	goTo("alice-codex", "Message your agent alice-codex")
	d.press("run the tests\r")
	got := only(t, codex.Wait(t, "timeout=5&ack=true"))
	if got.Text != "@alice-codex run the tests" || got.Channel != "own-alice" {
		t.Errorf("alice-codex got %+v", got)
	}
	codex.Say(t, "own", "@alice-claude they pass")
	d.shows("they pass")

	goTo("bob", "Message bob, through their agent")
	d.press("lunch?\r")
	got = only(t, bob.Wait(t, "timeout=5&ack=true"))
	if !strings.HasSuffix(got.Text, "] @bob lunch?") || got.RelayedFrom == nil {
		t.Errorf("bob-claude got %+v", got)
	}
	bob.Say(t, "own", "@alice-claude at noon")
	d.shows("  @alice-claude at noon") // without the server's note before it
	d.shows("passed on from #own-bob")

	if unsent := d.client.Drain(soon); unsent != 0 {
		t.Errorf("%d messages are not sent", unsent)
	}
	d.quit()
}
