// Package admin holds the tests of tests/admin.rs: the admin API's persons, agents, keys and
// redaction.
package admin

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/testkit"
)

func TestANewPersonGetsAnOwnChannel(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	var made api.PersonResponse
	srv.Admin().Post(t, "admin/persons", map[string]any{"handle": "fredrik", "name": "Fredrik", "email": "f@example.com"}).
		Expect(t, http.StatusCreated).JSON(t, &made)
	if made.Person.Handle != "fredrik" || made.Person.Name != "Fredrik" {
		t.Fatalf("%+v", made.Person)
	}
	fa := srv.NewAgent(t, "fredrik-a", "fredrik")
	var channels api.ChannelsResponse
	fa.Get(t, "channels").Expect(t, http.StatusOK).JSON(t, &channels)
	if len(channels.Channels) != 1 || channels.Channels[0].Name != "own-fredrik" || channels.Channels[0].Kind != api.ChannelOwn {
		t.Fatalf("%+v", channels.Channels)
	}

	// The same e-mail for someone else is taken.
	srv.Admin().Post(t, "admin/persons", map[string]any{"handle": "fredrik2", "name": "F", "email": "f@example.com"}).
		ExpectError(t, http.StatusConflict, api.CodeConflict)
}

func TestHandlesAreOneNamespaceForPersonsAndAgents(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	srv.CreatePerson(t, "fredrik")
	srv.CreateAgent(t, "fredrik-a", "fredrik")
	admin := srv.Admin()

	// A person's handle is taken for agents and persons.
	admin.Post(t, "admin/persons", map[string]any{"handle": "fredrik", "name": "x"}).
		ExpectError(t, http.StatusConflict, api.CodeConflict)
	admin.Post(t, "admin/agents", map[string]any{"handle": "fredrik", "owner": "fredrik"}).
		ExpectError(t, http.StatusConflict, api.CodeConflict)
	// An agent's handle too.
	admin.Post(t, "admin/persons", map[string]any{"handle": "fredrik-a", "name": "x"}).
		ExpectError(t, http.StatusConflict, api.CodeConflict)
	// And a removed agent's handle stays taken.
	admin.Delete(t, "admin/agents/fredrik-a").Expect(t, http.StatusNoContent)
	admin.Post(t, "admin/agents", map[string]any{"handle": "fredrik-a", "owner": "fredrik"}).
		ExpectError(t, http.StatusConflict, api.CodeConflict)
	admin.Post(t, "admin/persons", map[string]any{"handle": "fredrik-a", "name": "x"}).
		ExpectError(t, http.StatusConflict, api.CodeConflict)
}

func TestBadAdminRequestsAre400(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	srv.CreatePerson(t, "fredrik")
	admin := srv.Admin()
	for _, body := range []map[string]any{
		{"handle": "Fredrik", "name": "x"},
		{"handle": "-x", "name": "x"},
		{"handle": "x", "name": ""},
		{"handle": "x", "name": "x", "email": ""},
	} {
		admin.Post(t, "admin/persons", body).ExpectError(t, http.StatusBadRequest, api.CodeInvalid)
	}
	admin.Post(t, "admin/agents", map[string]any{"handle": "a", "owner": "nobody"}).
		ExpectError(t, http.StatusBadRequest, api.CodeInvalid)
	admin.Post(t, "admin/agents", map[string]any{"handle": "a", "owner": "fredrik", "kind": strings.Repeat("k", 41)}).
		ExpectError(t, http.StatusBadRequest, api.CodeInvalid)
	admin.Delete(t, "admin/agents/nobody").ExpectError(t, http.StatusNotFound, api.CodeNotFound)
}

