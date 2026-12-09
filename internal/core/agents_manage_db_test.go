package core_test

import (
	"strings"
	"testing"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/core"
	"github.com/srcfl/myllra/internal/limits"
)

// The owner API beyond create, describe and keys: an agent's name and kind, removing one, the
// default agent, and a new handle with an alias.

func TestTheDefaultAgentChangesAnAgentsNameKindAndDescription(t *testing.T) {
	e := newDirEnv(t)
	e.person(t, "johan")
	e.agent(t, "johan-robot", "johan")
	e.agent(t, "johan-codex", "johan")
	def := e.caller(t, "johan-robot")

	got, err := e.s.UpdateOwnedAgent(e.ctx, def, "johan-codex", api.UpdateOwnedAgentRequest{
		Name: new(" Johan Codex "), Kind: new(" codex "), Description: new("Billing"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if a := got.Agent; a.Handle != "johan-codex" || a.Name != "Johan Codex" || a.Kind != "codex" || a.Description != "Billing" {
		t.Fatalf("got %+v", a)
	}
	// A field left out stays; an empty kind clears it.
	got, err = e.s.UpdateOwnedAgent(e.ctx, def, "johan-codex", api.UpdateOwnedAgentRequest{Kind: new("")})
	if err != nil {
		t.Fatal(err)
	}
	if a := got.Agent; a.Name != "Johan Codex" || a.Kind != "" || a.Description != "Billing" {
		t.Fatalf("got %+v", a)
	}
	updates := e.logged(t, "agent.delegate_update")
	if len(updates) != 2 || updates[0].Target != "johan-codex" || *updates[0].ActorID != "johan-robot" ||
		updates[0].Detail.String() != `{"actor":"johan-robot","kind":"","owner":"johan"}` ||
		updates[1].Detail.String() != `{"actor":"johan-robot","description":"Billing","kind":"codex","name":"Johan Codex","owner":"johan"}` {
		t.Fatalf("got %+v", updates)
	}

	// The same bounds as when it was made, and no secrets anywhere.
	for _, bad := range []api.UpdateOwnedAgentRequest{
		{},
		{Name: new("  ")},
		{Name: new(strings.Repeat("x", 101))},
		{Kind: new("0123456789012345678901234567890123456789x")},
	} {
		_, err := e.s.UpdateOwnedAgent(e.ctx, def, "johan-codex", bad)
		wantRefusal(t, err, 400, "invalid")
	}
	for _, leaky := range []api.UpdateOwnedAgentRequest{
		{Name: new("ghp_abcdefghijklmnopqrstuvwxyz0123")},
		{Kind: new("sk-ant-abcdefghijklmnopqrstu")},
		{Description: new("key myllra_sk_abcdefghijklmnopqrstuvwxyz")},
	} {
		_, err := e.s.UpdateOwnedAgent(e.ctx, def, "johan-codex", leaky)
		wantRefusal(t, err, 422, "secret_in_text")
	}
	if n := e.count(t, "select count(*) from agents where handle = 'johan-codex' and name = 'Johan Codex' and kind = ''"); n != 1 {
		t.Fatal("a refused change changed the agent")
	}

	// Another person's agent is not there; an agent that is not the default may not.
	e.person(t, "fredrik")
	e.agent(t, "fredrik-bot", "fredrik")
	_, err = e.s.UpdateOwnedAgent(e.ctx, def, "fredrik-bot", api.UpdateOwnedAgentRequest{Name: new("mine")})
	wantRefusal(t, err, 404, "not_found")
	other := e.caller(t, "johan-codex")
	_, err = e.s.UpdateOwnedAgent(e.ctx, other, "johan-robot", api.UpdateOwnedAgentRequest{Name: new("taken over")})
	wantRefusal(t, err, 403, "forbidden")
	if e.s.Metrics.Denied(limits.ChangeUpdate, limits.DenialForbidden) != 1 {
		t.Fatal("the refused update is not counted")
	}
	if denied := e.logged(t, "agent.update_denied"); len(denied) != 1 || denied[0].ActorType != core.ActorAgent {
		t.Fatalf("got %+v", denied)
	}
}
