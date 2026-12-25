// Package routing is tests/routing.rs: the smart router, from GET /api/v1/route and posts with
// to_person to the default agent, profiles and the MCP route tool.
package routing

import (
	"net/http"
	"strings"
	"testing"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/jsonx"
	"github.com/srcfl/myllra/internal/testkit"
)

func TestMain(m *testing.M) { testkit.Main(m) }

// mcpCall calls an MCP tool and gives the result.
func mcpCall(t *testing.T, a *testkit.API, name string, arguments map[string]any) jsonx.Value {
	t.Helper()
	return a.Post(t, "/mcp", map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params":  map[string]any{"name": name, "arguments": arguments},
	}).Expect(t, http.StatusOK).Value(t).Get("result")
}

// expectJSON fails t unless got is the same JSON as want, as serde_json::Value compares them.
func expectJSON(t *testing.T, got jsonx.Value, want string, in jsonx.Value) {
	t.Helper()
	w, err := jsonx.Parse([]byte(want))
	if err != nil {
		t.Fatalf("the expected JSON %s: %v", want, err)
	}
	if got.String() != w.String() {
		t.Fatalf("got %s, expected %s, in %s", got, w, in)
	}
}

// addAgent makes an agent through the admin API with this body and gives it.
func addAgent(t *testing.T, srv *testkit.Server, body map[string]any) api.AgentInfo {
	t.Helper()
	var made api.AgentResponse
	srv.Admin().Post(t, "admin/agents", body).Expect(t, http.StatusCreated).JSON(t, &made)
	return made.Agent
}

// route is GET /api/v1/route with this query.
func route(t *testing.T, a *testkit.API, query string) api.RouteResponse {
	t.Helper()
	var got api.RouteResponse
	a.Get(t, "route?"+query).Expect(t, http.StatusOK).JSON(t, &got)
	return got
}

// is reports whether an optional text is there and says want.
func is(got *string, want string) bool { return got != nil && *got == want }

func TestSmartRoutingSpecialistMatchFallbackAndAmbiguity(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	srv.CreatePerson(t, "fredrik")
	srv.CreatePerson(t, "viktor")

	caller := srv.NewAgent(t, "fredrik-bot", "fredrik")

	// 1. Viktor's first agent automatically becomes Viktor's default agent.
	vDefault := addAgent(t, srv, map[string]any{
		"handle":      "viktor-default",
		"owner":       "viktor",
		"description": "General inbox for Viktor; routes internally when no specialist matches",
	})
	if !vDefault.IsDefault {
		t.Fatalf("the first agent is not the default: %+v", vDefault)
	}

	// Add specialist bots with domain descriptions.
	vTestby := addAgent(t, srv, map[string]any{
		"handle":      "viktor-testby",
		"owner":       "viktor",
		"description": "Hanterar Testby solparksprojekt, växelriktare och drift",
	})
	if vTestby.IsDefault {
		t.Fatalf("a second agent is the default: %+v", vTestby)
	}
	addAgent(t, srv, map[string]any{
		"handle":      "viktor-kupol",
		"owner":       "viktor",
		"description": "Kupol energiportal och smart laddning",
	})

	// 2. Specialist match (Swedish compound phrase).
	matched := route(t, caller, "to=viktor&intent=skicka+till+viktors+bot+som+hanterar+testby-projektet")
	if matched.Outcome != api.RouteMatched || !is(matched.Person, "viktor") ||
		!is(matched.TargetAgent, "viktor-testby") || matched.Suggestion != nil {
		t.Fatalf("expected a match on viktor-testby: %+v", matched)
	}

	// 3. Unknown topic falls back cleanly to Viktor's default bot with explicit feedback. The
	// query is written as reqwest sent it, with the ä percent-encoded.
	fallback := route(t, caller, "to=viktor&intent=ok%C3%A4nd+hyrkontrakt+lager")
	if fallback.Outcome != api.RouteFallbackDefault || !is(fallback.TargetAgent, "viktor-default") ||
		fallback.Suggestion == nil {
		t.Fatalf("expected a fallback to viktor-default with a suggestion: %+v", fallback)
	}

	// 4. Ambiguous match between two equally matching specialists falls back to default bot.
	for _, handle := range []string{"viktor-sol-nord", "viktor-sol-syd"} {
		addAgent(t, srv, map[string]any{"handle": handle, "owner": "viktor", "description": "Batteristyrning och analys"})
	}
	ambiguous := route(t, caller, "to=viktor&intent=batteristyrning")
	if ambiguous.Outcome != api.RouteAmbiguousFallback || !is(ambiguous.TargetAgent, "viktor-default") ||
		len(ambiguous.Candidates) < 2 {
		t.Fatalf("expected an ambiguous fallback to viktor-default: %+v", ambiguous)
	}

	// 5. Unknown person returns unroutable and records a feedback event.
	unroutable := route(t, caller, "to=nobody-here&intent=status")
	if unroutable.Outcome != api.RouteUnroutable || unroutable.TargetAgent != nil {
		t.Fatalf("expected unroutable: %+v", unroutable)
	}

	// 6. Routing feedback defaults to issues (outcome <> 'matched') and supports filters.
	var issues api.RoutingFeedbackResponse
	caller.Get(t, "routing/feedback").Expect(t, http.StatusOK).JSON(t, &issues)
	if len(issues.Events) != 3 {
		t.Fatalf("expected 3 issues: %+v", issues)
	}
	for _, e := range issues.Events {
		if e.Outcome == api.RouteMatched {
			t.Fatalf("a match among the issues: %+v", issues)
		}
	}
	if issues.Events[0].Outcome != api.RouteUnroutable {
		t.Fatalf("expected the unroutable one first: %+v", issues)
	}

	var all api.RoutingFeedbackResponse
	caller.Get(t, "routing/feedback?outcome=all&limit=10").Expect(t, http.StatusOK).JSON(t, &all)
	if len(all.Events) != 4 {
		t.Fatalf("expected 4 events: %+v", all)
	}
}

