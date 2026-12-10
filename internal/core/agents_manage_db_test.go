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
	e.agent(t, "johan-rikke", "johan")
	e.agent(t, "johan-codex", "johan")
	def := e.caller(t, "johan-rikke")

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
	if len(updates) != 2 || updates[0].Target != "johan-codex" || *updates[0].ActorID != "johan-rikke" ||
		updates[0].Detail.String() != `{"actor":"johan-rikke","kind":"","owner":"johan"}` ||
		updates[1].Detail.String() != `{"actor":"johan-rikke","description":"Billing","kind":"codex","name":"Johan Codex","owner":"johan"}` {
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
	_, err = e.s.UpdateOwnedAgent(e.ctx, other, "johan-rikke", api.UpdateOwnedAgentRequest{Name: new("taken over")})
	wantRefusal(t, err, 403, "forbidden")
	if e.s.Metrics.Denied(limits.ChangeUpdate, limits.DenialForbidden) != 1 {
		t.Fatal("the refused update is not counted")
	}
	if denied := e.logged(t, "agent.update_denied"); len(denied) != 1 || denied[0].ActorType != core.ActorAgent {
		t.Fatalf("got %+v", denied)
	}
}

func TestTheDefaultAgentRemovesAnAgentAsThePortalDoes(t *testing.T) {
	e := newDirEnv(t)
	e.person(t, "johan")
	e.agent(t, "johan-rikke", "johan")
	e.agent(t, "johan-codex", "johan")
	e.agent(t, "johan-lab", "johan")
	def := e.caller(t, "johan-rikke")
	key, err := e.s.CreateOwnedKey(e.ctx, def, "johan-codex", api.CreateKeyRequest{})
	if err != nil {
		t.Fatal(err)
	}
	e.exec(t, `insert into oauth_clients (client_id, redirect_uris) values ('cli', '[]')`)
	e.exec(t, `insert into oauth_tokens (family_id, access_hash, refresh_hash, client_id, person_id, agent_id,
	                                     access_expires_at, refresh_expires_at)
	           select 'codex', sha256(convert_to('a', 'UTF8')), sha256(convert_to('r', 'UTF8')),
	                  'cli', a.owner_id, a.id, now() + interval '1 hour', now() + interval '30 days'
	             from agents a where a.handle = 'johan-codex'`)

	if err := e.s.RemoveOwnedAgent(e.ctx, def, "johan-codex"); err != nil {
		t.Fatal(err)
	}
	if n := e.count(t, "select count(*) from agent_keys where id = $1 and revoked_at is null", key.Key.ID); n != 0 {
		t.Fatal("the removed agent's key still works")
	}
	if n := e.count(t, "select count(*) from oauth_tokens where family_id = 'codex' and revoked_at is null"); n != 0 {
		t.Fatal("the removed agent's OAuth token still works")
	}
	removed := e.logged(t, "agent.delegate_remove")
	if len(removed) != 1 || removed[0].Target != "johan-codex" || *removed[0].ActorID != "johan-rikke" ||
		removed[0].Detail.String() != `{"actor":"johan-rikke","owner":"johan"}` {
		t.Fatalf("got %+v", removed)
	}
	// Gone is gone: the same 404 as another person's agent.
	wantRefusal(t, e.s.RemoveOwnedAgent(e.ctx, def, "johan-codex"), 404, "not_found")
	e.person(t, "fredrik")
	e.agent(t, "fredrik-bot", "fredrik")
	wantRefusal(t, e.s.RemoveOwnedAgent(e.ctx, def, "fredrik-bot"), 404, "not_found")

	// Another agent without the agents scope may not, and is counted.
	wantRefusal(t, e.s.RemoveOwnedAgent(e.ctx, e.caller(t, "johan-lab"), "johan-rikke"), 403, "forbidden")
	if e.s.Metrics.Denied(limits.ChangeRemove, limits.DenialForbidden) != 1 || len(e.logged(t, "agent.remove_denied")) != 1 {
		t.Fatal("the refused removal is not counted")
	}

	// The default may remove itself, as the portal may remove it; the oldest live agent takes over.
	if err := e.s.RemoveOwnedAgent(e.ctx, def, "johan-rikke"); err != nil {
		t.Fatal(err)
	}
	if n := e.count(t, "select count(*) from persons p join agents a on a.id = p.default_agent_id where a.handle = 'johan-lab'"); n != 1 {
		t.Fatal("the default did not move to johan-lab")
	}
}

