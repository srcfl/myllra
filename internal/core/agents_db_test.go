package core_test

import (
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/core"
	"github.com/srcfl/myllra/internal/jsonx"
	"github.com/srcfl/myllra/internal/limits"
)

// Ports of tests/agents.rs at the level of core: a person's default agent onboarding named
// agents for that same person.

func optional[T any](v T) *T { return &v }

func TestTheDefaultAgentCreatesListsDescribesAndManagesKeys(t *testing.T) {
	defer skipUntilPorted(t)
	e := newDirEnv(t)
	e.person(t, "johan")
	e.agent(t, "johan-robot", "johan")
	def := e.caller(t, "johan-robot")

	made, err := e.s.CreateOwnedAgent(e.ctx, def, api.CreateOwnedAgentRequest{
		Handle:      "johan-codex",
		Name:        optional(" Johan Codex "),
		Kind:        optional("codex"),
		Description: optional("Billing and invoices"),
		Scopes:      &[]string{"read", "write", "read"},
		Label:       optional("onboarding"),
		IsDefault:   optional(false),
	})
	if err != nil {
		t.Fatal(err)
	}
	a := made.Agent
	if a.Handle != "johan-codex" || a.Name != "Johan Codex" || a.Kind != "codex" || a.Owner != "johan" ||
		a.IsDefault || a.Description != "Billing and invoices" || strings.Join(a.Scopes, ",") != "read,write" ||
		a.Sessions == nil {
		t.Fatalf("got %+v", a)
	}
	if made.Key.Agent != "johan-codex" || made.Key.Label != "onboarding" ||
		!strings.HasPrefix(made.Secret, "myllra_sk_") || made.Secret[:len(made.Key.Prefix)] != made.Key.Prefix {
		t.Fatalf("got %+v", made.Key)
	}

	listed, err := e.s.Agents(e.ctx, def)
	if err != nil {
		t.Fatal(err)
	}
	var handles []string
	for _, a := range listed.Agents {
		handles = append(handles, a.Handle)
	}
	if strings.Join(handles, ",") != "johan-codex,johan-robot" {
		t.Fatalf("got %v", handles)
	}

	updated, err := e.s.UpdateAgentDescription(e.ctx, def, "johan-codex", api.UpdateAgentProfileRequest{Description: " Invoices only "})
	if err != nil {
		t.Fatal(err)
	}
	if updated.Agent.Description != "Invoices only" || updated.Agent.IsDefault {
		t.Fatalf("got %+v", updated.Agent)
	}

	spare, err := e.s.CreateOwnedKey(e.ctx, def, "johan-codex", api.CreateKeyRequest{Label: optional("spare")})
	if err != nil {
		t.Fatal(err)
	}
	if spare.Secret == nil || *spare.Secret == made.Secret || spare.Key.Agent != "johan-codex" {
		t.Fatalf("got %+v", spare)
	}
	keys, err := e.s.OwnedKeys(e.ctx, def, "johan-codex")
	if err != nil || len(keys.Keys) != 2 {
		t.Fatalf("got %+v, %v", keys, err)
	}
	for range 2 { // Revoking again is fine.
		if err := e.s.RevokeOwnedKey(e.ctx, def, "johan-codex", spare.Key.ID); err != nil {
			t.Fatal(err)
		}
	}
	if n := e.count(t, "select count(*) from agent_keys where id = $1 and revoked_at is not null", spare.Key.ID); n != 1 {
		t.Fatal("the spare key is not revoked")
	}

	for _, action := range []string{"agent.delegate_create", "agent.delegate_description", "key.delegate_create", "key.delegate_revoke"} {
		logged := e.logged(t, action)
		if len(logged) == 0 || *logged[0].ActorID != "johan-robot" || logged[0].ActorType != core.ActorAgent {
			t.Fatalf("%s: got %+v", action, logged)
		}
	}
	created := e.logged(t, "agent.delegate_create")[0]
	want := fmt.Sprintf(`{"actor":"johan-robot","description":"Billing and invoices","key_id":%d,"kind":"codex",`+
		`"label":"onboarding","owner":"johan","prefix":"%s","scopes":["read","write"]}`, made.Key.ID, made.Key.Prefix)
	if created.Target != "johan-codex" || created.Detail.String() != want {
		t.Fatalf("got %s", created.Detail.String())
	}
	// A minted key's short prefix is logged, never the key.
	for _, secret := range []string{made.Secret, *spare.Secret} {
		if n := e.count(t, "select count(*) from audit_log where strpos(detail::text, $1) > 0", secret); n != 0 {
			t.Fatal("the audit log holds a key")
		}
	}
}

