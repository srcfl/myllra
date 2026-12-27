package chat

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/client"
	"github.com/srcfl/myllra/internal/testkit/fake"
	"github.com/srcfl/myllra/tui/chattest"
)

// soon bounds how long a test waits for what must come.
const soon = 10 * time.Second

var (
	general = Target{Channel, "general"}
	own     = Target{Channel, "own-alice"}
	quick   = Timing{Reconnect: 10 * time.Millisecond, List: 10 * time.Millisecond, ListLive: 20 * time.Millisecond, SendPause: time.Millisecond, Save: 10 * time.Millisecond}
	// onlyFeed reads the channel list once, so whatever comes later came through the feed.
	onlyFeed = Timing{List: time.Hour, ListLive: time.Hour, Refresh: time.Hour, SendPause: time.Millisecond}
)

// run starts a client and stops it at the end of the test, or when stop is called.
func run(t *testing.T, srv Server, o Options) (c *Client, stop func()) {
	t.Helper()
	o.Session = chattest.Session
	c = New(srv, o)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- c.Run(ctx) }()
	stopped := false
	stop = func() {
		if stopped {
			return
		}
		stopped = true
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("it ended with %v", err)
			}
		case <-time.After(soon):
			t.Error("it does not end")
		}
	}
	t.Cleanup(stop)
	return c, stop
}

func until(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(soon); !ok(); time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("it never comes to this: %s", what)
		}
	}
}

func loaded(t *testing.T, c *Client) {
	t.Helper()
	until(t, "everything is loaded", func() bool { return !c.Messages(Target{}).Loading })
}

func ids(p Page) (out []int64) {
	for _, m := range p.Messages {
		out = append(out, m.ID)
	}
	return out
}

func holdsText(p Page, text string) bool {
	return slices.ContainsFunc(p.Messages, func(m *api.Message) bool { return strings.Contains(m.Text, text) })
}

func unread(c *Client, t Target) int {
	for _, conv := range c.State().Conversations {
		if conv.Target == t {
			return conv.Unread
		}
	}
	return -1
}

func TestTheConversationsAndWhatTheyHold(t *testing.T) {
	t.Parallel()
	srv := chattest.Start(t, chattest.Traffic()...)
	c, _ := run(t, srv.Client(t), Options{Timing: quick})
	loaded(t, c)
	var labels []string
	for _, conv := range c.State().Conversations {
		labels = append(labels, conv.Label)
	}
	// Dave has no agent to hear anyone, and Erin is of another organisation.
	if want := "All traffic, own, alarms, general, random, alice-claude, alice-codex, bob, carol"; strings.Join(labels, ", ") != want {
		t.Errorf("the list is %q, want %q", strings.Join(labels, ", "), want)
	}
	for _, tc := range []struct {
		t    Target
		want []int64
	}{
		{Target{}, []int64{100, 101, 102, 103, 105, 106, 107}},
		{general, []int64{100, 106}},
		{Target{Agent, "alice-codex"}, []int64{102, 106}},
		{Target{Person, "bob"}, []int64{105}},
		{Target{Person, "carol"}, nil},
	} {
		if got := ids(c.Messages(tc.t)); !slices.Equal(got, tc.want) {
			t.Errorf("%v holds %v, want %v", tc.t, got, tc.want)
		}
	}
	srv.CheckOnlyReads(t)
}

