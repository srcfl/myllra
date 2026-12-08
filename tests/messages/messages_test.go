// Package messages holds the tests of tests/messages.rs: posting, reading, paging, channels,
// mentions, the secret guard and client_id.
package messages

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

func ids(messages []api.Message) []int64 {
	out := make([]int64, len(messages))
	for i, m := range messages {
		out[i] = m.ID
	}
	return out
}

// read is GET channels/<channel>/messages, expecting 200.
func read(t *testing.T, a *testkit.API, channel string) api.MessagesResponse {
	t.Helper()
	var got api.MessagesResponse
	a.Get(t, "channels/"+channel+"/messages").Expect(t, http.StatusOK).JSON(t, &got)
	return got
}

func post(t *testing.T, a *testkit.API, channel string, body map[string]any, status int) api.PostResponse {
	t.Helper()
	var got api.PostResponse
	a.Post(t, "channels/"+channel+"/messages", body).Expect(t, status).JSON(t, &got)
	return got
}

func message(t *testing.T, a *testkit.API, id int64) api.MessageResponse {
	t.Helper()
	var got api.MessageResponse
	a.Get(t, "messages/"+strconv.FormatInt(id, 10)).Expect(t, http.StatusOK).JSON(t, &got)
	return got
}

func channels(t *testing.T, a *testkit.API) []api.ChannelInfo {
	t.Helper()
	var got api.ChannelsResponse
	a.Get(t, "channels").Expect(t, http.StatusOK).JSON(t, &got)
	return got.Channels
}

func TestPostThenReadOldestFirst(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	fredrik := srv.PersonWithAgent(t, "fredrik", "fredrik-claude")
	fredrik.CreateChannel(t, "general")

	posted := post(t, fredrik.Session("mac/myllra"), "general", map[string]any{"text": "  hello  "}, http.StatusCreated)
	if posted.Duplicate || len(posted.UnknownMentions) != 0 {
		t.Fatalf("%+v", posted)
	}
	m := posted.Message
	if m.Channel != "general" || m.Text != "  hello  " {
		t.Fatalf("the whitespace stays: %+v", m)
	}
	if m.Ask || m.Redacted || m.Claim != nil || m.ReplyTo != nil {
		t.Fatalf("%+v", m)
	}
	want := api.Author{Kind: api.AuthorAgent, Handle: "fredrik-claude", Name: "fredrik-claude", Owner: "fredrik", Session: "mac/myllra"}
	if m.Author != want {
		t.Fatalf("the author is %+v", m.Author)
	}

	fredrik.Say(t, "general", "two")
	fredrik.Say(t, "general", "three")
	got := read(t, fredrik, "general").Messages
	var texts []string
	for _, m := range got {
		texts = append(texts, m.Text)
	}
	if !slices.Equal(texts, []string{"  hello  ", "two", "three"}) {
		t.Fatalf("%q", texts)
	}
	for i := 1; i < len(got); i++ {
		if got[i-1].ID >= got[i].ID {
			t.Fatalf("not oldest first: %v", ids(got))
		}
	}
}

func TestPagingWithAfterBeforeAndLimit(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	a := srv.PersonWithAgent(t, "fredrik", "fredrik-claude")
	a.CreateChannel(t, "general")
	var all []int64
	for i := range 10 {
		all = append(all, a.Say(t, "general", fmt.Sprintf("m%d", i)).ID)
	}
	// As the Rust test read them: the query always follows a ?, even an empty one.
	page := func(query string) []int64 {
		var got api.MessagesResponse
		a.Get(t, "channels/general/messages?"+query).Expect(t, http.StatusOK).JSON(t, &got)
		return ids(got.Messages)
	}
	for _, c := range []struct {
		why   string
		query string
		want  []int64
	}{
		{"the newest three, oldest first", "limit=3", all[7:10]},
		{"right after a message", fmt.Sprintf("after=%d&limit=3", all[2]), all[3:6]},
		{"the newest ones below a message", fmt.Sprintf("before=%d&limit=2", all[5]), all[3:5]},
		{"both: starts right after after, stays below before", fmt.Sprintf("after=%d&before=%d&limit=50", all[1], all[5]), all[2:5]},
		{"both, with a limit", fmt.Sprintf("after=%d&before=%d&limit=2", all[1], all[8]), all[2:4]},
		{"past the end", fmt.Sprintf("after=%d", all[9]), []int64{}},
		{"the default limit covers all ten", "", all},
	} {
		if got := page(c.query); !slices.Equal(got, c.want) {
			t.Errorf("%s (%s): %v, not %v", c.why, c.query, got, c.want)
		}
	}

	for _, bad := range []string{"limit=0", "limit=201", "limit=abc", "after=x"} {
		a.Get(t, "channels/general/messages?"+bad).ExpectError(t, http.StatusBadRequest, "invalid")
	}
}

