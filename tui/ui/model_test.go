package ui

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/testkit/fake"
	"github.com/srcfl/myllra/tui/chat"
	"github.com/srcfl/myllra/tui/chattest"
)

func quits(d *desk) bool {
	return slices.ContainsFunc(d.did, func(m tea.Msg) bool { _, ok := m.(tea.QuitMsg); return ok })
}

// talk is n messages in #general, two lines each with a blank one before: no two go together.
func talk(n int) (out []api.Message) {
	for i := range n {
		author := chattest.Agent([]string{"bob-claude", "carol-bot"}[i%2])
		out = append(out, chattest.Message(int64(i+1), "general", author, chattest.Noon, fmt.Sprintf("line %d.", i+1)))
	}
	return out
}

func TestMovingBetweenConversations(t *testing.T) {
	t.Parallel()
	d := sitDown(t, chattest.Start(t, chattest.Traffic()...), 110, 30)
	for _, step := range []struct{ key, title string }{
		{"tab", "#own"}, {"down", "#alarms"}, {"ctrl+n", "#general"}, {"up", "#alarms"}, {"shift+tab", "#own"}, {"ctrl+p", "All traffic"},
		{"up", "carol"}, {"tab", "All traffic"},
	} {
		d.press(step.key)
		if title := strings.Split(d.screen(), "\n")[0]; !strings.Contains(title, "│  "+step.title+" ") {
			t.Errorf("%s leads to %q, want %s", step.key, title, step.title)
		}
	}
	d.press("ctrl+k", "gen", "enter")
	if d.at != (chat.Target{Kind: chat.Channel, Name: "general"}) {
		t.Errorf("the jump led to %v", d.at)
	}
	d.press("ctrl+k", "zzz", "enter")
	d.press("ctrl+k", "esc")
	if d.jump != nil || d.at.Name != "general" {
		t.Errorf("a jump to nothing led to %v", d.at)
	}
	// A click on a row of the list, as it is drawn.
	row := slices.IndexFunc(strings.Split(d.screen(), "\n"), func(l string) bool { return strings.HasPrefix(l, "  ● bob ") })
	d.do(tea.MouseClickMsg{X: 5, Y: row, Button: tea.MouseLeft})
	if d.at != (chat.Target{Kind: chat.Person, Name: "bob"}) {
		t.Errorf("a click on bob led to %v", d.at)
	}
}

func TestQuitting(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		keys []string
		want bool
	}{
		{[]string{"q"}, true},
		{[]string{"ctrl+c"}, true},
		{[]string{"?", "q"}, true},
		{[]string{"?", "x"}, false},
		{[]string{"tab", "enter", "quite so"}, false},
		{[]string{"tab", "enter", "quite so", "ctrl+c"}, true},
		{[]string{"tab", "enter", "quite so", "esc", "q"}, true},
		{[]string{"ctrl+k", "q"}, false},
		{[]string{"ctrl+k", "ctrl+c"}, true},
	} {
		d := sitDown(t, chattest.Start(t, chattest.Traffic()...), 110, 30)
		if d.press(tc.keys...); quits(d) != tc.want {
			t.Errorf("%q: quits %v", tc.keys, !tc.want)
		}
	}
}

// What is written shows before the server has said a word about it.
func TestSendingShowsAtOnce(t *testing.T) {
	t.Parallel()
	srv := chattest.Start(t, chattest.Traffic()...)
	open := make(chan bool)
	srv.OnPost = func(http.ResponseWriter, int) bool { <-open; return false }
	d := sitDown(t, srv, 110, 30)
	d.goTo("general")
	d.press("enter", "good morning", "shift+enter", "all", "enter")
	d.shows("◌ sending", "good morning", "    all", "Message everyone in #general")
	if len(d.page.Messages) != 2 {
		t.Fatal("the server has answered already")
	}
	close(open)
	d.until("it is confirmed", func() bool { return len(d.page.Pending) == 0 })
	d.shows("● alice  as alice-claude · laptop/shop/tui", "good morning")
	d.hides("◌ sending")
	if got := srv.Posts(); len(got) != 1 || got[0].Text != "good morning\nall" {
		t.Errorf("the server got %+v", got)
	}
	srv.CheckOnlyReads(t)
}

// Who writes while reading further up is taken to what they wrote, without a glide.
func TestSendingLeadsToTheNewestLine(t *testing.T) {
	t.Parallel()
	d := sitDown(t, chattest.Start(t, talk(40)...), 110, 30)
	d.goTo("general")
	d.press("pgup", "enter", "here I am")
	d.Update(named["enter"])
	d.shows("● alice", "here I am")
}