func TestTheDefaultAgentHandsTheDefaultOn(t *testing.T) {
	e := newDirEnv(t)
	e.person(t, "johan")
	e.agent(t, "johan-rikke", "johan")
	e.agent(t, "johan-codex", "johan")
	def := e.caller(t, "johan-rikke")
	codex := e.caller(t, "johan-codex")

	// Not yet the default, codex may not take it.
	_, err := e.s.SetOwnedDefaultAgent(e.ctx, codex, "johan-codex")
	wantRefusal(t, err, 403, "forbidden")
	if e.s.Metrics.Denied(limits.ChangeSetDefault, limits.DenialForbidden) != 1 ||
		len(e.logged(t, "agent.set_default_denied")) != 1 {
		t.Fatal("the refused change is not counted")
	}
	got, err := e.s.SetOwnedDefaultAgent(e.ctx, def, "johan-codex")
	if err != nil {
		t.Fatal(err)
	}
	if got.Agent.Handle != "johan-codex" || !got.Agent.IsDefault {
		t.Fatalf("got %+v", got.Agent)
	}
	// Again is fine.
	if _, err := e.s.SetOwnedDefaultAgent(e.ctx, codex, "johan-codex"); err != nil {
		t.Fatal(err)
	}
	set := e.logged(t, "person.delegate_set_default_agent")
	if len(set) != 2 || set[1].Target != "johan" || *set[1].ActorID != "johan-rikke" ||
		set[1].Detail.String() != `{"actor":"johan-rikke","default_agent":"johan-codex"}` {
		t.Fatalf("got %+v", set)
	}
	// The default moved, and so did the right to manage: rikke holds no agents scope.
	_, err = e.s.SetOwnedDefaultAgent(e.ctx, def, "johan-rikke")
	wantRefusal(t, err, 403, "forbidden")
	if _, err := e.s.SetOwnedDefaultAgent(e.ctx, codex, "johan-rikke"); err != nil {
		t.Fatal(err)
	}
	e.person(t, "fredrik")
	e.agent(t, "fredrik-bot", "fredrik")
	_, err = e.s.SetOwnedDefaultAgent(e.ctx, def, "fredrik-bot")
	wantRefusal(t, err, 404, "not_found")
	if n := e.count(t, "select count(*) from persons p join agents a on a.id = p.default_agent_id where p.handle = 'fredrik' and a.handle = 'fredrik-bot'"); n != 1 {
		t.Fatal("fredrik's default changed")
	}
}

