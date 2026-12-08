// Package hooks is tests/hooks.rs: making hooks, posting to them, and the rules on what a post
// becomes.
package hooks

import (
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/testkit"
)

// grafana is the author of every post to the hook setup makes.
var grafana = api.Author{Kind: api.AuthorHook, Name: "grafana", Owner: "fredrik"}

// setup makes Fredrik's agent, the channel alarms, and a hook grafana on it, and returns the
// agent and the hook's path.
func setup(t *testing.T, srv *testkit.Server) (*testkit.API, string) {
	t.Helper()
	fa := srv.PersonWithAgent(t, "fredrik", "fredrik-a")
	fa.CreateChannel(t, "alarms")
	return fa, makeHook(t, fa, "alarms", map[string]any{"name": "grafana"})
}

// makeHook makes a hook on channel, expecting 201, and returns its path.
func makeHook(t *testing.T, a *testkit.API, channel string, body map[string]any) string {
	t.Helper()
	var made api.HookResponse
	a.Post(t, "channels/"+channel+"/hooks", body).Expect(t, http.StatusCreated).JSON(t, &made)
	if made.Hook.URL == nil {
		t.Fatal("a new hook comes with its address")
	}
	return testkit.HookPath(t, *made.Hook.URL)
}

// incoming posts body to the hook at path, expecting status.
func incoming(t *testing.T, srv *testkit.Server, path, body string, status int) api.IncomingResponse {
	t.Helper()
	var got api.IncomingResponse
	srv.Anon().PostRaw(t, path, []byte(body)).Expect(t, status).JSON(t, &got)
	return got
}

func lastMessage(t *testing.T, a *testkit.API, channel string) api.Message {
	t.Helper()
	var read api.MessagesResponse
	a.Get(t, "channels/"+channel+"/messages?limit=1").Expect(t, http.StatusOK).JSON(t, &read)
	if len(read.Messages) == 0 {
		t.Fatalf("no message in %s", channel)
	}
	return read.Messages[0]
}

func listHooks(t *testing.T, a *testkit.API, channel string) testkit.Resp {
	t.Helper()
	return a.Get(t, "channels/"+channel+"/hooks").Expect(t, http.StatusOK)
}

// hooks.rs making_and_listing_hooks
func TestMakingAndListingHooks(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	fa := srv.PersonWithAgent(t, "fredrik", "fredrik-a")
	ta := srv.PersonWithAgent(t, "tobias", "tobias-a")
	fa.CreateChannel(t, "alarms")

	var made api.HookResponse
	fa.Post(t, "channels/alarms/hooks", map[string]any{"name": "grafana"}).Expect(t, http.StatusCreated).JSON(t, &made)
	if made.Hook.URL == nil {
		t.Fatal("a new hook comes with its address")
	}
	url := *made.Hook.URL
	prefix := testkit.PublicURL + "/in/" + api.HookTokenPrefix
	if !strings.HasPrefix(url, prefix) || len(url) != len(prefix)+43 {
		t.Fatalf("the hook's address has the wrong shape: %d bytes", len(url))
	}
	if !made.Hook.Ask || made.Hook.CreatedBy != "fredrik-a" || made.Hook.Channel != "alarms" {
		t.Fatalf("the hook is %+v", made.Hook)
	}

	fa.Post(t, "channels/alarms/hooks", map[string]any{"name": "deploys", "ask": false}).Expect(t, http.StatusCreated)
	fa.Post(t, "channels/alarms/hooks", map[string]any{"name": "grafana"}).ExpectError(t, http.StatusConflict, api.CodeConflict)
	fa.Post(t, "channels/alarms/hooks", map[string]any{"name": "Bad Name"}).ExpectError(t, http.StatusBadRequest, api.CodeInvalid)
	ta.Post(t, "channels/own-fredrik/hooks", map[string]any{"name": "x"}).ExpectError(t, http.StatusNotFound, api.CodeNotFound)

	raw := listHooks(t, ta, "alarms")
	var list api.HooksResponse
	raw.JSON(t, &list)
	var names []string
	for _, h := range list.Hooks {
		names = append(names, h.Name)
		if h.URL != nil {
			t.Errorf("the list shows the address of %s", h.Name)
		}
	}
	if want := []string{"grafana", "deploys"}; !slices.Equal(names, want) {
		t.Fatalf("the hooks are %v, want %v", names, want)
	}
	if strings.Contains(string(raw.Body), api.HookTokenPrefix) {
		t.Fatal("the list holds a hook's address")
	}
}