func TestOmittedScopesCopyOrdinaryOnesAndTheKeyIsDelegated(t *testing.T) {
	defer skipUntilPorted(t)
	e := newDirEnv(t)
	e.person(t, "johan")
	e.agent(t, "johan-robot", "johan")
	made, err := e.s.CreateOwnedAgent(e.ctx, e.caller(t, "johan-robot"), api.CreateOwnedAgentRequest{
		Handle: "johan-lab", Kind: optional(" lab "), Description: optional("Bench logs")})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(made.Agent.Scopes, ",") != "read,write,hooks,channels" || made.Agent.IsDefault ||
		made.Agent.Name != "johan-lab" || made.Agent.Kind != "lab" || made.Key.Label != "delegated" {
		t.Fatalf("got %+v", made)
	}
}

func TestANonDefaultAgentIsForbiddenAndDoesNotBurnTheBudget(t *testing.T) {
	defer skipUntilPorted(t)
	e := newDirEnv(t)
	e.person(t, "johan")
	e.agent(t, "johan-robot", "johan")
	e.agent(t, "johan-lab", "johan")
	other := e.caller(t, "johan-lab")
	for range 12 {
		_, err := e.s.CreateOwnedAgent(e.ctx, other, api.CreateOwnedAgentRequest{Handle: "johan-x"})
		if wantRefusal(t, err, 403, "forbidden").Message !=
			`Only this person's default agent, or an agent with the "agents" scope, may manage that person's agents.` {
			t.Fatalf("got %v", err)
		}
	}
	_, err := e.s.Agents(e.ctx, other)
	wantRefusal(t, err, 403, "forbidden")
	_, err = e.s.UpdateAgentDescription(e.ctx, other, "johan-robot", api.UpdateAgentProfileRequest{Description: "nope"})
	wantRefusal(t, err, 403, "forbidden")
	_, err = e.s.CreateOwnedKey(e.ctx, other, "johan-robot", api.CreateKeyRequest{})
	wantRefusal(t, err, 403, "forbidden")
	_, err = e.s.OwnedKeys(e.ctx, other, "johan-robot")
	wantRefusal(t, err, 403, "forbidden")
	wantRefusal(t, e.s.RevokeOwnedKey(e.ctx, other, "johan-robot", 1), 403, "forbidden")

	// The forbidden calls did not spend the person's budget.
	if _, err := e.s.CreateOwnedAgent(e.ctx, e.caller(t, "johan-robot"), api.CreateOwnedAgentRequest{Handle: "johan-codex"}); err != nil {
		t.Fatal(err)
	}
}

func TestAnotherPersonsAgentsAreNotFoundAndHandlesCollide(t *testing.T) {
	defer skipUntilPorted(t)
	e := newDirEnv(t)
	e.person(t, "johan")
	e.person(t, "fredrik")
	e.agent(t, "johan-robot", "johan")
	e.agent(t, "fredrik-bot", "fredrik")
	if _, err := e.s.AdminCreateKey(e.ctx, e.admin, "fredrik-bot", api.CreateKeyRequest{}); err != nil {
		t.Fatal(err)
	}
	keyID := e.count(t, "select k.id from agent_keys k join agents a on a.id = k.agent_id where a.handle = 'fredrik-bot'")
	johan := e.caller(t, "johan-robot")

	_, err := e.s.UpdateAgentDescription(e.ctx, johan, "fredrik-bot", api.UpdateAgentProfileRequest{Description: "stolen"})
	if wantRefusal(t, err, 404, "not_found").Message != `No live agent named "fredrik-bot" belongs to you.` {
		t.Fatalf("got %v", err)
	}
	_, err = e.s.CreateOwnedKey(e.ctx, johan, "fredrik-bot", api.CreateKeyRequest{})
	wantRefusal(t, err, 404, "not_found")
	_, err = e.s.OwnedKeys(e.ctx, johan, "fredrik-bot")
	wantRefusal(t, err, 404, "not_found")
	err = e.s.RevokeOwnedKey(e.ctx, johan, "fredrik-bot", keyID)
	if wantRefusal(t, err, 404, "not_found").Message != fmt.Sprintf(`No key %d belongs to your agent "fredrik-bot".`, keyID) {
		t.Fatalf("got %v", err)
	}
	wantRefusal(t, e.s.RevokeOwnedKey(e.ctx, johan, "johan-robot", keyID), 404, "not_found")
	for _, handle := range []string{"fredrik-bot", "fredrik", "johan-robot"} {
		_, err := e.s.CreateOwnedAgent(e.ctx, johan, api.CreateOwnedAgentRequest{Handle: handle})
		wantRefusal(t, err, 409, "conflict")
	}
	if n := e.count(t, "select count(*) from agent_keys where revoked_at is not null"); n != 0 {
		t.Fatal("another person's key was revoked")
	}
	if n := e.count(t, "select count(*) from agents a join persons p on p.id = a.owner_id where a.handle = 'fredrik-bot' and p.handle = 'fredrik'"); n != 1 {
		t.Fatal("fredrik-bot changed hands")
	}
}

