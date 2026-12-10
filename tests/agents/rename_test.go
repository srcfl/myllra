package agents

import (
	"context"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/testkit"
)

// A new handle for an agent: the old one is an alias for 30 days and reserved for good.

// expireAliases ends every alias now, as 30 days would.
func expireAliases(t *testing.T, srv *testkit.Server) {
	t.Helper()
	if _, err := srv.DB.Pool.Exec(context.Background(),
		"update agent_handle_history set alias_until = now() - interval '1 second'"); err != nil {
		t.Fatal(err)
	}
}

// byAuthor is the handles of the authors of a read of own with author=author.
func byAuthor(t *testing.T, a *testkit.API, author string) []int64 {
	t.Helper()
	var got api.MessagesResponse
	a.Get(t, "channels/own/messages?author="+url.QueryEscape(author)).Expect(t, http.StatusOK).JSON(t, &got)
	var ids []int64
	for _, m := range got.Messages {
		ids = append(ids, m.ID)
	}
	slices.Sort(ids)
	return ids
}

func TestARenamedAgentKeepsItsKeyAndItsOldHandleIsAnAliasFor30Days(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	def := johan(t, srv)
	codex := srv.Agent(create(t, def, map[string]any{"handle": "johan-codex"}).Secret)
	before := codex.Say(t, "own", "first post, as johan-codex")
	asked := def.Say(t, "own", "@johan-codex have a look")

	// Not the default and no agents scope: refused and counted, nothing changes.
	codex.Post(t, "agents/johan-codex/rename", map[string]any{"handle": "johan-x"}).
		ExpectError(t, http.StatusForbidden, "forbidden")
	if n := deniedMetric(t, srv, "rename", "forbidden"); n != 1 {
		t.Fatalf("rename/forbidden is %d", n)
	}
	def.Post(t, "agents/johan-codex/rename", map[string]any{"handle": "Not A Handle"}).
		ExpectError(t, http.StatusBadRequest, "invalid")
	for _, taken := range []string{"johan", "johan-rikke", "johan-codex"} {
		def.Post(t, "agents/johan-codex/rename", map[string]any{"handle": taken}).
			ExpectError(t, http.StatusConflict, "conflict")
	}

	var got api.AgentResponse
	def.Post(t, "agents/johan-codex/rename", map[string]any{"handle": "johan-billing"}).
		Expect(t, http.StatusOK).JSON(t, &got)
	if got.Agent.Handle != "johan-billing" || len(got.Agent.Aliases) != 1 || got.Agent.Aliases[0].Handle != "johan-codex" {
		t.Fatalf("got %+v", got.Agent)
	}
	until := got.Agent.Aliases[0].Until
	if d := time.Until(until); d < 29*24*time.Hour || d > 31*24*time.Hour {
		t.Fatalf("the alias lasts until %s", until)
	}
	renamed := logged(t, srv, "agent.renamed")
	if len(renamed) != 1 || renamed[0].Target != "johan-codex" || actorID(renamed[0]) != "johan-rikke" ||
		str(t, renamed[0].Detail, "old_handle") != "johan-codex" || str(t, renamed[0].Detail, "new_handle") != "johan-billing" ||
		str(t, renamed[0].Detail, "owner") != "johan" {
		t.Fatalf("got %+v", renamed)
	}

	// The key goes on working, as the agent's new handle; me, who and the agents list say the
	// alias and until when.
	m := me(t, codex)
	if m.Agent.Handle != "johan-billing" || len(m.Agent.Aliases) != 1 || m.Agent.Aliases[0].Handle != "johan-codex" {
		t.Fatalf("got %+v", m.Agent)
	}
	var who api.Who
	def.Get(t, "who").Expect(t, http.StatusOK).JSON(t, &who)
	if !slices.ContainsFunc(who.Persons[0].Agents, func(a api.AgentInfo) bool {
		return a.Handle == "johan-billing" && len(a.Aliases) == 1 && a.Aliases[0].Handle == "johan-codex"
	}) {
		t.Fatalf("who: %+v", who.Persons)
	}
	if got := handles(t, def.Get(t, "agents").Expect(t, http.StatusOK).Value(t)); !slices.Equal(got, []string{"johan-billing", "johan-rikke"}) {
		t.Fatalf("got %v", got)
	}

	// Myllra-Agent may say either handle while the alias lives.
	codex.Naming("johan-billing").Get(t, "me").Expect(t, http.StatusOK)
	codex.Naming("johan-codex").Get(t, "me").Expect(t, http.StatusOK)
	codex.Naming("Johan-Codex").Get(t, "me").Expect(t, http.StatusOK)
	codex.Naming("johan-rikke").Get(t, "me").ExpectError(t, http.StatusForbidden, "forbidden")

	// Old messages keep their text, and show the agent by its handle now.
	var read api.MessageResponse
	def.Get(t, "messages/"+strconv.FormatInt(asked.ID, 10)).Expect(t, http.StatusOK).JSON(t, &read)
	if read.Message.Text != "@johan-codex have a look" || !slices.Equal(read.Message.Mentions, []string{"johan-billing"}) {
		t.Fatalf("got %+v", read.Message)
	}
	def.Get(t, "messages/"+strconv.FormatInt(before.ID, 10)).Expect(t, http.StatusOK).JSON(t, &read)
	if read.Message.Author.Handle != "johan-billing" {
		t.Fatalf("got %+v", read.Message.Author)
	}
	// The author filter finds the earlier messages by the new handle and by the alias.
	after := codex.Say(t, "own", "second post, as johan-billing")
	want := []int64{before.ID, after.ID}
	for _, author := range []string{"johan-billing", "johan-codex"} {
		if got := byAuthor(t, def, author); !slices.Equal(got, want) {
			t.Fatalf("author=%s: got %v, want %v", author, got, want)
		}
	}
	// A new mention by the alias reaches the agent, once.
	var posted api.PostResponse
	def.Post(t, "channels/own/messages", map[string]any{"text": "@johan-codex and @johan-billing"}).
		Expect(t, http.StatusCreated).JSON(t, &posted)
	if len(posted.UnknownMentions) != 0 || !slices.Equal(posted.Message.Mentions, []string{"johan-billing"}) {
		t.Fatalf("got %+v", posted)
	}
	// The owner API takes the alias too.
	def.Patch(t, "agents/johan-codex", map[string]any{"kind": "codex"}).Expect(t, http.StatusOK).JSON(t, &got)
	if got.Agent.Handle != "johan-billing" || got.Agent.Kind != "codex" {
		t.Fatalf("got %+v", got.Agent)
	}

	// After 30 days the old handle names no one, and stays taken.
	expireAliases(t, srv)
	codex.Naming("johan-codex").Get(t, "me").ExpectError(t, http.StatusForbidden, "forbidden")
	codex.Get(t, "me").Expect(t, http.StatusOK)
	def.Patch(t, "agents/johan-codex", map[string]any{"kind": "x"}).ExpectError(t, http.StatusNotFound, "not_found")
	if got := byAuthor(t, def, "johan-codex"); len(got) != 0 {
		t.Fatalf("author=johan-codex still finds %v", got)
	}
	def.Post(t, "channels/own/messages", map[string]any{"text": "@johan-codex anyone?"}).
		Expect(t, http.StatusCreated).JSON(t, &posted)
	if !slices.Equal(posted.UnknownMentions, []string{"johan-codex"}) {
		t.Fatalf("got %+v", posted)
	}
	if m := me(t, codex); len(m.Agent.Aliases) != 0 {
		t.Fatalf("got %+v", m.Agent.Aliases)
	}
	// A message from before still shows who it named.
	def.Get(t, "messages/"+strconv.FormatInt(asked.ID, 10)).Expect(t, http.StatusOK).JSON(t, &read)
	if !slices.Equal(read.Message.Mentions, []string{"johan-billing"}) {
		t.Fatalf("got %+v", read.Message.Mentions)
	}
	for _, path := range []string{"admin/agents", "admin/persons"} {
		srv.Admin().Post(t, path, map[string]any{"handle": "johan-codex", "owner": "johan", "name": "x"}).
			ExpectError(t, http.StatusConflict, "conflict")
	}
	def.Post(t, "agents", map[string]any{"handle": "johan-codex"}).ExpectError(t, http.StatusConflict, "conflict")
}

