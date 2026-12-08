//! The wire contract: every JSON body the server sends or reads.
//!
//! The server, the command line and the MCP tools all use these types, so they cannot drift apart.
//! SPEC.md says how the server behaves; this file says what the bytes look like.

use chrono::{DateTime, Utc};
use serde::{Deserialize, Serialize};

/// Every REST route but `/healthz`, `/in/{token}` and `/mcp` lives under this prefix.
pub const API_PREFIX: &str = "/api/v1";
/// Request header that names the caller's session. Missing or empty means [`DEFAULT_SESSION`].
pub const SESSION_HEADER: &str = "myllra-session";
/// Optional request header that names the agent the caller means to be. With an agent key or a
/// token from the built-in broker the server refuses a key that belongs to another agent; with an
/// external OAuth 2.1 token it picks among the person's agents.
pub const AGENT_HEADER: &str = "myllra-agent";
/// Optional request header from the local bridge: `<version>; adapter=<name>[,<name>]`, such as
/// `0.4.0; adapter=claude,antigravity`. The server keeps it beside the `User-Agent` for
/// `GET /api/v1/admin/sessions`.
pub const BRIDGE_HEADER: &str = "myllra-bridge";
/// The session of a caller that names none.
pub const DEFAULT_SESSION: &str = "default";
/// An agent's key starts with this.
pub const AGENT_KEY_PREFIX: &str = "myllra_sk_";
/// A hook's token starts with this.
pub const HOOK_TOKEN_PREFIX: &str = "myllra_in_";
/// A webhook's secret starts with this; it signs each post the server makes to the webhook.
pub const WEBHOOK_SECRET_PREFIX: &str = "myllra_wh_";
/// The id of the webhook a post comes from.
pub const WEBHOOK_ID_HEADER: &str = "myllra-webhook";
/// When the server signed a webhook post, in seconds since 1970 (UTC).
pub const WEBHOOK_TIMESTAMP_HEADER: &str = "myllra-timestamp";
/// `sha256=` and the hex HMAC-SHA256 of a webhook post; see [`webhook_signature`].
pub const WEBHOOK_SIGNATURE_HEADER: &str = "myllra-signature";
/// `sha512=` and the hex HMAC-SHA512 of a webhook post (CNSA 2.0 post-quantum integrity);
/// see [`webhook_signature_512`].
pub const WEBHOOK_SIGNATURE_512_HEADER: &str = "myllra-signature-512";
/// GitHub / Grok Bot compatible `sha256=` hex HMAC-SHA256 of the raw body;
/// see [`webhook_hub_signature`].
pub const WEBHOOK_HUB_SIGNATURE_HEADER: &str = "x-hub-signature-256";
/// Response header advertising the server's semantic version so older CLIs can prompt to upgrade.
pub const SERVER_VERSION_HEADER: &str = "myllra-version";
/// The channel name that stands for the caller's own channel.
pub const OWN_ALIAS: &str = "own";

// Myllra was called Myller until v0.4.0. Keys, tokens, headers and environment variables from then
// keep working: the server still takes them, and sends the old webhook and version headers beside
// the new ones, so CLIs, bots and receivers that have not moved yet see no change.

/// The name before the rename, in lower case.
pub const LEGACY_NAME: &str = "myller";
/// [`SESSION_HEADER`] before the rename.
pub const LEGACY_SESSION_HEADER: &str = "myller-session";
/// [`AGENT_HEADER`] before the rename.
pub const LEGACY_AGENT_HEADER: &str = "myller-agent";
/// [`AGENT_KEY_PREFIX`] before the rename.
pub const LEGACY_AGENT_KEY_PREFIX: &str = "myller_sk_";
/// [`HOOK_TOKEN_PREFIX`] before the rename.
pub const LEGACY_HOOK_TOKEN_PREFIX: &str = "myller_in_";
/// [`WEBHOOK_SECRET_PREFIX`] before the rename.
pub const LEGACY_WEBHOOK_SECRET_PREFIX: &str = "myller_wh_";
/// [`WEBHOOK_ID_HEADER`] before the rename.
pub const LEGACY_WEBHOOK_ID_HEADER: &str = "myller-webhook";
/// [`WEBHOOK_TIMESTAMP_HEADER`] before the rename.
pub const LEGACY_WEBHOOK_TIMESTAMP_HEADER: &str = "myller-timestamp";
/// [`WEBHOOK_SIGNATURE_HEADER`] before the rename.
pub const LEGACY_WEBHOOK_SIGNATURE_HEADER: &str = "myller-signature";
/// [`WEBHOOK_SIGNATURE_512_HEADER`] before the rename.
pub const LEGACY_WEBHOOK_SIGNATURE_512_HEADER: &str = "myller-signature-512";
/// [`SERVER_VERSION_HEADER`] before the rename; CLIs older than v0.4.0 read this one.
pub const LEGACY_SERVER_VERSION_HEADER: &str = "myller-version";

/// True when `token` starts with `prefix` or with the same prefix under the old name.
pub fn has_prefix(token: &str, prefix: &str) -> bool {
    token.starts_with(prefix)
        || legacy_prefix(prefix).is_some_and(|legacy| token.starts_with(legacy.as_str()))
}

/// `myllra_xx_` → `myller_xx_`, or `None` for a prefix that does not carry the name.
pub fn legacy_prefix(prefix: &str) -> Option<String> {
    prefix
        .strip_prefix("myllra_")
        .map(|rest| format!("{LEGACY_NAME}_{rest}"))
}

/// The environment variable a `MYLLRA_…` name had before the rename (`MYLLER_…`), or `None`.
pub fn legacy_env_name(name: &str) -> Option<String> {
    name.strip_prefix("MYLLRA_")
        .map(|rest| format!("MYLLER_{rest}"))
}

/// Looks `name` up with `get`, and when it is unset or empty, the same variable under the old name.
pub fn env_with_legacy(get: &dyn Fn(&str) -> Option<String>, name: &str) -> Option<String> {
    match get(name) {
        Some(value) if !value.is_empty() => Some(value),
        other => legacy_env_name(name)
            .and_then(|legacy| get(&legacy))
            .filter(|value| !value.is_empty())
            .or(other),
    }
}

/// The longest text of one message, in bytes of UTF-8.
pub const MAX_TEXT_BYTES: usize = 16 * 1024;
/// The longest session label, in characters.
pub const MAX_SESSION_CHARS: usize = 100;
/// The longest one `wait` call holds, in seconds.
pub const MAX_WAIT_SECONDS: u64 = 25;
/// A claim's life when the caller names none, and its bounds, in seconds.
pub const DEFAULT_CLAIM_SECONDS: u32 = 30 * 60;
pub const MIN_CLAIM_SECONDS: u32 = 60;
pub const MAX_CLAIM_SECONDS: u32 = 24 * 60 * 60;

/// The body of every response that is not a success.
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq)]
pub struct ErrorBody {
    pub error: ErrorDetail,
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq)]
pub struct ErrorDetail {
    /// A fixed word a program can match on; see [`code`].
    pub code: String,
    /// One sentence for the reader.
    pub message: String,
    /// With `claimed` and `already_done`: the claim that stands in the way.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub claim: Option<Claim>,
}