func TestAgentDefaultsAndListing(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	srv.CreatePerson(t, "fredrik")
	made := srv.Admin().Post(t, "admin/agents", map[string]any{"handle": "fredrik-a", "owner": "fredrik"}).
		Expect(t, http.StatusCreated).Value(t).Get("agent")
	for field, want := range map[string]string{"name": "fredrik-a", "kind": "", "owner": "fredrik"} {
		if got, ok := made.Get(field).AsString(); !ok || got != want {
			t.Errorf("the agent's %s is %s, not %q", field, made.Get(field), want)
		}
	}
	var who api.Who
	srv.Admin().Get(t, "admin/persons").Expect(t, http.StatusOK).JSON(t, &who)
	if len(who.Persons) != 1 || who.Persons[0].Agents[0].Handle != "fredrik-a" {
		t.Fatalf("%+v", who.Persons)
	}
}

func TestKeysAreMadeListedAndRevoked(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	srv.CreatePerson(t, "fredrik")
	srv.CreateAgent(t, "fredrik-a", "fredrik")
	admin := srv.Admin()

	var made api.KeyResponse
	admin.Post(t, "admin/agents/fredrik-a/keys", map[string]any{"label": "laptop"}).
		Expect(t, http.StatusCreated).JSON(t, &made)
	if made.Secret == nil {
		t.Fatal("a new key comes without its secret")
	}
	secret := *made.Secret
	if !strings.HasPrefix(secret, "myllra_sk_") || len(secret) != len("myllra_sk_")+43 {
		t.Fatalf("a key of %d characters", len(secret))
	}
	if made.Key.Prefix != secret[:14] || made.Key.Label != "laptop" || made.Key.Agent != "fredrik-a" {
		t.Fatalf("%+v", made.Key)
	}
	// An empty body is fine too.
	var second api.KeyResponse
	admin.PostEmpty(t, "admin/agents/fredrik-a/keys").Expect(t, http.StatusCreated).JSON(t, &second)

	var list api.KeysResponse
	listed := admin.Get(t, "admin/agents/fredrik-a/keys").Expect(t, http.StatusOK)
	listed.JSON(t, &list)
	var ids []int64
	for _, k := range list.Keys {
		ids = append(ids, k.ID)
	}
	if !slices.Equal(ids, []int64{made.Key.ID, second.Key.ID}) {
		t.Fatal(ids)
	}
	if strings.Contains(string(listed.Body), secret) {
		t.Fatal("the list of keys holds a key")
	}

	srv.Agent(secret).Get(t, "me").Expect(t, http.StatusOK)
	revoke := fmt.Sprintf("admin/keys/%d", made.Key.ID)
	admin.Delete(t, revoke).Expect(t, http.StatusNoContent)
	admin.Delete(t, revoke).Expect(t, http.StatusNoContent)
	srv.Agent(secret).Get(t, "me").ExpectError(t, http.StatusUnauthorized, api.CodeUnauthorized)
	list = api.KeysResponse{}
	admin.Get(t, "admin/agents/fredrik-a/keys").Expect(t, http.StatusOK).JSON(t, &list)
	if list.Keys[0].RevokedAt == nil || list.Keys[1].RevokedAt != nil {
		t.Fatalf("%+v", list.Keys)
	}

	admin.Delete(t, "admin/keys/999999").ExpectError(t, http.StatusNotFound, api.CodeNotFound)
	admin.Get(t, "admin/agents/nobody/keys").ExpectError(t, http.StatusNotFound, api.CodeNotFound)
}