func TestAToastEndsAndANewerOneStays(t *testing.T) {
	t.Parallel()
	d := sitDown(t, chattest.Start(t, chattest.Traffic()...), 110, 30)
	d.say(false, "first")
	d.say(false, "second")
	d.do(toastEndMsg(1))
	d.shows(" second")
	d.do(toastEndMsg(2))
	d.shows(" enter write")
}

func TestAFailedMessageStaysAndCanBeSentOrTakenBack(t *testing.T) {
	t.Parallel()
	srv := chattest.Start(t, chattest.Traffic()...)
	srv.OnPost = func(w http.ResponseWriter, n int) bool {
		if n <= 2 {
			w.WriteHeader(403)
			_ = json.NewEncoder(w).Encode(fake.ErrorBody(api.CodeForbidden, "This key may not write.", nil))
		}
		return n <= 2
	}
	d := sitDown(t, srv, 110, 30)
	d.goTo("general")
	d.press("enter", "hello", "enter")
	d.until("it has failed", func() bool { return d.state.Failed == 1 })
	d.shows("✗ not sent", "This key may not write.", "ctrl+r send again", "hello")
	// Something else is being written: it is not thrown away.
	d.press("x", "ctrl+x")
	d.shows("send or delete what you are writing first", "✗ not sent")
	d.press("esc", "ctrl+r")
	d.until("it has failed again", func() bool { return len(srv.Posts()) == 2 && d.state.Failed == 1 })
	d.press("ctrl+r")
	d.until("it is sent", func() bool { return len(d.page.Messages) == 3 && len(d.page.Pending) == 0 })

	srv.SetDown(true)
	d.input.Reset()
	d.press("enter", "later", "enter")
	d.until("it has failed", func() bool { return d.state.Failed == 1 })
	d.press("ctrl+x")
	if d.input.Value() != "later" || len(d.page.Pending) != 0 {
		t.Errorf("taking it back gave %q and left %+v", d.input.Value(), d.page.Pending)
	}
}

func TestAWrongCommandIsNotSent(t *testing.T) {
	t.Parallel()
	srv := chattest.Start(t, chattest.Traffic()...)
	d := sitDown(t, srv, 110, 30)
	d.press("enter", "hello", "enter")
	d.shows("All traffic is for reading", "│ hello")
	d.goTo("general")
	d.press("/joni", "enter")
	d.shows("/joni is no command", "│ /joni")
	if len(srv.Posts()) != 0 {
		t.Errorf("the server got %+v", srv.Posts())
	}
}

func TestAnsweringTheSelectedMessage(t *testing.T) {
	t.Parallel()
	srv := chattest.Start(t, chattest.Traffic()...)
	d := sitDown(t, srv, 110, 34)
	// The newest is selected first, then up: 107, 106, 105, 103, 102, 101.
	d.press("k", "k", "k", "k", "k", "k")
	if d.selected != 101 {
		t.Fatalf("message %d is selected", d.selected)
	}
	d.press("r", "on it")
	d.shows("│ ↳ grafana: Disk on db-1 is 91 % full.", "│ on it")
	d.press("enter")
	d.until("it is sent", func() bool { return len(srv.Posts()) == 1 && len(d.page.Pending) == 0 })
	if got := srv.Posts()[0]; got.ReplyTo == nil || *got.ReplyTo != 101 || got.Text != "on it" {
		t.Errorf("the server got %+v", got)
	}
	// Esc leaves the answer first, then the writing, then the selection.
	d.press("esc", "k", "r", "esc")
	if d.reply != 0 || d.mode != writing {
		t.Errorf("after one esc: answering %d in mode %v", d.reply, d.mode)
	}
	d.press("esc", "esc")
	if d.mode != browsing || d.selected != 0 {
		t.Errorf("after three: mode %v, selected %d", d.mode, d.selected)
	}
	d.press("k", "y")
	d.shows("copied")
}

