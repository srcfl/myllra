// Package agents is tests/agents.rs: a person's default agent onboarding named agents for that
// same person.
package agents

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/jsonx"
	"github.com/srcfl/myllra/internal/testkit"
)

func TestMain(m *testing.M) { testkit.Main(m) }

// johan makes the person johan with his default agent johan-robot, the first he has, and gives
// it as a client.
func johan(t *testing.T, srv *testkit.Server) *testkit.API {
	t.Helper()
	srv.CreatePerson(t, "johan")
	return srv.NewAgent(t, "johan-robot", "johan")
}

// mcpCall calls an MCP tool and gives the call's result.
func mcpCall(t *testing.T, a *testkit.API, name string, arguments map[string]any) jsonx.Value {
	t.Helper()
	return a.Post(t, "/mcp", map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params":  map[string]any{"name": name, "arguments": arguments},
	}).Expect(t, http.StatusOK).Value(t).Get("result")
}

// expectToolError fails t unless the result is an error, or not one, as isError says.
func expectToolError(t *testing.T, result jsonx.Value, isError bool) {
	t.Helper()
	if got, ok := result.Get("isError").AsBool(); !ok || got != isError {
		t.Fatalf("isError is not %v: %s", isError, result)
	}
}

// str is the string at the end of the path of keys, or fails t.
func str(t *testing.T, v jsonx.Value, path ...string) string {
	t.Helper()
	for _, key := range path {
		v = v.Get(key)
	}
	s, ok := v.AsString()
	if !ok {
		t.Fatalf("no string at %v in %s", path, v)
	}
	return s
}

// handles are the handles in a list of agents.
func handles(t *testing.T, body jsonx.Value) []string {
	t.Helper()
	agents, ok := body.Get("agents").AsArray()
	if !ok {
		t.Fatalf("no agents in %s", body)
	}
	out := make([]string, len(agents))
	for i, a := range agents {
		out[i] = str(t, a, "handle")
	}
	return out
}

func me(t *testing.T, a *testkit.API) api.Me {
	t.Helper()
	var got api.Me
	a.Get(t, "me").Expect(t, http.StatusOK).JSON(t, &got)
	return got
}

// create makes an agent as a, expecting 201.
func create(t *testing.T, a *testkit.API, body map[string]any) api.CreatedOwnedAgentResponse {
	t.Helper()
	var got api.CreatedOwnedAgentResponse
	a.Post(t, "agents", body).Expect(t, http.StatusCreated).JSON(t, &got)
	return got
}

// count runs a select count(*) on the test database.
func count(t *testing.T, srv *testkit.Server, sql string) int64 {
	t.Helper()
	var n int64
	if err := srv.DB.Pool.QueryRow(context.Background(), sql).Scan(&n); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
	return n
}

// logged is the audit entries for action, newest first.
func logged(t *testing.T, srv *testkit.Server, action string) []api.AuditEntry {
	t.Helper()
	var log api.AuditResponse
	srv.Admin().Get(t, "admin/audit").Expect(t, http.StatusOK).JSON(t, &log)
	return slices.DeleteFunc(log.Entries, func(e api.AuditEntry) bool { return e.Action != action })
}

// deniedMetric is myllra_agent_mgmt_denied_total for one change and reason.
func deniedMetric(t *testing.T, srv *testkit.Server, action, reason string) uint64 {
	t.Helper()
	text := string(srv.Admin().Get(t, "admin/metrics").Expect(t, http.StatusOK).Body)
	series := fmt.Sprintf("myllra_agent_mgmt_denied_total{action=%q,reason=%q} ", action, reason)
	for line := range strings.Lines(text) {
		if value, ok := strings.CutPrefix(line, series); ok {
			n, err := strconv.ParseUint(strings.TrimSuffix(value, "\n"), 10, 64)
			if err != nil {
				t.Fatalf("%s: %v", line, err)
			}
			return n
		}
	}
	t.Fatalf("no %s in %s", series, text)
	return 0
}

// actorID is the entry's actor id, or "" when it has none.
func actorID(e api.AuditEntry) string {
	if e.ActorID == nil {
		return ""
	}
	return *e.ActorID
}

