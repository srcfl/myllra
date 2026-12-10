package googleoauth

import (
	"context"
	"net/http"
	"testing"
)

// TestARenamedMCPAgentIsStillThePersonsAndIsNotMadeAgain: <handle>-mcp keeps being found by the
// handle it had, for good, after a rename; a sign-in never makes another; the tokens it had go
// on working; and requested_agent may name it by either handle.
func TestARenamedMCPAgentIsStillThePersonsAndIsNotMadeAgain(t *testing.T) {
	t.Parallel()
	c := startBroker(t)
	s := c.s
	c.redirect = loopbackRedirect
	const email = "erik@sourceful.energy"
	tk := c.tokensFor(t, c.signIn(t, email, nil).Expect(t, http.StatusFound))
	expectEqual(t, "the agent", s.agentOf(t, tk), "erik-mcp")

	// erik-mcp is erik's default, so its own token may rename it.
	s.Agent(tk.AccessToken).Post(t, "agents/erik-mcp/rename", map[string]any{"handle": "erik-laptop"}).
		Expect(t, http.StatusOK)
	expectEqual(t, "the token's agent", s.agentOf(t, tk), "erik-laptop")
	expectEqual(t, "after a refresh", s.agentOf(t, c.renew(t, tk)), "erik-laptop")

	signIns := func(when string) {
		t.Helper()
		for _, extra := range []pairs{nil, {{"requested_agent", "erik-mcp"}}, {{"requested_agent", "erik-laptop"}}} {
			back := c.signIn(t, email, extra).Expect(t, http.StatusFound)
			expectEqual(t, when+": the agent", s.agentOf(t, c.tokensFor(t, back)), "erik-laptop")
		}
	}
	signIns("while the alias lives")
	s.exec(t, "update agent_handle_history set alias_until = now() - interval '1 second'")
	signIns("after the alias ran out")
	var agents int64
	if err := s.DB.Pool.QueryRow(context.Background(),
		"select count(*) from agents a join persons p on p.id = a.owner_id where p.handle = 'erik'").Scan(&agents); err != nil {
		t.Fatal(err)
	}
	expectEqual(t, "erik's agents", agents, 1)

	// With a second agent there is a page, and the renamed -mcp is picked on it to begin with.
	s.CreateAgent(t, "erik-lab", "erik")
	has(t, "the page", c.choicePage(t, email), `value="erik-laptop" checked`, `value="erik-lab"`)
}