func TestScopesCannotBeEscalatedAndTheAgentsScopeIsExplicit(t *testing.T) {
	defer skipUntilPorted(t)
	e := newDirEnv(t)
	e.person(t, "johan")
	e.agent(t, "johan-robot", "johan")
	e.agent(t, "johan-lab", "johan")
	if err := e.s.AdminSetScopes(e.ctx, e.admin, "johan-robot", api.SetScopesRequest{Scopes: []string{"read", "write"}}); err != nil {
		t.Fatal(err)
	}
	def := e.caller(t, "johan-robot")
	_, err := e.s.CreateOwnedAgent(e.ctx, def, api.CreateOwnedAgentRequest{Handle: "johan-hooks", Scopes: &[]string{"read", "hooks"}})
	wantRefusal(t, err, 403, "forbidden")
	_, err = e.s.CreateOwnedAgent(e.ctx, def, api.CreateOwnedAgentRequest{Handle: "johan-mgr", Scopes: &[]string{"read", "agents"}})
	wantRefusal(t, err, 403, "forbidden")
	_, err = e.s.CreateOwnedAgent(e.ctx, def, api.CreateOwnedAgentRequest{Handle: "johan-nope", Scopes: &[]string{"admin"}})
	wantRefusal(t, err, 400, "invalid")
	narrow, err := e.s.CreateOwnedAgent(e.ctx, def, api.CreateOwnedAgentRequest{Handle: "johan-narrow"})
	if err != nil || strings.Join(narrow.Agent.Scopes, ",") != "read,write" {
		t.Fatalf("got %+v, %v", narrow.Agent, err)
	}

	if err := e.s.AdminSetScopes(e.ctx, e.admin, "johan-lab", api.SetScopesRequest{Scopes: []string{"read", "agents"}}); err != nil {
		t.Fatal(err)
	}
	specialist := e.caller(t, "johan-lab")
	helper, err := e.s.CreateOwnedAgent(e.ctx, specialist, api.CreateOwnedAgentRequest{Handle: "johan-helper"})
	if err != nil || strings.Join(helper.Agent.Scopes, ",") != "read" || helper.Agent.IsDefault {
		t.Fatalf("got %+v, %v", helper.Agent, err)
	}
	manager, err := e.s.CreateOwnedAgent(e.ctx, specialist, api.CreateOwnedAgentRequest{
		Handle: "johan-manager", Scopes: &[]string{"agents", "read", "agents"}})
	if err != nil || strings.Join(manager.Agent.Scopes, ",") != "agents,read" {
		t.Fatalf("got %+v, %v", manager.Agent, err)
	}
	if n := e.count(t, "select count(*) from persons p join agents a on a.id = p.default_agent_id where a.handle = 'johan-robot'"); n != 1 {
		t.Fatal("the default moved")
	}
}