// byActor is the entry whose actor is the agent, and fails t when there is none.
func byActor(t *testing.T, entries []api.AuditEntry, agent string) api.AuditEntry {
	t.Helper()
	i := slices.IndexFunc(entries, func(e api.AuditEntry) bool { return actorID(e) == agent })
	if i < 0 {
		t.Fatalf("no entry by %s in %+v", agent, entries)
	}
	return entries[i]
}

// agents.rs the_default_agent_creates_lists_describes_and_manages_keys
func TestTheDefaultAgentCreatesListsDescribesAndManagesKeys(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	def := johan(t, srv)

	body := create(t, def, map[string]any{
		"handle":      "johan-codex",
		"name":        "Johan Codex",
		"kind":        "codex",
		"description": "Billing and invoices",
		"scopes":      []string{"read", "write", "read"},
		"label":       "onboarding",
		"owner":       "fredrik",
		"is_default":  false,
	})
	a := body.Agent
	if a.Handle != "johan-codex" || a.Name != "Johan Codex" || a.Kind != "codex" || a.Owner != "johan" ||
		a.IsDefault || a.Description != "Billing and invoices" || !slices.Equal(a.Scopes, []string{"read", "write"}) {
		t.Errorf("the agent: %+v", a)
	}
	if body.Key.Agent != "johan-codex" || body.Key.Label != "onboarding" {
		t.Errorf("the key: %+v", body.Key)
	}
	secret := body.Secret
	if !strings.HasPrefix(secret, api.AgentKeyPrefix) || !strings.HasPrefix(secret, body.Key.Prefix) {
		t.Errorf("a key with the prefix %s does not start so", body.Key.Prefix)
	}

	child := srv.Agent(secret)
	if m := me(t, child); m.Agent.Handle != "johan-codex" || m.Agent.IsDefault ||
		m.Owner.DefaultAgent == nil || *m.Owner.DefaultAgent != "johan-robot" {
		t.Errorf("me of the new agent: %+v", m)
	}

	if got := handles(t, def.Get(t, "agents").Expect(t, http.StatusOK).Value(t)); !slices.Equal(got, []string{"johan-codex", "johan-robot"}) {
		t.Errorf("listed %v", got)
	}

	updated := def.Patch(t, "agents/johan-codex", map[string]any{"description": "Invoices only"}).Expect(t, http.StatusOK).Value(t)
	if str(t, updated, "agent", "description") != "Invoices only" || updated.Get("agent").Get("is_default").String() != "false" {
		t.Errorf("updated: %s", updated)
	}

	minted := def.Post(t, "agents/johan-codex/keys", map[string]any{"label": "spare"}).Expect(t, http.StatusCreated).Value(t)
	spare := str(t, minted, "secret")
	spareID, ok := minted.Get("key").Get("id").AsI64()
	if !ok {
		t.Fatalf("no key id in %s", minted.Get("key"))
	}
	if !strings.HasPrefix(spare, api.AgentKeyPrefix) || spare == secret {
		t.Fatal("the spare is no new key")
	}

	keys := def.Get(t, "agents/johan-codex/keys").Expect(t, http.StatusOK).Value(t)
	if dumped := keys.String(); strings.Contains(dumped, secret) || strings.Contains(dumped, spare) {
		t.Error("the list of keys holds a key")
	}
	if list, _ := keys.Get("keys").AsArray(); len(list) != 2 {
		t.Errorf("%d keys", len(list))
	}

	revoke := fmt.Sprintf("agents/johan-codex/keys/%d", spareID)
	def.Delete(t, revoke).Expect(t, http.StatusNoContent)
	srv.Agent(spare).Get(t, "me").ExpectError(t, http.StatusUnauthorized, "unauthorized")
	child.Get(t, "me").Expect(t, http.StatusOK)
	// Revoking again is fine.
	def.Delete(t, revoke).Expect(t, http.StatusNoContent)

	text := srv.Admin().Get(t, "admin/audit").Expect(t, http.StatusOK).Value(t).String()
	for _, action := range []string{"agent.delegate_create", "agent.delegate_description", "key.delegate_create", "key.delegate_revoke"} {
		if !strings.Contains(text, action) {
			t.Errorf("%s missing from %s", action, text)
		}
	}
	if strings.Contains(text, secret) {
		t.Error("audit held the key")
	}
	if strings.Contains(text, spare) {
		t.Error("audit held the spare key")
	}
	if !strings.Contains(text, "johan-robot") || strings.Contains(text, `"owner":"fredrik"`) {
		t.Errorf("the audit: %s", text)
	}
}

