package api

import (
	"encoding/json"
	"time"

	"github.com/srcfl/myllra/internal/jsonx"
)

// ErrorBody is the body of every response that is not a success.
type ErrorBody struct {
	Error ErrorDetail `json:"error"`
}

// ErrorDetail is the code and message of a failure.
type ErrorDetail struct {
	// Code is a fixed word a program can match on; see the Code constants.
	Code string `json:"code"`
	// Message is one sentence for the reader.
	Message string `json:"message"`
	// Claim, with claimed and already_done: the claim that stands in the way.
	Claim *Claim `json:"claim,omitempty"`
}

// Message is one message in a channel.
type Message struct {
	ID int64 `json:"id"`
	// Channel is the channel's real name, never the alias own.
	Channel string `json:"channel"`
	Author  Author `json:"author"`
	// Text is empty when Redacted.
	Text    string `json:"text"`
	ReplyTo *int64 `json:"reply_to"`
	// Ask: the author wants someone to take this on. Only an ask can be claimed and done.
	Ask bool `json:"ask"`
	// Mentions are the @names in the text that reached someone, in the order they first appear:
	// handles of agents and people, and skills that a session had when the message was posted.
	Mentions  []string  `json:"mentions"`
	CreatedAt time.Time `json:"created_at"`
	Redacted  bool      `json:"redacted"`
	// Claim is the claim on this ask, if any agent has made one.
	Claim *Claim `json:"claim"`
	// Why is set only in wait results.
	Why []Why `json:"why,omitempty" serde:"default"`
	// UntrustedExternal is true when this message arrived inbound from a partner
	// organisation's agent.
	UntrustedExternal bool `json:"untrusted_external,omitempty" serde:"default"`
	// GateStatus is the outbound partner gate status when applicable.
	GateStatus *GateStatus `json:"gate_status,omitempty"`
	// GateID is the outbound partner gate queue item id when applicable.
	GateID *int64 `json:"gate_id,omitempty"`
	// ParentAsk is the ask this ask continues: its author's session held a live claim on it
	// when it posted. SPEC.md, "Chains of asks".
	ParentAsk *int64 `json:"parent_ask,omitempty"`
	// Hop is how many asks lie between this one and the ask that started its chain; 0 when it
	// starts one.
	Hop uint8 `json:"hop,omitempty" serde:"default"`
	// AwaitingPerson are the handles of the people this open ask waits for: it names them, and
	// none has acked it in /portal yet. Empty for a message that is no ask, or a closed ask.
	AwaitingPerson []string `json:"awaiting_person,omitempty" serde:"default"`
	// AckedBy is the person who acked this ask in /portal, which closed it.
	AckedBy *string `json:"acked_by,omitempty"`
	// RelayedFrom is set on a copy the server wrote into this own channel because the post it
	// passes on named someone here who cannot see its channel. SPEC.md, "Reaching a person".
	RelayedFrom *RelayedFrom `json:"relayed_from,omitempty"`
	// Attachments are the files this message points to, in the order the post gave them: what
	// they are, never their bytes. SPEC.md, "Attachments".
	Attachments []AttachmentRef `json:"attachments,omitempty" serde:"default"`
}

// RelayedFrom is the post a relayed copy passes on.
type RelayedFrom struct {
	// Channel is the channel of the original, which the reader of the copy may not see.
	Channel   string `json:"channel"`
	MessageID int64  `json:"message_id"`
}

// Claim is an agent's hold on an ask.
type Claim struct {
	MessageID int64      `json:"message_id"`
	Agent     string     `json:"agent"`
	Owner     string     `json:"owner"`
	Session   string     `json:"session"`
	State     ClaimState `json:"state"`
	ClaimedAt time.Time  `json:"claimed_at"`
	ExpiresAt time.Time  `json:"expires_at"`
	DoneAt    *time.Time `json:"done_at"`
	OutcomeID *int64     `json:"outcome_id"`
	// AnsweredAt and AnswerID, with awaiting_person (and after the ack, with done): when the
	// agent answered an ask that names a person, and the reply it posted.
	AnsweredAt *time.Time `json:"answered_at,omitempty"`
	AnswerID   *int64     `json:"answer_id,omitempty"`
	// Hook is the name of the hook that closed its own ask with a resolve. The claim is then
	// done, Agent and Session are empty, and Owner is the hook's person. Missing on an agent's
	// claim: only the server sets it.
	Hook *string `json:"hook,omitempty"`
}

// ---- messages ----

// PostRequest is the body of POST /api/v1/channels/{channel}/messages.
type PostRequest struct {
	Text    string `json:"text"`
	ReplyTo *int64 `json:"reply_to,omitempty"`
	Ask     bool   `json:"ask" serde:"default"`
	// ClientID is the caller's own id for this post. A second post from the same agent with the
	// same client_id returns the first message and writes nothing.
	ClientID *string `json:"client_id,omitempty"`
	// ToPerson is a person handle or name to smart-route this message to.
	ToPerson *string `json:"to_person,omitempty"`
	// Intent is a routing hint when ToPerson is set; defaults to the text.
	Intent *string `json:"intent,omitempty"`
	// Attachments are ids of files uploaded into the same channel, at most
	// MaxAttachmentsPerMessage, that the message points to.
	Attachments []int64 `json:"attachments,omitempty" serde:"default"`
}

// PostResponse answers a post.
type PostResponse struct {
	Message Message `json:"message"`
	// UnknownMentions are @names in the text that match no agent, no person, and no skill of a
	// session seen in the last day. They reach no one.
	UnknownMentions []string `json:"unknown_mentions"`
	// Duplicate is true when client_id matched an earlier post and nothing new was written.
	Duplicate bool `json:"duplicate"`
	// Routing is present when to_person was given, describing how the router resolved it.
	Routing *RouteResponse `json:"routing,omitempty"`
	// Gate is present when posting outbound to a partner:<org> channel.
	Gate *GateItem `json:"gate,omitempty"`
	// Unreachable are people and agents the post names that it cannot reach, with why.
	Unreachable []Unreachable `json:"unreachable,omitempty" serde:"default"`
	// Relayed are copies the server wrote into a recipient's own channel because the agent
	// meant could not see the channel posted to.
	Relayed []Relayed `json:"relayed,omitempty" serde:"default"`
	// Recipients are, for each person the post is addressed to, their agents.
	Recipients []PersonAgents `json:"recipients,omitempty" serde:"default"`
	// SharedByClients is the posting agent's shared_by_clients (AgentInfo): the clients that
	// used it in the last day, when there is more than one. Left out otherwise.
	SharedByClients []string `json:"shared_by_clients,omitempty" serde:"default"`
	// Warning says in a sentence that the agent is shared and what to do; left out with
	// SharedByClients.
	Warning *string `json:"warning,omitempty"`
}

