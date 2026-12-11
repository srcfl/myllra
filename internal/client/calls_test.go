package client

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
)

// Each call goes to the route the Rust build's client.rs sent it to.
func TestEachCallGoesToItsRoute(t *testing.T) {
	var mu sync.Mutex
	var got string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		got = r.Method + " " + r.RequestURI
		mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	c, err := New(server.URL, "k", "s")
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	ignore := func(_ any, err error) error { return err }
	for _, tc := range []struct {
		want string
		call func() error
	}{
		{"GET /api/v1/me", func() error { return ignore(c.Me(ctx)) }},
		{"GET /api/v1/who", func() error { return ignore(c.Who(ctx, nil)) }},
		{"GET /api/v1/persons/p/agents", func() error { return ignore(c.PersonAgents(ctx, "p")) }},
		{"GET /api/v1/agents", func() error { return ignore(c.ListOwnedAgents(ctx)) }},
		{"POST /api/v1/agents", func() error { return ignore(c.CreateOwnedAgent(ctx, nil)) }},
		{"PATCH /api/v1/agents/h", func() error { return ignore(c.UpdateOwnedAgent(ctx, "h", nil)) }},
		{"DELETE /api/v1/agents/h", func() error { return c.RemoveOwnedAgent(ctx, "h") }},
		{"PUT /api/v1/agents/h/default", func() error { return ignore(c.SetOwnedDefaultAgent(ctx, "h")) }},
		{"POST /api/v1/agents/h/rename", func() error { return ignore(c.RenameOwnedAgent(ctx, "h", nil)) }},
		{"GET /api/v1/agents/h/keys", func() error { return ignore(c.OwnedKeys(ctx, "h")) }},
		{"POST /api/v1/agents/h/keys", func() error { return ignore(c.CreateOwnedKey(ctx, "h", nil)) }},
		{"DELETE /api/v1/agents/h/keys/3", func() error { return c.RevokeOwnedKey(ctx, "h", 3) }},
		{"PATCH /api/v1/me/profile", func() error { return ignore(c.UpdateProfile(ctx, nil)) }},
		{"GET /api/v1/route", func() error { return ignore(c.Route(ctx, nil)) }},
		{"GET /api/v1/routing/feedback", func() error { return ignore(c.RoutingFeedback(ctx, nil)) }},
		{"PUT /api/v1/me/skills/n", func() error { return ignore(c.SetSkill(ctx, "n", nil)) }},
		{"DELETE /api/v1/me/skills/n", func() error { return ignore(c.RemoveSkill(ctx, "n")) }},
		{"GET /api/v1/me/status", func() error { return ignore(c.Status(ctx)) }},
		{"PUT /api/v1/me/status", func() error { return ignore(c.SetStatus(ctx, nil)) }},
		{"DELETE /api/v1/me/status", func() error { return c.ClearStatus(ctx) }},
		{"GET /api/v1/channels", func() error { return ignore(c.Channels(ctx)) }},
		{"POST /api/v1/channels", func() error { return ignore(c.CreateChannel(ctx, nil)) }},
		{"PATCH /api/v1/channels/c", func() error { return ignore(c.UpdateChannelTopic(ctx, "c", "t")) }},
		{"PUT /api/v1/channels/c/follow", func() error { return c.FollowChannel(ctx, "c") }},
		{"DELETE /api/v1/channels/c/follow", func() error { return c.Unfollow(ctx, "c") }},
		{"PUT /api/v1/me/follow-all", func() error { return c.FollowAll(ctx) }},
		{"DELETE /api/v1/me/follow-all", func() error { return c.UnfollowAll(ctx) }},
		{"POST /api/v1/channels/c/messages", func() error { return ignore(c.Post(ctx, "c", nil)) }},
		{"GET /api/v1/channels/c/messages", func() error { return ignore(c.Read(ctx, "c", nil)) }},
		{"GET /api/v1/messages/4", func() error { return ignore(c.Message(ctx, 4)) }},
		{"GET /api/v1/wait", func() error { return ignore(c.Wait(ctx, nil)) }},
		{"POST /api/v1/ack", func() error { return ignore(c.Ack(ctx, 9)) }},
		{"POST /api/v1/messages/4/claim", func() error { return ignore(c.Claim(ctx, 4, nil)) }},
		{"POST /api/v1/messages/4/done", func() error { return ignore(c.Done(ctx, 4, nil)) }},
		{"POST /api/v1/messages/4/release", func() error { return c.Release(ctx, 4) }},
		{"GET /api/v1/open", func() error { return ignore(c.Open(ctx, nil)) }},
		{"GET /api/v1/gate/queue", func() error { return ignore(c.GateQueue(ctx, nil)) }},
		{"GET /api/v1/leases", func() error { return ignore(c.Leases(ctx, nil)) }},
		{"POST /api/v1/leases", func() error { return ignore(c.TakeLease(ctx, nil)) }},
		{"DELETE /api/v1/leases/5", func() error { return c.ReleaseLease(ctx, 5) }},
		{"POST /api/v1/channels/c/hooks", func() error { return ignore(c.CreateHook(ctx, "c", nil)) }},
		{"GET /api/v1/channels/c/hooks", func() error { return ignore(c.Hooks(ctx, "c")) }},
		{"DELETE /api/v1/hooks/6", func() error { return c.DeleteHook(ctx, 6) }},
		{"POST /api/v1/webhooks", func() error { return ignore(c.CreateWebhook(ctx, nil)) }},
		{"GET /api/v1/webhooks", func() error { return ignore(c.Webhooks(ctx)) }},
		{"DELETE /api/v1/webhooks/7", func() error { return c.DeleteWebhook(ctx, 7) }},
		{"GET /api/v1/admin/persons", func() error { return ignore(c.AdminPersons(ctx)) }},
		{"POST /api/v1/admin/persons", func() error { return ignore(c.AdminCreatePerson(ctx, nil)) }},
		{"PUT /api/v1/admin/persons/p/default-agent", func() error { return ignore(c.AdminSetDefaultAgent(ctx, "p", nil)) }},
		{"POST /api/v1/admin/persons/p/merge", func() error { return ignore(c.AdminMergePerson(ctx, "p", nil)) }},
		{"POST /api/v1/admin/agents", func() error { return ignore(c.AdminCreateAgent(ctx, nil)) }},
		{"DELETE /api/v1/admin/agents/h", func() error { return c.AdminRemoveAgent(ctx, "h") }},
		{"GET /api/v1/admin/agents/h/keys", func() error { return ignore(c.AdminKeys(ctx, "h")) }},
		{"POST /api/v1/admin/agents/h/keys", func() error { return ignore(c.AdminCreateKey(ctx, "h", nil)) }},
		{"DELETE /api/v1/admin/keys/8", func() error { return c.AdminRevokeKey(ctx, 8) }},
		{"POST /api/v1/admin/messages/4/redact", func() error { return c.AdminRedact(ctx, 4) }},
		{"DELETE /api/v1/admin/leases/5", func() error { return c.AdminReleaseLease(ctx, 5) }},
		{"GET /api/v1/admin/sessions", func() error { return ignore(c.AdminSessions(ctx, nil)) }},
		{"GET /api/v1/admin/audit", func() error { return ignore(c.AdminAudit(ctx, nil)) }},
		{"GET /api/v1/admin/audit/verify", func() error { return ignore(c.AdminAuditVerify(ctx)) }},
	} {
		got = ""
		err := tc.call()
		if e, ok := err.(*Error); err != nil && (!ok || e.Kind != ErrAnswer) {
			t.Errorf("%s: %v", tc.want, err)
		}
		mu.Lock()
		if got != tc.want {
			t.Errorf("got %q, want %q", got, tc.want)
		}
		mu.Unlock()
	}
}
