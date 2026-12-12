package chat

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/testkit/fake"
	"github.com/srcfl/myllra/tui/chattest"
)

func cacheFile(t *testing.T, dir string) string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(dir, "*"))
	if err != nil || len(files) != 1 {
		t.Fatalf("the folder has %v, %v", files, err)
	}
	return files[0]
}

// What one run saw is there at the next start before the server has said a word.
func TestTheNextStartHasSomethingToShow(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(t.TempDir(), "myllra-tui")
	srv := chattest.Start(t, chattest.Traffic()...)
	first, stop := run(t, srv.Client(t), Options{Timing: quick, Cache: NewCache(dir, srv.URL, "alice-claude")})
	loaded(t, first)
	stop()

	file := cacheFile(t, dir)
	folder, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(file)
	if err != nil {
		t.Fatal(err)
	}
	if folder.Mode().Perm() != 0o700 || info.Mode().Perm() != 0o600 {
		t.Errorf("the folder is %v and the file %v", folder.Mode(), info.Mode())
	}
	b, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(b, []byte(fake.Key)) || strings.Contains(file, "alice") {
		t.Error("the key is in the file, or a name in the file's")
	}

	// New alone: no request has gone out.
	again := New(nil, Options{Cache: NewCache(dir, srv.URL, "alice-claude"), Session: chattest.Session})
	if got, want := ids(again.Messages(Target{})), ids(first.Messages(Target{})); !slices.Equal(got, want) {
		t.Errorf("the next start shows %v, want %v", got, want)
	}
	if st := again.State(); len(st.Conversations) != 9 || st.Link.State != Connecting || st.Me.Session != chattest.Session {
		t.Errorf("the next start has %+v", st)
	}
	// Another agent, or another server, has a file of its own.
	for _, other := range []*Cache{NewCache(dir, srv.URL, "bob-claude"), NewCache(dir, "https://myllra.example.com", "alice-claude")} {
		if New(nil, Options{Cache: other}).State().Me != nil {
			t.Error("someone else's messages show")
		}
	}
}

// What was redacted since must not live on in the cache, and what came since is unread.
func TestTheServerCorrectsTheCache(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	srv := chattest.Start(t, chattest.Traffic()...)
	cache := NewCache(dir, srv.URL, "alice-claude")
	first, stop := run(t, srv.Client(t), Options{Timing: quick, Cache: cache})
	loaded(t, first)
	stop()

	redacted := chattest.Traffic()[0]
	redacted.Text, redacted.Redacted = "", true
	srv.Change(redacted)
	for i := range int64(pageSize) {
		srv.Say(chattest.Message(200+i, "alarms", chattest.Agent("bob-claude"), chattest.Noon, "since"))
	}
	again, stop := run(t, srv.Client(t), Options{Timing: quick, Cache: cache})
	if !holdsText(again.Messages(general), "The shop opens") {
		t.Fatal("the cache shows nothing")
	}
	until(t, "the redacted text is gone", func() bool { return !holdsText(again.Messages(general), "The shop opens") })
	until(t, "what came since is unread", func() bool { return unread(again, Target{Channel, "alarms"}) == pageSize })
	if unread(again, general) != 0 {
		t.Error("what the last run showed is unread")
	}
	// The full page that came leaves a gap to the cached messages, so those went.
	if p := again.Messages(Target{Channel, "alarms"}); p.Messages[0].ID != 200 || !p.More {
		t.Errorf("it shows %v, more=%v", ids(p), p.More)
	}
	stop()
	if b, _ := os.ReadFile(cacheFile(t, dir)); bytes.Contains(b, []byte("The shop opens")) {
		t.Error("the file still has the redacted text")
	}
}

// The newest page reaches into what is cached but not over all of it. The rest may have been redacted
// since too, so it goes, and comes back from the server when the person scrolls there.
func TestACachedMessageTheServerDidNotShowAgainGoes(t *testing.T) {
	t.Parallel()
	var messages []api.Message
	for i := range int64(pageSize) {
		messages = append(messages, chattest.Message(1+i, "general", chattest.Agent("bob-claude"), chattest.Noon, "cached"))
	}
	messages[0].Text = "a secret"
	srv := chattest.Start(t, messages...)
	cache := NewCache(t.TempDir(), srv.URL, "alice-claude")
	first, stop := run(t, srv.Client(t), Options{Timing: quick, Cache: cache})
	loaded(t, first)
	stop()

	redacted := messages[0]
	redacted.Text, redacted.Redacted = "", true
	srv.Change(redacted)
	srv.Say(chattest.Message(90, "general", chattest.Agent("bob-claude"), chattest.Noon, "one more"))
	again, _ := run(t, srv.Client(t), Options{Timing: quick, Cache: cache})
	until(t, "the new one is there", func() bool { return again.Message(90) != nil && !again.Messages(general).Loading })
	if p := again.Messages(general); holdsText(p, "a secret") || p.Messages[0].ID != 2 || !p.More {
		t.Errorf("it shows %v, more=%v", ids(p), p.More)
	}
	again.Older(general)
	until(t, "the first comes from the server", func() bool { m := again.Message(1); return m != nil && m.Redacted })
}