func TestNewMessagesArePushed(t *testing.T) {
	t.Parallel()
	srv := chattest.Start(t, chattest.Traffic()...)
	c, _ := run(t, srv.Client(t), Options{Timing: onlyFeed})
	until(t, "it is live", func() bool {
		state := c.State().Link.State
		if state == Polling {
			t.Fatal("it says that it polls before it has tried the feed")
		}
		return state == Live
	})
	loaded(t, c)
	srv.Say(chattest.Message(150, "random", chattest.Agent("bob-claude"), chattest.Noon, "pushed"))
	until(t, "the message is there", func() bool { return holdsText(c.Messages(Target{Channel, "random"}), "pushed") })
	if unread(c, Target{}) != 1 || unread(c, Target{Channel, "random"}) != 1 || unread(c, general) != 0 {
		t.Errorf("the unread counts are %+v", c.State().Conversations)
	}
	if got := c.Messages(Target{}).FirstUnseen; got != 150 {
		t.Errorf("the first unseen message is %d", got)
	}
	// Seen in one conversation is seen in all, and only as far as it was on the screen.
	if c.Seen(Target{}, 149); unread(c, Target{}) != 1 {
		t.Error("a message below the screen counts as seen")
	}
	if c.Seen(Target{}, 150); unread(c, Target{Channel, "random"}) != 0 {
		t.Error("it is seen in one conversation and not in the other")
	}
}

func TestAServerWithoutTheFeedIsPolled(t *testing.T) {
	t.Parallel()
	srv := chattest.Start(t, chattest.Traffic()...)
	srv.NoFeed = true
	c, _ := run(t, srv.Client(t), Options{Timing: quick})
	loaded(t, c)
	srv.Say(chattest.Message(150, "general", chattest.Agent("bob-claude"), chattest.Noon, "polled"))
	until(t, "the message is there", func() bool { return holdsText(c.Messages(general), "polled") })
	until(t, "it says that it polls", func() bool { return c.State().Link.State == Polling })
	asked := 0
	for _, r := range srv.Requests() {
		if r == "GET feed" {
			asked++
		}
	}
	if asked != 1 {
		t.Errorf("a server without a feed was asked for it %d times", asked)
	}
	srv.CheckOnlyReads(t)
}

func TestNothingIsLostWhenTheServerGoesAway(t *testing.T) {
	t.Parallel()
	srv := chattest.Start(t, chattest.Traffic()...)
	c, _ := run(t, srv.Client(t), Options{Timing: quick})
	loaded(t, c)
	until(t, "it is live", func() bool { return c.State().Link.State == Live })
	srv.SetDown(true)
	until(t, "it says so", func() bool { l := c.State().Link; return l.State == Offline && l.Problem != "" })
	srv.Say(chattest.Message(150, "general", chattest.Agent("bob-claude"), chattest.Noon, "missed"))
	srv.SetDown(false)
	until(t, "the missed message is there", func() bool { return holdsText(c.Messages(general), "missed") })
	until(t, "it is live again", func() bool { return c.State().Link.State == Live })
}

// After a long time away there is more than is worth reading: the newest page shows, with no gap
// hidden before it.
func TestALongTimeAwayLeavesNoHiddenGap(t *testing.T) {
	t.Parallel()
	srv := chattest.Start(t, chattest.Traffic()...)
	srv.NoFeed = true
	c, _ := run(t, srv.Client(t), Options{Timing: quick})
	loaded(t, c)
	srv.SetDown(true)
	until(t, "it is offline", func() bool { return c.State().Link.State == Offline })
	for i := range int64(newSize + 30) {
		srv.Say(chattest.Message(1000+i, "general", chattest.Agent("bob-claude"), chattest.Noon, "while away"))
	}
	srv.SetDown(false)
	until(t, "the newest is there", func() bool { return c.Message(1000+newSize+29) != nil })
	for range 10 {
		p := c.Messages(general)
		if got := ids(p); p.More != (got[0] != 100) {
			t.Fatalf("from %d on it says more=%v", got[0], p.More)
		}
		if !p.More {
			break
		}
		c.Older(general)
		n := len(p.Messages)
		until(t, "older ones come", func() bool { p := c.Messages(general); return len(p.Messages) > n && !p.LoadingOlder })
	}
	if got := len(c.Messages(general).Messages); got != 2+newSize+30 {
		t.Errorf("there are %d messages", got)
	}
}