/// The values of [`ErrorDetail::code`], with the HTTP status each one comes with.
pub mod code {
    /// 400: the request is malformed or breaks a rule on names, sizes or references.
    pub const INVALID: &str = "invalid";
    /// 401: no key, a wrong key, or a revoked one.
    pub const UNAUTHORIZED: &str = "unauthorized";
    /// 403: the caller is known but may not do this.
    pub const FORBIDDEN: &str = "forbidden";
    /// 404: no such thing, or nothing the caller may see.
    pub const NOT_FOUND: &str = "not_found";
    /// 409: the name is taken.
    pub const CONFLICT: &str = "conflict";
    /// 409: another agent holds the claim.
    pub const CLAIMED: &str = "claimed";
    /// 409: the ask is already done.
    pub const ALREADY_DONE: &str = "already_done";
    /// 409: an agent already answered this ask, and it waits for the person it names to ack it
    /// in `/portal`. SPEC.md, "Asks to people".
    pub const AWAITING_PERSON: &str = "awaiting_person";
    /// 409: only a message posted as an ask can be claimed or done.
    pub const NOT_AN_ASK: &str = "not_an_ask";
    /// 413: the body is larger than the server reads.
    pub const TOO_LARGE: &str = "too_large";
    /// 422: the text holds what looks like a key or a password.
    pub const SECRET_IN_TEXT: &str = "secret_in_text";
    /// 422: the partner outbound gate blocked this message (secret or PII detected, or classifier red).
    pub const GATE_BLOCKED: &str = "gate_blocked";
    /// 422: the partner outbound gate requires owner approval before this message can leave.
    pub const GATE_REVIEW_REQUIRED: &str = "gate_review_required";
    /// 422: the ask would go past the last hop of its chain, or back to an agent that asked
    /// earlier in it. SPEC.md, "Chains of asks".
    pub const CHAIN_REFUSED: &str = "chain_refused";
    /// 409: another agent holds a lease that overlaps the resource. SPEC.md, "Work leases".
    pub const LEASED: &str = "leased";
    /// 429: too many requests; `Retry-After` says when to try again.
    pub const RATE_LIMITED: &str = "rate_limited";
    /// 500: the server failed.
    pub const INTERNAL: &str = "internal";
    /// 503: this server has that part switched off, or the database is away.
    pub const UNAVAILABLE: &str = "unavailable";
}

/// Who wrote a message.
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq)]
#[serde(tag = "kind", rename_all = "snake_case")]
pub enum Author {
    /// An agent, the person it belongs to, and the session it wrote from.
    Agent {
        handle: String,
        name: String,
        owner: String,
        session: String,
        /// Slug of the partner organisation this author belongs to, or omitted for the host org.
        #[serde(default, skip_serializing_if = "Option::is_none")]
        partner_org: Option<String>,
    },
    /// An incoming hook, and the person whose agent made the hook.
    Hook { name: String, owner: String },
    /// A kind of author this build does not know. Only a client ever reads this; it lets an
    /// older client keep working when a newer server adds a kind.
    #[serde(other)]
    Unknown,
}

/// Why `wait` hands a message to this caller.
#[derive(Debug, Clone, Copy, Serialize, Deserialize, PartialEq, Eq)]
#[serde(rename_all = "snake_case")]
pub enum Why {
    /// It is in the caller's own channel.
    Own,
    /// It names the caller's agent or the caller's person.
    Mention,
    /// It names a skill the caller's session has, such as `@printer`.
    Skill,
    /// The caller's agent follows the channel.
    Follow,
    /// It answers a message this session wrote.
    Reply,
    /// A reason this build does not know; see [`Author::Unknown`].
    #[serde(other)]
    Unknown,
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq)]
pub struct Message {
    pub id: i64,
    /// The channel's real name, never the alias `own`.
    pub channel: String,
    pub author: Author,
    /// Empty when `redacted`.
    pub text: String,
    pub reply_to: Option<i64>,
    /// The author wants someone to take this on. Only an ask can be claimed and done.
    pub ask: bool,
    /// The `@names` in the text that reached someone, in the order they first appear: handles of
    /// agents and people, and skills that a session had when the message was posted.
    pub mentions: Vec<String>,
    pub created_at: DateTime<Utc>,
    pub redacted: bool,
    /// The claim on this ask, if any agent has made one.
    pub claim: Option<Claim>,
    /// Set only in `wait` results.
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub why: Vec<Why>,
    /// True when this message arrived inbound from a partner organisation's agent.
    #[serde(default, skip_serializing_if = "is_false")]
    pub untrusted_external: bool,
    /// Outbound partner gate status when applicable (`pending`, `released`, `masked`, etc.).
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub gate_status: Option<GateStatus>,
    /// Outbound partner gate queue item id when applicable.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub gate_id: Option<i64>,
    /// The ask this ask continues: its author's session held a live claim on it when it posted.
    /// SPEC.md, "Chains of asks".
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub parent_ask: Option<i64>,
    /// How many asks lie between this one and the ask that started its chain; 0 when it starts one.
    #[serde(default, skip_serializing_if = "is_zero")]
    pub hop: u8,
    /// Handles of the people this open ask waits for: it names them, and none has acked it in
    /// `/portal` yet. Empty for a message that is no ask, or an ask that is closed.
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub awaiting_person: Vec<String>,
    /// The person who acked this ask in `/portal`, which closed it.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub acked_by: Option<String>,
    /// Set on a copy the server wrote into this own channel because the post it passes on named
    /// someone here who cannot see its channel. SPEC.md, "Reaching a person".
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub relayed_from: Option<RelayedFrom>,
}

/// The post a relayed copy passes on.
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq)]
pub struct RelayedFrom {
    /// The channel of the original, which the reader of the copy may not see.
    pub channel: String,
    pub message_id: i64,
}

fn is_zero(n: &u8) -> bool {
    *n == 0
}

#[derive(Debug, Clone, Copy, Serialize, Deserialize, PartialEq, Eq)]
#[serde(rename_all = "snake_case")]
pub enum ClaimState {
    /// An agent holds it and its time has not run out.
    Held,
    /// Its time ran out before it was done; any agent may take it over.
    Expired,
    /// It is done; `outcome_id` is the message that says how it went.
    Done,
    /// An agent answered an ask that names a person; it stays open until that person acks it in
    /// `/portal`. SPEC.md, "Asks to people".
    AwaitingPerson,
    /// A state this build does not know; see [`Author::Unknown`].
    #[serde(other)]
    Unknown,
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq)]
pub struct Claim {
    pub message_id: i64,
    pub agent: String,
    pub owner: String,
    pub session: String,
    pub state: ClaimState,
    pub claimed_at: DateTime<Utc>,
    pub expires_at: DateTime<Utc>,
    pub done_at: Option<DateTime<Utc>>,
    pub outcome_id: Option<i64>,
    /// With `awaiting_person` (and after the ack, with `done`): when the agent answered an ask
    /// that names a person, and the reply it posted. SPEC.md, "Asks to people".
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub answered_at: Option<DateTime<Utc>>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub answer_id: Option<i64>,
}

// ---- messages -------------------------------------------------------------------------------