// agents.rs omitted_scopes_copy_ordinary_ones_and_mcp_create_works
func TestOmittedScopesCopyOrdinaryOnesAndMCPCreateWorks(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	def := johan(t, srv)

	created := mcpCall(t, def, "agent", map[string]any{
		"action":      "create",
		"handle":      "johan-lab",
		"kind":        "lab",
		"description": "Bench logs",
	})
	expectToolError(t, created, false)
	structured := created.Get("structuredContent")
	secret := str(t, structured, "secret")
	if !strings.HasPrefix(secret, api.AgentKeyPrefix) {
		t.Error("no key in the result")
	}
	if got := structured.Get("agent").Get("scopes").String(); got != `["read","write","hooks","channels"]` {
		t.Errorf("scopes %s", got)
	}
	if got := structured.Get("agent").Get("is_default").String(); got != "false" {
		t.Errorf("is_default %s", got)
	}
	if got := str(t, structured, "key", "label"); got != "delegated" {
		t.Errorf("label %s", got)
	}
	content, _ := created.Get("content").AsArray()
	if len(content) == 0 || !strings.Contains(str(t, content[0], "text"), secret) {
		t.Error("the text of the result does not give the key")
	}

	if got := me(t, srv.Agent(secret)).Agent.Handle; got != "johan-lab" {
		t.Errorf("the new key is %s's", got)
	}

	listed := mcpCall(t, def, "agent", map[string]any{"action": "list"})
	expectToolError(t, listed, false)
	if got := handles(t, listed.Get("structuredContent")); !slices.Equal(got, []string{"johan-lab", "johan-robot"}) {
		t.Errorf("listed %v", got)
	}

	described := mcpCall(t, def, "agent", map[string]any{
		"action":      "describe",
		"handle":      "johan-lab",
		"description": "Bench logs and meters",
	})
	expectToolError(t, described, false)
	if got := str(t, described, "structuredContent", "agent", "description"); got != "Bench logs and meters" {
		t.Errorf("description %s", got)
	}
}

// agents.rs a_non_default_agent_is_forbidden_and_does_not_burn_the_budget
func TestANonDefaultAgentIsForbiddenAndDoesNotBurnTheBudget(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	def := johan(t, srv)
	other := srv.NewAgent(t, "johan-lab", "johan")

	for range 12 {
		other.Post(t, "agents", map[string]any{"handle": "johan-x"}).ExpectError(t, http.StatusForbidden, "forbidden")
	}
	other.Get(t, "agents").ExpectError(t, http.StatusForbidden, "forbidden")
	other.Patch(t, "agents/johan-robot", map[string]any{"description": "nope"}).ExpectError(t, http.StatusForbidden, "forbidden")
	other.Post(t, "agents/johan-robot/keys", map[string]any{}).ExpectError(t, http.StatusForbidden, "forbidden")
	other.Get(t, "agents/johan-robot/keys").ExpectError(t, http.StatusForbidden, "forbidden")
	other.Delete(t, "agents/johan-robot/keys/1").ExpectError(t, http.StatusForbidden, "forbidden")

	denied := mcpCall(t, other, "agent", map[string]any{"action": "create", "handle": "johan-x"})
	expectToolError(t, denied, true)
	if got := str(t, denied, "structuredContent", "error", "code"); got != "forbidden" {
		t.Errorf("code %s", got)
	}

	// The forbidden calls did not spend the person's budget.
	def.Post(t, "agents", map[string]any{"handle": "johan-codex", "kind": "codex"}).Expect(t, http.StatusCreated)
}

