package core

import (
	"context"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/db"
)

// ---- access.rs ----

// ChannelRef is a channel the caller may see.
type ChannelRef struct {
	ID           int64
	Name         string
	Kind         api.ChannelKind
	PartnerOrgID *int64
}

// Channel resolves a channel name, or own, for c. Another person's own channel: 404.
func (s *Service) Channel(ctx context.Context, c *Caller, name string) (ChannelRef, error) {
	panic("not ported: messages")
}

// KindOf reads channels.kind.
func KindOf(kind string) api.ChannelKind { panic("not ported: messages") }

// MessageMeta is what claims and replies need to know of a message the caller may see.
type MessageMeta struct {
	ID, ChannelID int64
	Ask, Redacted bool
}

// IsOpenToClaims: a redacted ask counts as not an ask.
func (m MessageMeta) IsOpenToClaims() bool { return m.Ask && !m.Redacted }

// MessageMeta finds message id if c may see it; 404 otherwise.
func (s *Service) MessageMeta(ctx context.Context, c *Caller, id int64) (MessageMeta, error) {
	panic("not ported: messages")
}

// ---- render.rs ----

// MessageSelect is the select every message read starts with (ops/render.rs MESSAGE_SELECT).
const MessageSelect = ""

// MessagesByIDs renders messages, in the order of ids.
func MessagesByIDs(ctx context.Context, q db.Querier, ids []int64) ([]api.Message, error) {
	panic("not ported: messages")
}

// MessageByID renders one message.
func MessageByID(ctx context.Context, q db.Querier, id int64) (api.Message, error) {
	panic("not ported: messages")
}

// ClaimOf renders the claim on a message, if any.
func ClaimOf(ctx context.Context, q db.Querier, messageID int64) (*api.Claim, error) {
	panic("not ported: messages")
}

// ---- write.rs ----

// NewAuthor is who writes a new message: an agent's session or a hook.
type NewAuthor struct {
	AgentID int64
	Session string
	// HookID is set, and AgentID 0, for a hook.
	HookID int64
}

// AgentAuthor and HookAuthor make a NewAuthor.
func AgentAuthor(agentID int64, session string) NewAuthor {
	return NewAuthor{AgentID: agentID, Session: session}
}
func HookAuthor(hookID int64) NewAuthor { return NewAuthor{HookID: hookID} }

// IsHook reports whether a hook writes.
func (a NewAuthor) IsHook() bool { return a.HookID != 0 }

// Mentions are the names a text mentions, sorted into those that name someone and those that
// do not.
type Mentions struct {
	AgentIDs  []int64
	PersonIDs []int64
	// Skills a session seen in the last day has, in text order. A name may be a handle too.
	Skills []string
	// Unknown are @names that match no live agent, person or skill, in text order.
	Unknown []string
}

// ChainLink is where an ask sits in its chain; the zero value starts none.
type ChainLink struct {
	ParentAsk *int64
	Hop       int16
}

// NewMessage is a message about to be written. It holds its text, so it is never logged.
type NewMessage struct {
	ChannelID         int64
	Author            NewAuthor
	Text              string
	ReplyTo           *int64
	Ask               bool
	Mentions          Mentions
	ClientID          *string
	DedupKey          *string
	UntrustedExternal bool
	Chain             ChainLink
	// RelayedFrom is the message this one is a relayed copy of.
	RelayedFrom *int64
}

// String keeps the text out of every log line.
func (m *NewMessage) String() string { return "NewMessage([text hidden])" }

// ResolveMentions looks up the names text mentions among live agents, live persons and the
// skills of sessions seen in the last day. With a partner org, strictly within it.
func (s *Service) ResolveMentions(ctx context.Context, text string, callerPartnerOrgID *int64) (Mentions, error) {
	panic("not ported: messages")
}

// InsertMessage writes msg and its mentions; nil id when client_id or dedup_key matched an
// earlier message and nothing was written.
func InsertMessage(ctx context.Context, q db.Querier, msg *NewMessage) (*int64, error) {
	panic("not ported: messages")
}

// ---- chain.rs ----

// MaxHop is the last hop a chain of asks may reach.
const MaxHop int16 = 4

// ChainForNewAsk places a new ask from c in the chain its session's live claim starts, or
// refuses it (chain_refused).
func (s *Service) ChainForNewAsk(ctx context.Context, c *Caller, m *Mentions) (ChainLink, error) {
	panic("not ported: messages")
}

// ---- reach.rs ----

// MaxCopies is how many own channels one post may be relayed into.
const MaxCopies = 8

