package acceptance_test

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/testkit"
	"github.com/srcfl/myllra/pwa/push"
	"github.com/srcfl/myllra/pwa/push/pushtest"
)

func TestAPersonReadsAndWritesWithAKey(t *testing.T) {
	s := start(t)
	bob := s.PersonWithAgent(t, "bob", "bob-desk")
	bob.CreateChannel(t, "general")
	s.CreatePerson(t, "alice")
	s.CreateAgent(t, "alice-laptop", "alice")
	key := s.CreateKey(t, "alice-laptop")
	bob.Say(t, "general", "hello from bob")

	p := s.phone(t, "iphone-1a2b")
	if got := p.send("GET", "/api/v1/me", nil, nil); got != http.StatusUnauthorized {
		t.Fatalf("before signing in: HTTP %d", got)
	}
	p.withKey(key)
	var me api.Me
	p.want(200, "GET", "/api/v1/me", nil, &me)
	if me.Agent.Handle != "alice-laptop" || me.Session != "iphone-1a2b/web" {
		t.Errorf("%+v", me)
	}
	var page api.MessagesResponse
	p.want(200, "GET", "/api/v1/channels/general/messages?limit=10", nil, &page)
	if len(page.Messages) != 1 || page.Messages[0].Text != "hello from bob" {
		t.Errorf("%+v", page)
	}
	var posted api.PostResponse
	post := map[string]any{"text": "@bob-desk hello back", "client_id": "a-post-of-mine"}
	p.want(201, "POST", "/api/v1/channels/general/messages", post, &posted)
	// The outbox sends again when an answer was lost: that must not say it twice.
	var again api.PostResponse
	if got := p.send("POST", "/api/v1/channels/general/messages", post, &again); got/100 != 2 || again.Message.ID != posted.Message.ID {
		t.Errorf("HTTP %d, message %d after %d", got, again.Message.ID, posted.Message.ID)
	}
	p.want(204, "POST", "/auth/logout", map[string]any{}, nil)
	if got := p.send("GET", "/api/v1/me", nil, nil); got != http.StatusUnauthorized {
		t.Errorf("after signing out: HTTP %d", got)
	}
}

// What a person reads in the app, their agents still get: the app acknowledges nothing, and has no
// place of its own in what agents wait for.
func TestTheAgentsMissNothing(t *testing.T) {
	s := start(t)
	bob := s.PersonWithAgent(t, "bob", "bob-desk")
	bob.CreateChannel(t, "general")
	s.CreatePerson(t, "alice")
	s.CreateAgent(t, "alice-laptop", "alice")
	key := s.CreateKey(t, "alice-laptop")
	agent := s.Agent(key).Session("laptop/shop")
	agent.StartCursor(t)

	p := s.phone(t, "iphone-1a2b").withKey(key)
	said := bob.Say(t, "general", "@alice-laptop look at this")
	p.want(200, "GET", "/api/v1/channels/general/messages", nil, nil)
	p.want(200, "GET", fmt.Sprintf("/api/v1/messages/%d", said.ID), nil, nil)
	if got := agent.Wait(t, "timeout=5"); len(got.Messages) != 1 || got.Messages[0].ID != said.ID {
		t.Errorf("the agent was given %+v", got.Messages)
	}
	if s.HasCursor(t, "alice-laptop", p.device) {
		t.Error("the app has a cursor, so messages may go to it and not to an agent")
	}
}

func TestSignInThroughTheServersOwnPage(t *testing.T) {
	s := start(t)
	p := s.phone(t, "iphone-1a2b")
	var options struct {
		OAuth  bool   `json:"oauth"`
		Key    bool   `json:"key"`
		Portal string `json:"portal"`
	}
	p.want(200, "GET", "/auth/options", nil, &options)
	if !options.OAuth || !options.Key || options.Portal != s.URL+"/portal" {
		t.Errorf("%+v", options)
	}
	// To Myllra, to Google, and back. On this machine the server asks nothing while there is one agent.
	visit := func(resp *http.Response, err error) (string, string) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		html, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		return resp.Request.URL.String(), string(html)
	}
	me := func() (me api.Me) {
		t.Helper()
		p.want(200, "GET", "/api/v1/me", nil, &me)
		return me
	}
	if at, _ := visit(p.http.Get(s.App + "/auth/login?next=/asks")); at != s.App+"/asks" {
		t.Fatalf("ended at %s", at)
	}
	first := me()
	if first.Owner.Handle != "dana" || !first.Agent.IsDefault {
		t.Errorf("%+v", first)
	}

	// With two, the person picks one, on a page that says which app asks.
	s.CreateAgent(t, "dana-lab", "dana")
	_, html := visit(p.http.Get(s.App + "/auth/login"))
	if !strings.Contains(html, "Myllra web") || !strings.Contains(html, `value="dana-lab"`) {
		t.Fatalf("the page: %.3000s", html)
	}
	form := url.Values{"agent": {"dana-lab"}}
	for _, name := range []string{"choice", "csrf_token"} {
		form.Set(name, regexp.MustCompile(`name="` + name + `" value="([^"]+)"`).FindStringSubmatch(html)[1])
	}
	if at, _ := visit(p.http.PostForm(s.URL+"/oauth/choose", form)); at != s.App+"/" {
		t.Fatalf("ended at %s", at)
	}
	if got := me(); got.Agent.Handle != "dana-lab" || got.Agent.IsDefault || *got.Owner.DefaultAgent != first.Agent.Handle {
		t.Errorf("%+v", got)
	}
}

