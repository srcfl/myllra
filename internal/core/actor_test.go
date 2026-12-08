package core

import (
	"strings"
	"testing"
)

// actor::tests::the_admin_token_is_a_label_never_a_secret
func TestTheAdminTokenIsALabelNeverASecret(t *testing.T) {
	actor := AdminTokenActor(nil)
	if actor.Kind() != ActorAdminToken {
		t.Errorf("kind %q", actor.Kind())
	}
	if showText(actor.ID()) != `"admin-token"` {
		t.Errorf("id %s", showText(actor.ID()))
	}
	if actor.name != nil || actor.session != nil || actor.client != nil || actor.agentID != nil {
		t.Errorf("more than the label: %+v", actor)
	}
	if got := AdminTokenActor(optText("myllra/0.7.1")).client; showText(got) != `"myllra/0.7.1"` {
		t.Errorf("client %s", showText(got))
	}
}

// actor::tests::a_client_is_the_cli_version_and_the_mcp_client_else_the_user_agent
func TestAClientIsTheCLIVersionAndTheMCPClientElseTheUserAgent(t *testing.T) {
	for _, tc := range []struct {
		ua, name, version, bridge *string
		want                      *string
	}{
		{optText("myllra/0.7.1 (linux)"), nil, nil, nil, optText("myllra/0.7.1")},
		{optText("node"), optText("Claude Code"), optText("2.1.0"), nil, optText("Claude Code/2.1.0")},
		{nil, optText("Claude Code"), optText("2.1.0"), optText("0.7.1"), optText("myllra/0.7.1 · Claude Code/2.1.0")},
		{optText("curl/8.5"), nil, nil, nil, optText("curl/8.5")},
		{nil, nil, nil, nil, nil},
		// A name without a version is the name alone; a version without a name is nothing.
		{nil, optText("Claude Code"), nil, nil, optText("Claude Code")},
		{optText("curl/8.5"), nil, optText("2.1.0"), nil, optText("curl/8.5")},
		// Cut to 200 characters.
		{optText(strings.Repeat("u", 250)), nil, nil, nil, optText(strings.Repeat("u", 200))},
	} {
		got := DescribeClient(tc.ua, tc.name, tc.version, tc.bridge)
		if showText(got) != showText(tc.want) {
			t.Errorf("DescribeClient(%s, %s, %s, %s) = %s, want %s",
				showText(tc.ua), showText(tc.name), showText(tc.version), showText(tc.bridge), showText(got), showText(tc.want))
		}
	}
}

// actor::tests::a_client_that_looks_like_a_token_is_dropped
func TestAClientThatLooksLikeATokenIsDropped(t *testing.T) {
	if got := DescribeClient(optText("agent myllra_sk_abc"), nil, nil, nil); got != nil {
		t.Errorf("kept %s", showText(got))
	}
}

func TestAnAgentIsNamedByCleanTexts(t *testing.T) {
	c := &Caller{AgentID: 7, Handle: "fredrik-a", Name: "Fredrik\u202E A", Session: "mac/work\x01"}
	actor := AgentActor(c)
	if actor.Kind() != ActorAgent {
		t.Errorf("kind %q", actor.Kind())
	}
	if showText(actor.ID()) != `"fredrik-a"` || showText(actor.name) != `"Fredrik A"` || showText(actor.session) != `"mac/work"` {
		t.Errorf("got %s %s %s", showText(actor.ID()), showText(actor.name), showText(actor.session))
	}
	// The raw session finds the session's row; the cleaned one is what the log shows.
	if actor.agentID == nil || *actor.agentID != 7 || showText(actor.rawSession) != `"mac/work\x01"` {
		t.Errorf("lookup %v %s", actor.agentID, showText(actor.rawSession))
	}
	if actor.client != nil {
		t.Errorf("client set before the entry is written: %s", showText(actor.client))
	}
	// Changing the caller later changes nothing the actor holds.
	c.AgentID, c.Session = 8, "other"
	if *actor.agentID != 7 || *actor.rawSession != "mac/work\x01" {
		t.Error("the actor shares the caller's fields")
	}
}

func TestAPersonAndTheServer(t *testing.T) {
	p := PersonActor("fredrik", strings.Repeat("n", 150))
	if p.Kind() != ActorPerson || showText(p.ID()) != `"fredrik"` || len(*p.name) != 100 {
		t.Errorf("person %+v", p)
	}
	if p.session != nil || p.client != nil || p.agentID != nil {
		t.Errorf("a person with more than a handle and a name: %+v", p)
	}
	// A name that looks like a token is not kept.
	if p := PersonActor("fredrik", "myllra_sk_x"); p.name != nil {
		t.Errorf("name %s", showText(p.name))
	}
	s := SystemActor()
	if s.Kind() != ActorSystem || s.ID() != nil || s.name != nil || s.session != nil || s.client != nil {
		t.Errorf("system %+v", s)
	}
}

func TestAdminProofNamesTheOperator(t *testing.T) {
	actor := NewAdmin(optText("myllra/0.7.1")).Actor()
	if actor.Kind() != ActorAdminToken || showText(actor.client) != `"myllra/0.7.1"` {
		t.Errorf("got %+v", actor)
	}
}