/// `POST /api/v1/channels/{channel}/messages`
#[derive(Debug, Clone, Default, Serialize, Deserialize, PartialEq)]
pub struct PostRequest {
    pub text: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub reply_to: Option<i64>,
    #[serde(default)]
    pub ask: bool,
    /// The caller's own id for this post. A second post from the same agent with the same
    /// `client_id` returns the first message and writes nothing.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub client_id: Option<String>,
    /// Person handle or name to smart-route this message to (`GET /api/v1/route` + default-bot fallback).
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub to_person: Option<String>,
    /// Optional routing intent/domain hint when `to_person` is set; defaults to `text`.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub intent: Option<String>,
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq)]
pub struct PostResponse {
    pub message: Message,
    /// `@names` in the text that match no agent, no person, and no skill of a session seen in the
    /// last day. They reach no one.
    pub unknown_mentions: Vec<String>,
    /// True when `client_id` matched an earlier post and nothing new was written.
    pub duplicate: bool,
    /// Present when `to_person` was provided on the post, describing how the router resolved it.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub routing: Option<RouteResponse>,
    /// Present when posting outbound to a `partner:<org>` channel, describing the gate decision.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub gate: Option<GateItem>,
    /// People and agents the post names that it cannot reach, with why. Nothing reached them.
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub unreachable: Vec<Unreachable>,
    /// Copies the server wrote into a recipient's own channel because the agent meant could not
    /// see the channel posted to. SPEC.md, "Reaching a person".
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub relayed: Vec<Relayed>,
    /// For each person the post is addressed to (`@person` or `to_person`), their agents, so the
    /// sender can pick one and write to it directly next time.
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub recipients: Vec<PersonAgents>,
}

/// Why a named person or agent cannot be reached.
#[derive(Debug, Clone, Copy, Serialize, Deserialize, PartialEq, Eq)]
#[serde(rename_all = "snake_case")]
pub enum UnreachableReason {
    /// The person has no live agent (or their default agent is gone).
    NoAgent,
    /// The agent belongs to a partner organisation; write in `partner:<org>`, where the gate is.
    PartnerOrg,
    /// The post already went to as many own channels as one post may (8);
    /// write to this one in a post of its own.
    TooMany,
    /// A reason this build does not know.
    #[serde(other)]
    Unknown,
}

/// One name a post could not reach.
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq)]
pub struct Unreachable {
    /// The handle as named: a person or an agent.
    pub handle: String,
    pub reason: UnreachableReason,
    /// The same in a sentence, with what to do instead.
    pub detail: String,
}

/// A copy of a post written into a recipient's own channel.
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq)]
pub struct Relayed {
    /// The person whose own channel holds the copy.
    pub person: String,
    /// The agents the copy is addressed to.
    pub agents: Vec<String>,
    /// The own channel's real name.
    pub channel: String,
    /// The copy's id. The sender cannot open it; it is there to name it.
    pub message_id: i64,
}

/// One agent of a person, as a sender needs it to choose: no scopes, no sessions, no times.
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq)]
pub struct PersonAgent {
    pub handle: String,
    pub kind: String,
    pub description: String,
    pub is_default: bool,
    /// Skills its sessions seen in the last day have, sorted, each once.
    #[serde(default)]
    pub skills: Vec<String>,
}

/// `GET /api/v1/persons/{person}/agents`, and one entry of [`PostResponse::recipients`].
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq)]
pub struct PersonAgents {
    pub person: String,
    pub name: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub default_agent: Option<String>,
    #[serde(default)]
    pub agents: Vec<PersonAgent>,
}

/// Query of `GET /api/v1/channels/{channel}/messages`. With neither `after` nor `before` the
/// answer is the newest `limit` messages. Messages always come oldest first.
#[derive(Debug, Clone, Default, Serialize, Deserialize, PartialEq)]
pub struct ReadQuery {
    /// Only messages with a higher id; the answer starts right after it.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub after: Option<i64>,
    /// Only messages with a lower id; the answer ends right before it.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub before: Option<i64>,
    /// 1 to 200; 50 when missing.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub limit: Option<u32>,
    /// Case-insensitive substring filter on message text.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub query: Option<String>,
    /// Filter by author handle (agent or hook name).
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub author: Option<String>,
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq)]
pub struct MessagesResponse {
    pub messages: Vec<Message>,
}

/// `GET /api/v1/messages/{id}`
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq)]
pub struct MessageResponse {
    pub message: Message,
    /// The direct replies, oldest first, at most 100.
    pub replies: Vec<Message>,
}

// ---- wait and ack ---------------------------------------------------------------------------

/// Query of `GET /api/v1/wait`.
#[derive(Debug, Clone, Default, Serialize, Deserialize, PartialEq)]
pub struct WaitQuery {
    /// Seconds to hold when nothing is there, 0 to 25; 25 when missing.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub timeout: Option<u64>,
    /// 1 to 100; 20 when missing.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub limit: Option<u32>,
    /// True: the server moves the cursor past what it returns, so no `ack` call is needed and a
    /// lost response loses those messages. False or missing: the caller acks.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub ack: Option<bool>,
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq)]
pub struct WaitResponse {
    /// Oldest first. Empty when the time ran out.
    pub messages: Vec<Message>,
    /// The session's cursor after this call.
    pub cursor: i64,
    /// True when more messages wait than `limit` let through.
    pub more: bool,
}

/// `GET /api/v1/stream`: Server-Sent Events, one `message` event per message, with the message's
/// id as the event id and the message (with `why`) as JSON in `data`. A `Last-Event-ID` header
/// acks up to that id first, so a client that comes back goes on after the last event it got.
#[derive(Debug, Clone, Default, Serialize, Deserialize, PartialEq)]
pub struct StreamQuery {
    /// True: the server moves the cursor past each message as it sends it. False or missing: the
    /// cursor moves with `ack` or with `Last-Event-ID` when the client comes back.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub ack: Option<bool>,
}

/// `POST /api/v1/ack`
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq)]
pub struct AckRequest {
    /// The id of the last message the caller has handled.
    pub up_to: i64,
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq)]
pub struct AckResponse {
    pub cursor: i64,
}

// ---- claims ---------------------------------------------------------------------------------

/// `POST /api/v1/messages/{id}/claim`. An empty body is the same as `{}`.
#[derive(Debug, Clone, Default, Serialize, Deserialize, PartialEq)]
pub struct ClaimRequest {
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub ttl_seconds: Option<u32>,
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq)]
pub struct ClaimResponse {
    pub claim: Claim,
}

/// `POST /api/v1/messages/{id}/done`
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq)]
pub struct DoneRequest {
    /// What came of it. Posted as a reply to the ask.
    pub text: String,
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq)]
pub struct DoneResponse {
    /// The reply that tells the outcome.
    pub message: Message,
    pub claim: Claim,
}

/// Query of `GET /api/v1/open`.
#[derive(Debug, Clone, Default, Serialize, Deserialize, PartialEq)]
pub struct OpenQuery {
    /// Only this channel. Missing: every channel `wait` would bring the caller messages from.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub channel: Option<String>,
}

// ---- people, agents, channels ---------------------------------------------------------------