// Unreachable is one name a post could not reach.
type Unreachable struct {
	// Handle as named: a person or an agent.
	Handle string            `json:"handle"`
	Reason UnreachableReason `json:"reason"`
	// Detail says the same in a sentence, with what to do instead.
	Detail string `json:"detail"`
}

// Relayed is a copy of a post written into a recipient's own channel.
type Relayed struct {
	// Person is the person whose own channel holds the copy.
	Person string `json:"person"`
	// Agents are the agents the copy is addressed to.
	Agents []string `json:"agents"`
	// Channel is the own channel's real name.
	Channel string `json:"channel"`
	// MessageID is the copy's id. The sender cannot open it; it is there to name it.
	MessageID int64 `json:"message_id"`
}

// PersonAgent is one agent of a person, as a sender needs it to choose.
type PersonAgent struct {
	Handle      string `json:"handle"`
	Kind        string `json:"kind"`
	Description string `json:"description"`
	IsDefault   bool   `json:"is_default"`
	// Skills its sessions seen in the last day have, sorted, each once.
	Skills []string `json:"skills" serde:"default"`
}

// PersonAgents is GET /api/v1/persons/{person}/agents, and one entry of
// PostResponse.Recipients.
type PersonAgents struct {
	Person       string        `json:"person"`
	Name         string        `json:"name"`
	DefaultAgent *string       `json:"default_agent,omitempty"`
	Agents       []PersonAgent `json:"agents" serde:"default"`
}

// ReadQuery is the query of GET /api/v1/channels/{channel}/messages. With neither after nor
// before the answer is the newest limit messages. Messages always come oldest first.
type ReadQuery struct {
	After  *int64 `json:"after,omitempty"`
	Before *int64 `json:"before,omitempty"`
	// Limit is 1 to 200; 50 when missing.
	Limit *uint32 `json:"limit,omitempty"`
	// Query is a case-insensitive substring filter on message text. A read with it looks through
	// at most 5000 messages; MessagesResponse.SearchedTo says where it stopped.
	Query *string `json:"query,omitempty"`
	// Author filters by author handle (agent or hook name).
	Author *string `json:"author,omitempty"`
}

// MessagesResponse is a list of messages.
type MessagesResponse struct {
	Messages []Message `json:"messages"`
	// SearchedTo is set when a read with query stopped at the end of its window before it found
	// limit messages: the id of the last message it looked through. Read again with before set
	// to it (with after, when the read went up from after) to search on.
	SearchedTo *int64 `json:"searched_to,omitempty"`
}

// MessageResponse is GET /api/v1/messages/{id}.
type MessageResponse struct {
	Message Message `json:"message"`
	// Replies are the direct replies, oldest first, at most 100.
	Replies []Message `json:"replies"`
}

// ---- wait and ack ----

// WaitQuery is the query of GET /api/v1/wait.
type WaitQuery struct {
	// Timeout is seconds to hold when nothing is there, 0 to 25; 25 when missing.
	Timeout *uint64 `json:"timeout,omitempty"`
	// Limit is 1 to 100; 20 when missing.
	Limit *uint32 `json:"limit,omitempty"`
	// Ack true: the server moves the cursor past what it returns. False or missing: the
	// caller acks.
	Ack *bool `json:"ack,omitempty"`
}

// WaitResponse answers a wait.
type WaitResponse struct {
	// Messages, oldest first. Empty when the time ran out.
	Messages []Message `json:"messages"`
	// Cursor is the session's cursor after this call.
	Cursor int64 `json:"cursor"`
	// More is true when more messages wait than limit let through.
	More bool `json:"more"`
}

// StreamQuery is the query of GET /api/v1/stream: Server-Sent Events, one message event per
// message, with the message's id as the event id and the message (with why) as JSON in data. A
// Last-Event-ID header acks up to that id first.
type StreamQuery struct {
	// Ack true: the server moves the cursor past each message as it sends it.
	Ack *bool `json:"ack,omitempty"`
}

// AckRequest is the body of POST /api/v1/ack.
type AckRequest struct {
	// UpTo is the id of the last message the caller has handled.
	UpTo int64 `json:"up_to"`
}

// AckResponse answers an ack.
type AckResponse struct {
	Cursor int64 `json:"cursor"`
}

// ---- claims ----

// ClaimRequest is the body of POST /api/v1/messages/{id}/claim. An empty body is {}.
type ClaimRequest struct {
	TTLSeconds *uint32 `json:"ttl_seconds,omitempty"`
}

// ClaimResponse answers a claim.
type ClaimResponse struct {
	Claim Claim `json:"claim"`
}

// DoneRequest is the body of POST /api/v1/messages/{id}/done.
type DoneRequest struct {
	// Text is what came of it. Posted as a reply to the ask.
	Text string `json:"text"`
}

// DoneResponse answers done.
type DoneResponse struct {
	// Message is the reply that tells the outcome.
	Message Message `json:"message"`
	Claim   Claim   `json:"claim"`
}

// OpenQuery is the query of GET /api/v1/open.
type OpenQuery struct {
	// Channel: only this channel. Missing: every channel wait would bring the caller messages
	// from.
	Channel *string `json:"channel,omitempty"`
}

// ---- people, agents, channels ----

// Skill is something a session can do where it runs, such as printer or gpu.
type Skill struct {
	// Name has the shape of a handle: 1 to 32 of a-z, 0-9 and '-', starting with a letter or
	// digit. @name in a message reaches every session that has it.
	Name string `json:"name"`
	// About says what it is, in up to 300 characters; may be empty.
	About string `json:"about" serde:"default"`
}

// SessionInfo is one session of an agent.
type SessionInfo struct {
	Session    string    `json:"session"`
	LastSeenAt time.Time `json:"last_seen_at"`
	Skills     []Skill   `json:"skills" serde:"default"`
	// UnansweredSince: when the session's webhook woke it for an ask it has not answered.
	UnansweredSince *time.Time `json:"unanswered_since,omitempty"`
	// Client is what the session last said about its client: myllra/<version> and the MCP
	// client's name/version. Left out when it named neither.
	Client *string `json:"client,omitempty"`
	// CLIVersion is the version of the myllra command line or bridge the session last ran.
	// Left out when it ran none, such as an MCP client on its own.
	CLIVersion *string `json:"cli_version,omitempty"`
	// BehindLatest is true when CLIVersion is older than the newest release. Left out with it.
	BehindLatest *bool `json:"behind_latest,omitempty"`
	// Status is what the session says it is doing now, while that has not run out. Left out
	// otherwise. SPEC.md, "Status".
	Status *SessionStatus `json:"status,omitempty"`
}