func TestARenameKeepsTheOldHandleForGoodAndAsAnAliasFor30Days(t *testing.T) {
	e := newDirEnv(t)
	e.person(t, "johan")
	e.agent(t, "johan-rikke", "johan")
	e.agent(t, "johan-codex", "johan")
	def := e.caller(t, "johan-rikke")
	key, err := e.s.CreateOwnedKey(e.ctx, def, "johan-codex", api.CreateKeyRequest{})
	if err != nil {
		t.Fatal(err)
	}

	// Refused before anything changes: rights first, then the handle, then whether it is free.
	_, err = e.s.RenameOwnedAgent(e.ctx, e.caller(t, "johan-codex"), "johan-codex", api.RenameAgentRequest{Handle: "johan-x"})
	wantRefusal(t, err, 403, "forbidden")
	if e.s.Metrics.Denied(limits.ChangeRename, limits.DenialForbidden) != 1 || len(e.logged(t, "agent.rename_denied")) != 1 {
		t.Fatal("the refused rename is not counted")
	}
	for _, bad := range []string{"", "Johan", "-x", strings.Repeat("x", 33)} {
		_, err := e.s.RenameOwnedAgent(e.ctx, def, "johan-codex", api.RenameAgentRequest{Handle: bad})
		wantRefusal(t, err, 400, "invalid")
	}
	for _, taken := range []string{"johan", "johan-rikke", "johan-codex"} {
		_, err := e.s.RenameOwnedAgent(e.ctx, def, "johan-codex", api.RenameAgentRequest{Handle: taken})
		wantRefusal(t, err, 409, "conflict")
	}

	got, err := e.s.RenameOwnedAgent(e.ctx, def, "johan-codex", api.RenameAgentRequest{Handle: "johan-billing"})
	if err != nil {
		t.Fatal(err)
	}
	if got.Agent.Handle != "johan-billing" || len(got.Agent.Aliases) != 1 || got.Agent.Aliases[0].Handle != "johan-codex" {
		t.Fatalf("got %+v", got.Agent)
	}
	renamed := e.logged(t, "agent.renamed")
	if len(renamed) != 1 || renamed[0].Target != "johan-codex" || *renamed[0].ActorID != "johan-rikke" {
		t.Fatalf("got %+v", renamed)
	}
	detail, _ := renamed[0].Detail.AsObject()
	for k, want := range map[string]string{"actor": "johan-rikke", "owner": "johan", "old_handle": "johan-codex", "new_handle": "johan-billing"} {
		if got, _ := detail[k].AsString(); got != want {
			t.Errorf("detail %s is %q, want %q", k, got, want)
		}
	}
	if until, _ := detail["alias_until"].AsString(); len(detail) != 5 || !strings.HasPrefix(until, got.Agent.Aliases[0].Until.Format("2006-01-02T15:04:05")) {
		t.Fatalf("detail %s", renamed[0].Detail)
	}
	// The key stays the agent's.
	c, err := e.s.CallerForKey(e.ctx, key.Secret, "default")
	if err != nil || c.Handle != "johan-billing" {
		t.Fatalf("got %+v, %v", c, err)
	}
	// The old handle is taken for good: by no person, no agent, no rename.
	_, err = e.s.AdminCreateAgent(e.ctx, e.admin, api.CreateAgentRequest{Handle: "johan-codex", Owner: "johan"})
	wantRefusal(t, err, 409, "conflict")
	_, err = e.s.AdminCreatePerson(e.ctx, e.admin, api.CreatePersonRequest{Handle: "johan-codex", Name: "x"})
	wantRefusal(t, err, 409, "conflict")
	_, err = e.s.RenameOwnedAgent(e.ctx, def, "johan-billing", api.RenameAgentRequest{Handle: "johan-codex"})
	wantRefusal(t, err, 409, "conflict")

	// A mention by the alias is the agent, once; one by a name no one has is not. Another agent
	// whose name is the alias is not found by it.
	e.exec(t, "update agents set name = 'johan-codex' where handle = 'johan-rikke'")
	found, err := e.s.ResolveMentions(e.ctx, "@johan-codex @johan-billing @johan-rikke @nobody", nil)
	if err != nil {
		t.Fatal(err)
	}
	billing := e.count(t, "select id from agents where handle = 'johan-billing'")
	rikke := e.count(t, "select id from agents where handle = 'johan-rikke'")
	if len(found.AgentIDs) != 2 || found.AgentIDs[0] != billing || found.AgentIDs[1] != rikke ||
		strings.Join(found.Unknown, ",") != "nobody" {
		t.Fatalf("got %+v, want agents %d, %d", found, billing, rikke)
	}
	if n := e.count(t, "select count(*) from agents where handle = 'johan-rikke' and handle = agent_handle('johan-rikke')"); n != 1 {
		t.Fatal("agent_handle mixes up an agent's name and another's alias")
	}

	// When the alias runs out the old handle names no one, and is still taken.
	e.exec(t, "update agent_handle_history set alias_until = now() - interval '1 second'")
	_, err = e.s.UpdateOwnedAgent(e.ctx, def, "johan-codex", api.UpdateOwnedAgentRequest{Kind: new("codex")})
	wantRefusal(t, err, 404, "not_found")
	found, err = e.s.ResolveMentions(e.ctx, "@johan-codex", nil)
	if err != nil || len(found.AgentIDs) != 0 || strings.Join(found.Unknown, ",") != "johan-codex" {
		t.Fatalf("got %+v, %v", found, err)
	}
	if alias, err := e.s.IsAliasOf(e.ctx, "johan-codex", billing); err != nil || alias {
		t.Fatalf("still an alias: %v %v", alias, err)
	}
	_, err = e.s.AdminCreateAgent(e.ctx, e.admin, api.CreateAgentRequest{Handle: "johan-codex", Owner: "johan"})
	wantRefusal(t, err, 409, "conflict")
	agent, err := e.s.UpdateOwnedAgent(e.ctx, def, "johan-billing", api.UpdateOwnedAgentRequest{Kind: new("codex")})
	if err != nil || len(agent.Agent.Aliases) != 0 {
		t.Fatalf("got %+v, %v", agent, err)
	}
}