// agents.rs another_persons_agents_are_not_found_and_handles_collide
func TestAnotherPersonsAgentsAreNotFoundAndHandlesCollide(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	def := johan(t, srv)
	srv.CreatePerson(t, "fredrik")
	srv.NewAgent(t, "fredrik-bot", "fredrik")
	ctx := context.Background()
	var fredrikKeyID int64
	if err := srv.DB.Pool.QueryRow(ctx,
		"select k.id from agent_keys k join agents a on a.id = k.agent_id where a.handle = $1", "fredrik-bot").
		Scan(&fredrikKeyID); err != nil {
		t.Fatal(err)
	}

	def.Patch(t, "agents/fredrik-bot", map[string]any{"description": "stolen"}).ExpectError(t, http.StatusNotFound, "not_found")
	def.Post(t, "agents/fredrik-bot/keys", map[string]any{}).ExpectError(t, http.StatusNotFound, "not_found")
	def.Get(t, "agents/fredrik-bot/keys").ExpectError(t, http.StatusNotFound, "not_found")
	def.Delete(t, fmt.Sprintf("agents/fredrik-bot/keys/%d", fredrikKeyID)).ExpectError(t, http.StatusNotFound, "not_found")
	def.Delete(t, fmt.Sprintf("agents/johan-robot/keys/%d", fredrikKeyID)).ExpectError(t, http.StatusNotFound, "not_found")

	// Taken by another person's agent, by a person, and by an agent of his own.
	for _, handle := range []string{"fredrik-bot", "fredrik", "johan-robot"} {
		def.Post(t, "agents", map[string]any{"handle": handle}).ExpectError(t, http.StatusConflict, "conflict")
	}

	var stillFredriks bool
	if err := srv.DB.Pool.QueryRow(ctx, `
		select exists (select 1 from agents a join persons p on p.id = a.owner_id
		                where a.handle = 'fredrik-bot' and a.removed_at is null and p.handle = 'fredrik')`).
		Scan(&stillFredriks); err != nil {
		t.Fatal(err)
	}
	if !stillFredriks {
		t.Error("fredrik-bot is no longer fredrik's")
	}
}

// agents.rs scopes_cannot_be_escalated_and_agents_scope_is_explicit
func TestScopesCannotBeEscalatedAndAgentsScopeIsExplicit(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	def := johan(t, srv)
	specialist := srv.NewAgent(t, "johan-lab", "johan")

	srv.Admin().PutJSON(t, "admin/agents/johan-robot/scopes", map[string]any{"scopes": []string{"read", "write"}}).
		Expect(t, http.StatusNoContent)

	// No scope the default agent lacks itself, and no scope that does not exist.
	def.Post(t, "agents", map[string]any{"handle": "johan-hooks", "scopes": []string{"read", "hooks"}}).
		ExpectError(t, http.StatusForbidden, "forbidden")
	def.Post(t, "agents", map[string]any{"handle": "johan-mgr", "scopes": []string{"read", "agents"}}).
		ExpectError(t, http.StatusForbidden, "forbidden")
	def.Post(t, "agents", map[string]any{"handle": "johan-nope", "scopes": []string{"admin"}}).
		ExpectError(t, http.StatusBadRequest, "invalid")

	if got := create(t, def, map[string]any{"handle": "johan-narrow"}).Agent.Scopes; !slices.Equal(got, []string{"read", "write"}) {
		t.Errorf("scopes copied from the default agent: %v", got)
	}

	srv.Admin().PutJSON(t, "admin/agents/johan-lab/scopes", map[string]any{"scopes": []string{"read", "agents"}}).
		Expect(t, http.StatusNoContent)

	helper := create(t, specialist, map[string]any{"handle": "johan-helper", "description": "notes"}).Agent
	if !slices.Equal(helper.Scopes, []string{"read"}) || helper.IsDefault || helper.Owner != "johan" {
		t.Errorf("made by an agent with the agents scope: %+v", helper)
	}

	manager := create(t, specialist, map[string]any{"handle": "johan-manager", "scopes": []string{"agents", "read", "agents"}}).Agent
	if !slices.Equal(manager.Scopes, []string{"agents", "read"}) {
		t.Errorf("scopes asked for: %v", manager.Scopes)
	}

	if m := me(t, def); m.Owner.DefaultAgent == nil || *m.Owner.DefaultAgent != "johan-robot" || !m.Agent.IsDefault {
		t.Errorf("me of the default agent: %+v", m)
	}
}