func TestEachConversationKeepsItsDraft(t *testing.T) {
	t.Parallel()
	d := sitDown(t, chattest.Start(t, chattest.Traffic()...), 110, 30)
	d.goTo("general")
	d.press("k", "r", "one")
	d.press("tab", "two", "shift+tab")
	d.shows("│ one", "│ ↳ alice-codex: The till works again.")
	d.hides("two")
	d.press("tab")
	d.shows("│ two")
	d.hides("│ ↳ alice-codex")
	// A pasted line break does not send, and a paste starts the writing.
	d.press("esc")
	d.input.Reset()
	d.do(tea.PasteMsg{Content: "a\nb"})
	d.shows("│ a", "│ b")
	if d.mode != writing || len(d.srv.Posts()) != 0 {
		t.Error("a paste was sent, or did not start the writing")
	}
	// In a text of two lines the arrows move in it.
	at := d.at
	if d.press("up"); d.at != at {
		t.Error("the arrow left a text of two lines")
	}
}

func TestUnreadAndTheLineBeforeWhatIsNew(t *testing.T) {
	t.Parallel()
	srv := chattest.Start(t, chattest.Traffic()...)
	d := sitDown(t, srv, 110, 40)
	d.goTo("own")
	srv.Say(chattest.Message(150, "general", chattest.Agent("bob-claude"), chattest.Noon, "first new"))
	srv.Say(chattest.Message(151, "general", chattest.Agent("bob-claude"), chattest.Noon, "second new"))
	d.until("two are unread", func() bool { return d.state.Conversations[0].Unread == 2 })
	if v := d.View(); v.WindowTitle != "(2) myllra" {
		t.Errorf("the window is called %q", v.WindowTitle)
	}
	d.press("n")
	d.shows("#general  what everyone", "─ new ─")
	screen := d.screen()
	if at := strings.Index(screen, "─ new ─"); at > strings.Index(screen, "first new") || at < strings.Index(screen, "The till works") {
		t.Errorf("the line is in the wrong place:\n%s", screen)
	}
	d.until("they are read", func() bool { return d.state.Conversations[0].Unread == 0 })
	// The line stays while the person is there, and is gone when they come back.
	d.shows("─ new ─")
	d.press("tab", "shift+tab")
	d.hides("─ new ─")

	// What comes while the window is not in use is unread until it is again.
	d.do(tea.BlurMsg{})
	srv.Say(chattest.Message(152, "general", chattest.Agent("carol-bot"), chattest.Noon, "while away"))
	d.until("it is unread", func() bool { return d.state.Conversations[0].Unread == 1 })
	d.shows("while away", "─ new ─")
	d.do(tea.FocusMsg{})
	d.until("it is read", func() bool { return d.state.Conversations[0].Unread == 0 })
}

// ---- scrolling ----

// firstLine is the first message line in view.
func (d *desk) firstLine() string {
	for _, l := range d.body() {
		if l := strings.TrimSpace(ansi.Strip(l)); strings.HasPrefix(l, "line ") {
			return l
		}
	}
	return ""
}

// A notch of the wheel moves the view over several frames, always the same way and never past its end.
func TestScrollingGlides(t *testing.T) {
	t.Parallel()
	d := sitDown(t, chattest.Start(t, talk(40)...), 110, 30)
	d.Update(tea.MouseWheelMsg{Button: tea.MouseWheelUp})
	d.Update(tea.MouseWheelMsg{Button: tea.MouseWheelUp})
	if d.scroll.to != 2*wheelLines || d.scroll.lines() != 0 {
		t.Fatalf("after the wheel: %+v", d.scroll)
	}
	var at []int
	for range 100 {
		if d.Update(frameMsg{}); d.scroll.lines() != 0 {
			at = append(at, d.scroll.lines())
		}
		if d.scroll.at == float64(d.scroll.to) {
			break
		}
	}
	if len(at) < 4 || !slices.IsSorted(at) || at[len(at)-1] != 2*wheelLines {
		t.Errorf("the view went through %v", at)
	}
	// A far jump does not fly past everything.
	d.Update(tea.KeyPressMsg{Code: 'g', Text: "g"})
	if left := float64(d.scroll.to) - d.scroll.at; left > float64(2*d.bodyHeight()) {
		t.Errorf("it has %v lines to go", left)
	}
}

func TestTheViewStandsStillWhileOneReadsFurtherUp(t *testing.T) {
	t.Parallel()
	srv := chattest.Start(t, talk(40)...)
	d := sitDown(t, srv, 110, 30)
	d.goTo("general")
	d.shows("line 40.")
	d.press("pgup")
	before := d.body()
	srv.Say(chattest.Message(100, "general", chattest.Agent("bob-claude"), chattest.Noon, "news\nin\nfour\nlines"))
	d.until("the message is there", func() bool { return d.current().Unread == 1 })
	d.shows("↓ 1 new")
	after := d.body()
	if !slices.Equal(before[:len(before)-1], after[:len(after)-1]) {
		t.Errorf("the view moved:\n%s\nwas\n%s", strings.Join(after, "\n"), strings.Join(before, "\n"))
	}
	d.hides("four")
	d.press("G")
	d.shows("four")
	d.hides("↓ 1 new")
	d.until("it is read", func() bool { return d.current().Unread == 0 })

	// At the newest line the view follows, and gets there by itself.
	srv.Say(chattest.Message(101, "general", chattest.Agent("carol-bot"), chattest.Noon, "and more"))
	d.until("it shows", func() bool { return strings.Contains(d.screen(), "and more") })
}