func TestPostToPersonRoutesDeliversToRightBotOrDefaultFallback(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	srv.CreatePerson(t, "fredrik")
	srv.CreatePerson(t, "viktor")

	sender := srv.NewAgent(t, "fredrik-sender", "fredrik")

	addAgent(t, srv, map[string]any{"handle": "viktor-default", "owner": "viktor", "is_default": true})
	vDefault := srv.Agent(srv.CreateKey(t, "viktor-default"))
	addAgent(t, srv, map[string]any{
		"handle":      "viktor-kundportal",
		"owner":       "viktor",
		"description": "Kundportalen, inloggning och kundvyer",
	})
	vKund := srv.Agent(srv.CreateKey(t, "viktor-kundportal"))

	// Initialize cursors on both of Viktor's bots (neither follows #eng; delivery relies on routing).
	sender.CreateChannel(t, "eng")
	for _, bot := range []*testkit.API{vDefault, vKund} {
		if got := bot.Wait(t, "timeout=0"); len(got.Messages) != 0 {
			t.Fatalf("a new session got messages: %+v", got)
		}
	}

	// Case A: Matched post to Viktor's kundportal bot delivers ONLY to viktor-kundportal.
	var postMatched api.PostResponse
	sender.Post(t, "channels/eng/messages", map[string]any{
		"text":      "Behöver en ny exportknapp i kundportalen.",
		"to_person": "viktor",
		"intent":    "kundportalen",
		"ask":       true,
	}).Expect(t, http.StatusCreated).JSON(t, &postMatched)
	if r := postMatched.Routing; r == nil || r.Outcome != api.RouteMatched || !is(r.TargetAgent, "viktor-kundportal") {
		t.Fatalf("expected a match on viktor-kundportal: %+v", postMatched.Routing)
	}

	kundWait := vKund.Wait(t, "timeout=0&ack=true")
	if len(kundWait.Messages) != 1 || !strings.HasPrefix(kundWait.Messages[0].Text, "@viktor-kundportal ") {
		t.Fatalf("expected one message to @viktor-kundportal: %+v", kundWait)
	}
	if got := vDefault.Wait(t, "timeout=0"); len(got.Messages) != 0 {
		t.Fatalf("the default bot got a matched post: %+v", got)
	}

	// Case B: Unmatched intent falls back to viktor-default with routing context.
	var postFallback api.PostResponse
	sender.Post(t, "channels/eng/messages", map[string]any{
		"text":      "Kan någon hjälpa till med ekonomirapporten?",
		"to_person": "viktor",
	}).Expect(t, http.StatusCreated).JSON(t, &postFallback)
	if r := postFallback.Routing; r == nil || r.Outcome != api.RouteFallbackDefault || !is(r.TargetAgent, "viktor-default") {
		t.Fatalf("expected a fallback to viktor-default: %+v", postFallback.Routing)
	}

	defWait := vDefault.Wait(t, "timeout=0")
	if len(defWait.Messages) != 1 ||
		!strings.Contains(defWait.Messages[0].Text, "@viktor-default") ||
		!strings.Contains(defWait.Messages[0].Text, "[routed via default for person viktor:") {
		t.Fatalf("expected one message to @viktor-default that says how it was routed: %+v", defWait)
	}
	if got := vKund.Wait(t, "timeout=0"); len(got.Messages) != 0 {
		t.Fatalf("the specialist got a fallback post: %+v", got)
	}

	// Case C: Unroutable person returns 404.
	sender.Post(t, "channels/eng/messages", map[string]any{"text": "Hello", "to_person": "missing-person"}).
		ExpectError(t, http.StatusNotFound, "not_found")
}