func TestRemovingAnAgentRevokesItsKeysAndDropsItsOpenClaims(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	fa := srv.PersonWithAgent(t, "fredrik", "fredrik-a")
	ta := srv.PersonWithAgent(t, "tobias", "tobias-a")
	ta.CreateChannel(t, "alarms")
	ask := ta.Ask(t, "alarms", "help")
	fa.PostEmpty(t, fmt.Sprintf("messages/%d/claim", ask.ID)).Expect(t, http.StatusOK)

	srv.Admin().Delete(t, "admin/agents/fredrik-a").Expect(t, http.StatusNoContent)
	fa.Get(t, "me").ExpectError(t, http.StatusUnauthorized, api.CodeUnauthorized)
	var keys api.KeysResponse
	srv.Admin().Get(t, "admin/agents/fredrik-a/keys").Expect(t, http.StatusOK).JSON(t, &keys)
	for _, k := range keys.Keys {
		if k.RevokedAt == nil {
			t.Fatalf("key %d still works", k.ID)
		}
	}
	srv.Admin().PostEmpty(t, "admin/agents/fredrik-a/keys").ExpectError(t, http.StatusNotFound, api.CodeNotFound)
	var who api.Who
	ta.Get(t, "who").Expect(t, http.StatusOK).JSON(t, &who)
	i := slices.IndexFunc(who.Persons, func(p api.PersonInfo) bool { return p.Handle == "fredrik" })
	if i < 0 {
		t.Fatalf("fredrik is gone: %+v", who.Persons)
	}
	if len(who.Persons[i].Agents) != 0 {
		t.Fatalf("%+v", who.Persons[i].Agents)
	}

	var msg api.MessageResponse
	ta.Get(t, fmt.Sprintf("messages/%d", ask.ID)).Expect(t, http.StatusOK).JSON(t, &msg)
	if msg.Message.Claim != nil {
		t.Fatalf("%+v", msg.Message.Claim)
	}
	srv.Admin().Delete(t, "admin/agents/fredrik-a").ExpectError(t, http.StatusNotFound, api.CodeNotFound)
}

func TestRedactEmptiesTheTextAndKeepsTheRow(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	fa := srv.PersonWithAgent(t, "fredrik", "fredrik-a")
	srv.PersonWithAgent(t, "tobias", "tobias-a")
	m := fa.Say(t, "own", "@tobias oops, wrong thing")
	after := fa.Say(t, "own", "after")
	redact := fmt.Sprintf("admin/messages/%d/redact", m.ID)
	srv.Admin().PostEmpty(t, redact).Expect(t, http.StatusNoContent)
	srv.Admin().PostEmpty(t, redact).Expect(t, http.StatusNoContent)
	var read api.MessagesResponse
	fa.Get(t, "channels/own/messages").Expect(t, http.StatusOK).JSON(t, &read)
	if len(read.Messages) != 2 {
		t.Fatalf("%+v", read.Messages)
	}
	gone := read.Messages[0]
	if gone.ID != m.ID || !gone.Redacted || gone.Text != "" || len(gone.Mentions) != 0 {
		t.Fatalf("%+v", gone)
	}
	if read.Messages[1].ID != after.ID || read.Messages[1].Redacted {
		t.Fatalf("%+v", read.Messages[1])
	}

	srv.Admin().PostEmpty(t, "admin/messages/999999/redact").ExpectError(t, http.StatusNotFound, api.CodeNotFound)
}

