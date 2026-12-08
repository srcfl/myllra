// Package auth holds the tests of tests/auth.rs: who may call, by agent key, session and admin
// token.
package auth

import (
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/testkit"
)

// notAKey has the shape of a key and is no key.
const notAKey = "myllra_sk_not-a-real-key-at-all-not-one-bit-of-it"

func TestAMissingKeyIs401(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	srv.Anon().Get(t, "me").ExpectError(t, http.StatusUnauthorized, api.CodeUnauthorized)
}

func TestAWrongKeyIs401(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	srv.PersonWithAgent(t, "fredrik", "fredrik-claude")
	srv.Agent(notAKey).Get(t, "me").ExpectError(t, http.StatusUnauthorized, api.CodeUnauthorized)
}

func TestARevokedKeyIs401(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	agent := srv.PersonWithAgent(t, "fredrik", "fredrik-claude")
	agent.Get(t, "me").Expect(t, http.StatusOK)
	var keys api.KeysResponse
	srv.Admin().Get(t, "admin/agents/fredrik-claude/keys").Expect(t, http.StatusOK).JSON(t, &keys)
	srv.Admin().Delete(t, "admin/keys/"+strconv.FormatInt(keys.Keys[0].ID, 10)).Expect(t, http.StatusNoContent)
	agent.Get(t, "me").ExpectError(t, http.StatusUnauthorized, api.CodeUnauthorized)
}

func TestARemovedAgentIs401(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	agent := srv.PersonWithAgent(t, "fredrik", "fredrik-claude")
	srv.Admin().Delete(t, "admin/agents/fredrik-claude").Expect(t, http.StatusNoContent)
	agent.Get(t, "me").ExpectError(t, http.StatusUnauthorized, api.CodeUnauthorized)
}

func TestAKeySentUnderAnotherAgentsNameIs403AndDoesNothing(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	claude := srv.PersonWithAgent(t, "fredrik", "fredrik-claude")
	agy := srv.NewAgent(t, "fredrik-agy", "fredrik")

	// Two tools on one machine: the one that means to be fredrik-agy holds fredrik-claude's key.
	mixedUp := claude.Naming("fredrik-agy")
	var refused api.ErrorBody
	mixedUp.Post(t, "channels/own/messages", map[string]any{"text": "hello"}).
		ExpectError(t, http.StatusForbidden, api.CodeForbidden).JSON(t, &refused)
	if said := refused.Error.Message; !strings.Contains(said, "belongs to fredrik-claude") {
		t.Fatal(said)
	}
	mixedUp.Get(t, "me").ExpectError(t, http.StatusForbidden, api.CodeForbidden)
	mixedUp.Get(t, "wait?timeout=0").ExpectError(t, http.StatusForbidden, api.CodeForbidden)
	// Nothing was written in either name.
	var read api.MessagesResponse
	agy.Get(t, "channels/own/messages").Expect(t, http.StatusOK).JSON(t, &read)
	if len(read.Messages) != 0 {
		t.Fatalf("%+v", read.Messages)
	}

	// The right name passes, whatever its case, and so does a call that names no one. (Go's
	// client trims the spaces around a header value as it sends it; the server would too.)
	for _, name := range []string{"fredrik-claude", "Fredrik-Claude", " fredrik-claude ", ""} {
		var me api.Me
		claude.Naming(name).Get(t, "me").Expect(t, http.StatusOK).JSON(t, &me)
		if me.Agent.Handle != "fredrik-claude" {
			t.Fatalf("%q: %s", name, me.Agent.Handle)
		}
	}
	var me api.Me
	agy.Naming("fredrik-agy").Get(t, "me").Expect(t, http.StatusOK).JSON(t, &me)
	if me.Agent.Handle != "fredrik-agy" {
		t.Fatal(me.Agent.Handle)
	}

	// A handle no agent has is still not this key's agent.
	claude.Naming("nobody-at-all").Get(t, "me").ExpectError(t, http.StatusForbidden, api.CodeForbidden)
	// A wrong key stays a 401 whatever name comes with it: the name is checked after the key.
	srv.Agent(notAKey).Naming("fredrik-claude").Get(t, "me").
		ExpectError(t, http.StatusUnauthorized, api.CodeUnauthorized)
}

func TestMCPRefusesAKeySentUnderAnotherAgentsName(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	claude := srv.PersonWithAgent(t, "fredrik", "fredrik-claude")
	srv.NewAgent(t, "fredrik-agy", "fredrik")
	ping := map[string]any{"jsonrpc": "2.0", "id": 1, "method": "ping"}
	claude.Naming("fredrik-agy").Post(t, "/mcp", ping).ExpectError(t, http.StatusForbidden, api.CodeForbidden)
	claude.Naming("fredrik-claude").Post(t, "/mcp", ping).Expect(t, http.StatusOK)
}