// All traffic starts where every channel is loaded, and goes further back as older pages come.
func TestAllTrafficHidesNoGap(t *testing.T) {
	t.Parallel()
	var messages []api.Message
	for i := range int64(60) {
		messages = append(messages, chattest.Message(1+2*i, "general", chattest.Agent("bob-claude"), chattest.Noon, "busy"))
	}
	messages = append(messages, chattest.Message(2, "random", chattest.Agent("carol-bot"), chattest.Noon, "early"))
	srv := chattest.Start(t, messages...)
	c, _ := run(t, srv.Client(t), Options{Timing: quick})
	loaded(t, c)
	if p := c.Messages(Target{}); holdsText(p, "early") || !p.More || len(p.Messages) != pageSize {
		t.Fatalf("it shows %v, more=%v", ids(p), p.More)
	}
	c.Older(Target{})
	until(t, "it reaches the start", func() bool { p := c.Messages(Target{}); return !p.More && holdsText(p, "early") })
}

func TestAChannelThatIsGoneTakesItsMessagesAlong(t *testing.T) {
	t.Parallel()
	srv := chattest.Start(t, chattest.Traffic()...)
	c, _ := run(t, srv.Client(t), Options{Timing: quick})
	loaded(t, c)
	srv.SetChannels(func(list []api.ChannelInfo) []api.ChannelInfo {
		return slices.DeleteFunc(slices.Clone(list), func(c api.ChannelInfo) bool { return c.Name == "alarms" })
	})
	until(t, "the messages are gone", func() bool { return !holdsText(c.Messages(Target{}), "Disk on db-1") })
	srv.SetChannels(func(list []api.ChannelInfo) []api.ChannelInfo {
		return append(slices.Clone(list), api.ChannelInfo{Name: "new", Kind: api.ChannelTeam})
	})
	srv.Say(chattest.Message(150, "new", chattest.Agent("bob-claude"), chattest.Noon, "first in here"))
	until(t, "a new channel shows", func() bool { return holdsText(c.Messages(Target{Channel, "new"}), "first in here") })
}

func TestAnAskInViewIsKeptUpToDate(t *testing.T) {
	t.Parallel()
	srv := chattest.Start(t, chattest.Traffic()...)
	timing := onlyFeed
	timing.Refresh = 5 * time.Millisecond
	c, _ := run(t, srv.Client(t), Options{Timing: timing})
	loaded(t, c)
	before := c.Message(101)
	done := chattest.Traffic()[1]
	done.Claim.State = api.ClaimDone
	srv.Change(done)
	until(t, "the ask is done", func() bool { return c.Message(101).Claim.State == api.ClaimDone })
	if before.Claim.State != api.ClaimHeld {
		t.Error("a message a frontend holds was changed under it")
	}
}

func TestAWrongKeyEndsIt(t *testing.T) {
	t.Parallel()
	srv := chattest.Start(t)
	wrong, err := client.New(srv.URL, fake.Key+"x", chattest.Session)
	if err != nil {
		t.Fatal(err)
	}
	if err := New(wrong, Options{}).Run(context.Background()); err == nil || !strings.Contains(err.Error(), "Unknown key.") {
		t.Errorf("it ended with %v", err)
	}
}

// ---- sending ----

