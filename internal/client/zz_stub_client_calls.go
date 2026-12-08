package client

import (
	"context"

	"github.com/srcfl/myllra/internal/api"
)

// The REST calls, one per route; paths are under /api/v1.

// Me is GET me.
func (c *Client) Me(ctx context.Context) (Reply[api.Me], error) { panic("not ported: client") }

// Who is GET who.
func (c *Client) Who(ctx context.Context, q *api.WhoQuery) (Reply[api.Who], error) {
	panic("not ported: client")
}

// PersonAgents is GET persons/{person}/agents.
func (c *Client) PersonAgents(ctx context.Context, person string) (Reply[api.PersonAgents], error) {
	panic("not ported: client")
}

// ListOwnedAgents is GET agents.
func (c *Client) ListOwnedAgents(ctx context.Context) (Reply[api.AgentsResponse], error) {
	panic("not ported: client")
}

// CreateOwnedAgent is POST agents.
func (c *Client) CreateOwnedAgent(ctx context.Context, req *api.CreateOwnedAgentRequest) (Reply[api.CreatedOwnedAgentResponse], error) {
	panic("not ported: client")
}

// UpdateOwnedAgent is PATCH agents/{handle}.
func (c *Client) UpdateOwnedAgent(ctx context.Context, handle string, req *api.UpdateAgentProfileRequest) (Reply[api.AgentResponse], error) {
	panic("not ported: client")
}

// OwnedKeys is GET agents/{handle}/keys.
func (c *Client) OwnedKeys(ctx context.Context, handle string) (Reply[api.KeysResponse], error) {
	panic("not ported: client")
}

// CreateOwnedKey is POST agents/{handle}/keys.
func (c *Client) CreateOwnedKey(ctx context.Context, handle string, req *api.CreateKeyRequest) (Reply[api.KeyResponse], error) {
	panic("not ported: client")
}

// RevokeOwnedKey is DELETE agents/{handle}/keys/{id}.
func (c *Client) RevokeOwnedKey(ctx context.Context, handle string, id int64) error {
	panic("not ported: client")
}

// UpdateProfile is PATCH me/profile.
func (c *Client) UpdateProfile(ctx context.Context, req *api.UpdateAgentProfileRequest) (Reply[api.AgentResponse], error) {
	panic("not ported: client")
}

// Route is GET route.
func (c *Client) Route(ctx context.Context, q *api.RouteQuery) (Reply[api.RouteResponse], error) {
	panic("not ported: client")
}

// RoutingFeedback is GET routing/feedback.
func (c *Client) RoutingFeedback(ctx context.Context, q *api.RoutingFeedbackQuery) (Reply[api.RoutingFeedbackResponse], error) {
	panic("not ported: client")
}

// SetSkill is PUT me/skills/{name}.
func (c *Client) SetSkill(ctx context.Context, name string, req *api.SetSkillRequest) (Reply[api.SkillsResponse], error) {
	panic("not ported: client")
}

// RemoveSkill is DELETE me/skills/{name}.
func (c *Client) RemoveSkill(ctx context.Context, name string) (Reply[api.SkillsResponse], error) {
	panic("not ported: client")
}

// Channels is GET channels.
func (c *Client) Channels(ctx context.Context) (Reply[api.ChannelsResponse], error) {
	panic("not ported: client")
}

// CreateChannel is POST channels.
func (c *Client) CreateChannel(ctx context.Context, req *api.CreateChannelRequest) (Reply[api.ChannelResponse], error) {
	panic("not ported: client")
}

// UpdateChannelTopic is PATCH channels/{channel}.
func (c *Client) UpdateChannelTopic(ctx context.Context, channel, topic string) (Reply[api.ChannelResponse], error) {
	panic("not ported: client")
}

// FollowChannel is PUT channels/{channel}/follow.
func (c *Client) FollowChannel(ctx context.Context, channel string) error {
	panic("not ported: client")
}

// Unfollow is DELETE channels/{channel}/follow.
func (c *Client) Unfollow(ctx context.Context, channel string) error { panic("not ported: client") }

// FollowAll is PUT me/follow-all.
func (c *Client) FollowAll(ctx context.Context) error { panic("not ported: client") }

// UnfollowAll is DELETE me/follow-all.
func (c *Client) UnfollowAll(ctx context.Context) error { panic("not ported: client") }

// Post is POST channels/{channel}/messages.
func (c *Client) Post(ctx context.Context, channel string, req *api.PostRequest) (Reply[api.PostResponse], error) {
	panic("not ported: client")
}

// Read is GET channels/{channel}/messages.
func (c *Client) Read(ctx context.Context, channel string, q *api.ReadQuery) (Reply[api.MessagesResponse], error) {
	panic("not ported: client")
}

// Message is GET messages/{id}.
func (c *Client) Message(ctx context.Context, id int64) (Reply[api.MessageResponse], error) {
	panic("not ported: client")
}

// Wait is GET wait, with a 40 s timeout.
func (c *Client) Wait(ctx context.Context, q *api.WaitQuery) (Reply[api.WaitResponse], error) {
	panic("not ported: client")
}

// Ack is POST ack.
func (c *Client) Ack(ctx context.Context, upTo int64) (Reply[api.AckResponse], error) {
	panic("not ported: client")
}

// Claim is POST messages/{id}/claim.
func (c *Client) Claim(ctx context.Context, id int64, req *api.ClaimRequest) (Reply[api.ClaimResponse], error) {
	panic("not ported: client")
}

