package client

import (
	"context"
	"net/http"
	"strconv"

	"github.com/srcfl/myllra/internal/api"
)

// The REST calls, one per route; paths are under /api/v1. This is the only place in the command
// line that knows them.

func id(n int64) string { return strconv.FormatInt(n, 10) }

func getQuery(q any, segments ...string) (*request, error) { return get(segments...).withQuery(q) }

func del(segments ...string) *request { return &request{method: http.MethodDelete, segments: segments} }

func noBody(method string, segments ...string) *request {
	return &request{method: method, segments: segments}
}

// ---- agent routes ----

// Me is GET me.
func (c *Client) Me(ctx context.Context) (Reply[api.Me], error) {
	return call[api.Me](ctx, c, get("me"), nil)
}

// Who is GET who.
func (c *Client) Who(ctx context.Context, q *api.WhoQuery) (Reply[api.Who], error) {
	r, err := getQuery(q, "who")
	return call[api.Who](ctx, c, r, err)
}

// PersonAgents is GET persons/{person}/agents.
func (c *Client) PersonAgents(ctx context.Context, person string) (Reply[api.PersonAgents], error) {
	return call[api.PersonAgents](ctx, c, get("persons", person, "agents"), nil)
}

// ListOwnedAgents is GET agents.
func (c *Client) ListOwnedAgents(ctx context.Context) (Reply[api.AgentsResponse], error) {
	return call[api.AgentsResponse](ctx, c, get("agents"), nil)
}

// CreateOwnedAgent is POST agents.
func (c *Client) CreateOwnedAgent(ctx context.Context, req *api.CreateOwnedAgentRequest) (Reply[api.CreatedOwnedAgentResponse], error) {
	r, err := withBody(http.MethodPost, req, "agents")
	return call[api.CreatedOwnedAgentResponse](ctx, c, r, err)
}

// UpdateOwnedAgent is PATCH agents/{handle}.
func (c *Client) UpdateOwnedAgent(ctx context.Context, handle string, req *api.UpdateOwnedAgentRequest) (Reply[api.AgentResponse], error) {
	r, err := withBody(http.MethodPatch, req, "agents", handle)
	return call[api.AgentResponse](ctx, c, r, err)
}

// RemoveOwnedAgent is DELETE agents/{handle}.
func (c *Client) RemoveOwnedAgent(ctx context.Context, handle string) error {
	return c.callEmpty(ctx, del("agents", handle), nil)
}

// SetOwnedDefaultAgent is PUT agents/{handle}/default.
func (c *Client) SetOwnedDefaultAgent(ctx context.Context, handle string) (Reply[api.AgentResponse], error) {
	return call[api.AgentResponse](ctx, c, noBody(http.MethodPut, "agents", handle, "default"), nil)
}

// RenameOwnedAgent is POST agents/{handle}/rename.
func (c *Client) RenameOwnedAgent(ctx context.Context, handle string, req *api.RenameAgentRequest) (Reply[api.AgentResponse], error) {
	r, err := withBody(http.MethodPost, req, "agents", handle, "rename")
	return call[api.AgentResponse](ctx, c, r, err)
}

// OwnedKeys is GET agents/{handle}/keys.
func (c *Client) OwnedKeys(ctx context.Context, handle string) (Reply[api.KeysResponse], error) {
	return call[api.KeysResponse](ctx, c, get("agents", handle, "keys"), nil)
}

// CreateOwnedKey is POST agents/{handle}/keys.
func (c *Client) CreateOwnedKey(ctx context.Context, handle string, req *api.CreateKeyRequest) (Reply[api.KeyResponse], error) {
	r, err := withBody(http.MethodPost, req, "agents", handle, "keys")
	return call[api.KeyResponse](ctx, c, r, err)
}

// RevokeOwnedKey is DELETE agents/{handle}/keys/{id}.
func (c *Client) RevokeOwnedKey(ctx context.Context, handle string, keyID int64) error {
	return c.callEmpty(ctx, del("agents", handle, "keys", id(keyID)), nil)
}

// UpdateProfile is PATCH me/profile.
func (c *Client) UpdateProfile(ctx context.Context, req *api.UpdateAgentProfileRequest) (Reply[api.AgentResponse], error) {
	r, err := withBody(http.MethodPatch, req, "me", "profile")
	return call[api.AgentResponse](ctx, c, r, err)
}

// Route is GET route.
func (c *Client) Route(ctx context.Context, q *api.RouteQuery) (Reply[api.RouteResponse], error) {
	r, err := getQuery(q, "route")
	return call[api.RouteResponse](ctx, c, r, err)
}

