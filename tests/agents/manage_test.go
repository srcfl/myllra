package agents

import (
	"net/http"
	"slices"
	"testing"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/testkit"
)

// The owner API beyond create, describe and keys, over REST and MCP: an agent's name and kind,
// removing an agent, the default agent, and a new handle with an alias.

func TestAnAgentsNameKindAndDescriptionChangeOverRESTAndMCP(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	def := johan(t, srv)
	create(t, def, map[string]any{"handle": "johan-codex", "kind": "codex"})

	var got api.AgentResponse
	def.Patch(t, "agents/johan-codex", map[string]any{"name": "Johan's Codex", "kind": " claude-code "}).
		Expect(t, http.StatusOK).JSON(t, &got)
	if got.Agent.Name != "Johan's Codex" || got.Agent.Kind != "claude-code" || got.Agent.Description != "" {
		t.Fatalf("got %+v", got.Agent)
	}
	def.Patch(t, "agents/johan-codex", map[string]any{}).ExpectError(t, http.StatusBadRequest, "invalid")
	def.Patch(t, "agents/johan-codex", map[string]any{"name": ""}).ExpectError(t, http.StatusBadRequest, "invalid")
	def.Patch(t, "agents/johan-codex", map[string]any{"name": "ghp_abcdefghijklmnopqrstuvwxyz0123"}).
		ExpectError(t, http.StatusUnprocessableEntity, "secret_in_text")

	result := mcpCall(t, def, "agent", map[string]any{
		"action": "update", "handle": "johan-codex", "kind": "", "description": "Invoices",
	})
	expectToolError(t, result, false)
	agent := result.Get("structuredContent").Get("agent")
	if str(t, agent, "name") != "Johan's Codex" || str(t, agent, "kind") != "" || str(t, agent, "description") != "Invoices" {
		t.Fatalf("got %s", agent)
	}
	expectToolError(t, mcpCall(t, def, "agent", map[string]any{"action": "update", "handle": "johan-codex"}), true)

	if n := len(logged(t, srv, "agent.delegate_update")); n != 2 {
		t.Fatalf("%d agent.delegate_update entries", n)
	}
}

func TestAnAgentIsRemovedOverRESTAndMCPAndItsKeyStops(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	def := johan(t, srv)
	codex := srv.Agent(create(t, def, map[string]any{"handle": "johan-codex"}).Secret)
	lab := srv.Agent(create(t, def, map[string]any{"handle": "johan-lab"}).Secret)
	create(t, def, map[string]any{"handle": "johan-spare"})
	codex.Get(t, "me").Expect(t, http.StatusOK)

	// Another agent without the agents scope may not.
	lab.Delete(t, "agents/johan-codex").ExpectError(t, http.StatusForbidden, "forbidden")
	if n := deniedMetric(t, srv, "remove", "forbidden"); n != 1 {
		t.Fatalf("remove/forbidden is %d", n)
	}

	def.Delete(t, "agents/johan-codex").Expect(t, http.StatusNoContent)
	codex.Get(t, "me").ExpectError(t, http.StatusUnauthorized, "unauthorized")
	def.Delete(t, "agents/johan-codex").ExpectError(t, http.StatusNotFound, "not_found")

	result := mcpCall(t, def, "agent", map[string]any{"action": "remove", "handle": "johan-lab"})
	expectToolError(t, result, false)
	if got := result.Get("structuredContent").String(); got != `{"handle":"johan-lab","removed":true}` {
		t.Fatalf("got %s", got)
	}
	lab.Get(t, "me").ExpectError(t, http.StatusUnauthorized, "unauthorized")
	if got := handles(t, def.Get(t, "agents").Expect(t, http.StatusOK).Value(t)); !slices.Equal(got, []string{"johan-rikke", "johan-spare"}) {
		t.Fatalf("got %v", got)
	}

	// The default may remove itself; its own key stops, and the oldest live agent takes over.
	def.Delete(t, "agents/johan-rikke").Expect(t, http.StatusNoContent)
	def.Get(t, "me").ExpectError(t, http.StatusUnauthorized, "unauthorized")
	var person api.Who
	srv.Admin().Get(t, "admin/persons").Expect(t, http.StatusOK).JSON(t, &person)
	if len(person.Persons) != 1 || person.Persons[0].DefaultAgent == nil || *person.Persons[0].DefaultAgent != "johan-spare" {
		t.Fatalf("got %+v", person.Persons)
	}
	if n := len(logged(t, srv, "agent.delegate_remove")); n != 3 {
		t.Fatalf("%d agent.delegate_remove entries", n)
	}
}

func TestTheDefaultMovesOverRESTAndMCP(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	def := johan(t, srv)
	codex := srv.Agent(create(t, def, map[string]any{"handle": "johan-codex"}).Secret)

	codex.Put(t, "agents/johan-codex/default").ExpectError(t, http.StatusForbidden, "forbidden")
	if n := deniedMetric(t, srv, "set_default", "forbidden"); n != 1 {
		t.Fatalf("set_default/forbidden is %d", n)
	}
	var got api.AgentResponse
	def.Put(t, "agents/johan-codex/default").Expect(t, http.StatusOK).JSON(t, &got)
	if got.Agent.Handle != "johan-codex" || !got.Agent.IsDefault {
		t.Fatalf("got %+v", got.Agent)
	}
	if !me(t, codex).Agent.IsDefault || me(t, def).Agent.IsDefault {
		t.Fatal("the default did not move")
	}
	// rikke is no longer the default and holds no agents scope; codex now manages.
	def.Put(t, "agents/johan-rikke/default").ExpectError(t, http.StatusForbidden, "forbidden")
	result := mcpCall(t, codex, "agent", map[string]any{"action": "set_default", "handle": "johan-rikke"})
	expectToolError(t, result, false)
	if str(t, result, "structuredContent", "agent", "handle") != "johan-rikke" {
		t.Fatalf("got %s", result)
	}
	if !me(t, def).Agent.IsDefault {
		t.Fatal("the default did not move back")
	}
	if n := len(logged(t, srv, "person.delegate_set_default_agent")); n != 2 {
		t.Fatalf("%d person.delegate_set_default_agent entries", n)
	}
}