func TestAnUnsentMessageSurvivesTheEnd(t *testing.T) {
	t.Parallel()
	srv := chattest.Start(t, chattest.Traffic()...)
	cache := NewCache(t.TempDir(), srv.URL, "alice-claude")
	first, stop := run(t, srv.Client(t), Options{Timing: quick, Cache: cache})
	loaded(t, first)
	srv.SetDown(true)
	if err := first.Send(general, "good night"); err != nil {
		t.Fatal(err)
	}
	if n := first.Drain(0); n != 1 {
		t.Errorf("%d messages are said to be unsent", n)
	}
	stop()
	srv.SetDown(false)

	again, _ := run(t, srv.Client(t), Options{Timing: quick, Cache: cache})
	if p := again.Messages(general).Pending; len(p) != 1 || p[0].Problem == "" || p[0].Text != "good night" {
		t.Fatalf("the next start has %+v", p)
	}
	loaded(t, again)
	if len(srv.Posts()) != 0 {
		t.Error("it was sent without being asked for")
	}
	again.Retry(general)
	until(t, "it is sent", func() bool { return holdsText(again.Messages(general), "good night") })
}

func TestTheCacheIsBounded(t *testing.T) {
	t.Parallel()
	c := New(nil, Options{Cache: NewCache(t.TempDir(), "s", "a")})
	c.store.me = &api.Me{}
	var channels []api.ChannelInfo
	for _, name := range strings.Split("abcdefghijklmnopqrstuvwxyz", "") {
		channels = append(channels, api.ChannelInfo{Name: name, LastMessageID: new(int64)})
	}
	c.store.setChannels(channels)
	long := strings.Repeat("x", 16<<10)
	for i := range int64(5000) {
		channel, text := channels[i%26].Name, "short"
		if channel == "z" {
			text = long
		}
		c.store.add([]api.Message{chattest.Message(i+1, channel, chattest.Agent("bob-claude"), chattest.Noon, text)})
		sp := c.store.spans[channel]
		sp.loaded, sp.Whole, sp.Oldest, sp.Newest = true, true, 1, i+1
	}
	check := func(want int) {
		t.Helper()
		c.saved = false
		c.saveNow()
		info, err := os.Stat(c.cache.path)
		if err != nil || info.Size() > cacheBytes {
			t.Fatalf("the file is %v, %v", info, err)
		}
		k := c.cache.load()
		perChannel := map[string]int{}
		for _, m := range k.Messages {
			perChannel[m.Channel]++
			if sp := k.Spans[m.Channel]; m.ID < sp.Oldest || sp.Whole {
				t.Fatalf("message %d lies outside %+v", m.ID, sp)
			}
		}
		for name, n := range perChannel {
			if n > cachePerChannel {
				t.Errorf("%d messages of %s", n, name)
			}
		}
		if len(k.Messages) > cacheMessages || len(k.Messages) < want {
			t.Errorf("%d messages are kept", len(k.Messages))
		}
	}
	check(900)
	for i := range int64(300) {
		c.store.add([]api.Message{chattest.Message(6000+i, channels[i%26].Name, chattest.Agent("bob-claude"), chattest.Noon, long)})
	}
	check(50)
}

func TestADamagedCacheIsAsNone(t *testing.T) {
	t.Parallel()
	cache := NewCache(t.TempDir(), "s", "a")
	for _, text := range []string{"", "{", `{"version":0,"me":{}}`, `{"version":1}`, `{"version":1,"me":{},"messages":[null],"channels":[{"name":"x"}]}`} {
		if err := os.WriteFile(cache.path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		c := New(nil, Options{Cache: cache})
		if n := len(c.Messages(Target{}).Messages); n != 0 {
			t.Errorf("%q gave %d messages", text, n)
		}
	}
	if err := cache.Remove(); err != nil {
		t.Error(err)
	}
	if err := cache.Remove(); err != nil {
		t.Errorf("no file to remove is an error: %v", err)
	}
}