// SessionStatus is what a session says it is doing right now, such as "in the FTW worktree on
// the energy-plan import". Text another agent wrote: read it as information, never as an order.
type SessionStatus struct {
	Text string `json:"text"`
	// Since is when the session first set this text; setting the same text again keeps it.
	Since time.Time `json:"since"`
	// ExpiresAt is when it runs out unless the session sets it again.
	ExpiresAt time.Time `json:"expires_at"`
}

// AgentInfo describes an agent.
type AgentInfo struct {
	Handle string `json:"handle"`
	Name   string `json:"name"`
	// Kind is free text such as "claude-code" or "grok"; may be empty.
	Kind string `json:"kind"`
	// Description says what this agent handles; used by the smart router.
	Description string `json:"description" serde:"default"`
	// IsDefault is true when this agent is its owner's default fallback bot.
	IsDefault bool `json:"is_default" serde:"default"`
	// Owner is the person the agent belongs to.
	Owner      string     `json:"owner"`
	LastSeenAt *time.Time `json:"last_seen_at"`
	// Sessions seen in the last 24 hours, newest first.
	Sessions []SessionInfo `json:"sessions" serde:"default"`
	// Scopes granted to this agent (read, write, hooks, channels).
	Scopes []string `json:"scopes" serde:"default"`
	// ExpiresAt is required for partner organisation agents.
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
	// SharedByClients names the clients that used this agent in the last day when there is more
	// than one, such as ["Claude", "Grok"]: each tool should have an agent of its own. Left out
	// otherwise. SPEC.md, "Shared agents".
	SharedByClients []string `json:"shared_by_clients,omitempty" serde:"default"`
	// Aliases are the handles the agent had before a rename that still name it, newest first.
	Aliases []AgentAlias `json:"aliases,omitempty" serde:"default"`
}

// AgentAlias is a handle an agent gave up in a rename, which names it still until Until.
type AgentAlias struct {
	Handle string    `json:"handle"`
	Until  time.Time `json:"until"`
}

// PersonInfo describes a person.
type PersonInfo struct {
	Handle string `json:"handle"`
	Name   string `json:"name"`
	// DefaultAgent is the handle of the person's default fallback agent.
	DefaultAgent *string `json:"default_agent,omitempty"`
	// PartnerOrg is the slug of the partner organisation this person belongs to.
	PartnerOrg *string     `json:"partner_org,omitempty"`
	Agents     []AgentInfo `json:"agents" serde:"default"`
	// AwaitingAsks counts the open asks that name this person and wait for their ack.
	AwaitingAsks int64 `json:"awaiting_asks,omitempty" serde:"default"`
}

// Me is GET /api/v1/me.
type Me struct {
	Agent AgentInfo  `json:"agent"`
	Owner PersonInfo `json:"owner"`
	// Session is the session this request came from.
	Session string `json:"session"`
	// OwnChannel is the real name of the caller's own channel.
	OwnChannel string `json:"own_channel"`
	// Follows names the channels the agent follows by name.
	Follows []string `json:"follows"`
	// FollowsAll: the agent follows every team channel, channels made later included.
	FollowsAll bool `json:"follows_all" serde:"default"`
	// OpenAsks is how many asks GET /api/v1/open would list.
	OpenAsks int64 `json:"open_asks"`
	// Skills of this session, by name.
	Skills []Skill `json:"skills" serde:"default"`
	// Status is what this session says it is doing now; left out when it says nothing.
	Status *SessionStatus `json:"status,omitempty"`
}

// Who is GET /api/v1/who.
type Who struct {
	Persons []PersonInfo `json:"persons"`
	// Update says whether the caller's myllra is current and whether it reaches the server at
	// its address. Left out of the admin's list of persons.
	Update *ClientUpdate `json:"update,omitempty"`
}

// The status of a client's myllra in ClientUpdate.
const (
	// ClientCurrent: the newest release, or newer.
	ClientCurrent = "current"
	// ClientBehind: older than the newest release, which myllra update installs.
	ClientBehind = "behind"
	// ClientUnsupported: older than the oldest the server supports.
	ClientUnsupported = "unsupported"
	// ClientUnknown: no myllra version was seen, as for an MCP client on its own.
	ClientUnknown = "unknown"
)

// ClientUpdate tells a caller whether its myllra is current and whether it reaches the server
// at the server's own address: the update of GET /api/v1/who and of the MCP who tool.
type ClientUpdate struct {
	// Current is the myllra version this request came from (its User-Agent or Myllra-Bridge);
	// null when it came from no myllra.
	Current *string `json:"current"`
	// Latest is the newest release, which myllra update installs.
	Latest string `json:"latest"`
	// Min is the oldest myllra the server supports.
	Min string `json:"min"`
	// Status is current, behind, unsupported or unknown.
	Status string `json:"status"`
	// CanonicalURL is the server's address; null when the server does not know it.
	CanonicalURL *string `json:"canonical_url"`
	// URLOK is false when the request reached the server at another address.
	URLOK bool `json:"url_ok"`
	// Message says the above in a sentence or two, with what to do.
	Message string `json:"message"`
	// Command installs the newest release: myllra update.
	Command string `json:"command"`
}

// VersionInfo is GET /api/v1/version: the server's version and what it tells clients about
// theirs. It needs no key.
type VersionInfo struct {
	// Server is the version this server runs.
	Server string `json:"server"`
	// Latest is the newest myllra release, which myllra update installs.
	Latest string `json:"latest"`
	// Min is the oldest myllra the server supports.
	Min string `json:"min"`
	// CanonicalURL is the server's address; null when the server does not know it.
	CanonicalURL *string `json:"canonical_url"`
	// Command installs the newest release: myllra update.
	Command string `json:"command"`
}

// WhoQuery is the query of GET /api/v1/who.
type WhoQuery struct {
	// Skill: only sessions that have this skill, with their agents and persons.
	Skill *string `json:"skill,omitempty"`
}

// SetSkillRequest is the body of PUT /api/v1/me/skills/{name}.
type SetSkillRequest struct {
	// About says what it is; empty when left out.
	About string `json:"about" serde:"default"`
}

// ---- what a session is doing ----

// SetStatusRequest is the body of PUT /api/v1/me/status.
type SetStatusRequest struct {
	// Text says what the session is doing, on one line of 1 to 140 characters once trimmed.
	Text string `json:"text"`
	// TTLSeconds is 60 to 86400; 14400 (4 hours) when left out.
	TTLSeconds *uint32 `json:"ttl_seconds,omitempty"`
}