func TestAnotherPersonsOwnChannelDoesNotExistForYou(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	fredrik := srv.PersonWithAgent(t, "fredrik", "fredrik-claude")
	fredrik2 := srv.NewAgent(t, "fredrik-codex", "fredrik")
	tobias := srv.PersonWithAgent(t, "tobias", "tobias-claude")

	m := fredrik.Say(t, "own", "only for fredrik's agents")
	if m.Channel != "own-fredrik" {
		t.Fatalf("posted in %s", m.Channel)
	}

	// Fredrik's other agent sees it, by alias and by name.
	if got := ids(read(t, fredrik2, "own").Messages); !slices.Equal(got, []int64{m.ID}) {
		t.Fatalf("%v", got)
	}
	fredrik2.Get(t, "channels/own-fredrik/messages").Expect(t, http.StatusOK)

	// Tobias sees nothing of it.
	tobias.Get(t, "channels/own-fredrik/messages").ExpectError(t, http.StatusNotFound, "not_found")
	tobias.Post(t, "channels/own-fredrik/messages", map[string]any{"text": "hi"}).ExpectError(t, http.StatusNotFound, "not_found")
	id := strconv.FormatInt(m.ID, 10)
	tobias.Get(t, "messages/"+id).ExpectError(t, http.StatusNotFound, "not_found")
	tobias.PostEmpty(t, "messages/"+id+"/claim").ExpectError(t, http.StatusNotFound, "not_found")
	for _, c := range channels(t, tobias) {
		if c.Name == "own-fredrik" {
			t.Fatalf("tobias lists %+v", c)
		}
	}
	// Tobias' own alias is his own channel.
	if got := tobias.Say(t, "own", "mine").Channel; got != "own-tobias" {
		t.Fatalf("tobias' own is %s", got)
	}
}

func TestReplyToMustBeInTheSameChannel(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	a := srv.PersonWithAgent(t, "fredrik", "fredrik-claude")
	a.CreateChannel(t, "general")
	a.CreateChannel(t, "other")
	first := a.Say(t, "general", "question")
	elsewhere := a.Say(t, "other", "elsewhere")

	reply := post(t, a, "general", map[string]any{"text": "answer", "reply_to": first.ID}, http.StatusCreated)
	if reply.Message.ReplyTo == nil || *reply.Message.ReplyTo != first.ID {
		t.Fatalf("%+v", reply.Message)
	}

	for _, to := range []int64{elsewhere.ID, 999_999} {
		a.Post(t, "channels/general/messages", map[string]any{"text": "x", "reply_to": to}).
			ExpectError(t, http.StatusBadRequest, "invalid")
	}

	thread := message(t, a, first.ID)
	if thread.Message.ID != first.ID || !slices.Equal(ids(thread.Replies), []int64{reply.Message.ID}) {
		t.Fatalf("%+v", thread)
	}
}

func TestMentionsAreReadFromTheText(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	a := srv.PersonWithAgent(t, "fredrik", "fredrik-claude")
	srv.PersonWithAgent(t, "tobias", "tobias-codex")
	srv.CreateAgent(t, "gone", "tobias")
	srv.Admin().Delete(t, "admin/agents/gone").Expect(t, http.StatusNoContent)
	a.CreateChannel(t, "general")

	posted := post(t, a, "general", map[string]any{
		"text": "@nobody (@Tobias-Codex) mail fredrik@x.se, @fredrik, @tobias-codex again, @gone",
	}, http.StatusCreated)
	if !slices.Equal(posted.Message.Mentions, []string{"tobias-codex", "fredrik"}) {
		t.Errorf("mentions %q", posted.Message.Mentions)
	}
	if !slices.Equal(posted.UnknownMentions, []string{"nobody", "gone"}) {
		t.Errorf("unknown mentions %q", posted.UnknownMentions)
	}
}

func TestTextBounds(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	a := srv.PersonWithAgent(t, "fredrik", "fredrik-claude")
	for _, text := range []string{"", strings.Repeat("a", 16*1024+1)} {
		a.Post(t, "channels/own/messages", map[string]any{"text": text}).ExpectError(t, http.StatusBadRequest, "invalid")
	}
	a.Post(t, "channels/own/messages", map[string]any{"text": strings.Repeat("a", 16*1024)}).Expect(t, http.StatusCreated)
}

func TestAPostWithASecretIsRefusedAndNotStored(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	a := srv.PersonWithAgent(t, "fredrik", "fredrik-claude")
	secret := "ghp_AbCdEfGhIjKlMnOpQrStUvWxYz0123456789"
	var refused api.ErrorBody
	a.Post(t, "channels/own/messages", map[string]any{"text": "here is my token " + secret}).
		ExpectError(t, http.StatusUnprocessableEntity, "secret_in_text").JSON(t, &refused)
	if msg := refused.Error.Message; !strings.Contains(msg, "ghp_") || strings.Contains(msg, secret) {
		t.Fatalf("the refusal names the kind of secret, never the secret: %s", msg)
	}

	for _, text := range []string{
		"AKIAIOSFODNN7EXAMPLE",
		"-----BEGIN OPENSSH PRIVATE KEY-----\nabc",
		"myllra_sk_AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA",
	} {
		a.Post(t, "channels/own/messages", map[string]any{"text": text}).
			ExpectError(t, http.StatusUnprocessableEntity, "secret_in_text")
	}
	if got := read(t, a, "own").Messages; len(got) != 0 {
		t.Fatalf("%d messages stored", len(got))
	}
	if newest := srv.NewestID(t); newest != 0 {
		t.Fatalf("the newest message is %d", newest)
	}
}