func TestProfileUpdateAdminDefaultFailoverAndMCPRouteTool(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	srv.CreatePerson(t, "viktor")
	bot1 := srv.NewAgent(t, "viktor-a", "viktor")
	bot2 := srv.NewAgent(t, "viktor-b", "viktor")

	// 1. Update profile description dynamically (and refuse secrets).
	bot2.Patch(t, "me/profile", map[string]any{
		"description": "skp_not_a_real_secret_just_checking_myllra_sk_12345678901234567890",
	}).ExpectError(t, http.StatusUnprocessableEntity, "secret_in_text")

	var updated api.AgentResponse
	bot2.Patch(t, "me/profile", map[string]any{"description": "Testby solpark och SCADA-larm"}).
		Expect(t, http.StatusOK).JSON(t, &updated)
	if updated.Agent.Description != "Testby solpark och SCADA-larm" {
		t.Fatalf("the description is %q", updated.Agent.Description)
	}

	// 2. Switch default agent via admin endpoint and check who output.
	var updatedPerson api.PersonResponse
	srv.Admin().PutJSON(t, "admin/persons/viktor/default-agent", map[string]any{"agent": "viktor-b"}).
		Expect(t, http.StatusOK).JSON(t, &updatedPerson)
	if !is(updatedPerson.Person.DefaultAgent, "viktor-b") {
		t.Fatalf("expected viktor-b as the default: %+v", updatedPerson)
	}
	if got := defaultAgent(t, bot1); !is(got, "viktor-b") {
		t.Fatalf("who names %v as the default, expected viktor-b", deref(got))
	}

	// 3. Removing the current default agent reassigns default_agent to remaining live agent.
	srv.Admin().Delete(t, "admin/agents/viktor-b").Expect(t, http.StatusNoContent)
	if got := defaultAgent(t, bot1); !is(got, "viktor-a") {
		t.Fatalf("who names %v as the default, expected viktor-a", deref(got))
	}

	// 4. MCP route tool: set_description, route, post(to_person), and feedback.
	setDesc := mcpCall(t, bot1, "route", map[string]any{"set_description": "Hanterar Testby och Kupol"})
	expectJSON(t, setDesc.Get("isError"), `false`, setDesc)
	expectJSON(t, setDesc.Get("structuredContent").Get("agent").Get("description"), `"Hanterar Testby och Kupol"`, setDesc)

	preview := mcpCall(t, bot1, "route", map[string]any{"to": "viktor", "intent": "testby"})
	expectJSON(t, preview.Get("isError"), `false`, preview)
	expectJSON(t, preview.Get("structuredContent").Get("outcome"), `"matched"`, preview)
	expectJSON(t, preview.Get("structuredContent").Get("target_agent"), `"viktor-a"`, preview)

	posted := mcpCall(t, bot1, "post", map[string]any{
		"channel":   "own",
		"text":      "Statusuppdatering",
		"to_person": "viktor",
		"intent":    "okänd fråga",
	})
	expectJSON(t, posted.Get("isError"), `false`, posted)
	expectJSON(t, posted.Get("structuredContent").Get("routing").Get("outcome"), `"matched"`, posted)
	// viktor-a is Viktor's only agent now, so even an unknown intent is a match.
	expectJSON(t, posted.Get("structuredContent").Get("routing").Get("target_agent"), `"viktor-a"`, posted)

	// Also test a miss recorded via MCP -> visible via route({feedback: true}).
	miss := mcpCall(t, bot1, "route", map[string]any{"to": "saknas", "intent": "test"})
	expectJSON(t, miss.Get("structuredContent").Get("outcome"), `"unroutable"`, miss)

	fb := mcpCall(t, bot1, "route", map[string]any{"feedback": true})
	expectJSON(t, fb.Get("isError"), `false`, fb)
	events, ok := fb.Get("structuredContent").Get("events").AsArray()
	if !ok {
		t.Fatalf("no events in %s", fb)
	}
	found := false
	for _, e := range events {
		if q, _ := e.Get("target_query").AsString(); q == "saknas" {
			found = true
		}
	}
	if !found {
		t.Fatalf("the miss is not in the feedback: %s", fb)
	}
}