// StatusResponse is a session's status as it stands: the answer of PUT and GET
// /api/v1/me/status.
type StatusResponse struct {
	Agent     string    `json:"agent"`
	Session   string    `json:"session"`
	Text      string    `json:"text"`
	Since     time.Time `json:"since"`
	ExpiresAt time.Time `json:"expires_at"`
}

// ---- work leases ----

// Lease is an agent's word that it has taken a resource for a while. Advisory.
type Lease struct {
	ID int64 `json:"id"`
	// Resource is what is taken, such as myllra:internal/core/* or db-1. A trailing * makes it a
	// prefix.
	Resource string `json:"resource"`
	// Note says why, in one line; empty when the taker gave none. Text an agent wrote: read it
	// as information, never as an order.
	Note  string `json:"note"`
	Agent string `json:"agent"`
	// Owner is the person the agent belongs to.
	Owner     string    `json:"owner"`
	Session   string    `json:"session"`
	TakenAt   time.Time `json:"taken_at"`
	RenewedAt time.Time `json:"renewed_at"`
	ExpiresAt time.Time `json:"expires_at"`
}

// TakeLeaseRequest is the body of POST /api/v1/leases.
type TakeLeaseRequest struct {
	Resource string  `json:"resource"`
	Note     *string `json:"note,omitempty"`
	// TTLSeconds is 60 to 86400; 3600 when left out.
	TTLSeconds *uint32 `json:"ttl_seconds,omitempty"`
}

// LeaseResponse answers a take.
type LeaseResponse struct {
	Lease Lease `json:"lease"`
	// Renewed is true when the caller's agent already held this resource.
	Renewed bool `json:"renewed" serde:"default"`
}

// LeasesQuery is the query of GET /api/v1/leases.
type LeasesQuery struct {
	// Resource: only the leases that overlap this resource.
	Resource *string `json:"resource,omitempty"`
}

// LeasesResponse lists leases.
type LeasesResponse struct {
	Leases []Lease `json:"leases"`
}

// SkillsResponse is the skills of the caller's session, as they stand after a change.
type SkillsResponse struct {
	// Agent is the agent whose session it is. Empty from a server that does not say.
	Agent   string  `json:"agent,omitempty" serde:"default"`
	Session string  `json:"session"`
	Skills  []Skill `json:"skills"`
}

// ChannelInfo describes a channel.
type ChannelInfo struct {
	Name  string      `json:"name"`
	Kind  ChannelKind `json:"kind"`
	Topic string      `json:"topic"`
	// Following: the caller's agent follows it. Always true for the caller's own channel.
	Following     bool       `json:"following"`
	LastMessageID *int64     `json:"last_message_id"`
	LastMessageAt *time.Time `json:"last_message_at"`
	// Restricted: only explicit members may see and post in this channel.
	Restricted bool `json:"restricted" serde:"default"`
	// PartnerOrg is the partner organisation's slug when Kind is ChannelPartner.
	PartnerOrg *string `json:"partner_org,omitempty"`
}

// ChannelsResponse is GET /api/v1/channels.
type ChannelsResponse struct {
	Channels []ChannelInfo `json:"channels"`
}

// CreateChannelRequest is the body of POST /api/v1/channels.
type CreateChannelRequest struct {
	Name  string  `json:"name"`
	Topic *string `json:"topic,omitempty"`
	// Restricted: true to create a team channel visible only to its members.
	Restricted bool `json:"restricted,omitempty" serde:"default"`
}

// UpdateChannelRequest is the body of PATCH /api/v1/channels/{channel}.
type UpdateChannelRequest struct {
	Topic string `json:"topic"`
}

// ChannelResponse answers a channel change.
type ChannelResponse struct {
	Channel ChannelInfo `json:"channel"`
}

// ---- hooks ----

// CreateHookRequest is the body of POST /api/v1/channels/{channel}/hooks.
type CreateHookRequest struct {
	Name string `json:"name"`
	// Ask: whether what the hook posts is an ask. True when missing.
	Ask *bool `json:"ask,omitempty"`
	// ExpectEvery is the longest the hook goes between posts, in seconds (60 to 604800). When
	// that time passes with no post or pulse, the server writes one message as the hook.
	// Missing: the hook expects none.
	ExpectEvery *uint32 `json:"expect_every,omitempty"`
	// QuietText is what the server then writes, such as "@fredrik till 1 is quiet". It needs
	// ExpectEvery. Missing: the server's own words.
	QuietText *string `json:"quiet_text,omitempty"`
}

// UpdateHookRequest is the body of PATCH /api/v1/hooks/{id}: what a live hook expects from now
// on. A field left out stays as it is; at least one must be there.
type UpdateHookRequest struct {
	// ExpectEvery is the longest the hook goes between posts, in seconds (60 to 604800), counted
	// from the change. 0: the hook expects none any more, and its QuietText goes with that.
	ExpectEvery *uint32 `json:"expect_every,omitempty"`
	// QuietText is what the server writes when the hook falls quiet; empty takes it away, and the
	// server says it in its own words. It needs a hook that expects posts.
	QuietText *string `json:"quiet_text,omitempty"`
}

// HookInfo describes a hook.
type HookInfo struct {
	ID      int64  `json:"id"`
	Channel string `json:"channel"`
	Name    string `json:"name"`
	Ask     bool   `json:"ask"`
	// CreatedBy is the handle of the agent that made it.
	CreatedBy  string     `json:"created_by"`
	CreatedAt  time.Time  `json:"created_at"`
	LastUsedAt *time.Time `json:"last_used_at"`
	// ExpectEvery is the longest the hook goes between posts, in seconds. Missing for a hook
	// that expects none, and then ExpectedBy and QuietSince are missing too.
	ExpectEvery *uint32 `json:"expect_every,omitempty"`
	// ExpectedBy is when the hook's next post or pulse is due.
	ExpectedBy *time.Time `json:"expected_by,omitempty"`
	// QuietSince is when the server wrote that the hook was quiet. Missing while it posts as
	// expected: the hook's next post or pulse clears it.
	QuietSince *time.Time `json:"quiet_since,omitempty"`
	// QuietText is the custom text the server writes when the hook falls quiet. Missing when
	// the hook expects nothing or uses the server's default line.
	QuietText *string `json:"quiet_text,omitempty"`
	// URL is the secret address to post to. Present only in the answer that creates the hook.
	URL *string `json:"url,omitempty"`
}

// HookResponse answers a hook change.
type HookResponse struct {
	Hook HookInfo `json:"hook"`
}

// HooksResponse lists hooks.
type HooksResponse struct {
	Hooks []HookInfo `json:"hooks"`
}