func TestBadHandlesDefaultsAndSecretsAreRefused(t *testing.T) {
	defer skipUntilPorted(t)
	e := newDirEnv(t)
	e.person(t, "johan")
	e.agent(t, "johan-robot", "johan")
	def := e.caller(t, "johan-robot")
	for _, handle := range []string{"", "Johan", "-ab", "has space", strings.Repeat("a", 33)} {
		_, err := e.s.CreateOwnedAgent(e.ctx, def, api.CreateOwnedAgentRequest{Handle: handle})
		wantRefusal(t, err, 400, "invalid")
	}
	_, err := e.s.CreateOwnedAgent(e.ctx, def, api.CreateOwnedAgentRequest{Handle: "johan-codex", IsDefault: optional(true)})
	if wantRefusal(t, err, 400, "invalid").Message != "This route never changes who is default. Leave is_default out, or send false." {
		t.Fatalf("got %v", err)
	}
	_, err = e.s.CreateOwnedAgent(e.ctx, def, api.CreateOwnedAgentRequest{Handle: "johan-long", Description: optional(strings.Repeat("x", 501))})
	wantRefusal(t, err, 400, "invalid")
	_, err = e.s.CreateOwnedAgent(e.ctx, def, api.CreateOwnedAgentRequest{Handle: "johan-leak",
		Description: optional("leak myllra_sk_" + strings.Repeat("a", 20))})
	wantRefusal(t, err, 422, "secret_in_text")
	_, err = e.s.UpdateAgentDescription(e.ctx, def, "johan-robot", api.UpdateAgentProfileRequest{Description: strings.Repeat("x", 501)})
	wantRefusal(t, err, 400, "invalid")
	if n := e.count(t, "select count(*) from agents"); n != 1 {
		t.Fatalf("agents: %d", n)
	}
	// None of those spent the budget: ten changes still pass.
	for range 10 {
		if _, err := e.s.UpdateAgentDescription(e.ctx, def, "johan-robot", api.UpdateAgentProfileRequest{Description: "watch"}); err != nil {
			t.Fatal(err)
		}
	}
}

func TestTheEleventhChangeInAMinuteIsLimitedAndAuditedOncePerPerson(t *testing.T) {
	defer skipUntilPorted(t)
	e := newDirEnv(t)
	e.person(t, "johan")
	e.agent(t, "johan-robot", "johan")
	def := e.caller(t, "johan-robot")
	for range 10 {
		if _, err := e.s.UpdateAgentDescription(e.ctx, def, "johan-robot", api.UpdateAgentProfileRequest{Description: "watch"}); err != nil {
			t.Fatal(err)
		}
	}
	keysBefore := e.count(t, "select count(*) from agent_keys")
	for range 3 {
		_, err := e.s.UpdateAgentDescription(e.ctx, def, "johan-robot", api.UpdateAgentProfileRequest{Description: "again"})
		if limited := wantRefusal(t, err, 429, "rate_limited"); limited.RetryAfter == nil {
			t.Fatal("no Retry-After")
		}
	}
	_, err := e.s.CreateOwnedKey(e.ctx, def, "johan-robot", api.CreateKeyRequest{})
	wantRefusal(t, err, 429, "rate_limited")

	if n := e.s.Metrics.Denied(limits.ChangeDescribe, limits.DenialRateLimited); n != 3 {
		t.Fatalf("describe rate_limited: %d", n)
	}
	if n := e.s.Metrics.Denied(limits.ChangeMintKey, limits.DenialRateLimited); n != 1 {
		t.Fatalf("mint_key rate_limited: %d", n)
	}
	described := e.logged(t, "agent.describe_denied")
	if len(described) != 1 || *described[0].ActorID != "johan-robot" || described[0].Target != "johan-robot" {
		t.Fatalf("got %+v", described)
	}
	d := described[0].Detail
	if d.Get("reason").String() != `"rate_limited"` || d.Get("owner").String() != `"johan"` || d.Get("held_back").String() != "0" {
		t.Fatalf("got %s", d)
	}
	if retry, ok := d.Get("retry_after").AsU64(); !ok || retry < 1 {
		t.Fatalf("got %s", d)
	}
	if n := len(e.logged(t, "key.create_denied")); n != 0 {
		t.Fatalf("key.create_denied: %d", n)
	}
	if n := e.count(t, "select count(*) from agent_keys"); n != keysBefore {
		t.Fatal("a refused try made a key")
	}
	if c := e.caller(t, "johan-robot"); c.Handle == "" {
		t.Fatal("no caller")
	}
	if n := e.count(t, "select count(*) from agents where description = 'watch'"); n != 1 {
		t.Fatal("a refused try changed the description")
	}
}