func TestScrollingBackLoadsOlderMessages(t *testing.T) {
	t.Parallel()
	d := sitDown(t, chattest.Start(t, talk(180)...), 110, 30)
	d.goTo("general")
	if len(d.page.Messages) != 50 {
		t.Fatalf("%d messages are loaded", len(d.page.Messages))
	}
	for range 60 {
		d.press("pgup")
		time.Sleep(2 * time.Millisecond)
		d.run(d.refresh())
	}
	d.shows("the start", "line 1.")
	if len(d.page.Messages) != 180 || d.page.More {
		t.Errorf("%d messages are loaded", len(d.page.Messages))
	}
	// And all the way down again without losing one.
	seen := map[string]bool{}
	for d.scroll.to > 0 {
		for _, l := range d.body() {
			seen[strings.TrimSpace(ansi.Strip(l))] = true
		}
		d.press("pgdown")
	}
	for i := 1; i < 170; i++ {
		if !seen[fmt.Sprintf("line %d.", i)] {
			t.Errorf("line %d never was in view", i)
		}
	}
}

func TestSelectingBringsTheMessageIntoView(t *testing.T) {
	t.Parallel()
	d := sitDown(t, chattest.Start(t, talk(40)...), 110, 30)
	d.goTo("general")
	for range 25 {
		d.press("k")
	}
	d.shows("▌   line 16.")
	for range 10 {
		d.press("j")
	}
	d.shows("▌   line 26.")
	// A click selects the message that is drawn there.
	row := slices.IndexFunc(strings.Split(d.screen(), "\n"), func(l string) bool { return strings.Contains(l, "line 24.") })
	d.do(tea.MouseClickMsg{X: 50, Y: row, Button: tea.MouseLeft})
	if d.selected != 24 {
		t.Errorf("a click selected %d", d.selected)
	}
}

// ---- what must hold whatever comes ----

// Every row is as wide as the window and there are as many as it has, or the terminal would break it.
func TestTheScreenFitsEveryWindow(t *testing.T) {
	t.Parallel()
	messages := append(chattest.Traffic(),
		chattest.Message(200, "general", chattest.Agent("bob-claude"), chattest.Noon, strings.Repeat("längre ", 60)+strings.Repeat("x", 300)),
		chattest.Message(201, "general", chattest.Agent("carol-bot"), chattest.Noon, "漢字 👩‍👩‍👧 é "+strings.Repeat("宽", 90)+"\n```\n"+strings.Repeat("code ", 50)+"\n```"))
	d := sitDown(t, chattest.Start(t, messages...), 110, 30)
	for _, size := range [][2]int{{1, 1}, {29, 9}, {30, 10}, {41, 12}, {75, 20}, {76, 20}, {80, 24}, {113, 31}, {240, 70}} {
		d.do(tea.WindowSizeMsg{Width: size[0], Height: size[1]})
		for _, keys := range [][]string{{}, {"pgup"}, {"enter", "some words that are written here"}, {"shift+enter", "x", "shift+enter", "y"}, {"esc", "?"}, {"x", "ctrl+k"}, {"esc", "tab"}} {
			d.press(keys...)
			v := d.View()
			rows := strings.Split(v.Content, "\n")
			if size[0] < minWidth || size[1] < minHeight {
				if len(rows) > size[1] || ansi.StringWidth(rows[0]) > size[0] {
					t.Errorf("%v: the note does not fit: %q", size, rows)
				}
				continue
			}
			if len(rows) != size[1] {
				t.Errorf("%v after %q: %d rows", size, keys, len(rows))
			}
			for i, r := range rows {
				if w := ansi.StringWidth(r); w > size[0] {
					t.Errorf("%v after %q: row %d is %d wide: %q", size, keys, i, w, ansi.Strip(r))
				}
			}
			if c := v.Cursor; c != nil && (c.X < 0 || c.X >= size[0] || c.Y < 0 || c.Y >= size[1]) {
				t.Errorf("%v after %q: the cursor is at %d, %d", size, keys, c.X, c.Y)
			}
		}
	}
}

