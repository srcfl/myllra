package oauth

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/server"
	"github.com/srcfl/myllra/internal/testkit"
)

// TestARenamedOAuthAgentIsStillThePersonsAndIsNotMadeAgain: the <handle>-oauth agent external
// OAuth made is found by the handle it had, for good, after a rename, and no other is made. A
// Myllra-Agent header may name it by the old handle only while the alias lives.
func TestARenamedOAuthAgentIsStillThePersonsAndIsNotMadeAgain(t *testing.T) {
	t.Parallel()
	idp := startIdP(t)
	srv := testkit.Start(t, func(c *server.Config) { c.OAuthIssuer = &idp.issuer })
	srv.Admin().Post(t, "admin/persons", map[string]any{
		"handle": "fredrik", "name": "Fredrik", "email": "fredrik@sourceful.energy",
	}).Expect(t, http.StatusCreated)
	srv.Admin().Post(t, "admin/agents", map[string]any{"handle": "fredrik-main", "owner": "fredrik", "is_default": true}).
		Expect(t, http.StatusCreated)
	main := srv.Agent(srv.CreateKey(t, "fredrik-main"))
	token := idp.signES256(t, idp.claims(time.Now().Unix(), testkit.PublicURL+"/mcp", ""))
	handle := func(a *testkit.API) string {
		t.Helper()
		var me api.Me
		a.Get(t, "me").Expect(t, http.StatusOK).JSON(t, &me)
		return me.Agent.Handle
	}
	if got := handle(srv.Agent(token)); got != "fredrik-oauth" {
		t.Fatalf("the token acts as %s", got)
	}

	main.Post(t, "agents/fredrik-oauth/rename", map[string]any{"handle": "fredrik-cloud"}).Expect(t, http.StatusOK)
	if got := handle(srv.Agent(token)); got != "fredrik-cloud" {
		t.Fatalf("after the rename the token acts as %s", got)
	}
	if got := handle(srv.Agent(token).Naming("fredrik-oauth")); got != "fredrik-cloud" {
		t.Fatalf("named by its alias, the token acts as %s", got)
	}

	if _, err := srv.DB.Pool.Exec(context.Background(),
		"update agent_handle_history set alias_until = now() - interval '1 second'"); err != nil {
		t.Fatal(err)
	}
	if got := handle(srv.Agent(token)); got != "fredrik-cloud" {
		t.Fatalf("after the alias ran out the token acts as %s", got)
	}
	srv.Agent(token).Naming("fredrik-oauth").Get(t, "me").ExpectError(t, http.StatusForbidden, "forbidden")
	var agents int64
	if err := srv.DB.Pool.QueryRow(context.Background(), "select count(*) from agents").Scan(&agents); err != nil {
		t.Fatal(err)
	}
	if agents != 2 {
		t.Fatalf("%d agents, want fredrik-main and fredrik-cloud", agents)
	}
}