// Done is POST messages/{id}/done.
func (c *Client) Done(ctx context.Context, id int64, req *api.DoneRequest) (Reply[api.DoneResponse], error) {
	panic("not ported: client")
}

// Release is POST messages/{id}/release.
func (c *Client) Release(ctx context.Context, id int64) error { panic("not ported: client") }

// Open is GET open.
func (c *Client) Open(ctx context.Context, q *api.OpenQuery) (Reply[api.MessagesResponse], error) {
	panic("not ported: client")
}

// GateQueue is GET gate/queue.
func (c *Client) GateQueue(ctx context.Context, q *api.GateQueueQuery) (Reply[api.GateQueueResponse], error) {
	panic("not ported: client")
}

// Leases is GET leases.
func (c *Client) Leases(ctx context.Context, q *api.LeasesQuery) (Reply[api.LeasesResponse], error) {
	panic("not ported: client")
}

// TakeLease is POST leases.
func (c *Client) TakeLease(ctx context.Context, req *api.TakeLeaseRequest) (Reply[api.LeaseResponse], error) {
	panic("not ported: client")
}

// ReleaseLease is DELETE leases/{id}.
func (c *Client) ReleaseLease(ctx context.Context, id int64) error { panic("not ported: client") }

// CreateHook is POST channels/{channel}/hooks.
func (c *Client) CreateHook(ctx context.Context, channel string, req *api.CreateHookRequest) (Reply[api.HookResponse], error) {
	panic("not ported: client")
}

// Hooks is GET channels/{channel}/hooks.
func (c *Client) Hooks(ctx context.Context, channel string) (Reply[api.HooksResponse], error) {
	panic("not ported: client")
}

// DeleteHook is DELETE hooks/{id}.
func (c *Client) DeleteHook(ctx context.Context, id int64) error { panic("not ported: client") }

// CreateWebhook is POST webhooks.
func (c *Client) CreateWebhook(ctx context.Context, req *api.CreateWebhookRequest) (Reply[api.WebhookResponse], error) {
	panic("not ported: client")
}

// Webhooks is GET webhooks.
func (c *Client) Webhooks(ctx context.Context) (Reply[api.WebhooksResponse], error) {
	panic("not ported: client")
}

// DeleteWebhook is DELETE webhooks/{id}.
func (c *Client) DeleteWebhook(ctx context.Context, id int64) error { panic("not ported: client") }

// AdminPersons is GET admin/persons.
func (c *Client) AdminPersons(ctx context.Context) (Reply[api.Who], error) {
	panic("not ported: client")
}

// AdminCreatePerson is POST admin/persons.
func (c *Client) AdminCreatePerson(ctx context.Context, req *api.CreatePersonRequest) (Reply[api.PersonResponse], error) {
	panic("not ported: client")
}

// AdminSetDefaultAgent is PUT admin/persons/{person}/default-agent.
func (c *Client) AdminSetDefaultAgent(ctx context.Context, person string, req *api.SetDefaultAgentRequest) (Reply[api.PersonResponse], error) {
	panic("not ported: client")
}

// AdminMergePerson is POST admin/persons/{from}/merge.
func (c *Client) AdminMergePerson(ctx context.Context, from string, req *api.MergePersonRequest) (Reply[api.MergePersonResponse], error) {
	panic("not ported: client")
}

// AdminCreateAgent is POST admin/agents.
func (c *Client) AdminCreateAgent(ctx context.Context, req *api.CreateAgentRequest) (Reply[api.AgentResponse], error) {
	panic("not ported: client")
}

// AdminRemoveAgent is DELETE admin/agents/{handle}.
func (c *Client) AdminRemoveAgent(ctx context.Context, handle string) error {
	panic("not ported: client")
}

// AdminKeys is GET admin/agents/{handle}/keys.
func (c *Client) AdminKeys(ctx context.Context, handle string) (Reply[api.KeysResponse], error) {
	panic("not ported: client")
}

// AdminCreateKey is POST admin/agents/{handle}/keys.
func (c *Client) AdminCreateKey(ctx context.Context, handle string, req *api.CreateKeyRequest) (Reply[api.KeyResponse], error) {
	panic("not ported: client")
}

// AdminRevokeKey is DELETE admin/keys/{id}.
func (c *Client) AdminRevokeKey(ctx context.Context, id int64) error { panic("not ported: client") }

// AdminRedact is POST admin/messages/{id}/redact.
func (c *Client) AdminRedact(ctx context.Context, id int64) error { panic("not ported: client") }

// AdminReleaseLease is DELETE admin/leases/{id}.
func (c *Client) AdminReleaseLease(ctx context.Context, id int64) error { panic("not ported: client") }

// AdminSessions is GET admin/sessions.
func (c *Client) AdminSessions(ctx context.Context, q *api.AdminSessionsQuery) (Reply[api.AdminSessionsResponse], error) {
	panic("not ported: client")
}

// AdminAudit is GET admin/audit.
func (c *Client) AdminAudit(ctx context.Context, q *api.AuditQuery) (Reply[api.AuditResponse], error) {
	panic("not ported: client")
}

// AdminAuditVerify is GET admin/audit/verify.
func (c *Client) AdminAuditVerify(ctx context.Context) (Reply[api.AuditVerifyResponse], error) {
	panic("not ported: client")
}