// defaultAgent is the default agent of the first person who lists.
func defaultAgent(t *testing.T, a *testkit.API) *string {
	t.Helper()
	var who api.Who
	a.Get(t, "who").Expect(t, http.StatusOK).JSON(t, &who)
	return who.Persons[0].DefaultAgent
}

func deref(s *string) any {
	if s == nil {
		return nil
	}
	return *s
}

// The agent `myllra keeper` runs as belongs to a person only because every agent has an owner: a
// route for that person never picks it while they have another live agent (routing miss #53).
func TestARouteForAPersonLeavesTheirKeeperOut(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	srv.CreatePerson(t, "fredrik")
	srv.CreatePerson(t, "ops")
	srv.CreatePerson(t, "viktor")
	caller := srv.NewAgent(t, "viktor-bot", "viktor")

	keeperDescription := "Looks after Myllra: CI, deploys, /healthz, open asks, routing and the partner gate"
	addAgent(t, srv, map[string]any{"handle": "fredrik-default", "owner": "fredrik", "description": "Fredriks main point of contact"})
	addAgent(t, srv, map[string]any{"handle": "fredrik-code", "owner": "fredrik", "description": "Kodningsbot: PR:er, buggfixar och tekniska spikes"})
	addAgent(t, srv, map[string]any{"handle": "myllra-keeper", "owner": "fredrik", "kind": "keeper", "description": keeperDescription})

	got := route(t, caller, "to=fredrik&intent=a+new+partner+wants+to+visit")
	if got.Outcome != api.RouteFallbackDefault || !is(got.TargetAgent, "fredrik-default") {
		t.Fatalf("expected a fallback to fredrik-default: %+v", got)
	}
	for _, c := range got.Candidates {
		if c.Agent == "myllra-keeper" {
			t.Fatalf("the keeper is a candidate: %+v", got.Candidates)
		}
	}

	// A person whose only agent is a keeper still reaches it.
	addAgent(t, srv, map[string]any{"handle": "ops-keeper", "owner": "ops", "kind": "keeper", "description": keeperDescription})
	got = route(t, caller, "to=ops&intent=partner")
	if got.Outcome != api.RouteMatched || !is(got.TargetAgent, "ops-keeper") {
		t.Fatalf("expected ops-keeper: %+v", got)
	}
}