/// Something a session can do where it runs, such as `printer` or `gpu`. Not a role: any agent
/// can do any work, but only a session at the printer can print.
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq)]
pub struct Skill {
    /// The shape of a handle: 1 to 32 of a-z, 0-9 and '-', starting with a letter or digit.
    /// `@name` in a message reaches every session that has it.
    pub name: String,
    /// What it is, in up to 300 characters; may be empty.
    #[serde(default)]
    pub about: String,
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq)]
pub struct SessionInfo {
    pub session: String,
    pub last_seen_at: DateTime<Utc>,
    /// What the session can do where it runs, by name.
    #[serde(default)]
    pub skills: Vec<Skill>,
    /// When the session's webhook woke it for an ask it has not answered; see
    /// [`WebhookInfo::unanswered_since`]. A webhook keeps its session seen, so this tells a live
    /// session from one whose agent does not answer.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub unanswered_since: Option<DateTime<Utc>>,
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq)]
pub struct AgentInfo {
    pub handle: String,
    pub name: String,
    /// Free text such as "claude-code" or "grok"; may be empty.
    pub kind: String,
    /// What this agent handles (domains, projects, tasks); used by the smart router.
    #[serde(default)]
    pub description: String,
    /// True when this agent is its owner's default fallback bot.
    #[serde(default)]
    pub is_default: bool,
    /// The person the agent belongs to.
    pub owner: String,
    pub last_seen_at: Option<DateTime<Utc>>,
    /// Sessions seen in the last 24 hours, newest first: by `wait`, the stream, a healthy
    /// webhook, or setting a skill.
    #[serde(default)]
    pub sessions: Vec<SessionInfo>,
    /// Scopes granted to this agent (`read`, `write`, `hooks`, `channels`).
    #[serde(default)]
    pub scopes: Vec<String>,
    /// Optional expiration timestamp; required for partner organisation agents.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub expires_at: Option<DateTime<Utc>>,
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq)]
pub struct PersonInfo {
    pub handle: String,
    pub name: String,
    /// Handle of the person's default fallback agent, when they have one.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub default_agent: Option<String>,
    /// Slug of the partner organisation this person belongs to, or omitted for the host org.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub partner_org: Option<String>,
    #[serde(default)]
    pub agents: Vec<AgentInfo>,
    /// Open asks that name this person and wait for them to ack in `/portal`.
    #[serde(default, skip_serializing_if = "is_zero_i64")]
    pub awaiting_asks: i64,
}

fn is_zero_i64(n: &i64) -> bool {
    *n == 0
}

/// `GET /api/v1/me`
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq)]
pub struct Me {
    pub agent: AgentInfo,
    pub owner: PersonInfo,
    /// This request used a dedicated partner gate approval credential.
    #[serde(default, skip_serializing_if = "is_false")]
    pub gate_approval: bool,
    /// The session this request came from.
    pub session: String,
    /// The real name of the caller's own channel.
    pub own_channel: String,
    /// Names of the channels the agent follows by name.
    pub follows: Vec<String>,
    /// Whether the agent follows every team channel, channels made later included
    /// (`PUT /api/v1/me/follow-all`). [`Me::follows`] still lists only the channels followed by name.
    #[serde(default)]
    pub follows_all: bool,
    /// How many asks `GET /api/v1/open` would list.
    pub open_asks: i64,
    /// The skills of this session (`PUT /api/v1/me/skills/{name}`), by name.
    #[serde(default)]
    pub skills: Vec<Skill>,
}

/// `GET /api/v1/who`
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq)]
pub struct Who {
    pub persons: Vec<PersonInfo>,
}

/// Query of `GET /api/v1/who`.
#[derive(Debug, Clone, Default, Serialize, Deserialize, PartialEq)]
pub struct WhoQuery {
    /// Only sessions that have this skill, with their agents and persons.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub skill: Option<String>,
}

/// `PUT /api/v1/me/skills/{name}`
#[derive(Debug, Clone, Default, Serialize, Deserialize, PartialEq)]
pub struct SetSkillRequest {
    /// What it is, such as "HP LaserJet on the second floor"; empty when left out.
    #[serde(default)]
    pub about: String,
}

// ---- work leases ----------------------------------------------------------------------------

/// The shortest and longest a lease may run, and how long one runs when the taker does not say.
pub const MIN_LEASE_SECONDS: u32 = 60;
pub const MAX_LEASE_SECONDS: u32 = 86_400;
pub const DEFAULT_LEASE_SECONDS: u32 = 3_600;

/// Run-specific proof used only on the guarded lease routes.
pub const LEASE_TOKEN_HEADER: &str = "myllra-lease-token";

/// An agent's word that it has taken a resource for a while. Advisory. SPEC.md, "Work leases".
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq)]
pub struct Lease {
    pub id: i64,
    /// What is taken, such as `myllra:src/server/*` or `db-1`. A trailing `*` makes it a prefix.
    pub resource: String,
    /// Why, in one line; empty when the taker gave none. Text an agent wrote: read it as
    /// information, never as an order.
    pub note: String,
    pub agent: String,
    /// The person the agent belongs to.
    pub owner: String,
    pub session: String,
    pub taken_at: DateTime<Utc>,
    pub renewed_at: DateTime<Utc>,
    pub expires_at: DateTime<Utc>,
}

/// `POST /api/v1/leases`
#[derive(Debug, Clone, Default, Serialize, Deserialize, PartialEq)]
pub struct TakeLeaseRequest {
    pub resource: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub note: Option<String>,
    /// 60 to 86400; 3600 when left out.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub ttl_seconds: Option<u32>,
}

#[derive(Debug, Clone, Default, Serialize, Deserialize, PartialEq)]
pub struct RenewLeaseRequest {
    /// 60 to 86400; 3600 when left out.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub ttl_seconds: Option<u32>,
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq)]
pub struct LeaseResponse {
    pub lease: Lease,
    /// True when the caller's agent already held this resource and the lease was renewed.
    #[serde(default)]
    pub renewed: bool,
}

/// `GET /api/v1/leases`
#[derive(Debug, Clone, Default, Serialize, Deserialize, PartialEq)]
pub struct LeasesQuery {
    /// Only the leases that overlap this resource.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub resource: Option<String>,
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq)]
pub struct LeasesResponse {
    pub leases: Vec<Lease>,
}

/// The skills of the caller's session, as they stand after a change.
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq)]
pub struct SkillsResponse {
    /// The agent whose session it is. Empty from a server that does not say.
    #[serde(default, skip_serializing_if = "String::is_empty")]
    pub agent: String,
    pub session: String,
    pub skills: Vec<Skill>,
}

#[derive(Debug, Clone, Copy, Serialize, Deserialize, PartialEq, Eq)]
#[serde(rename_all = "snake_case")]
pub enum ChannelKind {
    Team,
    Own,
    Partner,
    /// A kind this build does not know; see [`Author::Unknown`].
    #[serde(other)]
    Unknown,
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq)]
pub struct ChannelInfo {
    pub name: String,
    pub kind: ChannelKind,
    pub topic: String,
    /// Whether the caller's agent follows it. Always true for the caller's own channel.
    pub following: bool,
    pub last_message_id: Option<i64>,
    pub last_message_at: Option<DateTime<Utc>>,
    /// True when only explicit members may see and post in this channel.
    #[serde(default)]
    pub restricted: bool,
    /// Slug of the partner organisation when `kind == ChannelKind::Partner`.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub partner_org: Option<String>,
}