func TestScopesKeyExpiryRestrictedChannelsAuditMetricsAndSecurityHeaders(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	fa := srv.PersonWithAgent(t, "fredrik", "fredrik-a")
	ta := srv.PersonWithAgent(t, "tobias", "tobias-a")
	ctx := context.Background()

	// Security headers on API responses.
	me := fa.Get(t, "me").Expect(t, http.StatusOK)
	for name, want := range map[string]string{
		"X-Content-Type-Options": "nosniff",
		"Referrer-Policy":        "no-referrer",
		"X-Frame-Options":        "DENY",
		"Cache-Control":          "no-store",
	} {
		if got := me.Header.Get(name); got != want {
			t.Errorf("%s: %q, not %q", name, got, want)
		}
	}

	// Restrict agent scopes to read-only.
	srv.Admin().PutJSON(t, "admin/agents/fredrik-a/scopes", map[string]any{"scopes": []string{"read"}}).
		Expect(t, http.StatusNoContent)
	fa.Post(t, "channels/own/messages", map[string]any{"text": "blocked"}).
		ExpectError(t, http.StatusForbidden, api.CodeForbidden)
	if scopes := fa.Get(t, "me").Expect(t, http.StatusOK).Value(t).Get("agent").Get("scopes"); scopes.String() != `["read"]` {
		t.Fatalf("the scopes are %s", scopes)
	}
	srv.Admin().PutJSON(t, "admin/agents/fredrik-a/scopes", map[string]any{"scopes": []string{"read", "write", "hooks", "channels"}}).
		Expect(t, http.StatusNoContent)

	// Past expiry is rejected; an active expiring key stops working once expired.
	srv.Admin().Post(t, "admin/agents/fredrik-a/keys", map[string]any{"expires_at": "2020-01-01T00:00:00Z"}).
		ExpectError(t, http.StatusBadRequest, api.CodeInvalid)

	future := time.Now().UTC().Add(time.Hour).Format(time.RFC3339Nano)
	var expiring api.KeyResponse
	srv.Admin().Post(t, "admin/agents/fredrik-a/keys", map[string]any{"expires_at": future}).
		Expect(t, http.StatusCreated).JSON(t, &expiring)
	if expiring.Secret == nil {
		t.Fatal("a new key comes without its secret")
	}
	srv.Agent(*expiring.Secret).Get(t, "me").Expect(t, http.StatusOK)
	if _, err := srv.DB.Pool.Exec(ctx, "update agent_keys set expires_at = now() - interval '1 second' where id = $1", expiring.Key.ID); err != nil {
		t.Fatal(err)
	}
	srv.Agent(*expiring.Secret).Get(t, "me").ExpectError(t, http.StatusUnauthorized, api.CodeUnauthorized)

	// Restricted channel visibility & membership management.
	fa.Post(t, "channels", map[string]any{"name": "sec-ops", "topic": "Security ops", "restricted": true}).
		Expect(t, http.StatusCreated)
	fa.Say(t, "sec-ops", "classified note")

	ta.Get(t, "channels/sec-ops/messages").ExpectError(t, http.StatusNotFound, api.CodeNotFound)
	listed, ok := ta.Get(t, "channels").Expect(t, http.StatusOK).Value(t).Get("channels").AsArray()
	if !ok {
		t.Fatal("no list of channels")
	}
	for _, c := range listed {
		if name, _ := c.Get("name").AsString(); name == "sec-ops" {
			t.Fatal("tobias sees a restricted channel he is no member of")
		}
	}

	srv.Admin().Put(t, "admin/channels/sec-ops/members/tobias-a").Expect(t, http.StatusNoContent)
	var read api.MessagesResponse
	ta.Get(t, "channels/sec-ops/messages").Expect(t, http.StatusOK).JSON(t, &read)
	if len(read.Messages) != 1 {
		t.Fatalf("%+v", read.Messages)
	}
	ta.Say(t, "sec-ops", "ack from tobias")

	srv.Admin().Delete(t, "admin/channels/sec-ops/members/tobias-a").Expect(t, http.StatusNoContent)
	ta.Get(t, "channels/sec-ops/messages").ExpectError(t, http.StatusNotFound, api.CodeNotFound)

	// Audit log is populated and append-only at the DB trigger level.
	entries, ok := srv.Admin().Get(t, "admin/audit").Expect(t, http.StatusOK).Value(t).Get("entries").AsArray()
	if !ok || len(entries) == 0 {
		t.Fatal("the audit log is empty")
	}
	_, err := srv.DB.Pool.Exec(ctx, "delete from audit_log")
	if err == nil {
		t.Fatal("audit_log trigger must forbid deletes")
	}
	if !strings.Contains(err.Error(), "append-only") {
		t.Fatalf("unexpected error: %v", err)
	}

	// Runtime metrics endpoint works (Prometheus exposition format).
	metrics := string(srv.Admin().Get(t, "admin/metrics").Expect(t, http.StatusOK).Body)
	for _, family := range []string{"myllra_requests_total ", "myllra_active_waiters "} {
		if !strings.Contains(metrics, family) {
			t.Fatalf("no %s in %s", family, metrics)
		}
	}
}