func TestWhereAMessageGoes(t *testing.T) {
	t.Parallel()
	srv := chattest.Start(t, chattest.Traffic()...)
	c, _ := run(t, srv.Client(t), Options{Timing: quick})
	loaded(t, c)
	for _, tc := range []struct {
		to    Target
		typed string
		want  api.PostRequest
		path  string
	}{
		{general, "hello ", api.PostRequest{Text: "hello"}, "general"},
		{general, "/ask who has the key?", api.PostRequest{Text: "who has the key?", Ask: true}, "general"},
		{general, "//etc is a folder", api.PostRequest{Text: "/etc is a folder"}, "general"},
		{general, "/etc/hosts is a file", api.PostRequest{Text: "/etc/hosts is a file"}, "general"},
		{Target{Agent, "alice-codex"}, "run it", api.PostRequest{Text: "@alice-codex run it"}, "own-alice"},
		{Target{Agent, "alice-codex"}, "run it, @alice-codex", api.PostRequest{Text: "run it, @alice-codex"}, "own-alice"},
		{Target{Person, "bob"}, "lunch?", api.PostRequest{Text: "@bob lunch?"}, "own-alice"},
		{Target{Person, "bob"}, "@bob-claude lunch?", api.PostRequest{Text: "@bob-claude lunch?"}, "own-alice"},
		{Target{}, "/reply 101 on it", api.PostRequest{Text: "on it", ReplyTo: new(int64)}, "alarms"},
		// The author of a relayed copy cannot see the channel it lies in.
		{Target{}, "/reply 105 it is", api.PostRequest{Text: "@bob-claude it is", ReplyTo: new(int64)}, "own-alice"},
	} {
		n := len(srv.Posts())
		if err := c.Send(tc.to, tc.typed); err != nil {
			t.Fatalf("%q: %v", tc.typed, err)
		}
		until(t, "it is sent", func() bool { return len(srv.Posts()) > n && c.State().Sending == 0 })
		got := srv.Posts()[n]
		requests := srv.Requests()
		i := slices.IndexFunc(requests, func(r string) bool { return r == "POST channels/"+tc.path+"/messages" })
		if got.Text != tc.want.Text || got.Ask != tc.want.Ask || (got.ReplyTo == nil) != (tc.want.ReplyTo == nil) || i < 0 {
			t.Errorf("%q to %v went out as %+v", tc.typed, tc.to, got)
		}
	}
	for typed, want := range map[string]string{
		"hello": ErrReadOnly.Error(), "/ask": "write /ask TEXT", "/reply x y": "write /reply ID TEXT", "/joni hi": "/joni is no command",
	} {
		if err := c.Send(Target{}, typed); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q gave %v, want %q", typed, err, want)
		}
	}
	srv.CheckOnlyReads(t)
}

// A message shows the moment it is written, and at every moment after that exactly once: whether the
// feed or the answer to the post tells first that it is there.
func TestAMessageShowsAtOnceAndOnce(t *testing.T) {
	t.Parallel()
	for name, feedFirst := range map[string]bool{"the feed tells first": true, "the answer comes first": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			srv := chattest.Start(t, chattest.Traffic()...)
			srv.NoFeed = !feedFirst
			asked, open := make(chan bool, 1), make(chan bool)
			srv.OnPost = func(w http.ResponseWriter, _ int) bool {
				asked <- true
				<-open
				if feedFirst {
					// The feed has it before the post is answered.
					srv.Say(chattest.Message(160, "general", chattest.FromAlice(), chattest.Noon, "once"))
					time.Sleep(50 * time.Millisecond)
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(201)
					_ = json.NewEncoder(w).Encode(api.PostResponse{Message: chattest.Message(160, "general", chattest.FromAlice(), chattest.Noon, "once")})
				}
				return feedFirst
			}
			timing := onlyFeed
			c, _ := run(t, srv.Client(t), Options{Timing: timing})
			loaded(t, c)
			if feedFirst {
				until(t, "it is live", func() bool { return c.State().Link.State == Live })
			}
			count := func() (confirmed, pending int) {
				p := c.Messages(general)
				for _, m := range p.Messages {
					if m.Text == "once" {
						confirmed++
					}
				}
				return confirmed, len(p.Pending)
			}
			if err := c.Send(general, "once"); err != nil {
				t.Fatal(err)
			}
			if confirmed, pending := count(); confirmed != 0 || pending != 1 || c.State().Sending != 1 {
				t.Fatalf("right after Send it shows %d confirmed and %d pending", confirmed, pending)
			}
			<-asked
			close(open)
			until(t, "it is confirmed", func() bool {
				confirmed, pending := count()
				if confirmed+pending != 1 {
					t.Fatalf("it shows %d confirmed and %d pending", confirmed, pending)
				}
				return confirmed == 1 && c.State().Sending == 0
			})
			time.Sleep(80 * time.Millisecond)
			if confirmed, pending := count(); confirmed != 1 || pending != 0 {
				t.Errorf("at the end it shows %d confirmed and %d pending", confirmed, pending)
			}
			if unread(c, general) != 0 {
				t.Error("the person's own message is unread")
			}
		})
	}
}