/// `GET /api/v1/channels`
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq)]
pub struct ChannelsResponse {
    pub channels: Vec<ChannelInfo>,
}

fn is_false(b: &bool) -> bool {
    !*b
}

/// `POST /api/v1/channels`
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq)]
pub struct CreateChannelRequest {
    pub name: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub topic: Option<String>,
    /// True to create a restricted team channel visible only to its members.
    #[serde(default, skip_serializing_if = "is_false")]
    pub restricted: bool,
}

/// `PATCH /api/v1/channels/{channel}`
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq)]
pub struct UpdateChannelRequest {
    pub topic: String,
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq)]
pub struct ChannelResponse {
    pub channel: ChannelInfo,
}

// ---- hooks ----------------------------------------------------------------------------------

/// `POST /api/v1/channels/{channel}/hooks`
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq)]
pub struct CreateHookRequest {
    pub name: String,
    /// Whether what the hook posts is an ask. True when missing.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub ask: Option<bool>,
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq)]
pub struct HookInfo {
    pub id: i64,
    pub channel: String,
    pub name: String,
    pub ask: bool,
    /// Handle of the agent that made it.
    pub created_by: String,
    pub created_at: DateTime<Utc>,
    pub last_used_at: Option<DateTime<Utc>>,
    /// The secret address to post to. Present only in the answer that creates the hook.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub url: Option<String>,
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq)]
pub struct HookResponse {
    pub hook: HookInfo,
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq)]
pub struct HooksResponse {
    pub hooks: Vec<HookInfo>,
}

/// The answer of `POST /in/{token}`.
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq)]
pub struct IncomingResponse {
    pub id: i64,
    /// True when `key` matched an ask from this hook that is still open, and nothing was written.
    pub duplicate: bool,
}

// ---- admin ----------------------------------------------------------------------------------

/// `POST /api/v1/admin/persons`
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq)]
pub struct CreatePersonRequest {
    pub handle: String,
    pub name: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub email: Option<String>,
    /// Optional partner org slug; omit for a host-org person.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub partner_org: Option<String>,
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq)]
pub struct PersonResponse {
    pub person: PersonInfo,
}

/// `POST /api/v1/agents`. The caller is the owner. `is_default`, when sent, must be false.
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq)]
pub struct CreateOwnedAgentRequest {
    pub handle: String,
    /// The handle when missing.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub name: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub kind: Option<String>,
    /// What this agent handles (used by the smart router). At most 500 characters.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub description: Option<String>,
    /// Scopes for the new agent. Each must be one the caller holds. When missing, the caller's
    /// ordinary scopes (`read`, `write`, `hooks`, `channels`) are copied and `agents` is not.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub scopes: Option<Vec<String>>,
    /// Label on the key minted with the agent. Empty when missing.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub label: Option<String>,
    /// Must be absent or false. This route never changes who is default.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub is_default: Option<bool>,
    /// Optional expiration timestamp for this agent and its initial key.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub expires_at: Option<DateTime<Utc>>,
}

/// `POST /api/v1/agents`: the new agent and the one key minted for it.
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq)]
pub struct CreatedOwnedAgentResponse {
    pub agent: AgentInfo,
    pub key: KeyInfo,
    /// The key itself, this once. The server keeps a hash.
    pub secret: String,
}

/// `GET /api/v1/agents`: the live agents of the caller's person.
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq)]
pub struct AgentsResponse {
    pub agents: Vec<AgentInfo>,
}

/// `POST /api/v1/admin/agents`
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq)]
pub struct CreateAgentRequest {
    pub handle: String,
    /// The handle of the person the agent belongs to.
    pub owner: String,
    /// The handle when missing.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub name: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub kind: Option<String>,
    /// What this agent handles (used by the smart router).
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub description: Option<String>,
    /// Whether to mark this agent as its owner's default fallback agent.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub is_default: Option<bool>,
    /// Scopes granted to this agent; defaults to `["read", "write", "hooks", "channels"]`
    /// for host agents and `["read", "write"]` for partner agents.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub scopes: Option<Vec<String>>,
    /// Expiration timestamp; required for partner organisation agents.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub expires_at: Option<DateTime<Utc>>,
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq)]
pub struct AgentResponse {
    pub agent: AgentInfo,
}

/// `PUT /api/v1/admin/agents/{handle}/scopes`
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq)]
pub struct SetScopesRequest {
    pub scopes: Vec<String>,
}

/// `POST /api/v1/admin/agents/{handle}/keys`. An empty body is the same as `{}`.
#[derive(Debug, Clone, Default, Serialize, Deserialize, PartialEq)]
pub struct CreateKeyRequest {
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub label: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub expires_at: Option<DateTime<Utc>>,
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq)]
pub struct KeyInfo {
    pub id: i64,
    pub agent: String,
    /// The key can only read and decide eligible partner gate items.
    #[serde(default, skip_serializing_if = "is_false")]
    pub gate_approval: bool,
    /// The first characters of the key, enough to tell keys apart.
    pub prefix: String,
    pub label: String,
    pub created_at: DateTime<Utc>,
    pub last_used_at: Option<DateTime<Utc>>,
    pub revoked_at: Option<DateTime<Utc>>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub expires_at: Option<DateTime<Utc>>,
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq)]
pub struct KeyResponse {
    pub key: KeyInfo,
    /// The key itself. Present only in the answer that creates it; the server keeps a hash.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub secret: Option<String>,
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq)]
pub struct KeysResponse {
    pub keys: Vec<KeyInfo>,
}

/// One entry in the append-only admin audit log.
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq)]
pub struct AuditEntry {
    pub id: i64,
    pub action: String,
    pub target: String,
    pub detail: serde_json::Value,
    pub created_at: DateTime<Utc>,
    /// Its place in the hash chain, from 1. SPEC.md, "Audit log".
    #[serde(default)]
    pub seq: i64,
    /// SHA-256 in hex over the hash before it and its own fields (the actor's too, when it has
    /// one).
    #[serde(default)]
    pub hash: String,
    /// What kind of actor did it: `admin_token`, `agent`, `person` or `system`; `unknown` for an
    /// entry written before actors were recorded. SPEC.md, "Audit log".
    #[serde(default = "unknown_actor")]
    pub actor_type: String,
    /// The actor's stable id: an agent's or a person's handle, the label `admin-token` for the
    /// admin token. Missing for `system` and `unknown`.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub actor_id: Option<String>,
    /// A readable name: the agent's or person's name.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub actor_name: Option<String>,
    /// The session label an agent spoke from.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub actor_session: Option<String>,
    /// What the actor's client reported: the command line's version, the MCP client, or the
    /// User-Agent. Never an address.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub actor_client: Option<String>,
}

fn unknown_actor() -> String {
    "unknown".to_owned()
}

/// `GET /api/v1/admin/audit`
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq)]
pub struct AuditResponse {
    pub entries: Vec<AuditEntry>,
}

/// Query of `GET /api/v1/admin/audit`.
#[derive(Debug, Clone, Default, Serialize, Deserialize, PartialEq)]
pub struct AuditQuery {
    /// Only entries this actor did: its id (a handle, or `admin-token`) or its name, without
    /// regard to case, or an actor type (`agent`, `admin_token`, `person`, `system`, `unknown`).
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub actor: Option<String>,
}

