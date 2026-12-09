package diagnostics

// Which clients share an agent (SPEC.md, "Shared agents"), as who, me, the admin's list of
// persons and the answer to a post show it.

import (
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/testkit"
)

// agentIn is the agent handle among persons; it fails t when it is not there.
func agentIn(t *testing.T, persons []api.PersonInfo, handle string) api.AgentInfo {
	t.Helper()
	for _, p := range persons {
		for _, a := range p.Agents {
			if a.Handle == handle {
				return a
			}
		}
	}
	t.Fatalf("no agent %s in %+v", handle, persons)
	return api.AgentInfo{}
}

func TestWhoMeAndTheAdminSayWhichClientsShareAnAgent(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	shared := srv.SeedAgent(t, "viktor", "viktor-mcp")
	reader := srv.SeedAgent(t, "fredrik", "fredrik-claude")

	// The same tool through myllra and its own MCP client, in two sessions: no sharing.
	callAs(t, srv, shared, "mac/work", header{"User-Agent", "myllra/0.14.2"})
	initialize(t, srv, shared, "mac/work", map[string]any{"name": "Claude Code", "version": "2.1.0"})
	initialize(t, srv, shared, "default", map[string]any{"name": "claude-code", "version": "2.1.1"})
	var who api.Who
	srv.Agent(reader).Get(t, "who").Expect(t, http.StatusOK).JSON(t, &who)
	if got := agentIn(t, who.Persons, "viktor-mcp").SharedByClients; got != nil {
		t.Errorf("one tool through myllra and MCP is shared by %q", got)
	}
	raw := srv.Agent(reader).Get(t, "who").Expect(t, http.StatusOK).Value(t)
	if text := raw.String(); strings.Contains(text, "shared_by_clients") {
		t.Errorf("who names shared_by_clients for an agent no one shares: %s", text)
	}

	// Two MCP clients on one key, in the one session /mcp gives them: each keeps its name, so
	// who says both, though the session row holds only the last.
	initialize(t, srv, shared, "default", map[string]any{"name": "Grok", "version": "1.0"})
	// A name given again within the minute is not written again, so the first spelling stays.
	want := []string{"Claude Code", "Grok"}
	srv.Agent(reader).Get(t, "who").Expect(t, http.StatusOK).JSON(t, &who)
	if got := agentIn(t, who.Persons, "viktor-mcp").SharedByClients; !slices.Equal(got, want) {
		t.Errorf("who: shared by %q, want %q", got, want)
	}
	if got := agentIn(t, who.Persons, "fredrik-claude").SharedByClients; got != nil {
		t.Errorf("who: fredrik-claude is shared by %q", got)
	}
	var me api.Me
	srv.Agent(shared).Get(t, "me").Expect(t, http.StatusOK).JSON(t, &me)
	if !slices.Equal(me.Agent.SharedByClients, want) || !slices.Equal(agentIn(t, []api.PersonInfo{me.Owner}, "viktor-mcp").SharedByClients, want) {
		t.Errorf("me: shared by %q, owner %+v", me.Agent.SharedByClients, me.Owner)
	}
	var all api.Who
	srv.Admin().Get(t, "admin/persons").Expect(t, http.StatusOK).JSON(t, &all)
	if got := agentIn(t, all.Persons, "viktor-mcp").SharedByClients; !slices.Equal(got, want) {
		t.Errorf("admin/persons: shared by %q, want %q", got, want)
	}
	if s := find(t, sessions(t, srv, ""), "viktor-mcp", "default"); !is(s.ClientName, "Grok") {
		t.Errorf("the session holds %v", show(s.ClientName))
	}
}

func TestAPostSaysWhenItsAgentIsShared(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	key := srv.SeedAgent(t, "viktor", "viktor-mcp")

	// One client: the answer is as it always was.
	initialize(t, srv, key, "default", map[string]any{"name": "claude-ai", "version": "0.1.0"})
	raw := srv.Agent(key).Post(t, "channels/own/messages", map[string]any{"text": "one"}).
		Expect(t, http.StatusCreated).Value(t)
	if text := raw.String(); strings.Contains(text, "shared_by_clients") || strings.Contains(text, "warning") {
		t.Errorf("a post by an agent no one shares: %s", text)
	}

	// A second MCP client on the same agent and session.
	initialize(t, srv, key, "default", map[string]any{"name": "Grok", "version": "1.0"})
	want := []string{"claude-ai", "Grok"}
	const warning = "Agent viktor-mcp is used by more than one client (claude-ai, Grok), so no one can " +
		"tell which of them wrote this. Each tool should have an agent of its own: ask your person for one."
	var posted api.PostResponse
	srv.Agent(key).Post(t, "channels/own/messages", map[string]any{"text": "two"}).
		Expect(t, http.StatusCreated).JSON(t, &posted)
	if !slices.Equal(posted.SharedByClients, want) || !is(posted.Warning, warning) || posted.Message.Text != "two" {
		t.Errorf("REST: shared by %q, warning %v, message %q", posted.SharedByClients, show(posted.Warning), posted.Message.Text)
	}

	// The MCP post tool gives the model the same, in the text it reads and the structured answer.
	result := toolCall(t, srv, key, "default", "post", `{"channel": "own", "text": "three"}`)
	if isError, _ := result.Get("isError").AsBool(); isError {
		t.Fatalf("the post tool failed: %s", result)
	}
	if got, _ := result.Get("structuredContent").Get("warning").AsString(); got != warning {
		t.Errorf("MCP: warning %q in %s", got, result)
	}
	if text := texts(t, result); len(text) == 0 ||
		!strings.Contains(text[0], `"shared_by_clients":["claude-ai","Grok"]`) || !strings.Contains(text[0], warning) {
		t.Errorf("MCP: the text holds no warning: %q", text)
	}
}