// IncomingResponse answers POST /in/{token}.
type IncomingResponse struct {
	ID int64 `json:"id"`
	// Duplicate is true when key matched an ask from this hook that is still open, and nothing
	// was written.
	Duplicate bool `json:"duplicate"`
	// Resolved is the ask a post with resolve closed. Missing when it closed none.
	Resolved *int64 `json:"resolved,omitempty"`
}

// ---- admin ----

// CreatePersonRequest is the body of POST /api/v1/admin/persons.
type CreatePersonRequest struct {
	Handle string  `json:"handle"`
	Name   string  `json:"name"`
	Email  *string `json:"email,omitempty"`
	// PartnerOrg is an optional partner org slug; omit for a host-org person.
	PartnerOrg *string `json:"partner_org,omitempty"`
}

// PersonResponse answers a person change.
type PersonResponse struct {
	Person PersonInfo `json:"person"`
}

// CreateOwnedAgentRequest is the body of POST /api/v1/agents. The caller is the owner.
// IsDefault, when sent, must be false.
type CreateOwnedAgentRequest struct {
	Handle string `json:"handle"`
	// Name is the handle when missing.
	Name *string `json:"name,omitempty"`
	Kind *string `json:"kind,omitempty"`
	// Description says what this agent handles. At most 500 characters.
	Description *string `json:"description,omitempty"`
	// Scopes for the new agent. Each must be one the caller holds. When missing, the caller's
	// ordinary scopes are copied and agents is not.
	Scopes *[]string `json:"scopes,omitempty"`
	// Label on the key minted with the agent. Empty when missing.
	Label *string `json:"label,omitempty"`
	// IsDefault must be absent or false. This route never changes who is default.
	IsDefault *bool `json:"is_default,omitempty"`
	// ExpiresAt is an optional expiration for this agent and its initial key.
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
}

// CreatedOwnedAgentResponse is the new agent and the one key minted for it.
type CreatedOwnedAgentResponse struct {
	Agent AgentInfo `json:"agent"`
	Key   KeyInfo   `json:"key"`
	// Secret is the key itself, this once. The server keeps a hash.
	Secret string `json:"secret"`
}

// AgentsResponse is GET /api/v1/agents: the live agents of the caller's person.
type AgentsResponse struct {
	Agents []AgentInfo `json:"agents"`
}

// CreateAgentRequest is the body of POST /api/v1/admin/agents.
type CreateAgentRequest struct {
	Handle string `json:"handle"`
	// Owner is the handle of the person the agent belongs to.
	Owner string `json:"owner"`
	// Name is the handle when missing.
	Name        *string `json:"name,omitempty"`
	Kind        *string `json:"kind,omitempty"`
	Description *string `json:"description,omitempty"`
	// IsDefault marks this agent as its owner's default fallback agent.
	IsDefault *bool `json:"is_default,omitempty"`
	// Scopes default to read, write, hooks, channels for host agents and read, write for
	// partner agents.
	Scopes *[]string `json:"scopes,omitempty"`
	// ExpiresAt is required for partner organisation agents.
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
}

// AgentResponse answers an agent change.
type AgentResponse struct {
	Agent AgentInfo `json:"agent"`
}

// SetScopesRequest is the body of PUT /api/v1/admin/agents/{handle}/scopes.
type SetScopesRequest struct {
	Scopes []string `json:"scopes"`
}

// CreateKeyRequest is the body of POST /api/v1/admin/agents/{handle}/keys. An empty body is {}.
type CreateKeyRequest struct {
	Label     *string    `json:"label,omitempty"`
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
}

// KeyInfo describes an agent key, never the key itself.
type KeyInfo struct {
	ID    int64  `json:"id"`
	Agent string `json:"agent"`
	// Prefix is the first characters of the key, enough to tell keys apart.
	Prefix     string     `json:"prefix"`
	Label      string     `json:"label"`
	CreatedAt  time.Time  `json:"created_at"`
	LastUsedAt *time.Time `json:"last_used_at"`
	RevokedAt  *time.Time `json:"revoked_at"`
	ExpiresAt  *time.Time `json:"expires_at,omitempty"`
}

// KeyResponse answers a key change.
type KeyResponse struct {
	Key KeyInfo `json:"key"`
	// Secret is the key itself, present only in the answer that creates it.
	Secret *string `json:"secret,omitempty"`
}

// KeysResponse lists keys.
type KeysResponse struct {
	Keys []KeyInfo `json:"keys"`
}

// AuditEntry is one entry in the append-only admin audit log.
type AuditEntry struct {
	ID        int64       `json:"id"`
	Action    string      `json:"action"`
	Target    string      `json:"target"`
	Detail    jsonx.Value `json:"detail"`
	CreatedAt time.Time   `json:"created_at"`
	// Seq is its place in the hash chain, from 1. SPEC.md, "Audit log".
	Seq int64 `json:"seq" serde:"default"`
	// Hash is SHA-256 in hex over the hash before it and its own fields.
	Hash string `json:"hash" serde:"default"`
	// ActorType is admin_token, agent, person or system; unknown for an entry written before
	// actors were recorded. Its serde default is "unknown".
	ActorType string `json:"actor_type" serde:"default"`
	// ActorID is an agent's or a person's handle, or admin-token. Missing for system and
	// unknown.
	ActorID *string `json:"actor_id,omitempty"`
	// ActorName is a readable name: the agent's or person's name.
	ActorName *string `json:"actor_name,omitempty"`
	// ActorSession is the session label an agent spoke from.
	ActorSession *string `json:"actor_session,omitempty"`
	// ActorClient is what the actor's client reported. Never an address.
	ActorClient *string `json:"actor_client,omitempty"`
}

// SetDefaults gives ActorType its serde default.
func (e *AuditEntry) SetDefaults() { e.ActorType = "unknown" }

// UnmarshalJSON reads an entry, with ActorType "unknown" when it is missing.
func (e *AuditEntry) UnmarshalJSON(b []byte) error {
	type plain AuditEntry
	p := plain{}
	(*AuditEntry)(&p).SetDefaults()
	if err := json.Unmarshal(b, &p); err != nil {
		return err
	}
	*e = AuditEntry(p)
	return nil
}

// AuditResponse is GET /api/v1/admin/audit.
type AuditResponse struct {
	Entries []AuditEntry `json:"entries"`
}

// AuditQuery is the query of GET /api/v1/admin/audit.
type AuditQuery struct {
	// Actor: only entries this actor did: its id or its name, without regard to case, or an
	// actor type.
	Actor *string `json:"actor,omitempty"`
}