// hooks.rs each_body_shape_becomes_text
func TestEachBodyShapeBecomesText(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	fa, path := setup(t, srv)
	for _, c := range []struct{ body, want string }{
		{`{"text": "from text"}`, "from text"},
		{`{"content": "from content", "username": "x"}`, "from content"},
		{`{"message": "from message"}`, "from message"},
		{`{"alert": "cpu", "value": 97}`, "{\n  \"alert\": \"cpu\",\n  \"value\": 97\n}"},
		{"[1, 2]", "[\n  1,\n  2\n]"},
		{"Disk on db-1 is 91 % full.", "Disk on db-1 is 91 % full."},
	} {
		got := incoming(t, srv, path, c.body, http.StatusCreated)
		if got.Duplicate {
			t.Fatalf("body %s: a duplicate", c.body)
		}
		m := lastMessage(t, fa, "alarms")
		if m.ID != got.ID || m.Text != c.want || !m.Ask || m.Author != grafana {
			t.Fatalf("body %s became %+v, want the text %q", c.body, m, c.want)
		}
	}
	hook := srv.Anon()
	hook.PostRaw(t, path, []byte{0xff, 0xfe, 0x41}).ExpectError(t, http.StatusBadRequest, api.CodeInvalid)
	hook.PostRaw(t, path, []byte("")).ExpectError(t, http.StatusBadRequest, api.CodeInvalid)
	hook.PostRaw(t, path, []byte(`{"text": ""}`)).ExpectError(t, http.StatusBadRequest, api.CodeInvalid)
}

// hooks.rs a_hook_that_is_no_ask_posts_plain_messages
func TestAHookThatIsNoAskPostsPlainMessages(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	fa := srv.PersonWithAgent(t, "fredrik", "fredrik-a")
	fa.CreateChannel(t, "deploys")
	path := makeHook(t, fa, "deploys", map[string]any{"name": "ci", "ask": false})
	// The body cannot make it an ask.
	incoming(t, srv, path, `{"text": "deployed", "ask": true}`, http.StatusCreated)
	if lastMessage(t, fa, "deploys").Ask {
		t.Fatal("the post became an ask")
	}
}

// hooks.rs long_text_is_cut_on_a_character_boundary
func TestLongTextIsCutOnACharacterBoundary(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	fa, path := setup(t, srv)
	incoming(t, srv, path, strings.Repeat("é", 20_000), http.StatusCreated) // 40 000 bytes: inside 64 KiB, over 16 KiB.
	m := lastMessage(t, fa, "alarms")
	const cut = "… [cut]"
	if len(m.Text) > 16*1024 || !strings.HasSuffix(m.Text, cut) {
		t.Fatalf("the text is %d bytes and ends %q", len(m.Text), m.Text[max(0, len(m.Text)-20):])
	}
	kept := m.Text
	for strings.HasSuffix(kept, cut) {
		kept = strings.TrimSuffix(kept, cut)
	}
	if strings.Trim(kept, "é") != "" {
		t.Fatal("the text was cut inside a character")
	}

	srv.Anon().PostRaw(t, path, []byte(strings.Repeat("x", 64*1024+1))).ExpectError(t, http.StatusRequestEntityTooLarge, api.CodeTooLarge)
}

// hooks.rs secrets_in_a_hook_post_are_masked_and_the_post_is_kept
func TestSecretsInAHookPostAreMaskedAndThePostIsKept(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	fa, path := setup(t, srv)
	secret := "xoxb-1234567890-1234567890123-AbCdEfGhIjKl"
	incoming(t, srv, path, "bot token "+secret+" leaked", http.StatusCreated)
	if got := lastMessage(t, fa, "alarms").Text; got != "bot token [secret removed] leaked" {
		t.Fatalf("the text is %q", got)
	}
}