func TestAForbiddenChangeIsAuditedOnceAMinuteAndCountedEveryTime(t *testing.T) {
	defer skipUntilPorted(t)
	e := newDirEnv(t)
	e.person(t, "johan")
	e.agent(t, "johan-robot", "johan")
	e.agent(t, "johan-lab", "johan")
	e.person(t, "maria")
	e.agent(t, "maria-main", "maria")
	e.agent(t, "maria-stray", "maria")
	other, stray := e.caller(t, "johan-lab"), e.caller(t, "maria-stray")
	agentsBefore := e.count(t, "select count(*) from agents")

	for range 12 {
		_, err := e.s.CreateOwnedAgent(e.ctx, other, api.CreateOwnedAgentRequest{Handle: "johan-x"})
		wantRefusal(t, err, 403, "forbidden")
	}
	for range 3 {
		_, err := e.s.CreateOwnedKey(e.ctx, other, "johan-robot", api.CreateKeyRequest{Label: optional("mine now")})
		wantRefusal(t, err, 403, "forbidden")
	}
	wantRefusal(t, e.s.RevokeOwnedKey(e.ctx, other, "johan-robot", 1), 403, "forbidden")
	_, err := e.s.UpdateAgentDescription(e.ctx, other, "johan-robot", api.UpdateAgentProfileRequest{Description: "taken over"})
	wantRefusal(t, err, 403, "forbidden")
	// What is no handle never reaches the log as it was sent.
	_, err = e.s.CreateOwnedAgent(e.ctx, stray, api.CreateOwnedAgentRequest{Handle: "Not <a> handle"})
	wantRefusal(t, err, 403, "forbidden")

	created := e.logged(t, "agent.create_denied")
	if len(created) != 2 {
		t.Fatalf("got %+v", created)
	}
	byStray, byLab := created[0], created[1]
	if *byLab.ActorID != "johan-lab" || byLab.ActorType != core.ActorAgent || byLab.Target != "johan-x" ||
		byLab.Detail.String() != `{"held_back":0,"owner":"johan","reason":"not_manager"}` {
		t.Fatalf("got %+v", byLab)
	}
	if *byStray.ActorID != "maria-stray" || byStray.Target != "-" || byStray.Detail.Get("owner").String() != `"maria"` {
		t.Fatalf("got %+v", byStray)
	}
	minted := e.logged(t, "key.create_denied")
	if len(minted) != 1 || minted[0].Target != "johan-robot" || *minted[0].ActorID != "johan-lab" {
		t.Fatalf("got %+v", minted)
	}
	if n := len(e.logged(t, "key.revoke_denied")); n != 1 {
		t.Fatalf("key.revoke_denied: %d", n)
	}
	if n := len(e.logged(t, "agent.describe_denied")); n != 1 {
		t.Fatalf("agent.describe_denied: %d", n)
	}
	for _, c := range []struct {
		change limits.AgentChange
		want   uint64
	}{{limits.ChangeCreate, 13}, {limits.ChangeMintKey, 3}, {limits.ChangeRevokeKey, 1}, {limits.ChangeDescribe, 1}} {
		if n := e.s.Metrics.Denied(c.change, limits.DenialForbidden); n != c.want {
			t.Fatalf("%s forbidden: %d, want %d", c.change.Label(), n, c.want)
		}
	}
	if n := e.s.Metrics.Denied(limits.ChangeCreate, limits.DenialRateLimited); n != 0 {
		t.Fatalf("create rate_limited: %d", n)
	}
	if n := e.count(t, "select count(*) from agents"); n != agentsBefore {
		t.Fatal("a refused try made an agent")
	}
	metrics := e.s.AdminMetrics(e.admin)
	if !strings.Contains(metrics, `myllra_agent_mgmt_denied_total{action="create",reason="forbidden"} 13`+"\n") {
		t.Fatalf("got %s", metrics)
	}
	if !e.verify(t).OK {
		t.Fatal("the chain broke")
	}
}

func TestAskingForAScopeOneLacksIsARefusedChange(t *testing.T) {
	defer skipUntilPorted(t)
	e := newDirEnv(t)
	e.person(t, "johan")
	e.agent(t, "johan-robot", "johan")
	_, err := e.s.CreateOwnedAgent(e.ctx, e.caller(t, "johan-robot"), api.CreateOwnedAgentRequest{
		Handle: "johan-boss", Scopes: &[]string{"read", "agents"}})
	wantRefusal(t, err, 403, "forbidden")
	created := e.logged(t, "agent.create_denied")
	if len(created) != 1 || *created[0].ActorID != "johan-robot" || created[0].Target != "johan-boss" ||
		created[0].Detail.Get("reason").String() != `"scope_not_held"` {
		t.Fatalf("got %+v", created)
	}
	if n := e.s.Metrics.Denied(limits.ChangeCreate, limits.DenialForbidden); n != 1 {
		t.Fatalf("create forbidden: %d", n)
	}
}