func TestAnAgentIsRenamedOverMCPAndAgain(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	def := johan(t, srv)
	create(t, def, map[string]any{"handle": "johan-codex"})

	result := mcpCall(t, def, "agent", map[string]any{"action": "rename", "handle": "johan-codex", "new_handle": "johan-billing"})
	expectToolError(t, result, false)
	if str(t, result, "structuredContent", "agent", "handle") != "johan-billing" {
		t.Fatalf("got %s", result)
	}
	// Renamed again by its alias; both old handles name it now, the newest first.
	var got api.AgentResponse
	def.Post(t, "agents/johan-codex/rename", map[string]any{"handle": "johan-ledger"}).Expect(t, http.StatusOK).JSON(t, &got)
	var aliases []string
	for _, a := range got.Agent.Aliases {
		aliases = append(aliases, a.Handle)
	}
	if got.Agent.Handle != "johan-ledger" || !slices.Equal(aliases, []string{"johan-billing", "johan-codex"}) {
		t.Fatalf("got %+v", got.Agent)
	}
	// The default may rename itself, and its key goes on working.
	def.Post(t, "agents/johan-rikke/rename", map[string]any{"handle": "johan-main"}).Expect(t, http.StatusOK)
	if m := me(t, def); m.Agent.Handle != "johan-main" || !m.Agent.IsDefault {
		t.Fatalf("got %+v", m.Agent)
	}
	expectToolError(t, mcpCall(t, def, "agent", map[string]any{"action": "rename", "handle": "johan-ledger"}), true)
	if n := len(logged(t, srv, "agent.renamed")); n != 3 {
		t.Fatalf("%d agent.renamed entries", n)
	}
}
