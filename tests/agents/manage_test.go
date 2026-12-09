package agents

import (
	"net/http"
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