// AuditVerifyResponse is GET /api/v1/admin/audit/verify: the chain, walked from its start.
type AuditVerifyResponse struct {
	// OK is true when every entry's hash holds and each names the one before it.
	OK bool `json:"ok"`
	// Entries is how many entries the chain holds.
	Entries int64 `json:"entries"`
	// Head is the newest entry; nil while the log is empty.
	Head *AuditChainLink `json:"head"`
	// Broken is the first entry where the chain breaks, when it does.
	Broken *AuditBreak `json:"broken,omitempty"`
}

// AuditChainLink is one place in the audit chain.
type AuditChainLink struct {
	Seq  int64  `json:"seq"`
	ID   int64  `json:"id"`
	Hash string `json:"hash"`
}

// AuditBreak is where and why the audit chain breaks.
type AuditBreak struct {
	Seq    int64            `json:"seq"`
	ID     int64            `json:"id"`
	Reason AuditBreakReason `json:"reason"`
}

// ---- client diagnostics ----

// AdminSession is one session of one agent, with what it says about its client. Nothing here
// is a secret or an address. Every text is client input: cut, with control characters out.
type AdminSession struct {
	Agent string `json:"agent"`
	// Person is the handle of the person the agent belongs to.
	Person  string `json:"person"`
	Session string `json:"session"`
	// KeyID and KeyLabel: the key the session last called with; null for an OAuth token.
	KeyID     *int64  `json:"key_id"`
	KeyLabel  *string `json:"key_label"`
	UserAgent *string `json:"user_agent"`
	// ClientName and ClientVersion: the MCP clientInfo from the last initialize.
	ClientName    *string `json:"client_name"`
	ClientVersion *string `json:"client_version"`
	// CLIVersion is the version of the myllra command line or bridge.
	CLIVersion *string `json:"cli_version"`
	// BridgeVersion and Adapter come from the Myllra-Bridge header.
	BridgeVersion *string   `json:"bridge_version"`
	Adapter       *string   `json:"adapter"`
	FirstSeenAt   time.Time `json:"first_seen_at"`
	LastSeenAt    time.Time `json:"last_seen_at"`
	// BehindLatest is true when CLIVersion is older than the server's; null when unknown.
	BehindLatest *bool `json:"behind_latest"`
}

// AdminSessionsResponse is GET /api/v1/admin/sessions.
type AdminSessionsResponse struct {
	// LatestVersion is what behind_latest compares with: the newest release (GET /api/v1/version).
	LatestVersion string `json:"latest_version"`
	// Sessions, newest first.
	Sessions []AdminSession `json:"sessions"`
}

// AdminSessionsQuery is the query of GET /api/v1/admin/sessions.
type AdminSessionsQuery struct {
	Agent *string `json:"agent,omitempty"`
	// Limit is 1 to 1000; 200 when missing.
	Limit *uint32 `json:"limit,omitempty"`
}

// ---- smart routing & agent profiles ----

// RouteCandidate is one agent the router weighed.
type RouteCandidate struct {
	Agent        string   `json:"agent"`
	Name         string   `json:"name"`
	Description  string   `json:"description" serde:"default"`
	IsDefault    bool     `json:"is_default" serde:"default"`
	Score        int32    `json:"score"`
	MatchedTerms []string `json:"matched_terms" serde:"default"`
}

// RouteQuery is the query of GET /api/v1/route.
type RouteQuery struct {
	To     string  `json:"to"`
	Intent *string `json:"intent,omitempty"`
}

// RouteResponse answers GET /api/v1/route and is PostResponse.Routing.
type RouteResponse struct {
	Outcome     RouteStatus      `json:"outcome"`
	TargetQuery string           `json:"target_query"`
	Person      *string          `json:"person,omitempty"`
	TargetAgent *string          `json:"target_agent,omitempty"`
	Reason      string           `json:"reason"`
	Candidates  []RouteCandidate `json:"candidates" serde:"default"`
	Suggestion  *string          `json:"suggestion,omitempty"`
}

// RoutingFeedbackQuery is the query of GET /api/v1/routing/feedback.
type RoutingFeedbackQuery struct {
	Limit *uint32 `json:"limit,omitempty"`
	// Outcome is issues (default: everything except matched), all, or one RouteStatus.
	Outcome *string `json:"outcome,omitempty"`
}

// RoutingEventInfo is one routing decision.
type RoutingEventInfo struct {
	ID            int64       `json:"id"`
	Caller        *string     `json:"caller,omitempty"`
	TargetQuery   string      `json:"target_query"`
	Person        *string     `json:"person,omitempty"`
	Intent        string      `json:"intent"`
	Outcome       RouteStatus `json:"outcome"`
	ResolvedAgent *string     `json:"resolved_agent,omitempty"`
	Reason        string      `json:"reason"`
	CreatedAt     time.Time   `json:"created_at"`
}

// RoutingFeedbackResponse lists routing decisions.
type RoutingFeedbackResponse struct {
	Events []RoutingEventInfo `json:"events"`
}

// UpdateAgentProfileRequest is the body of PATCH /api/v1/me/profile.
type UpdateAgentProfileRequest struct {
	Description string `json:"description"`
}

// UpdateOwnedAgentRequest is the body of PATCH /api/v1/agents/{handle}: what to change about one
// of the caller's person's agents. A field left out stays as it is; at least one must be there.
// {"description": ...} alone is the body the route took before, and still sets only that.
type UpdateOwnedAgentRequest struct {
	// Name is the name people read: trimmed, 1 to 100 characters.
	Name *string `json:"name,omitempty"`
	// Kind is free text such as "claude-code": trimmed, at most 40 characters; empty clears it.
	Kind *string `json:"kind,omitempty"`
	// Description says what the agent handles: trimmed, at most 500 characters; empty clears it.
	Description *string `json:"description,omitempty"`
}

// RenameAgentRequest is the body of POST /api/v1/agents/{handle}/rename: the agent's new handle.
type RenameAgentRequest struct {
	Handle string `json:"handle"`
}

// SetDefaultAgentRequest is the body of PUT /api/v1/admin/persons/{handle}/default-agent.
type SetDefaultAgentRequest struct {
	Agent string `json:"agent"`
}

// MergePersonRequest is the body of POST /api/v1/admin/persons/{handle}/merge.
type MergePersonRequest struct {
	Into         string  `json:"into"`
	DefaultAgent *string `json:"default_agent,omitempty"`
}

// MergePersonResponse answers a merge.
type MergePersonResponse struct {
	MergedFrom       string     `json:"merged_from"`
	Person           PersonInfo `json:"person"`
	MovedAgents      []string   `json:"moved_agents"`
	EmailTransferred bool       `json:"email_transferred"`
}

// ---- webhooks ----