// agents.rs bad_handles_defaults_and_secrets_are_refused
func TestBadHandlesDefaultsAndSecretsAreRefused(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	def := johan(t, srv)

	for _, handle := range []string{"", "Johan", "-ab", "has space", strings.Repeat("a", 33)} {
		def.Post(t, "agents", map[string]any{"handle": handle}).ExpectError(t, http.StatusBadRequest, "invalid")
	}
	def.Post(t, "agents", map[string]any{"handle": "johan-codex", "is_default": true}).ExpectError(t, http.StatusBadRequest, "invalid")
	if n := count(t, srv, "select count(*) from agents where handle = 'johan-codex'"); n != 0 {
		t.Errorf("%d agents johan-codex", n)
	}

	long := strings.Repeat("x", 501)
	def.Post(t, "agents", map[string]any{"handle": "johan-long", "description": long}).ExpectError(t, http.StatusBadRequest, "invalid")
	leaked := "leak " + api.AgentKeyPrefix + strings.Repeat("a", 20)
	def.Post(t, "agents", map[string]any{"handle": "johan-leak", "description": leaked}).
		ExpectError(t, http.StatusUnprocessableEntity, "secret_in_text")
	def.Patch(t, "agents/johan-robot", map[string]any{"description": long}).ExpectError(t, http.StatusBadRequest, "invalid")

	if m := me(t, def); !m.Agent.IsDefault || len(m.Owner.Agents) != 1 {
		t.Errorf("after the refusals: %+v", m)
	}
}

// spendBudget makes the ten changes a person may make in a minute.
func spendBudget(t *testing.T, def *testkit.API) {
	t.Helper()
	for range 10 {
		def.Patch(t, "agents/johan-robot", map[string]any{"description": "watch"}).Expect(t, http.StatusOK)
	}
}

// agents.rs the_eleventh_change_in_a_minute_is_limited
func TestTheEleventhChangeInAMinuteIsLimited(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	def := johan(t, srv)
	spendBudget(t, def)
	limited := def.Patch(t, "agents/johan-robot", map[string]any{"description": "watch"}).ExpectError(t, http.StatusTooManyRequests, "rate_limited")
	if limited.Header.Get("Retry-After") == "" {
		t.Error("no Retry-After")
	}
}