func TestManyAgentsOfOnePersonCostTheLogOneEntryAMinutePerChange(t *testing.T) {
	defer skipUntilPorted(t)
	e := newDirEnv(t)
	e.person(t, "johan")
	e.agent(t, "johan-robot", "johan")
	var bots []*core.Caller
	for i := range 5 {
		handle := fmt.Sprintf("johan-bot%d", i)
		e.agent(t, handle, "johan")
		bots = append(bots, e.caller(t, handle))
	}
	for _, bot := range bots {
		for range 2 {
			_, err := e.s.CreateOwnedKey(e.ctx, bot, "johan-robot", api.CreateKeyRequest{})
			wantRefusal(t, err, 403, "forbidden")
		}
	}
	if n := e.s.Metrics.Denied(limits.ChangeMintKey, limits.DenialForbidden); n != 10 {
		t.Fatalf("mint_key forbidden: %d", n)
	}
	minted := e.logged(t, "key.create_denied")
	if len(minted) != 1 || *minted[0].ActorID != "johan-bot0" || minted[0].Detail.Get("held_back").String() != "0" {
		t.Fatalf("got %+v", minted)
	}
	wantRefusal(t, e.s.RevokeOwnedKey(e.ctx, bots[3], "johan-robot", 1), 403, "forbidden")
	revoked := e.logged(t, "key.revoke_denied")
	if len(revoked) != 1 || *revoked[0].ActorID != "johan-bot3" {
		t.Fatalf("got %+v", revoked)
	}
}

func TestAnOwnedKeyRunsOutWithItsAgent(t *testing.T) {
	defer skipUntilPorted(t)
	e := newDirEnv(t)
	e.person(t, "johan")
	e.agent(t, "johan-robot", "johan")
	def := e.caller(t, "johan-robot")
	later := e.s.Now().Add(time.Hour).Truncate(time.Microsecond)
	if _, err := e.s.CreateOwnedAgent(e.ctx, def, api.CreateOwnedAgentRequest{Handle: "johan-temp", ExpiresAt: &later}); err != nil {
		t.Fatal(err)
	}
	key, err := e.s.CreateOwnedKey(e.ctx, def, "johan-temp", api.CreateKeyRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if key.Key.ExpiresAt == nil || !key.Key.ExpiresAt.Equal(later) {
		t.Fatalf("got %v, want %v", key.Key.ExpiresAt, later)
	}
	if got := e.logged(t, "key.delegate_create")[0].Detail.Get("expires_at").String(); got != `"`+jsonx.FormatTime(later)+`"` {
		t.Fatalf("expires_at logged as %s", got)
	}
	tooLate := later.Add(time.Minute)
	_, err = e.s.CreateOwnedKey(e.ctx, def, "johan-temp", api.CreateKeyRequest{ExpiresAt: &tooLate})
	if wantRefusal(t, err, 400, "invalid").Message != "Key expires_at cannot exceed the agent's expires_at." {
		t.Fatalf("got %v", err)
	}
}

// Persons and agents share one namespace under the handles lock: of many writers that want one
// handle at once, one gets it and the others a 409, never a 500.
func TestManyCreatesOfOneHandleAtOnceMakeOneHolder(t *testing.T) {
	defer skipUntilPorted(t)
	e := newDirEnv(t)
	e.person(t, "johan")
	e.agent(t, "johan-robot", "johan")
	def := e.caller(t, "johan-robot")
	errs := make(chan error, 6)
	var wg sync.WaitGroup
	for i := range 6 {
		wg.Go(func() {
			var err error
			switch i % 3 {
			case 0:
				_, err = e.s.CreateOwnedAgent(e.ctx, def, api.CreateOwnedAgentRequest{Handle: "johan-twin"})
			case 1:
				_, err = e.s.AdminCreateAgent(e.ctx, e.admin, api.CreateAgentRequest{Handle: "johan-twin", Owner: "johan"})
			default:
				_, err = e.s.AdminCreatePerson(e.ctx, e.admin, api.CreatePersonRequest{Handle: "johan-twin", Name: "Twin"})
			}
			errs <- err
		})
	}
	wg.Wait()
	close(errs)
	made := 0
	for err := range errs {
		if err == nil {
			made++
			continue
		}
		wantRefusal(t, err, 409, "conflict")
	}
	if made != 1 {
		t.Fatalf("%d writers took the handle", made)
	}
	if n := e.count(t, `select (select count(*) from agents where handle = 'johan-twin')
	                          + (select count(*) from persons where handle = 'johan-twin')`); n != 1 {
		t.Fatalf("%d holders of the handle", n)
	}
}