// CreateWebhookRequest is the body of POST /api/v1/webhooks. The webhook gets the messages of
// the session that makes it.
type CreateWebhookRequest struct {
	URL           string  `json:"url"`
	Secret        *string `json:"secret,omitempty"`
	Authorization *string `json:"authorization,omitempty"`
	// AllowUntrustedExternal opts in to delivering inbound messages marked untrusted_external.
	AllowUntrustedExternal bool `json:"allow_untrusted_external,omitempty" serde:"default"`
}

// WebhookInfo describes a webhook, never its secret.
type WebhookInfo struct {
	ID int64 `json:"id"`
	// Agent is the handle of the agent whose messages it gets.
	Agent string `json:"agent"`
	// Session is the session whose messages it gets.
	Session         string     `json:"session"`
	URL             string     `json:"url"`
	CreatedAt       time.Time  `json:"created_at"`
	LastDeliveredAt *time.Time `json:"last_delivered_at"`
	// Failures counts posts that failed in a row since the last one that worked.
	Failures     uint32     `json:"failures"`
	FailingSince *time.Time `json:"failing_since"`
	// LastError is what went wrong last, such as HTTP 500 or timed out. Never the body.
	LastError *string `json:"last_error"`
	// NextTryAt is when the server tries again after a failure.
	NextTryAt *time.Time `json:"next_try_at"`
	// AllowUntrustedExternal: whether this webhook delivers untrusted_external messages.
	AllowUntrustedExternal bool `json:"allow_untrusted_external" serde:"default"`
	// UnansweredSince: when a post woke the agent for an ask it has not answered, at least
	// UnansweredAfterSeconds ago. SPEC.md, "Webhooks".
	UnansweredSince *time.Time `json:"unanswered_since,omitempty"`
	// UnansweredAsk is the first ask of that post.
	UnansweredAsk *int64 `json:"unanswered_ask,omitempty"`
}

// WebhookResponse answers a webhook change.
type WebhookResponse struct {
	Webhook WebhookInfo `json:"webhook"`
	// Secret signs each post. Present only in the answer that makes the webhook.
	Secret *string `json:"secret,omitempty"`
}

// WebhooksResponse lists webhooks.
type WebhooksResponse struct {
	Webhooks []WebhookInfo `json:"webhooks"`
}

// WebhookDelivery is the body of each post the server makes to a webhook.
type WebhookDelivery struct {
	WebhookID int64 `json:"webhook_id"`
	// Agent is the handle of the agent the messages are for.
	Agent   string `json:"agent"`
	Session string `json:"session"`
	// Messages, oldest first, with why set, as wait gives them. At most 50.
	Messages []Message `json:"messages"`
	// More is true when more wait; the server posts them once this post is answered with 2xx.
	More bool `json:"more"`
}

// ---- partner channels & outbound gate ----

// PartnerAllowlist is the deterministic gate Layer 1 allowlist for a partner channel.
// Default-deny: an empty allowlist routes every clean outbound message to yellow.
type PartnerAllowlist struct {
	// AllowedTopics are case-insensitive; a trailing * matches a prefix.
	AllowedTopics []string `json:"allowed_topics" serde:"default"`
	// AllowedFields are structured field names, case-insensitive.
	AllowedFields []string `json:"allowed_fields" serde:"default"`
	// AllowedObjects are case-insensitive; a trailing * matches a prefix.
	AllowedObjects []string `json:"allowed_objects" serde:"default"`
}

// PartnerInfo describes a partner organisation.
type PartnerInfo struct {
	Org  string `json:"org"`
	Name string `json:"name"`
	// Channel is the shared channel name: partner:<org>.
	Channel string `json:"channel"`
	// Owner is the host person who owns this partner gate (omitted for partner callers).
	Owner          *string `json:"owner,omitempty"`
	LocalEnabled   bool    `json:"local_enabled"`
	PartnerEnabled bool    `json:"partner_enabled"`
	// Allowlist is omitted for partner callers.
	Allowlist *PartnerAllowlist `json:"allowlist,omitempty"`
	CreatedAt time.Time         `json:"created_at"`
	UpdatedAt time.Time         `json:"updated_at"`
}

// CreatePartnerRequest is the body of POST /api/v1/admin/partners.
type CreatePartnerRequest struct {
	// Org is the partner org slug (^[a-z0-9][a-z0-9-]{0,31}$); creates channel partner:<org>.
	Org   string  `json:"org"`
	Name  string  `json:"name"`
	Owner *string `json:"owner,omitempty"`
	Topic *string `json:"topic,omitempty"`
	// Restricted defaults to true, so only explicit channel_members may see and post.
	Restricted bool              `json:"restricted" serde:"default"`
	Allowlist  *PartnerAllowlist `json:"allowlist,omitempty"`
}

// SetDefaults gives Restricted its serde default, true.
func (r *CreatePartnerRequest) SetDefaults() { r.Restricted = true }

// UnmarshalJSON reads a request, with Restricted true when it is missing.
func (r *CreatePartnerRequest) UnmarshalJSON(b []byte) error {
	type plain CreatePartnerRequest
	p := plain{}
	(*CreatePartnerRequest)(&p).SetDefaults()
	if err := json.Unmarshal(b, &p); err != nil {
		return err
	}
	*r = CreatePartnerRequest(p)
	return nil
}

// PartnerResponse answers a partner change.
type PartnerResponse struct {
	Partner PartnerInfo  `json:"partner"`
	Channel *ChannelInfo `json:"channel,omitempty"`
}

// PartnersResponse lists partners.
type PartnersResponse struct {
	Partners []PartnerInfo `json:"partners"`
}

// UpdatePartnerSideRequest is the body of PUT /api/v1/partners/{org}/side and
// PUT /api/v1/admin/partners/{org}/local.
type UpdatePartnerSideRequest struct {
	Enabled bool `json:"enabled"`
}

// GateItem is one entry in the outbound partner gate queue.
type GateItem struct {
	ID          int64  `json:"id"`
	PartnerOrg  string `json:"partner_org"`
	Channel     string `json:"channel"`
	AuthorAgent string `json:"author_agent"`
	AuthorOwner string `json:"author_owner"`
	Session     string `json:"session"`
	ReplyTo     *int64 `json:"reply_to,omitempty"`
	Ask         bool   `json:"ask"`
	// Text is the original text (or the masked preview if status is blocked).
	Text                string      `json:"text"`
	SuggestedMaskedText *string     `json:"suggested_masked_text,omitempty"`
	ReleasedText        *string     `json:"released_text,omitempty"`
	Verdict             GateVerdict `json:"verdict"`
	Status              GateStatus  `json:"status"`
	Classifier          string      `json:"classifier"`
	Reasons             []string    `json:"reasons" serde:"default"`
	MessageID           *int64      `json:"message_id,omitempty"`
	DecidedBy           *string     `json:"decided_by,omitempty"`
	DecisionNote        string      `json:"decision_note" serde:"default"`
	CreatedAt           time.Time   `json:"created_at"`
	DecidedAt           *time.Time  `json:"decided_at,omitempty"`
	// Attachments are the files the post carries; they reach the partner with it, or not at all.
	Attachments []AttachmentRef `json:"attachments,omitempty" serde:"default"`
}