// A post without an answer may have been stored: it goes out again under the same client_id.
func TestASendWithoutAnAnswerGoesOutAgain(t *testing.T) {
	t.Parallel()
	srv := chattest.Start(t, chattest.Traffic()...)
	srv.OnPost = func(w http.ResponseWriter, n int) bool {
		if n <= sendTries+1 {
			w.WriteHeader(http.StatusBadGateway)
		}
		return n <= sendTries+1
	}
	c, _ := run(t, srv.Client(t), Options{Timing: quick})
	loaded(t, c)
	if err := c.Send(general, "hello"); err != nil {
		t.Fatal(err)
	}
	until(t, "it gives up", func() bool { return c.State().Failed == 1 })
	if p := c.Messages(general).Pending; len(p) != 1 || p[0].Problem == "" {
		t.Fatalf("what failed shows as %+v", p)
	}
	c.Retry(general)
	until(t, "it is sent", func() bool { return holdsText(c.Messages(general), "hello") })
	posts := srv.Posts()
	for _, p := range posts {
		if *p.ClientID != *posts[0].ClientID {
			t.Errorf("a try has another client_id: %+v", posts)
		}
	}
	if len(posts) != sendTries+2 || c.State().Failed != 0 {
		t.Errorf("%d tries, state %+v", len(posts), c.State())
	}
}

func TestARefusedMessageIsMarkedAndCanBeTakenBack(t *testing.T) {
	t.Parallel()
	srv := chattest.Start(t, chattest.Traffic()...)
	srv.OnPost = func(w http.ResponseWriter, n int) bool {
		if n == 1 {
			w.WriteHeader(403)
			_ = json.NewEncoder(w).Encode(fake.ErrorBody(api.CodeForbidden, "This key may not write.", nil))
		}
		return n == 1
	}
	c, _ := run(t, srv.Client(t), Options{Timing: quick})
	loaded(t, c)
	for _, text := range []string{"refused", "the next one"} {
		if err := c.Send(general, text); err != nil {
			t.Fatal(err)
		}
	}
	// One that is refused does not hold up the next.
	until(t, "the next one is sent", func() bool { return holdsText(c.Messages(general), "the next one") })
	if p := c.Messages(general).Pending; len(p) != 1 || !strings.Contains(p[0].Problem, "may not write") {
		t.Fatalf("what was refused shows as %+v", p)
	}
	if _, ok := c.TakeBack(own); ok {
		t.Error("another conversation gives it back")
	}
	if p, ok := c.TakeBack(general); !ok || p.Typed != "refused" || len(c.Messages(general).Pending) != 0 {
		t.Errorf("it gave back %+v", p)
	}
	if n := len(srv.Posts()); n != 2 {
		t.Errorf("a refused message was posted %d times", n-1)
	}
}