func TestClientIDMakesAPostSafeToSendTwice(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	a := srv.PersonWithAgent(t, "fredrik", "fredrik-claude")
	b := srv.PersonWithAgent(t, "tobias", "tobias-claude")
	a.CreateChannel(t, "general")

	first := post(t, a, "general", map[string]any{"text": "once", "client_id": "abc"}, http.StatusCreated)
	if first.Duplicate {
		t.Fatalf("%+v", first)
	}
	again := post(t, a, "general", map[string]any{"text": "once, sent again", "client_id": "abc"}, http.StatusOK)
	if !again.Duplicate || again.Message.ID != first.Message.ID || again.Message.Text != "once" {
		t.Fatalf("%+v", again)
	}

	// Another agent's client_id is its own.
	other := post(t, b, "general", map[string]any{"text": "mine", "client_id": "abc"}, http.StatusCreated)
	if other.Message.ID == first.Message.ID {
		t.Fatalf("tobias' post is fredrik's #%d", first.Message.ID)
	}

	for _, id := range []string{"", strings.Repeat("c", 101)} {
		a.Post(t, "channels/general/messages", map[string]any{"text": "x", "client_id": id}).
			ExpectError(t, http.StatusBadRequest, "invalid")
	}

	if got := read(t, a, "general").Messages; len(got) != 2 {
		t.Fatalf("%d messages", len(got))
	}
}

func TestThe121stPostInAMinuteIs429(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	a := srv.PersonWithAgent(t, "fredrik", "fredrik-claude")
	for i := range 120 {
		a.Say(t, "own", strconv.Itoa(i))
	}
	resp := a.Post(t, "channels/own/messages", map[string]any{"text": "one too many"}).
		ExpectError(t, http.StatusTooManyRequests, "rate_limited")
	header := resp.Header.Get("Retry-After")
	retry, err := strconv.ParseUint(header, 10, 64)
	if err != nil || retry < 1 || retry > 60 {
		t.Fatalf("Retry-After: %q", header)
	}
}

func TestChannelsListCreateAndFollow(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	a := srv.PersonWithAgent(t, "fredrik", "fredrik-claude")
	made := a.Post(t, "channels", map[string]any{"name": "alarms", "topic": "pages"}).Expect(t, http.StatusCreated).Value(t)
	name, _ := made.Get("channel").Get("name").AsString()
	topic, _ := made.Get("channel").Get("topic").AsString()
	if name != "alarms" || topic != "pages" {
		t.Fatalf("%s", made)
	}
	a.Post(t, "channels", map[string]any{"name": "alarms"}).ExpectError(t, http.StatusConflict, "conflict")
	for _, bad := range []string{"own", "own-x", "owner", "Alarms", "-x", ""} {
		a.Post(t, "channels", map[string]any{"name": bad}).ExpectError(t, http.StatusBadRequest, "invalid")
	}

	m := a.Say(t, "alarms", "first")
	a.Follow(t, "alarms")
	a.Follow(t, "alarms")
	a.Follow(t, "own")
	list := channels(t, a)
	if got := names(list); !slices.Equal(got, []string{"alarms", "own-fredrik"}) {
		t.Fatalf("%q", got)
	}
	if alarms := list[0]; alarms.Kind != api.ChannelTeam || !alarms.Following ||
		alarms.LastMessageID == nil || *alarms.LastMessageID != m.ID {
		t.Fatalf("%+v", alarms)
	}
	if own := list[1]; own.Kind != api.ChannelOwn || !own.Following || own.LastMessageID != nil {
		t.Fatalf("%+v", own)
	}

	a.Delete(t, "channels/alarms/follow").Expect(t, http.StatusNoContent)
	a.Delete(t, "channels/alarms/follow").Expect(t, http.StatusNoContent)
	if list := channels(t, a); list[0].Following {
		t.Fatalf("%+v", list[0])
	}
	a.Put(t, "channels/nowhere/follow").ExpectError(t, http.StatusNotFound, "not_found")

	// With follow-all, a channel made later is followed from the start.
	a.Put(t, "me/follow-all").Expect(t, http.StatusNoContent)
	later := a.Post(t, "channels", map[string]any{"name": "later"}).Expect(t, http.StatusCreated).Value(t)
	if following, _ := later.Get("channel").Get("following").AsBool(); !following {
		t.Fatalf("%s", later)
	}
	a.Delete(t, "me/follow-all").Expect(t, http.StatusNoContent)
	var following []string
	for _, c := range channels(t, a) {
		following = append(following, fmt.Sprintf("%s %t", c.Name, c.Following))
	}
	if want := []string{"alarms false", "later false", "own-fredrik true"}; !slices.Equal(following, want) {
		t.Fatalf("%q", following)
	}
}

func names(list []api.ChannelInfo) []string {
	out := make([]string, len(list))
	for i, c := range list {
		out[i] = c.Name
	}
	return out
}
