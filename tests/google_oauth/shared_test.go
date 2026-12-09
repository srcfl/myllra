package googleoauth

// Two apps signed in with Google on one agent (SPEC.md, "Shared agents"): who, me and the answer
// to a post say so, and the page where a person picks an agent says which agent another app
// already uses. The command line's own sign-in is no other app.

import (
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/jsonx"
)

// initializeAs says MCP initialize with this token, as the MCP client name.
func (s *site) initializeAs(t *testing.T, token, name string) {
	t.Helper()
	a := s.Agent(token).Session("default")
	req := a.Request(t, http.MethodPost, "/mcp", jsonx.MustMarshal(map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "initialize",
		"params": map[string]any{"protocolVersion": "2025-06-18", "clientInfo": map[string]any{"name": name, "version": "1.0"}},
	}))
	a.Do(t, req).Expect(t, http.StatusOK)
}

// sharedBy is the agent's shared_by_clients as who gives it to this token.
func (s *site) sharedBy(t *testing.T, token, handle string) []string {
	t.Helper()
	var got api.Who
	s.Agent(token).Get(t, "who").Expect(t, http.StatusOK).JSON(t, &got)
	for _, p := range got.Persons {
		for _, a := range p.Agents {
			if a.Handle == handle {
				return a.SharedByClients
			}
		}
	}
	t.Fatalf("who has no agent %s", handle)
	return nil
}

// alsoUsedBy is what the choice page says another client uses the agent for, "" when nothing.
func alsoUsedBy(t *testing.T, html, handle string) string {
	t.Helper()
	start := strings.Index(html, `value="`+handle+`"`)
	if start < 0 {
		t.Fatalf("the page has no agent %s:\n%s", handle, html)
	}
	label := html[start : start+strings.Index(html[start:], "</label>")]
	_, used, ok := strings.Cut(label, "Also used by ")
	if !ok {
		return ""
	}
	used, _, _ = strings.Cut(used, "</span>")
	return used
}

func TestTwoAppsOnOneAgentAreShownWhereverItIs(t *testing.T) {
	t.Parallel()
	claude := startBroker(t)
	s := claude.s
	const email = "viktor@sourceful.energy"

	// The command line signs viktor in first, as viktor-mcp, on the person's own machine.
	cli := s.register(t, "myllra-cli", loopbackRedirect)
	cli.verifier, cli.state = strings.Repeat("c", 48), "cli-state"
	cliTokens := cli.tokensFor(t, cli.signIn(t, email, pairs{{"requested_agent", "viktor-mcp"}}).Expect(t, http.StatusFound))

	// claude.ai gets the page: the command line is no other app.
	html := claude.choicePage(t, email)
	expectEqual(t, "also used by, for claude.ai", alsoUsedBy(t, html, "viktor-mcp"), "")
	lacks(t, "the page", html, "/portal")
	claudeTokens := claude.tokensFor(t, s.pick(t, choiceFormOf(t, html), "viktor-mcp").Expect(t, http.StatusSeeOther))
	// Its MCP client calls itself claude-ai; through the app Claude it is that app.
	s.initializeAs(t, claudeTokens.AccessToken, "claude-ai")
	if got := s.sharedBy(t, cliTokens.AccessToken, "viktor-mcp"); got != nil {
		t.Errorf("the command line beside claude.ai is shared by %q", got)
	}
	// claude.ai signing in again sees no other app either.
	expectEqual(t, "also used by, for claude.ai again", alsoUsedBy(t, claude.choicePage(t, email), "viktor-mcp"), "")

	// Grok signs in too, and the page says that Claude uses viktor-mcp.
	grok := s.register(t, "Grok", "https://grok.example/cb")
	grok.verifier, grok.state = strings.Repeat("g", 48), "grok-state"
	html = grok.choicePage(t, email)
	expectEqual(t, "also used by, for Grok", alsoUsedBy(t, html, "viktor-mcp"), "Claude")
	has(t, "the page", html, `add one in <a href="/portal">/portal</a> and connect again`)
	grokTokens := grok.tokensFor(t, s.pick(t, choiceFormOf(t, html), "viktor-mcp").Expect(t, http.StatusSeeOther))
	expectEqual(t, "Grok's agent", s.agentOf(t, grokTokens), "viktor-mcp")

	// Now who and me name both, and so does the answer to a post by either.
	want := []string{"Claude", "Grok"}
	if got := s.sharedBy(t, cliTokens.AccessToken, "viktor-mcp"); !slices.Equal(got, want) {
		t.Errorf("who: shared by %q, want %q", got, want)
	}
	if got := s.me(t, claudeTokens.AccessToken).Agent.SharedByClients; !slices.Equal(got, want) {
		t.Errorf("me: shared by %q, want %q", got, want)
	}
	var posted api.PostResponse
	s.Agent(grokTokens.AccessToken).Post(t, "channels/own/messages", map[string]any{"text": "hello"}).
		Expect(t, http.StatusCreated).JSON(t, &posted)
	if !slices.Equal(posted.SharedByClients, want) || posted.Warning == nil ||
		!strings.Contains(*posted.Warning, "Agent viktor-mcp is used by more than one client (Claude, Grok)") {
		t.Errorf("post: shared by %q, warning %v", posted.SharedByClients, posted.Warning)
	}
	// And claude.ai's next page says Grok uses it.
	expectEqual(t, "also used by, for claude.ai at last", alsoUsedBy(t, claude.choicePage(t, email), "viktor-mcp"), "Grok")
}