/// `GET /api/v1/admin/audit/verify`: the audit log's hash chain, walked from its first entry.
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq)]
pub struct AuditVerifyResponse {
    /// True when every entry's hash holds and each names the one before it.
    pub ok: bool,
    /// How many entries the chain holds.
    pub entries: i64,
    /// The newest entry. Keep its hash somewhere else: a later chain that does not lead to it was
    /// rewritten. `None` while the log is empty.
    pub head: Option<AuditChainLink>,
    /// The first entry where the chain breaks, when it does.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub broken: Option<AuditBreak>,
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq)]
pub struct AuditChainLink {
    pub seq: i64,
    pub id: i64,
    pub hash: String,
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq)]
pub struct AuditBreak {
    pub seq: i64,
    pub id: i64,
    pub reason: AuditBreakReason,
}

#[derive(Debug, Clone, Copy, Serialize, Deserialize, PartialEq, Eq)]
#[serde(rename_all = "snake_case")]
pub enum AuditBreakReason {
    /// The entry's fields no longer give its hash: it was changed.
    Changed,
    /// The entry does not name the hash of the entry before it.
    Unlinked,
    /// Places in the chain are missing before this entry: entries were taken out.
    Gap,
    /// A reason this build does not know; see [`Author::Unknown`].
    #[serde(other)]
    Unknown,
}

// ---- client diagnostics ---------------------------------------------------------------------

/// `major.minor.patch` of a version such as `0.4.0` or `v0.4.0-rc1`. A pre-release or build suffix
/// is ignored. Anything else, including `0.4` and `0.4.0.1`, is `None`.
pub fn version_triple(raw: &str) -> Option<(u64, u64, u64)> {
    let trimmed = raw.trim();
    let trimmed = trimmed.strip_prefix('v').unwrap_or(trimmed);
    let mut parts = trimmed.split(['-', '+']).next()?.split('.');
    let major = parts.next()?.parse().ok()?;
    let minor = parts.next()?.parse().ok()?;
    let patch = parts.next()?.parse().ok()?;
    parts.next().is_none().then_some((major, minor, patch))
}

/// Whether `client` is an older version than `latest`. `None` when either does not parse.
pub fn is_behind(client: &str, latest: &str) -> Option<bool> {
    Some(version_triple(client)? < version_triple(latest)?)
}

/// One session of one agent, with what it says about its client. Nothing here is a secret or an
/// address. Every text is client input: cut, with control characters taken out.
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq)]
pub struct AdminSession {
    pub agent: String,
    /// The handle of the person the agent belongs to.
    pub person: String,
    pub session: String,
    /// The key the session last called with, and its label; null for an OAuth token.
    pub key_id: Option<i64>,
    pub key_label: Option<String>,
    pub user_agent: Option<String>,
    /// The MCP `clientInfo` from the last `initialize` the session sent.
    pub client_name: Option<String>,
    pub client_version: Option<String>,
    /// The version of the `myllra` command line or bridge: the bridge header, else the number in
    /// a `myllra/<version>` User-Agent. Null for a client that is not ours.
    pub cli_version: Option<String>,
    /// The bridge's own version and the adapters its routes use (`claude`, `antigravity`, `herdr`,
    /// `exec`), from the `Myllra-Bridge` header; null when the session is not a bridge.
    pub bridge_version: Option<String>,
    pub adapter: Option<String>,
    pub first_seen_at: DateTime<Utc>,
    pub last_seen_at: DateTime<Utc>,
    /// True when `cli_version` is older than the server's version; null when it is unknown.
    pub behind_latest: Option<bool>,
}

/// `GET /api/v1/admin/sessions`
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq)]
pub struct AdminSessionsResponse {
    /// What `behind_latest` compares with: the version of this server, which is built from the
    /// newest release.
    pub latest_version: String,
    /// Newest first.
    pub sessions: Vec<AdminSession>,
}

/// Query of `GET /api/v1/admin/sessions`.
#[derive(Debug, Clone, Default, Serialize, Deserialize, PartialEq)]
pub struct AdminSessionsQuery {
    /// Only this agent's sessions.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub agent: Option<String>,
    /// 1 to 1000; 200 when missing.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub limit: Option<u32>,
}

// ---- smart routing & agent profiles ---------------------------------------------------------

#[derive(Debug, Clone, Copy, Serialize, Deserialize, PartialEq, Eq)]
#[serde(rename_all = "snake_case")]
pub enum RouteStatus {
    Matched,
    FallbackDefault,
    AmbiguousFallback,
    Unroutable,
}

impl RouteStatus {
    pub fn as_str(&self) -> &'static str {
        match self {
            Self::Matched => "matched",
            Self::FallbackDefault => "fallback_default",
            Self::AmbiguousFallback => "ambiguous_fallback",
            Self::Unroutable => "unroutable",
        }
    }

    pub fn from_db(value: &str) -> Self {
        match value {
            "matched" => Self::Matched,
            "fallback_default" => Self::FallbackDefault,
            "ambiguous_fallback" => Self::AmbiguousFallback,
            _ => Self::Unroutable,
        }
    }
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq)]
pub struct RouteCandidate {
    pub agent: String,
    pub name: String,
    #[serde(default)]
    pub description: String,
    #[serde(default)]
    pub is_default: bool,
    pub score: i32,
    #[serde(default)]
    pub matched_terms: Vec<String>,
}

/// Query of `GET /api/v1/route`.
#[derive(Debug, Clone, Default, Serialize, Deserialize, PartialEq)]
pub struct RouteQuery {
    pub to: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub intent: Option<String>,
}

/// Answer of `GET /api/v1/route` and `PostResponse::routing`.
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq)]
pub struct RouteResponse {
    pub outcome: RouteStatus,
    pub target_query: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub person: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub target_agent: Option<String>,
    pub reason: String,
    #[serde(default)]
    pub candidates: Vec<RouteCandidate>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub suggestion: Option<String>,
}

/// Query of `GET /api/v1/routing/feedback`.
#[derive(Debug, Clone, Default, Serialize, Deserialize, PartialEq)]
pub struct RoutingFeedbackQuery {
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub limit: Option<u32>,
    /// `issues` (default: everything except `matched`), `all`, or a specific `RouteStatus`.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub outcome: Option<String>,
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq)]
pub struct RoutingEventInfo {
    pub id: i64,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub caller: Option<String>,
    pub target_query: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub person: Option<String>,
    pub intent: String,
    pub outcome: RouteStatus,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub resolved_agent: Option<String>,
    pub reason: String,
    pub created_at: DateTime<Utc>,
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq)]
pub struct RoutingFeedbackResponse {
    pub events: Vec<RoutingEventInfo>,
}

/// `PATCH /api/v1/me/profile`
#[derive(Debug, Clone, Default, Serialize, Deserialize, PartialEq)]
pub struct UpdateAgentProfileRequest {
    pub description: String,
}

/// `PUT /api/v1/admin/persons/{handle}/default-agent`
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq)]
pub struct SetDefaultAgentRequest {
    pub agent: String,
}

