package clicommands

import (
	"testing"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/testkit"
)

// myllra agent beyond add, describe and keys: update, rm, default and rename.

func TestAgentUpdateSendsOnlyWhatItIsGiven(t *testing.T) {
	t.Parallel()
	home := testkit.Home(t)
	made := agent("johan-codex", "johan")
	made.Name = "Johan Codex"
	made.Kind = ""
	made.Description = "Billing"

	f := serving(t, "PATCH", "/api/v1/agents/johan-codex", 200, api.AgentResponse{Agent: made})
	ran := run(t, home, f, "agent", "update", "johan-codex", "--name", "Johan Codex", "--kind", "").OK(t)
	expectIn(t, ran.Stdout, "updated johan-codex (Johan Codex)", "Billing")
	expectJSON(t, single(t, f, "PATCH", "/api/v1/agents/johan-codex").JSON(t), `{"name":"Johan Codex","kind":""}`)

	f = serving(t, "PATCH", "/api/v1/agents/johan-codex", 200, api.AgentResponse{Agent: made})
	ran = run(t, home, f, "agent", "update", "johan-codex").Failed(t)
	expectIn(t, ran.Stderr, "--name, --kind or --description")
	expectNothingSent(t, f)
}

func TestAgentRmRemovesOneOfThePersonsAgents(t *testing.T) {
	t.Parallel()
	home := testkit.Home(t)
	f := servingEmpty(t, "DELETE", "/api/v1/agents/johan-codex", 204)
	ran := run(t, home, f, "agent", "rm", "johan-codex").OK(t)
	if ran.Stdout != "removed johan-codex; its keys and OAuth tokens no longer work\n" {
		t.Fatalf("got %q", ran.Stdout)
	}
	single(t, f, "DELETE", "/api/v1/agents/johan-codex")
}

func TestAgentDefaultMakesOneThePersonsDefault(t *testing.T) {
	t.Parallel()
	home := testkit.Home(t)
	made := agent("johan-codex", "johan")
	made.IsDefault = true
	f := serving(t, "PUT", "/api/v1/agents/johan-codex/default", 200, api.AgentResponse{Agent: made})
	ran := run(t, home, f, "agent", "default", "johan-codex").OK(t)
	if ran.Stdout != "johan-codex is now the default agent of johan\n" {
		t.Fatalf("got %q", ran.Stdout)
	}
	single(t, f, "PUT", "/api/v1/agents/johan-codex/default")
}