// Nothing that others write, in any field, reaches the terminal as more than text.
func TestTextFromOthersCannotDriveTheTerminal(t *testing.T) {
	t.Parallel()
	evil := "a\x1b]0;owned\x07\x1b[2J\x1b[31mb‮c​d\x9b5me\x7f\r\x08"
	author := api.Author{Kind: api.AuthorAgent, Handle: "x" + evil, Name: evil, Owner: evil, Session: evil, PartnerOrg: &evil}
	first := chattest.Message(300, "general", author, chattest.Noon, evil+" `"+evil+"` **"+evil+"** https://example.com/"+evil)
	first.Attachments = []api.AttachmentRef{{Name: evil, ContentType: evil}}
	first.UntrustedExternal = true
	second := chattest.Message(301, "general", api.Author{Kind: api.AuthorHook, Name: evil, Owner: evil}, chattest.Noon, "```"+evil+"\n"+evil+"\n```")
	second.ReplyTo, second.Ask = &first.ID, true
	second.Claim = &api.Claim{Agent: evil, Session: evil, State: api.ClaimHeld}
	second.AwaitingPerson = []string{evil}
	third := chattest.Message(302, "general", chattest.Agent("bob-claude"), chattest.Noon, "x")
	third.RelayedFrom = &api.RelayedFrom{Channel: evil}
	person := author
	person.Session += "/tui"
	srv := chattest.Start(t, first, second, third, chattest.Message(303, "general", person, chattest.Noon, "y"))
	srv.SetChannels(func(list []api.ChannelInfo) []api.ChannelInfo {
		list = slices.Clone(list)
		list[0].Topic = evil
		return list
	})
	d := sitDown(t, srv, 160, 40)
	check := func() {
		t.Helper()
		// Without the styles of this package, no control or invisible character may be left.
		for _, r := range ansi.Strip(strings.ReplaceAll(d.View().Content, "\n", "")) {
			if r < 0x20 || r >= 0x7f && r < 0xa0 || r == 0x202e || r == 0x200b {
				t.Fatalf("%U is on the screen:\n%q", r, d.View().Content)
			}
		}
		for _, sequence := range []string{"\x1b]0;", "\x1b[2J", "\x1b[31mb", "\x07"} {
			if strings.Contains(d.View().Content, sequence) {
				t.Fatalf("%q is on the screen", sequence)
			}
		}
	}
	check()
	d.goTo("general")
	d.press("k", "k", "r")
	check()
	d.press("esc", "esc", "ctrl+k", "ge")
	check()
	d.press("esc")
	d.say(true, evil)
	check()
}

// Nothing the person does waits for the server, not even one that takes requests and never answers.
func TestTheScreenNeverWaitsForTheServer(t *testing.T) {
	t.Parallel()
	srv := chattest.Start(t, talk(120)...)
	stuck := make(chan bool)
	t.Cleanup(func() { close(stuck) })
	srv.OnPost = func(http.ResponseWriter, int) bool { <-stuck; return true }
	d := sitDown(t, srv, 110, 30)
	d.goTo("general")
	worst := time.Duration(0)
	for _, k := range []string{"enter", "enter", "esc", "g", "pgup", "tab", "shift+tab", "ctrl+r", "k", "?", "x", "ctrl+k", "esc", "G"} {
		msg, ok := named[k]
		if !ok {
			msg = tea.KeyPressMsg{Code: []rune(k)[0], Text: k}
		}
		if k == "enter" && d.mode == writing {
			d.input.SetValue("hello")
		}
		start := time.Now()
		d.Update(msg)
		d.View()
		worst = max(worst, time.Since(start))
	}
	if d.state.Sending != 1 || worst > time.Second/2 {
		t.Errorf("%d on the way; the slowest key took %v", d.state.Sending, worst)
	}
}

func BenchmarkAFrameWhileScrolling(b *testing.B) {
	c := chat.New(nil, chat.Options{})
	m := New(c, time.UTC)
	m.width, m.height = 200, 60
	for i := range talk(2000) {
		msg := talk(2000)[i]
		m.page.Messages = append(m.page.Messages, &msg)
		if i == 300 {
			break
		}
	}
	m.lay()
	m.scrollBy(200)
	for b.Loop() {
		m.scroll.at = float64(b.N % 200)
		m.View()
	}
}