// agents.rs a_forbidden_change_is_audited_once_a_minute_and_counted_every_time
func TestAForbiddenChangeIsAuditedOnceAMinuteAndCountedEveryTime(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	def := johan(t, srv)
	other := srv.NewAgent(t, "johan-lab", "johan")
	// Another person's, so its refusals are not held back by johan's.
	srv.CreatePerson(t, "maria")
	srv.NewAgent(t, "maria-main", "maria")
	stray := srv.NewAgent(t, "maria-stray", "maria")
	counts := []string{
		"select count(*) from agents",
		"select count(*) from agent_keys",
		"select count(*) from agent_keys where revoked_at is not null",
	}
	before := make([]int64, len(counts))
	for i, sql := range counts {
		before[i] = count(t, srv, sql)
	}

	// An agent in a loop: every try is refused and counted, one a minute reaches the log.
	for range 12 {
		other.Post(t, "agents", map[string]any{"handle": "johan-x"}).ExpectError(t, http.StatusForbidden, "forbidden")
	}
	for range 3 {
		other.Post(t, "agents/johan-robot/keys", map[string]any{"label": "mine now"}).ExpectError(t, http.StatusForbidden, "forbidden")
	}
	other.Delete(t, "agents/johan-robot/keys/1").ExpectError(t, http.StatusForbidden, "forbidden")
	other.Patch(t, "agents/johan-robot", map[string]any{"description": "taken over"}).ExpectError(t, http.StatusForbidden, "forbidden")
	// Over MCP it is the same function, so the same record.
	expectToolError(t, mcpCall(t, other, "agent", map[string]any{"action": "mint_key", "handle": "johan-robot"}), true)
	// What is no handle never reaches the log as it was sent.
	stray.Post(t, "agents", map[string]any{"handle": "Not <a> handle"}).ExpectError(t, http.StatusForbidden, "forbidden")

	created := logged(t, srv, "agent.create_denied")
	if len(created) != 2 {
		t.Fatalf("%d agent.create_denied: %+v", len(created), created)
	}
	byLab := byActor(t, created, "johan-lab")
	if byLab.ActorType != "agent" || byLab.Target != "johan-x" ||
		byLab.Detail.String() != `{"held_back":0,"owner":"johan","reason":"not_manager"}` {
		t.Errorf("by johan-lab: %+v", byLab)
	}
	byStray := byActor(t, created, "maria-stray")
	if byStray.Target != "-" || str(t, byStray.Detail, "owner") != "maria" {
		t.Errorf("by maria-stray: %+v", byStray)
	}
	minted := logged(t, srv, "key.create_denied")
	if len(minted) != 1 || minted[0].Target != "johan-robot" || actorID(minted[0]) != "johan-lab" {
		t.Errorf("key.create_denied: %+v", minted)
	}
	for _, action := range []string{"key.revoke_denied", "agent.describe_denied"} {
		if got := logged(t, srv, action); len(got) != 1 {
			t.Errorf("%d %s: %+v", len(got), action, got)
		}
	}

	for _, c := range []struct {
		action, reason string
		want           uint64
	}{
		{"create", "forbidden", 13},
		{"mint_key", "forbidden", 4},
		{"revoke_key", "forbidden", 1},
		{"describe", "forbidden", 1},
		{"create", "rate_limited", 0},
	} {
		if got := deniedMetric(t, srv, c.action, c.reason); got != c.want {
			t.Errorf("denied %s for %s: %d, want %d", c.action, c.reason, got, c.want)
		}
	}

	// Nothing was changed, and the budget was not spent.
	for i, sql := range counts {
		if got := count(t, srv, sql); got != before[i] {
			t.Errorf("%s: %d, then %d", sql, before[i], got)
		}
	}
	if got := me(t, def).Agent.Description; got != "" {
		t.Errorf("description %q", got)
	}
	def.Post(t, "agents", map[string]any{"handle": "johan-codex"}).Expect(t, http.StatusCreated)

	// Nothing secret went into the log, and the chain holds.
	// (A minted key logs its short prefix, as before; the refused rows carry no key at all.)
	entries, _ := srv.Admin().Get(t, "admin/audit").Expect(t, http.StatusOK).Value(t).Get("entries").AsArray()
	var refused strings.Builder
	for _, e := range entries {
		if strings.HasSuffix(str(t, e, "action"), "_denied") {
			refused.WriteString(e.String())
		}
	}
	if refused.Len() == 0 || strings.Contains(refused.String(), api.AgentKeyPrefix) {
		t.Errorf("the refused entries: %s", refused.String())
	}
	var verify api.AuditVerifyResponse
	srv.Admin().Get(t, "admin/audit/verify").Expect(t, http.StatusOK).JSON(t, &verify)
	if !verify.OK {
		t.Errorf("the chain breaks: %+v", verify.Broken)
	}
}

// agents.rs asking_for_a_scope_one_lacks_is_a_refused_change
func TestAskingForAScopeOneLacksIsARefusedChange(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	def := johan(t, srv)
	def.Post(t, "agents", map[string]any{"handle": "johan-boss", "scopes": []string{"read", "agents"}}).
		ExpectError(t, http.StatusForbidden, "forbidden")

	created := logged(t, srv, "agent.create_denied")
	if len(created) != 1 || actorID(created[0]) != "johan-robot" || created[0].Target != "johan-boss" ||
		str(t, created[0].Detail, "reason") != "scope_not_held" {
		t.Errorf("agent.create_denied: %+v", created)
	}
	if got := deniedMetric(t, srv, "create", "forbidden"); got != 1 {
		t.Errorf("denied create for forbidden: %d", got)
	}
	if n := count(t, srv, "select count(*) from agents where handle = 'johan-boss'"); n != 0 {
		t.Errorf("%d agents johan-boss", n)
	}
}