func TestANoteReachesTheBrowserAndOnlyWhenItShould(t *testing.T) {
	s := start(t)
	bob := s.PersonWithAgent(t, "bob", "bob-desk")
	bob.CreateChannel(t, "general")
	s.CreatePerson(t, "alice")
	s.CreateAgent(t, "alice-laptop", "alice")
	key := s.CreateKey(t, "alice-laptop")
	p := s.phone(t, "iphone-1a2b").withKey(key)
	browser := pushtest.NewBrowser(t)
	p.want(200, "POST", "/push/subscribe", map[string]any{
		"subscription": browser.Subscription(t, s.push.URL+"/device"), "prefs": push.Prefs{Mentions: true, Replies: true, Asks: true}, "hello": true,
	}, nil)
	read := func(n int) (note struct {
		Title, Body, Navigate string
	}) {
		t.Helper()
		if !testkit.Eventually(soon, func() bool { return len(s.push.Notes()) >= n }) {
			t.Fatalf("%d notes came, want %d", len(s.push.Notes()), n)
		}
		var got struct {
			Notification *struct{ Title, Body, Navigate string }
		}
		if err := json.Unmarshal(browser.Open(t, s.push.Notes()[n-1].Body), &got); err != nil || got.Notification == nil {
			t.Fatalf("%+v %v", got, err)
		}
		return *got.Notification
	}
	read(1) // the first one, to show that it works

	// What the person writes in the app themselves, and what names no one, is no news.
	p.want(201, "POST", "/api/v1/channels/general/messages", map[string]any{"text": "@alice-laptop a note to my agent", "client_id": "one"}, nil)
	bob.Say(t, "general", "nothing for anyone")
	said := bob.Say(t, "general", "@alice can you look at this?")
	got := read(2)
	if got.Title != "bob-desk in #general" || got.Body != "@alice can you look at this?" || got.Navigate != fmt.Sprintf("%s/c/general/%d", s.App, said.ID) {
		t.Errorf("%+v", got)
	}

	var mine api.PostResponse
	p.want(201, "POST", "/api/v1/channels/general/messages", map[string]any{"text": "a question from my phone", "client_id": "two"}, &mine)
	bob.Post(t, "channels/general/messages", map[string]any{"text": "and its answer", "reply_to": mine.Message.ID}).Expect(t, 201)
	if got := read(3); got.Body != "and its answer" {
		t.Errorf("%+v", got)
	}

	// A second device sees the first, and may turn it off.
	tablet := s.phone(t, "ipad-3c4d").withKey(key)
	var seen struct {
		On     bool
		Others []struct {
			Session string
			Works   bool
		}
	}
	tablet.want(200, "GET", "/push/status", nil, &seen)
	if seen.On || len(seen.Others) != 1 || seen.Others[0].Session != "iphone-1a2b/web" || !seen.Others[0].Works {
		t.Errorf("%+v", seen)
	}

	// Signing out takes the webhook away, and with it the notes.
	p.want(204, "POST", "/auth/logout", map[string]any{}, nil)
	var hooks api.WebhooksResponse
	s.Agent(key).Get(t, "webhooks").Expect(t, 200).JSON(t, &hooks)
	if len(hooks.Webhooks) != 0 {
		t.Errorf("%+v", hooks.Webhooks)
	}
	if n := len(s.push.Notes()); n != 3 {
		t.Errorf("%d notes in all, want 3", n)
	}
}

// A browser that gave its subscription up ends the webhook, so that Myllra does not go on calling.
func TestAGoneBrowserEndsItsWebhook(t *testing.T) {
	s := start(t)
	bob := s.PersonWithAgent(t, "bob", "bob-desk")
	bob.CreateChannel(t, "general")
	s.CreatePerson(t, "alice")
	s.CreateAgent(t, "alice-laptop", "alice")
	p := s.phone(t, "iphone-1a2b").withKey(s.CreateKey(t, "alice-laptop"))
	p.want(200, "POST", "/push/subscribe", map[string]any{
		"subscription": pushtest.NewBrowser(t).Subscription(t, s.push.URL+"/device"), "prefs": push.Prefs{Mentions: true},
	}, nil)
	on := func() bool {
		var got struct{ On bool }
		p.want(200, "GET", "/push/status", nil, &got)
		return got.On
	}
	if !on() {
		t.Fatal("not on after subscribing")
	}
	s.push.Answer(http.StatusGone)
	bob.Say(t, "general", "@alice are you there?")
	if !testkit.Eventually(soon, func() bool { return !on() }) {
		t.Error("still on, though the browser is gone")
	}
}