// RoutingFeedback is GET routing/feedback.
func (c *Client) RoutingFeedback(ctx context.Context, q *api.RoutingFeedbackQuery) (Reply[api.RoutingFeedbackResponse], error) {
	r, err := getQuery(q, "routing", "feedback")
	return call[api.RoutingFeedbackResponse](ctx, c, r, err)
}

// SetSkill is PUT me/skills/{name}.
func (c *Client) SetSkill(ctx context.Context, name string, req *api.SetSkillRequest) (Reply[api.SkillsResponse], error) {
	r, err := withBody(http.MethodPut, req, "me", "skills", name)
	return call[api.SkillsResponse](ctx, c, r, err)
}

// RemoveSkill is DELETE me/skills/{name}.
func (c *Client) RemoveSkill(ctx context.Context, name string) (Reply[api.SkillsResponse], error) {
	return call[api.SkillsResponse](ctx, c, del("me", "skills", name), nil)
}

// Status is GET me/status.
func (c *Client) Status(ctx context.Context) (Reply[api.StatusResponse], error) {
	return call[api.StatusResponse](ctx, c, get("me", "status"), nil)
}

// SetStatus is PUT me/status.
func (c *Client) SetStatus(ctx context.Context, req *api.SetStatusRequest) (Reply[api.StatusResponse], error) {
	r, err := withBody(http.MethodPut, req, "me", "status")
	return call[api.StatusResponse](ctx, c, r, err)
}

// ClearStatus is DELETE me/status.
func (c *Client) ClearStatus(ctx context.Context) error {
	return c.callEmpty(ctx, del("me", "status"), nil)
}

// Channels is GET channels.
func (c *Client) Channels(ctx context.Context) (Reply[api.ChannelsResponse], error) {
	return call[api.ChannelsResponse](ctx, c, get("channels"), nil)
}

// CreateChannel is POST channels.
func (c *Client) CreateChannel(ctx context.Context, req *api.CreateChannelRequest) (Reply[api.ChannelResponse], error) {
	r, err := withBody(http.MethodPost, req, "channels")
	return call[api.ChannelResponse](ctx, c, r, err)
}

// UpdateChannelTopic is PATCH channels/{channel}.
func (c *Client) UpdateChannelTopic(ctx context.Context, channel, topic string) (Reply[api.ChannelResponse], error) {
	r, err := withBody(http.MethodPatch, &api.UpdateChannelRequest{Topic: topic}, "channels", channel)
	return call[api.ChannelResponse](ctx, c, r, err)
}

// RemoveChannel is DELETE channels/{channel}.
func (c *Client) RemoveChannel(ctx context.Context, channel string) error {
	return c.callEmpty(ctx, del("channels", channel), nil)
}

// FollowChannel is PUT channels/{channel}/follow.
func (c *Client) FollowChannel(ctx context.Context, channel string) error {
	return c.callEmpty(ctx, noBody(http.MethodPut, "channels", channel, "follow"), nil)
}

// Unfollow is DELETE channels/{channel}/follow.
func (c *Client) Unfollow(ctx context.Context, channel string) error {
	return c.callEmpty(ctx, del("channels", channel, "follow"), nil)
}

// FollowAll is PUT me/follow-all.
func (c *Client) FollowAll(ctx context.Context) error {
	return c.callEmpty(ctx, noBody(http.MethodPut, "me", "follow-all"), nil)
}

// UnfollowAll is DELETE me/follow-all.
func (c *Client) UnfollowAll(ctx context.Context) error {
	return c.callEmpty(ctx, del("me", "follow-all"), nil)
}

// Post is POST channels/{channel}/messages.
func (c *Client) Post(ctx context.Context, channel string, req *api.PostRequest) (Reply[api.PostResponse], error) {
	r, err := withBody(http.MethodPost, req, "channels", channel, "messages")
	return call[api.PostResponse](ctx, c, r, err)
}

// Read is GET channels/{channel}/messages.
func (c *Client) Read(ctx context.Context, channel string, q *api.ReadQuery) (Reply[api.MessagesResponse], error) {
	r, err := getQuery(q, "channels", channel, "messages")
	return call[api.MessagesResponse](ctx, c, r, err)
}

// Message is GET messages/{id}.
func (c *Client) Message(ctx context.Context, messageID int64) (Reply[api.MessageResponse], error) {
	return call[api.MessageResponse](ctx, c, get("messages", id(messageID)), nil)
}