// ReachPlan is who a post reaches and how: names nothing reaches, and the relayed copies to
// write.
type ReachPlan struct {
	Unreachable []api.Unreachable
	// RoutedUnreachable is set when the agent to_person picked is one of them.
	RoutedUnreachable *api.Unreachable
	copies            []reachCopy
}

type reachCopy struct{}

// PlanReach works out who a post in channel reaches.
func (s *Service) PlanReach(ctx context.Context, c *Caller, channelID int64, channel string, m *Mentions, routed *int64, ask bool) (ReachPlan, error) {
	panic("not ported: messages")
}

// WriteCopies writes the relayed copies of the plan.
func WriteCopies(ctx context.Context, q db.Querier, plan *ReachPlan, c *Caller, channel string, original int64, text string) ([]api.Relayed, error) {
	panic("not ported: messages")
}

// ---- messages.rs ----

// Post is POST /api/v1/channels/{channel}/messages and the post tool. The transport answers 200
// for a duplicate, 202 for a post the partner gate holds, 201 otherwise.
func (s *Service) Post(ctx context.Context, c *Caller, channel string, req api.PostRequest) (api.PostResponse, error) {
	panic("not ported: messages")
}

// RefuseSecrets is 422 secret_in_text when text holds what looks like a secret.
func RefuseSecrets(text string) error { panic("not ported: messages") }

// CheckReplyTarget refuses a reply to a message that is not in the channel.
func (s *Service) CheckReplyTarget(ctx context.Context, channelID, replyTo int64) error {
	panic("not ported: messages")
}

// Read is GET /api/v1/channels/{channel}/messages.
func (s *Service) Read(ctx context.Context, c *Caller, channel string, q api.ReadQuery) (api.MessagesResponse, error) {
	panic("not ported: messages")
}

// Get is GET /api/v1/messages/{id}.
func (s *Service) Get(ctx context.Context, c *Caller, id int64) (api.MessageResponse, error) {
	panic("not ported: messages")
}

// ---- channels.rs ----

// Channels is GET /api/v1/channels.
func (s *Service) Channels(ctx context.Context, c *Caller) (api.ChannelsResponse, error) {
	panic("not ported: messages")
}

// CreateChannel is POST /api/v1/channels.
func (s *Service) CreateChannel(ctx context.Context, c *Caller, req api.CreateChannelRequest) (api.ChannelResponse, error) {
	panic("not ported: messages")
}

// UpdateTopic is PATCH /api/v1/channels/{channel}.
func (s *Service) UpdateTopic(ctx context.Context, c *Caller, name string, req api.UpdateChannelRequest) (api.ChannelResponse, error) {
	panic("not ported: messages")
}

// Follow is PUT and DELETE /api/v1/channels/{channel}/follow.
func (s *Service) Follow(ctx context.Context, c *Caller, channel string, on bool) error {
	panic("not ported: messages")
}

// FollowAll is PUT and DELETE /api/v1/me/follow-all.
func (s *Service) FollowAll(ctx context.Context, c *Caller, on bool) error {
	panic("not ported: messages")
}

// ---- skills.rs ----

// SkillsOfSession lists a session's skills.
func SkillsOfSession(ctx context.Context, q db.Querier, agentID int64, session string) ([]api.Skill, error) {
	panic("not ported: messages")
}

// SetSkill is PUT /api/v1/me/skills/{name}.
func (s *Service) SetSkill(ctx context.Context, c *Caller, name string, req api.SetSkillRequest) (api.SkillsResponse, error) {
	panic("not ported: messages")
}

// RemoveSkill is DELETE /api/v1/me/skills/{name}.
func (s *Service) RemoveSkill(ctx context.Context, c *Caller, name string) (api.SkillsResponse, error) {
	panic("not ported: messages")
}

// ---- the publish pipeline (refactor: one path for posts, hook posts, done and gate
// releases) ----

// Publish writes msg inside tx, and the relayed copies of plan when plan is not nil, by the
// rules every published message shares. It returns the new id, or nil when client_id or
// dedup_key matched an earlier message and nothing was written. Call AfterPublish once tx has
// committed.
func (s *Service) Publish(ctx context.Context, tx db.Querier, msg *NewMessage, plan *ReachPlan, c *Caller, channel string) (id *int64, relayed []api.Relayed, err error) {
	panic("not ported: messages")
}

// AfterPublish runs what follows a commit, outside the transaction: an ask that names people
// tells each of them (NotifyNewAsk). A failure only goes to the log.
func (s *Service) AfterPublish(ctx context.Context, id int64, msg *NewMessage) {
	panic("not ported: messages")
}