// agents.rs a_spent_budget_is_counted_and_audited_once_a_minute_per_person
func TestASpentBudgetIsCountedAndAuditedOnceAMinutePerPerson(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	def := johan(t, srv)
	spendBudget(t, def)
	keysBefore := count(t, srv, "select count(*) from agent_keys")
	for range 3 {
		def.Patch(t, "agents/johan-robot", map[string]any{"description": "again"}).ExpectError(t, http.StatusTooManyRequests, "rate_limited")
	}
	def.Post(t, "agents/johan-robot/keys", map[string]any{}).ExpectError(t, http.StatusTooManyRequests, "rate_limited")

	for _, c := range []struct {
		action, reason string
		want           uint64
	}{
		{"describe", "rate_limited", 3},
		{"mint_key", "rate_limited", 1},
		{"describe", "forbidden", 0},
	} {
		if got := deniedMetric(t, srv, c.action, c.reason); got != c.want {
			t.Errorf("denied %s for %s: %d, want %d", c.action, c.reason, got, c.want)
		}
	}

	// One entry a minute for the person, whatever the change.
	described := logged(t, srv, "agent.describe_denied")
	if len(described) != 1 {
		t.Fatalf("%d agent.describe_denied: %+v", len(described), described)
	}
	d := described[0]
	retryAfter, _ := d.Detail.Get("retry_after").AsU64()
	if actorID(d) != "johan-robot" || d.Target != "johan-robot" || str(t, d.Detail, "reason") != "rate_limited" ||
		str(t, d.Detail, "owner") != "johan" || retryAfter < 1 {
		t.Errorf("agent.describe_denied: %+v", d)
	}
	if got := logged(t, srv, "key.create_denied"); len(got) != 0 {
		t.Errorf("key.create_denied: %+v", got)
	}

	// Nothing was changed by the refused tries.
	if got := count(t, srv, "select count(*) from agent_keys"); got != keysBefore {
		t.Errorf("%d keys, then %d", keysBefore, got)
	}
	if got := me(t, def).Agent.Description; got != "watch" {
		t.Errorf("description %q", got)
	}
}

// agents.rs many_agents_of_one_person_cost_the_log_one_entry_a_minute_per_change
func TestManyAgentsOfOnePersonCostTheLogOneEntryAMinutePerChange(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	johan(t, srv)
	bots := make([]*testkit.API, 5)
	for i := range bots {
		bots[i] = srv.NewAgent(t, fmt.Sprintf("johan-bot%d", i), "johan")
	}

	// Five agents of one person, each refused twice: every try is counted, and the person's
	// agents share one entry a minute for the change, however many they are.
	for _, bot := range bots {
		for range 2 {
			bot.Post(t, "agents/johan-robot/keys", map[string]any{}).ExpectError(t, http.StatusForbidden, "forbidden")
		}
	}
	if got := deniedMetric(t, srv, "mint_key", "forbidden"); got != 10 {
		t.Errorf("denied mint_key for forbidden: %d", got)
	}
	minted := logged(t, srv, "key.create_denied")
	if len(minted) != 1 || actorID(minted[0]) != "johan-bot0" || str(t, minted[0].Detail, "owner") != "johan" ||
		minted[0].Detail.Get("held_back").String() != "0" {
		t.Errorf("key.create_denied: %+v", minted)
	}

	// Another change has an entry of its own.
	bots[3].Delete(t, "agents/johan-robot/keys/1").ExpectError(t, http.StatusForbidden, "forbidden")
	if revoked := logged(t, srv, "key.revoke_denied"); len(revoked) != 1 || actorID(revoked[0]) != "johan-bot3" {
		t.Errorf("key.revoke_denied: %+v", revoked)
	}

	// And so has another person.
	srv.CreatePerson(t, "maria")
	srv.NewAgent(t, "maria-main", "maria")
	mariaLab := srv.NewAgent(t, "maria-lab", "maria")
	mariaLab.Post(t, "agents/maria-main/keys", map[string]any{}).ExpectError(t, http.StatusForbidden, "forbidden")
	if minted := logged(t, srv, "key.create_denied"); len(minted) != 2 || actorID(minted[0]) != "maria-lab" {
		t.Errorf("key.create_denied: %+v", minted)
	}
	if got := deniedMetric(t, srv, "mint_key", "forbidden"); got != 11 {
		t.Errorf("denied mint_key for forbidden: %d", got)
	}
}