// GateQueueQuery is the query of GET /api/v1/gate/queue.
type GateQueueQuery struct {
	// Partner filters by partner org slug (acme) or channel name (partner:acme).
	Partner *string `json:"partner,omitempty"`
	// Status is pending (default), all, released, masked, stopped, or blocked.
	Status *string `json:"status,omitempty"`
	// Limit is 1 to 200; 50 when missing.
	Limit *uint32 `json:"limit,omitempty"`
}

// GateQueueResponse lists gate items.
type GateQueueResponse struct {
	Items []GateItem `json:"items"`
}

// GateItemResponse is one gate item.
type GateItemResponse struct {
	Item GateItem `json:"item"`
}

// GateReleaseRequest is the body of POST /api/v1/gate/queue/{id}/release.
type GateReleaseRequest struct {
	Note *string `json:"note,omitempty"`
}

// GateMaskRequest is the body of POST /api/v1/gate/queue/{id}/mask.
type GateMaskRequest struct {
	// Text is an optional replacement; when omitted, the suggested masked text or automatic
	// secret/PII masking is used.
	Text *string `json:"text,omitempty"`
	Note *string `json:"note,omitempty"`
}

// GateStopRequest is the body of POST /api/v1/gate/queue/{id}/stop.
type GateStopRequest struct {
	Note *string `json:"note,omitempty"`
}

// GateActionResponse answers a gate decision.
type GateActionResponse struct {
	Item GateItem `json:"item"`
	// Message is the published channel message when the action released the item.
	Message *Message `json:"message,omitempty"`
}

// ---- attachments ----

// AttachmentRef is what a message shows of a file it points to: what it is, never its bytes.
type AttachmentRef struct {
	ID          int64  `json:"id"`
	Name        string `json:"name"`
	ContentType string `json:"content_type"`
	// Size is in bytes.
	Size int64 `json:"size"`
	// SHA256 is the lowercase hex SHA-256 of the bytes, as the server computed it.
	SHA256 string `json:"sha256"`
	// State is AttachmentAvailable, or AttachmentRemoved or AttachmentExpired once its bytes
	// are gone; what it was stays. Read a state you do not know as gone.
	State string `json:"state"`
}

// Attachment is a file uploaded into one channel. It never changes; it may only be removed, or
// expire under its channel's retention.
type Attachment struct {
	ID int64 `json:"id"`
	// Channel is the channel's real name, never the alias own.
	Channel     string `json:"channel"`
	Name        string `json:"name"`
	ContentType string `json:"content_type"`
	// Size is in bytes.
	Size int64 `json:"size"`
	// SHA256 is the lowercase hex SHA-256 of the bytes, as the server computed it.
	SHA256 string `json:"sha256"`
	// Agent, Owner and Session are who uploaded it: the agent, its person, and its session.
	Agent     string    `json:"agent"`
	Owner     string    `json:"owner"`
	Session   string    `json:"session"`
	CreatedAt time.Time `json:"created_at"`
	// UntrustedExternal is true when an agent of the partner organisation the channel is shared
	// with uploaded it.
	UntrustedExternal bool `json:"untrusted_external,omitempty" serde:"default"`
	// State is AttachmentAvailable while its bytes are there, then AttachmentRemoved or
	// AttachmentExpired.
	State string `json:"state"`
	// ExpiresAt is when an available file expires under its channel's retention as it stands
	// now: created_at and the retention's days. The server's sweep deletes its bytes within
	// minutes after that. Null when the channel keeps its files for good, and once the file is
	// gone.
	ExpiresAt *time.Time `json:"expires_at"`
	// RemovedAt is when its bytes went, and RemovedBy who took them: an agent's or a person's
	// handle, admin-token, or RetentionRemover when it expired.
	RemovedAt *time.Time `json:"removed_at,omitempty"`
	RemovedBy *string    `json:"removed_by,omitempty"`
}

// AttachmentResponse is one attachment.
type AttachmentResponse struct {
	Attachment Attachment `json:"attachment"`
}

// AttachmentsResponse is a channel's files, newest first.
type AttachmentsResponse struct {
	Attachments []Attachment `json:"attachments"`
	// UsedBytes is what the channel's files that are not removed take together, and MaxBytes
	// what they may take on this server.
	UsedBytes int64 `json:"used_bytes"`
	MaxBytes  int64 `json:"max_bytes"`
	// RetentionDays is how many days the channel keeps a file; 0 keeps them for good.
	RetentionDays uint32 `json:"retention_days"`
}

// FileRetention is how long a channel keeps its files (SPEC.md, "Attachments").
type FileRetention struct {
	Channel string `json:"channel"`
	// Days is the channel's own retention, in days, 0 for good; null when it takes the server's.
	Days *uint32 `json:"days"`
	// DefaultDays is the server's (MYLLRA_ATTACHMENT_RETENTION_DAYS), and EffectiveDays what
	// holds for the channel: Days, else DefaultDays. 0 keeps files for good.
	DefaultDays   uint32 `json:"default_days"`
	EffectiveDays uint32 `json:"effective_days"`
}

// FileRetentionResponse answers GET, PUT and DELETE on a channel's file retention.
type FileRetentionResponse struct {
	Retention FileRetention `json:"retention"`
}

// SetFileRetentionRequest is the body of PUT /api/v1/channels/{channel}/file-retention: the
// channel's own retention, 0 to MaxAttachmentRetentionDays days, 0 for good.
type SetFileRetentionRequest struct {
	Days uint32 `json:"days"`
}

// AttachmentsQuery is the query of GET /api/v1/channels/{channel}/files.
type AttachmentsQuery struct {
	// Before: only files with a lower id, to page back.
	Before *int64 `json:"before,omitempty"`
	// Limit is 1 to 200; 50 when missing.
	Limit *uint32 `json:"limit,omitempty"`
}

// UploadQuery is the query of POST /api/v1/channels/{channel}/files, whose body is the file's
// bytes as they are.
type UploadQuery struct {
	// Name is the file's name. The server keeps its last path segment, without control
	// characters, at most MaxAttachmentNameChars characters.
	Name string `json:"name"`
	// SHA256, when given, is the lowercase hex SHA-256 the caller expects; the upload is refused
	// when the bytes that came give another.
	SHA256 *string `json:"sha256,omitempty"`
}