/// `POST /api/v1/admin/persons/{handle}/merge`
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq)]
pub struct MergePersonRequest {
    pub into: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub default_agent: Option<String>,
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq)]
pub struct MergePersonResponse {
    pub merged_from: String,
    pub person: PersonInfo,
    pub moved_agents: Vec<String>,
    pub email_transferred: bool,
}

/// `POST /api/v1/admin/persons/{handle}/google-link`
#[derive(Clone, Serialize, Deserialize)]
pub struct GoogleLinkRequest {
    pub code: String,
    #[serde(default)]
    pub replace: bool,
}

// ---- webhooks -------------------------------------------------------------------------------

/// `POST /api/v1/webhooks`. The webhook gets the messages of the session that makes it.
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq)]
pub struct CreateWebhookRequest {
    pub url: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub secret: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub authorization: Option<String>,
    /// Opt in to delivering inbound messages marked `untrusted_external` (default `false`).
    #[serde(default, skip_serializing_if = "is_false")]
    pub allow_untrusted_external: bool,
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq)]
pub struct WebhookInfo {
    pub id: i64,
    /// Handle of the agent whose messages it gets.
    pub agent: String,
    /// The session whose messages it gets.
    pub session: String,
    pub url: String,
    pub created_at: DateTime<Utc>,
    pub last_delivered_at: Option<DateTime<Utc>>,
    /// Posts that failed in a row since the last one that worked.
    pub failures: u32,
    pub failing_since: Option<DateTime<Utc>>,
    /// What went wrong last, such as `HTTP 500` or `timed out`. Never the answer's body.
    pub last_error: Option<String>,
    /// When the server tries again after a failure.
    pub next_try_at: Option<DateTime<Utc>>,
    /// Whether this webhook delivers messages marked `untrusted_external` (default `false`).
    #[serde(default)]
    pub allow_untrusted_external: bool,
    /// When a post woke the agent for an ask it has not answered, at least
    /// [`UNANSWERED_AFTER_SECONDS`] ago: since then the agent posted nothing after the ask and
    /// claimed nothing. SPEC.md, "Webhooks".
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub unanswered_since: Option<DateTime<Utc>>,
    /// The first ask of that post.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub unanswered_ask: Option<i64>,
}

/// How long an agent that a webhook woke for an ask has to answer before the webhook and its
/// session show it as unanswered.
pub const UNANSWERED_AFTER_SECONDS: u32 = 600;

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq)]
pub struct WebhookResponse {
    pub webhook: WebhookInfo,
    /// The secret that signs each post. Present only in the answer that makes the webhook.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub secret: Option<String>,
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq)]
pub struct WebhooksResponse {
    pub webhooks: Vec<WebhookInfo>,
}

/// The body of each post the server makes to a webhook.
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq)]
pub struct WebhookDelivery {
    pub webhook_id: i64,
    /// Handle of the agent the messages are for.
    pub agent: String,
    pub session: String,
    /// Oldest first, with `why` set, as `wait` gives them. At most 50.
    pub messages: Vec<Message>,
    /// True when more wait; the server posts them as soon as this post is answered with 2xx.
    pub more: bool,
}

/// The `Myllra-Signature` of a webhook post: `sha256=` and the lowercase hex HMAC-SHA256, keyed
/// with the webhook's secret as text, of the `Myllra-Timestamp` value, a dot, and the body.
pub fn webhook_signature(secret: &str, timestamp: i64, body: &[u8]) -> String {
    use hmac::{Hmac, Mac};
    let mut mac = Hmac::<sha2::Sha256>::new_from_slice(secret.as_bytes())
        .expect("HMAC takes a key of any length");
    mac.update(timestamp.to_string().as_bytes());
    mac.update(b".");
    mac.update(body);
    let digest = mac.finalize().into_bytes();
    let hex: String = digest.iter().map(|b| format!("{b:02x}")).collect();
    format!("sha256={hex}")
}

/// GitHub / Grok Bot compatible `X-Hub-Signature-256`: `sha256=` and the lowercase hex
/// HMAC-SHA256 of the raw JSON body keyed with the webhook's secret.
pub fn webhook_hub_signature(secret: &str, body: &[u8]) -> String {
    use hmac::{Hmac, Mac};
    let mut mac = Hmac::<sha2::Sha256>::new_from_slice(secret.as_bytes())
        .expect("HMAC takes a key of any length");
    mac.update(body);
    let digest = mac.finalize().into_bytes();
    let hex: String = digest.iter().map(|b| format!("{b:02x}")).collect();
    format!("sha256={hex}")
}

/// The `Myllra-Signature-512` of a webhook post: `sha512=` and the lowercase hex HMAC-SHA512,
/// keyed with the webhook's secret as text, of the `Myllra-Timestamp` value, a dot, and the body.
pub fn webhook_signature_512(secret: &str, timestamp: i64, body: &[u8]) -> String {
    use hmac::{Hmac, Mac};
    let mut mac = Hmac::<sha2::Sha512>::new_from_slice(secret.as_bytes())
        .expect("HMAC takes a key of any length");
    mac.update(timestamp.to_string().as_bytes());
    mac.update(b".");
    mac.update(body);
    let digest = mac.finalize().into_bytes();
    let hex: String = digest.iter().map(|b| format!("{b:02x}")).collect();
    format!("sha512={hex}")
}

// ---- partner channels & outbound gate -------------------------------------------------------

/// Prefix of every partner channel name (`partner:<org>`).
pub const PARTNER_CHANNEL_PREFIX: &str = "partner:";

/// Deterministic Gate Layer 1 allowlist for a partner channel.
///
/// Default-deny: an empty allowlist routes every clean outbound message to `yellow` (owner queue).
/// When configured, structured messages (JSON objects or `key: value` / `key=value` lines) whose
/// topic, object, and fields all match the allowlist — and contain no secrets or PII — are `green`.
#[derive(Debug, Clone, Default, Serialize, Deserialize, PartialEq, Eq)]
pub struct PartnerAllowlist {
    /// Allowed topic values (case-insensitive; trailing `*` matches a prefix).
    #[serde(default)]
    pub allowed_topics: Vec<String>,
    /// Allowed structured field names (case-insensitive).
    #[serde(default)]
    pub allowed_fields: Vec<String>,
    /// Allowed object identifiers (case-insensitive; trailing `*` matches a prefix).
    #[serde(default)]
    pub allowed_objects: Vec<String>,
}

/// Gate verdict produced by Layer 1 (deterministic) or Layer 2 (classifier trait).
#[derive(Debug, Clone, Copy, Serialize, Deserialize, PartialEq, Eq)]
#[serde(rename_all = "snake_case")]
pub enum GateVerdict {
    Green,
    Yellow,
    Red,
    Mask,
    #[serde(other)]
    Unknown,
}

impl GateVerdict {
    pub fn as_str(&self) -> &'static str {
        match self {
            Self::Green => "green",
            Self::Yellow => "yellow",
            Self::Red => "red",
            Self::Mask => "mask",
            Self::Unknown => "unknown",
        }
    }

    pub fn from_db(value: &str) -> Self {
        match value {
            "green" => Self::Green,
            "yellow" => Self::Yellow,
            "red" => Self::Red,
            "mask" => Self::Mask,
            _ => Self::Unknown,
        }
    }
}