// hooks.rs a_key_dedups_while_the_ask_is_open
func TestAKeyDedupsWhileTheAskIsOpen(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	fa, path := setup(t, srv)
	first := incoming(t, srv, path, `{"text": "disk full", "key": "disk-db-1"}`, http.StatusCreated)
	again := incoming(t, srv, path, `{"text": "disk still full", "key": "disk-db-1"}`, http.StatusOK)
	if !again.Duplicate || again.ID != first.ID {
		t.Fatalf("the second post is %+v, the first %d", again, first.ID)
	}
	// The key may come in the query too.
	if byQuery := incoming(t, srv, path+"?key=disk-db-1", "disk full", http.StatusOK); byQuery.ID != first.ID {
		t.Fatalf("the key in the query matched %d, not %d", byQuery.ID, first.ID)
	}
	// Another key is another alarm.
	if other := incoming(t, srv, path+"?key=cpu", "cpu high", http.StatusCreated); other.ID == first.ID {
		t.Fatal("another key matched the first post")
	}

	// Once the ask is done, the same key makes a fresh message.
	fa.Post(t, fmt.Sprintf("messages/%d/done", first.ID), map[string]any{"text": "cleared"}).Expect(t, http.StatusCreated)
	fresh := incoming(t, srv, path, `{"text": "disk full again", "key": "disk-db-1"}`, http.StatusCreated)
	if fresh.Duplicate || fresh.ID <= first.ID {
		t.Fatalf("the post after done is %+v, the first %d", fresh, first.ID)
	}

	srv.Anon().PostRaw(t, path+"?key=", []byte("x")).ExpectError(t, http.StatusBadRequest, api.CodeInvalid)
}

// hooks.rs unknown_and_revoked_tokens_are_404
func TestUnknownAndRevokedTokensAre404(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	fa, path := setup(t, srv)
	fb := srv.NewAgent(t, "fredrik-b", "fredrik")
	ta := srv.PersonWithAgent(t, "tobias", "tobias-a")
	srv.Anon().PostRaw(t, "/in/myllra_in_nothing-here", []byte("x")).ExpectError(t, http.StatusNotFound, api.CodeNotFound)

	var list api.HooksResponse
	listHooks(t, fa, "alarms").JSON(t, &list)
	revoke := "hooks/" + strconv.FormatInt(list.Hooks[0].ID, 10)
	// Another person's agent may not revoke it.
	ta.Delete(t, revoke).ExpectError(t, http.StatusForbidden, api.CodeForbidden)
	// Another agent of the same person may.
	fb.Delete(t, revoke).Expect(t, http.StatusNoContent)
	fa.Delete(t, revoke).ExpectError(t, http.StatusNotFound, api.CodeNotFound)
	srv.Anon().PostRaw(t, path, []byte("x")).ExpectError(t, http.StatusNotFound, api.CodeNotFound)
	listHooks(t, fa, "alarms").JSON(t, &list)
	if len(list.Hooks) != 0 {
		t.Fatalf("the revoked hook is still listed: %+v", list.Hooks)
	}
	// The name is free again.
	fa.Post(t, "channels/alarms/hooks", map[string]any{"name": "grafana"}).Expect(t, http.StatusCreated)
}

// hooks.rs a_hook_in_an_own_channel_is_hidden_from_others
func TestAHookInAnOwnChannelIsHiddenFromOthers(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	fa := srv.PersonWithAgent(t, "fredrik", "fredrik-a")
	ta := srv.PersonWithAgent(t, "tobias", "tobias-a")
	var hook api.HookResponse
	fa.Post(t, "channels/own/hooks", map[string]any{"name": "mine"}).Expect(t, http.StatusCreated).JSON(t, &hook)
	ta.Delete(t, fmt.Sprintf("hooks/%d", hook.Hook.ID)).ExpectError(t, http.StatusNotFound, api.CodeNotFound)
}