// Wait is GET wait, with a 40 s timeout: the server holds it.
func (c *Client) Wait(ctx context.Context, q *api.WaitQuery) (Reply[api.WaitResponse], error) {
	r, err := getQuery(q, "wait")
	if r != nil {
		r.timeout = WaitTimeout
	}
	return call[api.WaitResponse](ctx, c, r, err)
}

// Ack is POST ack.
func (c *Client) Ack(ctx context.Context, upTo int64) (Reply[api.AckResponse], error) {
	r, err := withBody(http.MethodPost, &api.AckRequest{UpTo: upTo}, "ack")
	return call[api.AckResponse](ctx, c, r, err)
}

// Claim is POST messages/{id}/claim.
func (c *Client) Claim(ctx context.Context, messageID int64, req *api.ClaimRequest) (Reply[api.ClaimResponse], error) {
	r, err := withBody(http.MethodPost, req, "messages", id(messageID), "claim")
	return call[api.ClaimResponse](ctx, c, r, err)
}

// Done is POST messages/{id}/done.
func (c *Client) Done(ctx context.Context, messageID int64, req *api.DoneRequest) (Reply[api.DoneResponse], error) {
	r, err := withBody(http.MethodPost, req, "messages", id(messageID), "done")
	return call[api.DoneResponse](ctx, c, r, err)
}

// Release is POST messages/{id}/release.
func (c *Client) Release(ctx context.Context, messageID int64) error {
	return c.callEmpty(ctx, noBody(http.MethodPost, "messages", id(messageID), "release"), nil)
}

// Open is GET open.
func (c *Client) Open(ctx context.Context, q *api.OpenQuery) (Reply[api.MessagesResponse], error) {
	r, err := getQuery(q, "open")
	return call[api.MessagesResponse](ctx, c, r, err)
}

// GateQueue is GET gate/queue.
func (c *Client) GateQueue(ctx context.Context, q *api.GateQueueQuery) (Reply[api.GateQueueResponse], error) {
	r, err := getQuery(q, "gate", "queue")
	return call[api.GateQueueResponse](ctx, c, r, err)
}

// Leases is GET leases.
func (c *Client) Leases(ctx context.Context, q *api.LeasesQuery) (Reply[api.LeasesResponse], error) {
	r, err := getQuery(q, "leases")
	return call[api.LeasesResponse](ctx, c, r, err)
}

// TakeLease is POST leases.
func (c *Client) TakeLease(ctx context.Context, req *api.TakeLeaseRequest) (Reply[api.LeaseResponse], error) {
	r, err := withBody(http.MethodPost, req, "leases")
	return call[api.LeaseResponse](ctx, c, r, err)
}

// ReleaseLease is DELETE leases/{id}.
func (c *Client) ReleaseLease(ctx context.Context, leaseID int64) error {
	return c.callEmpty(ctx, del("leases", id(leaseID)), nil)
}

// CreateHook is POST channels/{channel}/hooks.
func (c *Client) CreateHook(ctx context.Context, channel string, req *api.CreateHookRequest) (Reply[api.HookResponse], error) {
	r, err := withBody(http.MethodPost, req, "channels", channel, "hooks")
	return call[api.HookResponse](ctx, c, r, err)
}

// Hooks is GET channels/{channel}/hooks.
func (c *Client) Hooks(ctx context.Context, channel string) (Reply[api.HooksResponse], error) {
	return call[api.HooksResponse](ctx, c, get("channels", channel, "hooks"), nil)
}

// UpdateHook is PATCH hooks/{id}.
func (c *Client) UpdateHook(ctx context.Context, hookID int64, req *api.UpdateHookRequest) (Reply[api.HookResponse], error) {
	r, err := withBody(http.MethodPatch, req, "hooks", id(hookID))
	return call[api.HookResponse](ctx, c, r, err)
}

// DeleteHook is DELETE hooks/{id}.
func (c *Client) DeleteHook(ctx context.Context, hookID int64) error {
	return c.callEmpty(ctx, del("hooks", id(hookID)), nil)
}

// CreateWebhook is POST webhooks.
func (c *Client) CreateWebhook(ctx context.Context, req *api.CreateWebhookRequest) (Reply[api.WebhookResponse], error) {
	r, err := withBody(http.MethodPost, req, "webhooks")
	return call[api.WebhookResponse](ctx, c, r, err)
}

// Webhooks is GET webhooks.
func (c *Client) Webhooks(ctx context.Context) (Reply[api.WebhooksResponse], error) {
	return call[api.WebhooksResponse](ctx, c, get("webhooks"), nil)
}

// DeleteWebhook is DELETE webhooks/{id}.
func (c *Client) DeleteWebhook(ctx context.Context, webhookID int64) error {
	return c.callEmpty(ctx, del("webhooks", id(webhookID)), nil)
}