func TestAnAnswerToAMessageThatIsNotLoaded(t *testing.T) {
	t.Parallel()
	messages := []api.Message{chattest.Message(1, "alarms", chattest.Agent("bob-claude"), chattest.Noon, "long ago")}
	for i := range int64(pageSize) {
		messages = append(messages, chattest.Message(10+i, "alarms", chattest.Agent("bob-claude"), chattest.Noon, "since"))
	}
	srv := chattest.Start(t, messages...)
	c, _ := run(t, srv.Client(t), Options{Timing: quick})
	loaded(t, c)
	if c.Message(1) != nil {
		t.Fatal("the message is loaded")
	}
	if err := c.Send(general, "/reply 1 still true"); err != nil {
		t.Fatal(err)
	}
	until(t, "it is in the other's channel", func() bool { return holdsText(c.Messages(Target{Channel, "alarms"}), "still true") })
	if err := c.Send(general, "/reply 999 hm"); err != nil {
		t.Fatal(err)
	}
	until(t, "it says why not", func() bool {
		p := c.Messages(general).Pending
		return len(p) == 1 && strings.Contains(p[0].Problem, "No message 999")
	})
}

func TestItTellsWhomAMessageReached(t *testing.T) {
	t.Parallel()
	srv := chattest.Start(t, chattest.Traffic()...)
	c, _ := run(t, srv.Client(t), Options{Timing: quick})
	loaded(t, c)
	if err := c.Send(Target{Person, "bob"}, "lunch?"); err != nil {
		t.Fatal(err)
	}
	until(t, "the notice comes", func() bool { return c.State().Notice.Text == "passed on to @bob-claude" })
	warning := "slow down"
	text, bad := outcome(&api.PostResponse{UnknownMentions: []string{"bbo"}, Warning: &warning})
	if text != "no one is called @bbo; slow down" || !bad {
		t.Errorf("got %q, %v", text, bad)
	}
	if text, bad := outcome(&api.PostResponse{}); text != "" || bad {
		t.Errorf("an ordinary post gives a notice: %q", text)
	}
}

func TestMentions(t *testing.T) {
	for text, want := range map[string]bool{
		"@bob hi": true, "hi (@Bob)": true, "@bob, hi": true, "hi @bob-": true, "@bobby": false, "@bob_x": false,
		"mail bob@bob": false, "@bob-claude": false, "": false,
	} {
		if mentions(text, "bob") != want {
			t.Errorf("%q: %v", text, !want)
		}
	}
}

func TestSessionLabel(t *testing.T) {
	long := SessionLabel(strings.Repeat("å", api.MaxSessionChars))
	if SessionLabel("laptop/shop") != "laptop/shop/tui" || SessionLabel("laptop/shop/tui") != "laptop/shop/tui" ||
		len([]rune(long)) != api.MaxSessionChars || !FromPerson(long) || FromPerson("laptop/shop") {
		t.Errorf("got %q and %q", SessionLabel("laptop/shop"), long)
	}
	// The web app's sessions are a person's too, but not one to write in here: Myllra would hide what
	// each of the two writes from the other.
	if !FromPerson("iphone-3f2a/web") || !FromPerson("web") || FromPerson("laptop/cobweb") || SessionLabel("iphone-3f2a/web") != "iphone-3f2a/web/tui" {
		t.Error("the web app's sessions are not told apart")
	}
}

// The interface is the promise that nothing is acked: a call that has a cursor must not slip in.
func TestTheServerInterfaceHasNoCursor(t *testing.T) {
	var names []string
	for m := range reflect.TypeFor[Server]().Methods() {
		names = append(names, m.Name)
	}
	if want := []string{"Channels", "Feed", "Me", "Message", "Post", "Read", "Who"}; !slices.Equal(names, want) {
		t.Errorf("Server has %q, want %q", names, want)
	}
}

func BenchmarkMessagesOfAPerson(b *testing.B) {
	c := New(nil, Options{})
	c.store.me = &api.Me{Owner: api.PersonInfo{Handle: "alice"}}
	c.store.setChannels([]api.ChannelInfo{{Name: "own-alice"}})
	var list []api.Message
	for i := range int64(keepInMemory) {
		list = append(list, chattest.Message(i+1, "own-alice", chattest.Agent("bob-claude"), chattest.Noon, fmt.Sprintf("@alice %d", i)))
	}
	c.store.add(list)
	for b.Loop() {
		c.Messages(Target{Person, "bob"})
	}
}