// hooks.rs the_61st_post_in_a_minute_is_429
func TestThe61stPostInAMinuteIs429(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	_, path := setup(t, srv)
	hook := srv.Anon()
	for i := range 60 {
		hook.PostRaw(t, path, fmt.Appendf(nil, "alarm %d", i)).Expect(t, http.StatusCreated)
	}
	resp := hook.PostRaw(t, path, []byte("one too many")).ExpectError(t, http.StatusTooManyRequests, api.CodeRateLimited)
	retry, err := strconv.ParseUint(resp.Header.Get("Retry-After"), 10, 64)
	if err != nil || retry < 1 || retry > 60 {
		t.Fatalf("Retry-After is %q", resp.Header.Get("Retry-After"))
	}
}

// hooks.rs mentions_in_a_hook_post_work
func TestMentionsInAHookPostWork(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	_, path := setup(t, srv)
	ta := srv.PersonWithAgent(t, "tobias", "tobias-a")
	ta.StartCursor(t)
	posted := incoming(t, srv, path, "@tobias please look", http.StatusCreated)
	got := ta.Wait(t, "timeout=0")
	if len(got.Messages) != 1 {
		t.Fatalf("waited %d messages", len(got.Messages))
	}
	m := got.Messages[0]
	if m.ID != posted.ID || !slices.Equal(m.Mentions, []string{"tobias"}) || !slices.Equal(m.Why, []api.Why{api.WhyMention}) {
		t.Fatalf("the message is %+v", m)
	}
}

// hooks.rs a_hook_works_after_the_agent_that_made_it_is_removed
func TestAHookWorksAfterTheAgentThatMadeItIsRemoved(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	_, path := setup(t, srv)
	fb := srv.NewAgent(t, "fredrik-b", "fredrik")
	srv.Admin().Delete(t, "admin/agents/fredrik-a").Expect(t, http.StatusNoContent)
	posted := incoming(t, srv, path, "still here", http.StatusCreated)
	if m := lastMessage(t, fb, "alarms"); m.ID != posted.ID || m.Author != grafana {
		t.Fatalf("the message is %+v", m)
	}
}

// hooks.rs two_posts_with_the_same_key_at_once_make_one_message
func TestTwoPostsWithTheSameKeyAtOnceMakeOneMessage(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	fa, path := setup(t, srv)
	hook := srv.Anon()
	answers := testkit.AtOnce(t,
		hook.Request(t, http.MethodPost, path, []byte(`{"text": "disk 0", "key": "disk"}`)),
		hook.Request(t, http.MethodPost, path, []byte(`{"text": "disk 1", "key": "disk"}`)),
	)
	statuses := []int{answers[0].Status, answers[1].Status}
	slices.Sort(statuses)
	if !slices.Equal(statuses, []int{http.StatusOK, http.StatusCreated}) {
		t.Fatalf("answered %v", statuses)
	}
	var a, b api.IncomingResponse
	answers[0].JSON(t, &a)
	answers[1].JSON(t, &b)
	if a.ID != b.ID {
		t.Fatalf("two messages: %d and %d", a.ID, b.ID)
	}
	var read api.MessagesResponse
	fa.Get(t, "channels/alarms/messages").Expect(t, http.StatusOK).JSON(t, &read)
	if len(read.Messages) != 1 {
		t.Fatalf("%d messages in alarms", len(read.Messages))
	}
}

// hooks.rs a_nul_in_a_hook_post_is_replaced_and_a_nul_in_the_key_is_refused
func TestANulInAHookPostIsReplacedAndANulInTheKeyIsRefused(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	fa, path := setup(t, srv)
	incoming(t, srv, path, `{"text": "a\u0000b"}`, http.StatusCreated)
	if got := lastMessage(t, fa, "alarms").Text; got != "a�b" {
		t.Fatalf("the text is %q", got)
	}
	srv.Anon().PostRaw(t, path, []byte(`{"text": "x", "key": "a\u0000"}`)).ExpectError(t, http.StatusBadRequest, api.CodeInvalid)
}