func TestMeNamesTheAgentItsPersonAndSession(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	agent := srv.PersonWithAgent(t, "fredrik", "fredrik-claude")
	var me api.Me
	agent.Get(t, "me").Expect(t, http.StatusOK).JSON(t, &me)
	if me.Agent.Handle != "fredrik-claude" || me.Agent.Owner != "fredrik" || me.Owner.Handle != "fredrik" ||
		me.OwnChannel != "own-fredrik" || me.Session != "default" || len(me.Follows) != 0 || me.OpenAsks != 0 {
		t.Fatalf("%+v", me)
	}

	var there api.Me
	agent.Session("mac/kupé").Get(t, "me").Expect(t, http.StatusOK).JSON(t, &there)
	if there.Session != "mac/kupé" {
		t.Fatal(there.Session)
	}
}

func TestABadSessionLabelIs400(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	agent := srv.PersonWithAgent(t, "fredrik", "fredrik-claude")
	agent.Session("tab\there").Get(t, "me").ExpectError(t, http.StatusBadRequest, api.CodeInvalid)
	agent.Session(strings.Repeat("s", 101)).Get(t, "me").ExpectError(t, http.StatusBadRequest, api.CodeInvalid)
	agent.Session(strings.Repeat("s", 100)).Get(t, "me").Expect(t, http.StatusOK)
}

func TestARequestStampsTheAgentAsSeen(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	agent := srv.PersonWithAgent(t, "fredrik", "fredrik-claude")
	agent.Get(t, "me").Expect(t, http.StatusOK)
	var who api.Who
	agent.Get(t, "who").Expect(t, http.StatusOK).JSON(t, &who)
	if who.Persons[0].Agents[0].LastSeenAt == nil {
		t.Fatal("the agent was not seen")
	}
	var keys api.KeysResponse
	srv.Admin().Get(t, "admin/agents/fredrik-claude/keys").Expect(t, http.StatusOK).JSON(t, &keys)
	if keys.Keys[0].LastUsedAt == nil {
		t.Fatal("the key was not used")
	}
}

func TestWhoListsLivePeopleAgentsAndRecentSessions(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	fredrik := srv.PersonWithAgent(t, "fredrik", "fredrik-claude")
	srv.PersonWithAgent(t, "tobias", "tobias-codex")
	srv.CreateAgent(t, "fredrik-old", "fredrik")
	srv.Admin().Delete(t, "admin/agents/fredrik-old").Expect(t, http.StatusNoContent)
	fredrik.Session("mac/myllra").StartCursor(t)

	var who api.Who
	fredrik.Get(t, "who").Expect(t, http.StatusOK).JSON(t, &who)
	var persons, agents, sessions []string
	for _, p := range who.Persons {
		persons = append(persons, p.Handle)
	}
	for _, a := range who.Persons[0].Agents {
		agents = append(agents, a.Handle)
	}
	for _, s := range who.Persons[0].Agents[0].Sessions {
		sessions = append(sessions, s.Session)
	}
	if !slices.Equal(persons, []string{"fredrik", "tobias"}) {
		t.Fatal(persons)
	}
	if !slices.Equal(agents, []string{"fredrik-claude"}) {
		t.Fatal(agents)
	}
	if !slices.Equal(sessions, []string{"mac/myllra"}) {
		t.Fatal(sessions)
	}
}

func TestTheAdminAPIWantsTheAdminToken(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	agent := srv.PersonWithAgent(t, "fredrik", "fredrik-claude")
	srv.Anon().Get(t, "admin/persons").ExpectError(t, http.StatusUnauthorized, api.CodeUnauthorized)
	srv.Agent("a-token-that-is-wrong-but-long-enough-to-pass").Get(t, "admin/persons").
		ExpectError(t, http.StatusUnauthorized, api.CodeUnauthorized)
	// An agent key is no admin token.
	agent.Get(t, "admin/persons").ExpectError(t, http.StatusUnauthorized, api.CodeUnauthorized)
	srv.Admin().Get(t, "admin/persons").Expect(t, http.StatusOK)
}

func TestWithTheAdminAPIOffEveryAdminRouteIs503(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t, testkit.WithoutAdmin)
	agent := srv.Agent(srv.SeedAgent(t, "fredrik", "fredrik-claude"))
	agent.Get(t, "me").Expect(t, http.StatusOK)
	for _, route := range []struct{ method, path string }{
		{http.MethodGet, "admin/persons"},
		{http.MethodPost, "admin/persons"},
		{http.MethodPost, "admin/agents"},
		{http.MethodDelete, "admin/agents/fredrik-claude"},
		{http.MethodGet, "admin/agents/fredrik-claude/keys"},
		{http.MethodPost, "admin/agents/fredrik-claude/keys"},
		{http.MethodDelete, "admin/keys/1"},
		{http.MethodPost, "admin/messages/1/redact"},
	} {
		t.Run(route.method+" "+route.path, func(t *testing.T) {
			agent.Send(t, route.method, route.path, []byte("{}")).
				ExpectError(t, http.StatusServiceUnavailable, api.CodeUnavailable)
		})
	}
}