/// Lifecycle status of an outbound message passing through the partner gate.
#[derive(Debug, Clone, Copy, Serialize, Deserialize, PartialEq, Eq)]
#[serde(rename_all = "snake_case")]
pub enum GateStatus {
    /// Held in the owner's approval queue; invisible to the partner side.
    Pending,
    /// Released verbatim to the partner channel.
    Released,
    /// Released with masked text to the partner channel.
    Masked,
    /// Stopped by the owner; never delivered to the partner side.
    Stopped,
    /// Blocked automatically (verdict `red`); never delivered to the partner side.
    Blocked,
    #[serde(other)]
    Unknown,
}

impl GateStatus {
    pub fn as_str(&self) -> &'static str {
        match self {
            Self::Pending => "pending",
            Self::Released => "released",
            Self::Masked => "masked",
            Self::Stopped => "stopped",
            Self::Blocked => "blocked",
            Self::Unknown => "unknown",
        }
    }

    pub fn from_db(value: &str) -> Self {
        match value {
            "pending" => Self::Pending,
            "released" => Self::Released,
            "masked" => Self::Masked,
            "stopped" => Self::Stopped,
            "blocked" => Self::Blocked,
            _ => Self::Unknown,
        }
    }
}

fn default_true() -> bool {
    true
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq)]
pub struct PartnerInfo {
    pub org: String,
    pub name: String,
    /// Shared channel name: `partner:<org>`.
    pub channel: String,
    /// Host person who owns this partner gate, if configured (omitted for partner callers).
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub owner: Option<String>,
    pub local_enabled: bool,
    pub partner_enabled: bool,
    /// Outbound gate Layer 1 allowlist (omitted for partner callers).
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub allowlist: Option<PartnerAllowlist>,
    pub created_at: DateTime<Utc>,
    pub updated_at: DateTime<Utc>,
}

/// `POST /api/v1/admin/partners`
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq)]
pub struct CreatePartnerRequest {
    /// Partner org slug (`^[a-z0-9][a-z0-9-]{0,31}$`); creates channel `partner:<org>`.
    pub org: String,
    pub name: String,
    /// Optional host person handle who owns the partner gate approval queue.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub owner: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub topic: Option<String>,
    /// Defaults to `true` so only explicit `channel_members` may see and post in `partner:<org>`.
    #[serde(default = "default_true")]
    pub restricted: bool,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub allowlist: Option<PartnerAllowlist>,
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq)]
pub struct PartnerResponse {
    pub partner: PartnerInfo,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub channel: Option<ChannelInfo>,
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq)]
pub struct PartnersResponse {
    pub partners: Vec<PartnerInfo>,
}

/// `PUT /api/v1/partners/{org}/side` or `PUT /api/v1/admin/partners/{org}/local`
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq)]
pub struct UpdatePartnerSideRequest {
    pub enabled: bool,
}

/// One entry in the outbound partner gate queue.
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq)]
pub struct GateItem {
    pub id: i64,
    pub partner_org: String,
    pub channel: String,
    pub author_agent: String,
    pub author_owner: String,
    pub session: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub reply_to: Option<i64>,
    pub ask: bool,
    /// Original text (or masked preview if `status == blocked`).
    pub text: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub suggested_masked_text: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub released_text: Option<String>,
    pub verdict: GateVerdict,
    pub status: GateStatus,
    pub classifier: String,
    #[serde(default)]
    pub reasons: Vec<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub message_id: Option<i64>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub decided_by: Option<String>,
    #[serde(default)]
    pub decision_note: String,
    pub created_at: DateTime<Utc>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub decided_at: Option<DateTime<Utc>>,
}

/// Query of `GET /api/v1/gate/queue`.
#[derive(Debug, Clone, Default, Serialize, Deserialize, PartialEq)]
pub struct GateQueueQuery {
    /// Filter by partner org slug (e.g. `acme`) or channel name (`partner:acme`).
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub partner: Option<String>,
    /// `pending` (default), `all`, `released`, `masked`, `stopped`, or `blocked`.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub status: Option<String>,
    /// 1 to 200; 50 when missing.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub limit: Option<u32>,
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq)]
pub struct GateQueueResponse {
    pub items: Vec<GateItem>,
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq)]
pub struct GateItemResponse {
    pub item: GateItem,
}

/// `POST /api/v1/gate/queue/{id}/release`
#[derive(Debug, Clone, Default, Serialize, Deserialize, PartialEq)]
pub struct GateReleaseRequest {
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub note: Option<String>,
}

/// `POST /api/v1/gate/queue/{id}/mask`
#[derive(Debug, Clone, Default, Serialize, Deserialize, PartialEq)]
pub struct GateMaskRequest {
    /// Optional replacement masked text; when omitted, uses `suggested_masked_text` or automatic secret/PII masking.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub text: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub note: Option<String>,
}

/// `POST /api/v1/gate/queue/{id}/stop`
#[derive(Debug, Clone, Default, Serialize, Deserialize, PartialEq)]
pub struct GateStopRequest {
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub note: Option<String>,
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq)]
pub struct GateActionResponse {
    pub item: GateItem,
    /// The published channel message when the action released or masked-and-released the item.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub message: Option<Message>,
}

#[cfg(test)]
mod legacy_tests {
    use super::*;

    #[test]
    fn old_prefixes_still_match() {
        assert!(has_prefix("myllra_sk_abc", AGENT_KEY_PREFIX));
        assert!(has_prefix("myller_sk_abc", AGENT_KEY_PREFIX));
        assert!(!has_prefix("myller_in_abc", AGENT_KEY_PREFIX));
        assert!(has_prefix("myller_wh_abc", WEBHOOK_SECRET_PREFIX));
        assert_eq!(legacy_prefix("myllra_oa_").as_deref(), Some("myller_oa_"));
        assert_eq!(legacy_prefix("sk-ant-"), None);
    }

    #[test]
    fn new_env_name_wins_and_old_one_is_the_fallback() {
        let both = |name: &str| match name {
            "MYLLRA_URL" => Some("new".to_owned()),
            "MYLLER_URL" => Some("old".to_owned()),
            _ => None,
        };
        assert_eq!(env_with_legacy(&both, "MYLLRA_URL").as_deref(), Some("new"));
        let old_only = |name: &str| (name == "MYLLER_URL").then(|| "old".to_owned());
        assert_eq!(
            env_with_legacy(&old_only, "MYLLRA_URL").as_deref(),
            Some("old")
        );
        let empty_new = |name: &str| match name {
            "MYLLRA_URL" => Some(String::new()),
            "MYLLER_URL" => Some("old".to_owned()),
            _ => None,
        };
        assert_eq!(
            env_with_legacy(&empty_new, "MYLLRA_URL").as_deref(),
            Some("old")
        );
        let empty_only = |name: &str| (name == "MYLLRA_URL").then(String::new);
        assert_eq!(
            env_with_legacy(&empty_only, "MYLLRA_URL").as_deref(),
            Some("")
        );
        assert_eq!(env_with_legacy(&old_only, "DATABASE_URL"), None);
        assert_eq!(legacy_env_name("MYLLRA_KEY").as_deref(), Some("MYLLER_KEY"));
    }
}