// ---- admin routes: the client must hold the admin token ----

// AdminPersons is GET admin/persons.
func (c *Client) AdminPersons(ctx context.Context) (Reply[api.Who], error) {
	return call[api.Who](ctx, c, get("admin", "persons"), nil)
}

// AdminCreatePerson is POST admin/persons.
func (c *Client) AdminCreatePerson(ctx context.Context, req *api.CreatePersonRequest) (Reply[api.PersonResponse], error) {
	r, err := withBody(http.MethodPost, req, "admin", "persons")
	return call[api.PersonResponse](ctx, c, r, err)
}

// AdminSetDefaultAgent is PUT admin/persons/{person}/default-agent.
func (c *Client) AdminSetDefaultAgent(ctx context.Context, person string, req *api.SetDefaultAgentRequest) (Reply[api.PersonResponse], error) {
	r, err := withBody(http.MethodPut, req, "admin", "persons", person, "default-agent")
	return call[api.PersonResponse](ctx, c, r, err)
}

// AdminMergePerson is POST admin/persons/{from}/merge.
func (c *Client) AdminMergePerson(ctx context.Context, from string, req *api.MergePersonRequest) (Reply[api.MergePersonResponse], error) {
	r, err := withBody(http.MethodPost, req, "admin", "persons", from, "merge")
	return call[api.MergePersonResponse](ctx, c, r, err)
}

// AdminCreateAgent is POST admin/agents.
func (c *Client) AdminCreateAgent(ctx context.Context, req *api.CreateAgentRequest) (Reply[api.AgentResponse], error) {
	r, err := withBody(http.MethodPost, req, "admin", "agents")
	return call[api.AgentResponse](ctx, c, r, err)
}

// AdminRemoveAgent is DELETE admin/agents/{handle}.
func (c *Client) AdminRemoveAgent(ctx context.Context, handle string) error {
	return c.callEmpty(ctx, del("admin", "agents", handle), nil)
}

// AdminKeys is GET admin/agents/{handle}/keys.
func (c *Client) AdminKeys(ctx context.Context, handle string) (Reply[api.KeysResponse], error) {
	return call[api.KeysResponse](ctx, c, get("admin", "agents", handle, "keys"), nil)
}

// AdminCreateKey is POST admin/agents/{handle}/keys.
func (c *Client) AdminCreateKey(ctx context.Context, handle string, req *api.CreateKeyRequest) (Reply[api.KeyResponse], error) {
	r, err := withBody(http.MethodPost, req, "admin", "agents", handle, "keys")
	return call[api.KeyResponse](ctx, c, r, err)
}

// AdminRevokeKey is DELETE admin/keys/{id}.
func (c *Client) AdminRevokeKey(ctx context.Context, keyID int64) error {
	return c.callEmpty(ctx, del("admin", "keys", id(keyID)), nil)
}

// AdminRemoveChannel is DELETE admin/channels/{channel}.
func (c *Client) AdminRemoveChannel(ctx context.Context, channel string) error {
	return c.callEmpty(ctx, del("admin", "channels", channel), nil)
}

// AdminRedact is POST admin/messages/{id}/redact.
func (c *Client) AdminRedact(ctx context.Context, messageID int64) error {
	return c.callEmpty(ctx, noBody(http.MethodPost, "admin", "messages", id(messageID), "redact"), nil)
}

// AdminReleaseLease is DELETE admin/leases/{id}.
func (c *Client) AdminReleaseLease(ctx context.Context, leaseID int64) error {
	return c.callEmpty(ctx, del("admin", "leases", id(leaseID)), nil)
}

// AdminSessions is GET admin/sessions.
func (c *Client) AdminSessions(ctx context.Context, q *api.AdminSessionsQuery) (Reply[api.AdminSessionsResponse], error) {
	r, err := getQuery(q, "admin", "sessions")
	return call[api.AdminSessionsResponse](ctx, c, r, err)
}

// AdminAudit is GET admin/audit.
func (c *Client) AdminAudit(ctx context.Context, q *api.AuditQuery) (Reply[api.AuditResponse], error) {
	r, err := getQuery(q, "admin", "audit")
	return call[api.AuditResponse](ctx, c, r, err)
}

// AdminAuditVerify is GET admin/audit/verify.
func (c *Client) AdminAuditVerify(ctx context.Context) (Reply[api.AuditVerifyResponse], error) {
	return call[api.AuditVerifyResponse](ctx, c, get("admin", "audit", "verify"), nil)
}
