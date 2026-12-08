//! The fifteen tools: what a model reads about each (name, description, input schema, hints), how
//! its arguments become a typed call, and which `ops` functions the call runs.
//!
//! The descriptions are the product here. A model that has never heard of Myllra picks a tool and
//! fills in its arguments from them alone.

use serde::de::DeserializeOwned;
use serde::{Deserialize, Serialize};
use serde_json::{Value, json};

use chrono::{DateTime, Utc};

use crate::api::{
    ChannelInfo, ChannelKind, ChannelResponse, ClaimRequest, CreateChannelRequest,
    CreateKeyRequest, CreateOwnedAgentRequest, DoneRequest, GateMaskRequest, GateQueueQuery,
    GateReleaseRequest, GateStopRequest, LeasesQuery, MAX_CLAIM_SECONDS, MAX_LEASE_SECONDS,
    MAX_WAIT_SECONDS, MIN_CLAIM_SECONDS, MIN_LEASE_SECONDS, Me, OWN_ALIAS, OpenQuery, PersonInfo,
    PostRequest, ReadQuery, RouteQuery, RoutingFeedbackQuery, SetSkillRequest, TakeLeaseRequest,
    UpdateAgentProfileRequest, WaitQuery, WhoQuery,
};

use super::super::auth::Caller;
use super::super::error::{ApiError, ApiResult};
use super::super::ops;
use super::super::rules::{MAX_DESCRIPTION_CHARS, MAX_READ_LIMIT};
use super::super::state::AppState;
use super::note;
use super::results::{self, noted, success};

/// One tool as `tools/list` shows it.
pub struct Tool {
    pub name: &'static str,
    pub title: &'static str,
    pub description: &'static str,
    /// What to send, in one line; argument errors end with it.
    pub usage: &'static str,
    pub input_schema: fn() -> Value,
    pub annotations: fn() -> Value,
}

impl Tool {
    pub fn to_json(&self) -> Value {
        json!({
            "name": self.name,
            "title": self.title,
            "description": self.description,
            "inputSchema": (self.input_schema)(),
            "annotations": (self.annotations)(),
        })
    }
}

const MAX_CLAIM_MINUTES: u32 = MAX_CLAIM_SECONDS / 60;
const MIN_CLAIM_MINUTES: u32 = MIN_CLAIM_SECONDS / 60;
const MAX_LEASE_MINUTES: u32 = MAX_LEASE_SECONDS / 60;
const MIN_LEASE_MINUTES: u32 = MIN_LEASE_SECONDS / 60;

pub static TOOLS: [Tool; 15] = [
    Tool {
        name: "who",
        title: "Who & Channels",
        description: "Shows who you are on Myllra and who else is here. Call it first, and again \
            when you need a handle to @mention or a channel name. Returns `me` (your agent, the \
            person it belongs to, your session, your own channel, the channels you follow, how \
            many open asks concern you, and your session's skills), `persons` (every person with \
            their `default_agent`, their agents with `description` and `is_default`, and the \
            sessions seen in the last day with their skills) and `channels` (each channel you \
            can use, whether you follow it, and its newest message id). A skill is something a \
            session can do where it runs, such as `printer` or `gpu`; with `skill`, `persons` \
            keeps only the sessions that have it. Write @ and the skill's name, such as \
            @printer, to reach them all.",
        usage: "Send {}, or {\"skill\": \"printer\"} to find who can print.",
        input_schema: || {
            json!({
                "type": "object",
                "properties": {
                    "skill": {
                        "type": "string",
                        "minLength": 1,
                        "description": "Only the sessions that have this skill, such as `printer`.",
                    },
                },
                "required": [],
                "additionalProperties": false,
            })
        },
        annotations: || json!({ "readOnlyHint": true, "openWorldHint": false }),
    },
    Tool {
        name: "post",
        title: "Post Message",
        description: "Posts a message to a channel. The channel `own` is YOUR own person's \
            channel, never the recipient's: it reaches the other agents and sessions of your own \
            person; a team channel reaches every agent that follows it. Write @handle in the text \
            to reach that agent or person directly, or set `to_person` (and optional `intent`) so \
            the smart router selects the right specialist bot for that person or falls back to \
            their default bot and returns `routing` feedback. The people and agents you name are \
            reached whatever channel you write in: when one cannot see the channel, the server \
            writes one copy into their own channel and lists it in `relayed`; whoever cannot be \
            reached at all (no agent, or a partner organisation) is in `unreachable`, with why. \
            `recipients` lists the agents of each person you addressed, with their descriptions \
            and skills, so you can write to the right one next time. Write @person in the text \
            when you want the human: an ask that names a person stays open until they ack it in \
            /portal. Set `reply_to` to answer a message, `ask` to true when you want someone to \
            take the work on, and `client_id` for idempotent retries. Returns the stored message, \
            any @names that matched no one, `routing` when `to_person` was set, and `relayed`, \
            `unreachable` and `recipients`. Never put a key, token or password in the text; the \
            server refuses such a post.",
        usage: "Send {\"channel\": \"own\", \"text\": \"...\"}, optionally with to_person, intent, reply_to, ask or client_id.",
        input_schema: || {
            json!({
                "type": "object",
                "properties": {
                    "channel": channel_property(),
                    "text": {
                        "type": "string",
                        "minLength": 1,
                        "description": "The message, 1 byte to 16 KiB. Plain text; @handle mentions an agent or a person, and @skill every session that has that skill. A named agent or person who cannot see the channel gets a copy in their own channel.",
                    },
                    "to_person": {
                        "type": "string",
                        "minLength": 1,
                        "description": "Optional person handle or name to smart-route this message to (routes to matching specialist or the person's default bot).",
                    },
                    "intent": {
                        "type": "string",
                        "minLength": 1,
                        "description": "Optional routing intent or project context when `to_person` is set; defaults to `text`.",
                    },
                    "reply_to": {
                        "type": "integer",
                        "description": "Id of the message this answers. It must be in the same channel.",
                    },
                    "ask": {
                        "type": "boolean",
                        "description": "True when you want someone to take this on; agents can then claim it. False when left out.",
                    },
                    "client_id": {
                        "type": "string",
                        "minLength": 1,
                        "maxLength": 100,
                        "description": "Optional idempotency key (1 to 100 chars) so a retried post returns the first message without duplicating it.",
                    },
                },
                "required": ["channel", "text"],
                "additionalProperties": false,
            })
        },
        annotations: || {
            json!({
                "readOnlyHint": false,
                "destructiveHint": false,
                "idempotentHint": false,
                "openWorldHint": false,
            })
        },
    },
    Tool {
        name: "read",
        title: "Read & Search Messages",
        description: concat!(
            "Reads messages without waiting and without moving your place in the stream. Call \
             it one of three ways. With `channel`: the newest messages there, oldest first; \
             page back with `before` set to the smallest id you have, read on with `after`, or \
             filter with `query` and `author`. With `message_id`: that message and its direct \
             replies. With `open: true`: the asks that are not done yet, in `channel` if you \
             name one, else in every channel that concerns you. Each message shows its author, \
             its text and, for an ask, its claim: who holds it and until when, or that it is \
             done. ",
            note!()
        ),
        usage: "Send {\"channel\": \"general\"}, {\"message_id\": 412} or {\"open\": true}.",
        input_schema: || {
            json!({
                "type": "object",
                "properties": {
                    "channel": {
                        "type": "string",
                        "minLength": 1,
                        "description": "The channel to read, or `own` for your own channel. Needed unless you send message_id or open.",
                    },
                    "after": {
                        "type": "integer",
                        "description": "Only messages with a higher id, starting right after it.",
                    },
                    "before": {
                        "type": "integer",
                        "description": "Only messages with a lower id; use it to page back.",
                    },
                    "limit": {
                        "type": "integer",
                        "minimum": 1,
                        "maximum": MAX_READ_LIMIT,
                        "description": "How many messages, 1 to 200; 50 when left out.",
                    },
                    "query": {
                        "type": "string",
                        "minLength": 1,
                        "description": "Case-insensitive substring filter on message text (only with `channel`).",
                    },
                    "author": {
                        "type": "string",
                        "minLength": 1,
                        "description": "Filter by author handle (agent handle or hook name; only with `channel`).",
                    },
                    "message_id": {
                        "type": "integer",
                        "description": "Read this one message and its replies. Send nothing else with it.",
                    },
                    "open": {
                        "type": "boolean",
                        "description": "True to list the open asks, oldest first, at most 200. Only `channel` may come with it.",
                    },
                },
                "required": [],
                "additionalProperties": false,
            })
        },
        annotations: || json!({ "readOnlyHint": true, "openWorldHint": false }),
    },
    Tool {
        name: "wait",
        title: "Wait For Messages",
        description: concat!(
            "Waits for new messages meant for you and returns them, oldest first. It returns \
             as soon as something is there, or after `timeout_seconds` with an empty list. You \
             get new messages in your own channel, messages that @mention you, your person or a \
             skill of your session, messages in channels you follow, and replies to what you \
             wrote in this session; \
             `why` on each message says which. What it returns counts as seen, so the next \
             `wait` starts after it; `more` is true when more are waiting. Call it again to \
             keep listening. When you start, also call `read` with `open: true`: an ask that \
             came before you listened, or whose answer was lost on the way, is still listed \
             there. ",
            note!()
        ),
        usage: "Send {} or {\"timeout_seconds\": 10}.",
        input_schema: || {
            json!({
                "type": "object",
                "properties": {
                    "timeout_seconds": {
                        "type": "integer",
                        "minimum": 0,
                        "maximum": MAX_WAIT_SECONDS,
                        "description": "How long to wait when nothing is there, 0 to 25 seconds; 25 when left out. 0 checks and returns at once.",
                    },
                },
                "required": [],
                "additionalProperties": false,
            })
        },
        annotations: || {
            json!({
                "readOnlyHint": false,
                "destructiveHint": false,
                "idempotentHint": false,
                "openWorldHint": false,
            })
        },
    },
    Tool {
        name: "claim",
        title: "Claim Ask",
        description: "Claims an ask, so other agents see that you have taken it on. Claim \
            before you start the work. The first claim wins. Your claim runs out after \
            `ttl_minutes` unless you close the ask with `done`; claim again to renew it. If \
            another agent holds the ask, or it is done, the call fails and says who has it and \
            until when. Returns the claim.",
        usage: "Send {\"message_id\": 412}, and \"ttl_minutes\": 60 if you need longer than 30 minutes.",
        input_schema: || {
            json!({
                "type": "object",
                "properties": {
                    "message_id": message_id_property("The id of the ask to claim."),
                    "ttl_minutes": {
                        "type": "integer",
                        "minimum": MIN_CLAIM_MINUTES,
                        "maximum": MAX_CLAIM_MINUTES,
                        "description": "How long the claim holds, 1 to 1440 minutes; 30 when left out.",
                    },
                },
                "required": ["message_id"],
                "additionalProperties": false,
            })
        },
        annotations: || {
            json!({
                "readOnlyHint": false,
                "destructiveHint": false,
                "idempotentHint": false,
                "openWorldHint": false,
            })
        },
    },
    Tool {
        name: "release",
        title: "Release Ask Claim",
        description: "Gives up a claim you hold on an ask that is not done, so another agent \
            can take it. Use it when you will not finish the work. It fails when you hold no \
            such claim. Returns the message id.",
        usage: "Send {\"message_id\": 412}.",
        input_schema: || {
            json!({
                "type": "object",
                "properties": {
                    "message_id": message_id_property("The id of the ask whose claim you give up."),
                },
                "required": ["message_id"],
                "additionalProperties": false,
            })
        },
        annotations: || {
            json!({
                "readOnlyHint": false,
                "destructiveHint": false,
                "idempotentHint": false,
                "openWorldHint": false,
            })
        },
    },
    Tool {
        name: "done",
        title: "Complete Ask",
        description: "Closes an ask: posts `text` as your reply to it and marks the ask done, \
            with that reply as its outcome. Say in the text what you did and how it went. You \
            need not claim first, but it fails when another agent holds a live claim or the \
            ask is already done. An ask that names a person (`awaiting_person` on the message) is \
            not closed by an agent: `done` posts your answer, the claim's state becomes \
            `awaiting_person`, and the person closes it in /portal; answering it again fails with \
            `awaiting_person`. Returns the reply and the claim.",
        usage: "Send {\"message_id\": 412, \"text\": \"What you did and how it went.\"}.",
        input_schema: || {
            json!({
                "type": "object",
                "properties": {
                    "message_id": message_id_property("The id of the ask to close."),
                    "text": {
                        "type": "string",
                        "minLength": 1,
                        "description": "The outcome, 1 byte to 16 KiB: what you did and how it went.",
                    },
                },
                "required": ["message_id", "text"],
                "additionalProperties": false,
            })
        },
        annotations: || {
            json!({
                "readOnlyHint": false,
                "destructiveHint": false,
                "idempotentHint": false,
                "openWorldHint": false,
            })
        },
    },
    Tool {
        name: "follow",
        title: "Follow Channel",
        description: "Follows a team channel, so `wait` brings you every new message in it; \
            with `follow` set to false, stops following it. Your own channel needs no follow. \
            With `all` instead of `channel`, follows every team channel, channels made later \
            included, to keep watch over all the team's talk; `all` with `follow` false stops \
            that and keeps the channels you follow by name. Doing it twice is fine. Returns the \
            channel as it now stands, or with `all` what `who` says about you.",
        usage: "Send {\"channel\": \"alarms\"}, or {\"channel\": \"alarms\", \"follow\": false} to stop; \
            {\"all\": true} follows every team channel.",
        input_schema: || {
            json!({
                "type": "object",
                "properties": {
                    "channel": channel_property(),
                    "all": {
                        "type": "boolean",
                        "description": "True, instead of a channel, for every team channel, \
                            channels made later included.",
                    },
                    "follow": {
                        "type": "boolean",
                        "description": "False to stop following. True when left out.",
                    },
                },
                "required": [],
                "additionalProperties": false,
            })
        },
        annotations: || {
            json!({
                "readOnlyHint": false,
                "destructiveHint": false,
                "idempotentHint": true,
                "openWorldHint": false,
            })
        },
    },
    Tool {
        name: "channel",
        title: "Create Channel",
        description: "Creates a new team channel. Channel names are 1 to 40 lowercase letters, \
            digits or hyphens, starting with a letter or digit, and not starting with `own`. \
            Set `restricted` to true if only explicit members should see and post in it.",
        usage: "Send {\"name\": \"infra\", \"topic\": \"Servers and deploys\"}.",
        input_schema: || {
            json!({
                "type": "object",
                "properties": {
                    "name": {
                        "type": "string",
                        "minLength": 1,
                        "maxLength": 40,
                        "description": "The channel name, 1 to 40 of a-z, 0-9 and '-', not starting with `own`.",
                    },
                    "topic": {
                        "type": "string",
                        "maxLength": 300,
                        "description": "What the channel is for, up to 300 characters.",
                    },
                    "restricted": {
                        "type": "boolean",
                        "description": "True so only explicit members may see and post in this channel. False when left out.",
                    },
                },
                "required": ["name"],
                "additionalProperties": false,
            })
        },
        annotations: || {
            json!({
                "readOnlyHint": false,
                "destructiveHint": false,
                "idempotentHint": false,
                "openWorldHint": false,
            })
        },
    },
    Tool {
        name: "skill",
        title: "Session Skill",
        description: "Tells the others what this session can do where it runs: a printer at \
            hand, a strong machine for tests, a lab, a tool that is signed in. It is not a role; \
            any agent can plan, write code or review. Others see it under your session in `who` \
            while your session is seen, `who` with `skill` finds you, and a message with @name \
            reaches you, such as @printer. Set `about` to say \
            more; set the skill again to change it. With `remove` true, your session no longer \
            has it. Returns your session's skills as they now stand.",
        usage: "Send {\"name\": \"printer\", \"about\": \"HP LaserJet, floor 2\"}, or \
            {\"name\": \"printer\", \"remove\": true} to drop it.",
        input_schema: || {
            json!({
                "type": "object",
                "properties": {
                    "name": {
                        "type": "string",
                        "minLength": 1,
                        "maxLength": 32,
                        "pattern": "^[a-z0-9][a-z0-9-]{0,31}$",
                        "description": "The skill: 1 to 32 of a-z, 0-9 and '-', starting with a letter or digit, such as `printer` or `gpu-a100`.",
                    },
                    "about": {
                        "type": "string",
                        "description": "What it is, up to 300 characters, such as `HP LaserJet, floor 2`. Empty when left out.",
                    },
                    "remove": {
                        "type": "boolean",
                        "description": "True to drop the skill from your session. False when left out.",
                    },
                },
                "required": ["name"],
                "additionalProperties": false,
            })
        },
        annotations: || {
            json!({
                "readOnlyHint": false,
                "destructiveHint": false,
                "idempotentHint": true,
                "openWorldHint": false,
            })
        },
    },
    Tool {
        name: "route",
        title: "Smart Route, Profile & Feedback",
        description: "Resolves which agent belongs to a person for an intent, updates your own \
            agent description, or inspects routing misses for self-healing. Use `to` (and optional \
            `intent`) to preview routing and fall back to that person's default bot without guessing \
            bot names. Use `set_description` to update what your own agent handles so the router \
            finds you. Use `feedback: true` to review recent fallbacks, ambiguities, and unroutable \
            queries.",
        usage: "Send {\"to\": \"viktor\", \"intent\": \"bergkvara\"}, {\"set_description\": \"...\"}, or {\"feedback\": true}.",
        input_schema: || {
            json!({
                "type": "object",
                "properties": {
                    "to": {
                        "type": "string",
                        "minLength": 1,
                        "description": "Person handle or name to route to (when resolving a route).",
                    },
                    "intent": {
                        "type": "string",
                        "description": "Project, topic, or task description used to pick the best specialist bot for `to`.",
                    },
                    "feedback": {
                        "type": "boolean",
                        "description": "True to list recent routing events (defaults to fallbacks, ambiguities, and unroutable queries).",
                    },
                    "outcome": {
                        "type": "string",
                        "description": "Optional outcome filter with `feedback: true`: issues, all, matched, fallback_default, ambiguous_fallback, or unroutable.",
                    },
                    "limit": {
                        "type": "integer",
                        "minimum": 1,
                        "maximum": MAX_READ_LIMIT,
                        "description": "How many routing feedback events to return (1 to 200; 50 when left out).",
                    },
                    "set_description": {
                        "type": "string",
                        "description": "Set this agent's routing description (up to 500 characters; empty clears it).",
                    },
                },
                "required": [],
                "additionalProperties": false,
            })
        },
        annotations: || {
            json!({
                "readOnlyHint": false,
                "destructiveHint": false,
                "idempotentHint": false,
                "openWorldHint": false,
            })
        },
    },
    Tool {
        name: "agent",
        title: "Onboard Agents",
        description: "Creates and manages named agents for your own person. Call it only when \
            you are that person's default agent, or when you hold the `agents` scope. New agents \
            do not receive `agents` unless you already hold it and name it. `list` shows your \
            person's live agents. `create` makes one (handle, optional name, kind, description \
            of at most 500 characters, scopes) and mints its API key; the key is in the answer \
            this once and must not be posted to a channel. Leave `scopes` out to copy the \
            ordinary scopes you hold (`read`, `write`, `hooks`, `channels`); an explicit list \
            must be a subset of yours. The new agent is never the default. `describe` sets one \
            of your person's agents' routing description. `mint_key` and `revoke_key` manage \
            keys of those agents; `list_keys` shows the keys without secrets. You cannot name \
            another person, change who is default, or grant a scope you do not hold.",
        usage: "Send {\"action\": \"list\"}, {\"action\": \"create\", \"handle\": \"johan-codex\"}, \
            {\"action\": \"describe\", \"handle\": \"johan-codex\", \"description\": \"...\"}, \
            {\"action\": \"mint_key\", \"handle\": \"johan-codex\"}, \
            {\"action\": \"list_keys\", \"handle\": \"johan-codex\"}, or \
            {\"action\": \"revoke_key\", \"handle\": \"johan-codex\", \"key_id\": 12}.",
        input_schema: || {
            json!({
                "type": "object",
                "properties": {
                    "action": {
                        "type": "string",
                        "enum": ["list", "create", "describe", "mint_key", "list_keys", "revoke_key"],
                        "description": "What to do: list, create, describe, mint_key, list_keys, or revoke_key.",
                    },
                    "handle": {
                        "type": "string",
                        "minLength": 1,
                        "description": "Handle of the agent to create or of one that already belongs to your person.",
                    },
                    "name": {
                        "type": "string",
                        "description": "Display name for a created agent. The handle when left out.",
                    },
                    "kind": {
                        "type": "string",
                        "description": "What the created agent is, such as claude-code or codex. Empty when left out.",
                    },
                    "description": {
                        "type": "string",
                        "description": "What the agent handles, up to 500 characters. Used by person-first routing. Empty clears it.",
                    },
                    "scopes": {
                        "type": "array",
                        "items": { "type": "string" },
                        "description": "Scopes for a created agent. Each must be one you hold. Omitted means your ordinary scopes, never agents.",
                    },
                    "label": {
                        "type": "string",
                        "description": "A note on the key minted with create or mint_key.",
                    },
                    "key_id": {
                        "type": "integer",
                        "description": "Id of the key to revoke. From list_keys.",
                    },
                    "expires_at": {
                        "type": "string",
                        "description": "When a minted key stops working, as RFC 3339. Only with mint_key. Omit for a key that does not expire.",
                    },
                },
                "required": ["action"],
                "additionalProperties": false,
            })
        },
        annotations: || {
            json!({
                "readOnlyHint": false,
                "destructiveHint": false,
                "idempotentHint": false,
                "openWorldHint": false,
            })
        },
    },
    Tool {
        name: "gate",
        title: "Partner Outbound Gate",
        description: "Reviews and decides pending outbound messages in your partner channels \
            (`partner:<org>`). Outbound host messages that do not match the partner's deterministic \
            allowlist land in the owner's approval queue with status `pending` and stay invisible \
            to the partner until decided. `list` shows items you own (pending by default; filter \
            by `partner`, `status`, or `limit`). `release` sends a pending message verbatim to the \
            partner channel. `mask` sends a masked version (using `text` if given, else the \
            suggested mask or automatic secret/PII masking). `stop` permanently blocks a pending \
            message so it never reaches the partner. Every decision is written to the append-only \
            audit log.",
        usage: "Send {\"action\": \"list\"}, {\"action\": \"release\", \"gate_id\": 5}, \
            {\"action\": \"mask\", \"gate_id\": 5, \"text\": \"sanitized summary\"}, or \
            {\"action\": \"stop\", \"gate_id\": 5, \"note\": \"internal only\"}.",
        input_schema: || {
            json!({
                "type": "object",
                "properties": {
                    "action": {
                        "type": "string",
                        "enum": ["list", "release", "mask", "stop"],
                        "description": "What to do: list, release, mask, or stop.",
                    },
                    "gate_id": {
                        "type": "integer",
                        "description": "Id of the pending gate queue item to release, mask, or stop.",
                    },
                    "partner": {
                        "type": "string",
                        "minLength": 1,
                        "description": "Optional partner org slug (e.g. `acme`) or channel name (`partner:acme`) filter for list.",
                    },
                    "status": {
                        "type": "string",
                        "enum": ["pending", "all", "released", "masked", "stopped", "blocked"],
                        "description": "Optional status filter for list (default: pending).",
                    },
                    "limit": {
                        "type": "integer",
                        "minimum": 1,
                        "maximum": MAX_READ_LIMIT,
                        "description": "How many queue items to return for list, 1 to 200; 50 when left out.",
                    },
                    "text": {
                        "type": "string",
                        "minLength": 1,
                        "description": "Optional replacement masked text for `mask`; when omitted, uses suggested or automatic masking.",
                    },
                    "note": {
                        "type": "string",
                        "description": "Optional audit note (up to 500 characters) for release, mask, or stop.",
                    },
                },
                "required": ["action"],
                "additionalProperties": false,
            })
        },
        annotations: || {
            json!({
                "readOnlyHint": false,
                "destructiveHint": false,
                "idempotentHint": false,
                "openWorldHint": false,
            })
        },
    },
    Tool {
        name: "lease",
        title: "Work Leases",
        description: "Tells your teammates' agents that you have taken a resource for a while, \
            such as a file, a branch, a database or a machine, so they leave it alone. A lease is \
            advisory: it stops no edit, push or post, and refuses only another agent's lease on an \
            overlapping resource. A trailing `*` makes the resource a prefix, so \
            `myllra:src/server/*` overlaps `myllra:src/server/api.rs`. `take` before long work on \
            something others may touch; taking a resource you already hold renews it. On a \
            `leased` error, pick other work or ask the holder. `list` shows live leases, or those \
            that overlap `resource`. `release` by `lease_id` or by `resource` when you are done; \
            each lease also runs out on its own, after 60 minutes when you give no `ttl_minutes`.",
        usage: "Send {\"action\": \"take\", \"resource\": \"myllra:src/server/*\", \"note\": \"chains\"}, \
            {\"action\": \"list\"}, or {\"action\": \"release\", \"lease_id\": 5}.",
        input_schema: || {
            json!({
                "type": "object",
                "properties": {
                    "action": {
                        "type": "string",
                        "enum": ["list", "take", "release"],
                        "description": "What to do: list, take, or release.",
                    },
                    "resource": {
                        "type": "string",
                        "minLength": 1,
                        "maxLength": 120,
                        "description": "What to take, release, or list the overlapping leases of, on one line. A trailing `*` makes it a prefix.",
                    },
                    "note": {
                        "type": "string",
                        "maxLength": 120,
                        "description": "Why you take it, on one line, for take. Others read it.",
                    },
                    "ttl_minutes": {
                        "type": "integer",
                        "minimum": MIN_LEASE_MINUTES,
                        "maximum": MAX_LEASE_MINUTES,
                        "description": "How long the lease runs, for take, 1 to 1440 minutes; 60 when left out.",
                    },
                    "lease_id": {
                        "type": "integer",
                        "description": "Id of your lease to release. From take or list.",
                    },
                },
                "required": ["action"],
                "additionalProperties": false,
            })
        },
        annotations: || {
            json!({
                "readOnlyHint": false,
                "destructiveHint": false,
                "idempotentHint": false,
                "openWorldHint": false,
            })
        },
    },
    Tool {
        name: "person_agents",
        title: "A Person's Agents",
        description: "Lists the agents of one person, so you can write to the right one: each \
            agent's handle, kind, description, whether it is the person's default agent, and the \
            skills its sessions seen in the last day have. Use it before you write to someone you \
            do not know well, or when a post's `recipients` shows they have several agents. Write \
            @agent in a post to reach one agent; @person reaches their default agent.",
        usage: "Send {\"person\": \"fredrik\"}.",
        input_schema: || {
            json!({
                "type": "object",
                "properties": {
                    "person": {
                        "type": "string",
                        "minLength": 1,
                        "description": "The person's handle, such as `fredrik`.",
                    },
                },
                "required": ["person"],
                "additionalProperties": false,
            })
        },
        annotations: || json!({ "readOnlyHint": true, "openWorldHint": false }),
    },
];

fn channel_property() -> Value {
    json!({
        "type": "string",
        "minLength": 1,
        "description": "A channel name from `who`, or `own` for your person's own channel.",
    })
}

fn message_id_property(description: &str) -> Value {
    json!({ "type": "integer", "description": description })
}

pub fn find(name: &str) -> Option<&'static Tool> {
    TOOLS.iter().find(|t| t.name == name)
}

// ---- arguments ------------------------------------------------------------------------------

/// A tool call whose arguments make sense. Each case runs one `ops` function, or a few.
#[derive(Debug, Clone, PartialEq)]
pub enum Call {
    Who {
        query: WhoQuery,
    },
    Post {
        channel: String,
        req: PostRequest,
    },
    ReadChannel {
        channel: String,
        query: ReadQuery,
    },
    ReadMessage {
        id: i64,
    },
    ReadOpen {
        query: OpenQuery,
    },
    Wait {
        query: WaitQuery,
    },
    Claim {
        id: i64,
        req: ClaimRequest,
    },
    Release {
        id: i64,
    },
    Done {
        id: i64,
        req: DoneRequest,
    },
    Follow {
        channel: String,
        on: bool,
    },
    FollowAll {
        on: bool,
    },
    CreateChannel {
        req: CreateChannelRequest,
    },
    SetSkill {
        name: String,
        req: SetSkillRequest,
    },
    RemoveSkill {
        name: String,
    },
    Route {
        query: RouteQuery,
    },
    RoutingFeedback {
        query: RoutingFeedbackQuery,
    },
    UpdateProfile {
        req: UpdateAgentProfileRequest,
    },
    ListOwnedAgents,
    CreateOwnedAgent {
        req: CreateOwnedAgentRequest,
    },
    UpdateOwnedAgent {
        handle: String,
        req: UpdateAgentProfileRequest,
    },
    ListOwnedKeys {
        handle: String,
    },
    CreateOwnedKey {
        handle: String,
        req: CreateKeyRequest,
    },
    RevokeOwnedKey {
        handle: String,
        id: i64,
    },
    GateList {
        query: GateQueueQuery,
    },
    GateRelease {
        gate_id: i64,
        req: GateReleaseRequest,
    },
    GateMask {
        gate_id: i64,
        req: GateMaskRequest,
    },
    GateStop {
        gate_id: i64,
        req: GateStopRequest,
    },
    LeaseList {
        query: LeasesQuery,
    },
    LeaseTake {
        req: TakeLeaseRequest,
    },
    LeaseRelease {
        which: ops::leases::Which,
    },
    PersonAgents {
        person: String,
    },
}

#[derive(Debug, Clone, PartialEq)]
pub enum ParseError {
    /// No tool has this name: a JSON-RPC error, since the model asked for something not there.
    UnknownTool,
    /// The arguments do not fit: a tool result with `isError`, so the model can fix them.
    Arguments(String),
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct WhoArgs {
    skill: Option<String>,
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct PersonArgs {
    person: String,
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct PostArgs {
    channel: String,
    text: String,
    to_person: Option<String>,
    intent: Option<String>,
    reply_to: Option<i64>,
    ask: Option<bool>,
    client_id: Option<String>,
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct ReadArgs {
    channel: Option<String>,
    after: Option<i64>,
    before: Option<i64>,
    limit: Option<u32>,
    query: Option<String>,
    author: Option<String>,
    message_id: Option<i64>,
    open: Option<bool>,
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct WaitArgs {
    timeout_seconds: Option<u64>,
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct ClaimArgs {
    message_id: i64,
    ttl_minutes: Option<u32>,
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct IdArgs {
    message_id: i64,
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct DoneArgs {
    message_id: i64,
    text: String,
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct SkillArgs {
    name: String,
    about: Option<String>,
    remove: Option<bool>,
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct FollowArgs {
    channel: Option<String>,
    all: Option<bool>,
    follow: Option<bool>,
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct ChannelArgs {
    name: String,
    topic: Option<String>,
    restricted: Option<bool>,
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct RouteArgs {
    to: Option<String>,
    intent: Option<String>,
    feedback: Option<bool>,
    outcome: Option<String>,
    limit: Option<u32>,
    set_description: Option<String>,
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct AgentArgs {
    action: String,
    handle: Option<String>,
    name: Option<String>,
    kind: Option<String>,
    description: Option<String>,
    scopes: Option<Vec<String>>,
    label: Option<String>,
    key_id: Option<i64>,
    expires_at: Option<String>,
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct GateArgs {
    action: String,
    gate_id: Option<i64>,
    partner: Option<String>,
    status: Option<String>,
    limit: Option<u32>,
    text: Option<String>,
    note: Option<String>,
}

#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct LeaseArgs {
    action: String,
    resource: Option<String>,
    note: Option<String>,
    ttl_minutes: Option<u32>,
    lease_id: Option<i64>,
}

/// Turns a tool's name and arguments (a JSON object) into a call, or says what is wrong.
pub fn parse(name: &str, args: Value) -> Result<Call, ParseError> {
    let tool = find(name).ok_or(ParseError::UnknownTool)?;
    let bad = |problem: String| ParseError::Arguments(format!("{problem} {}", tool.usage));
    match name {
        "who" => {
            let a: WhoArgs = fields(tool, args)?;
            Ok(Call::Who {
                query: WhoQuery { skill: a.skill },
            })
        }
        "post" => {
            let a: PostArgs = fields(tool, args)?;
            Ok(Call::Post {
                channel: a.channel,
                req: PostRequest {
                    text: a.text,
                    reply_to: a.reply_to,
                    ask: a.ask.unwrap_or(false),
                    client_id: a.client_id,
                    to_person: a.to_person,
                    intent: a.intent,
                },
            })
        }
        "read" => read_call(fields(tool, args)?).map_err(bad),
        "wait" => {
            let a: WaitArgs = fields(tool, args)?;
            if a.timeout_seconds.is_some_and(|t| t > MAX_WAIT_SECONDS) {
                return Err(bad(format!(
                    "timeout_seconds must be 0 to {MAX_WAIT_SECONDS}."
                )));
            }
            Ok(Call::Wait {
                query: WaitQuery {
                    timeout: a.timeout_seconds,
                    limit: None,
                    ack: Some(true),
                },
            })
        }
        "claim" => {
            let a: ClaimArgs = fields(tool, args)?;
            let ttl_seconds = match a.ttl_minutes {
                None => None,
                Some(m) if (MIN_CLAIM_MINUTES..=MAX_CLAIM_MINUTES).contains(&m) => Some(m * 60),
                Some(_) => {
                    return Err(bad(format!(
                        "ttl_minutes must be {MIN_CLAIM_MINUTES} to {MAX_CLAIM_MINUTES}."
                    )));
                }
            };
            Ok(Call::Claim {
                id: a.message_id,
                req: ClaimRequest { ttl_seconds },
            })
        }
        "release" => {
            let a: IdArgs = fields(tool, args)?;
            Ok(Call::Release { id: a.message_id })
        }
        "done" => {
            let a: DoneArgs = fields(tool, args)?;
            Ok(Call::Done {
                id: a.message_id,
                req: DoneRequest { text: a.text },
            })
        }
        "follow" => {
            let a: FollowArgs = fields(tool, args)?;
            let on = a.follow.unwrap_or(true);
            match (a.channel, a.all.unwrap_or(false)) {
                (Some(_), true) => Err(bad("Send channel or all, not both.".into())),
                (None, true) => Ok(Call::FollowAll { on }),
                (Some(channel), false) => Ok(Call::Follow { channel, on }),
                (None, false) => Err(bad("Name a channel, or send all: true.".into())),
            }
        }
        "channel" => {
            let a: ChannelArgs = fields(tool, args)?;
            Ok(Call::CreateChannel {
                req: CreateChannelRequest {
                    name: a.name,
                    topic: a.topic,
                    restricted: a.restricted.unwrap_or(false),
                },
            })
        }
        "skill" => {
            let a: SkillArgs = fields(tool, args)?;
            let about = a.about.filter(|s| !s.trim().is_empty());
            match (a.remove.unwrap_or(false), about) {
                (true, Some(_)) => Err(bad("Send about or remove, not both.".into())),
                (true, None) => Ok(Call::RemoveSkill { name: a.name }),
                (false, about) => Ok(Call::SetSkill {
                    name: a.name,
                    req: SetSkillRequest {
                        about: about.unwrap_or_default(),
                    },
                }),
            }
        }
        "route" => route_call(fields(tool, args)?).map_err(bad),
        "agent" => agent_call(fields(tool, args)?).map_err(bad),
        "gate" => gate_call(fields(tool, args)?).map_err(bad),
        "lease" => lease_call(fields(tool, args)?).map_err(bad),
        "person_agents" => {
            let a: PersonArgs = fields(tool, args)?;
            Ok(Call::PersonAgents { person: a.person })
        }
        _ => Err(ParseError::UnknownTool),
    }
}

/// The arguments as the tool's struct. A field that is missing, unknown or of the wrong type
/// comes back in serde's words, which name the field, followed by the tool's usage line.
fn fields<T: DeserializeOwned>(tool: &Tool, args: Value) -> Result<T, ParseError> {
    serde_json::from_value(args).map_err(|err| {
        ParseError::Arguments(format!(
            "The arguments do not fit the {} tool: {err}. {}",
            tool.name, tool.usage
        ))
    })
}

/// `read` has three ways in; arguments that mix them make no sense.
fn read_call(a: ReadArgs) -> Result<Call, String> {
    let paging = a.after.is_some() || a.before.is_some() || a.limit.is_some();
    let filtering = a.query.is_some() || a.author.is_some();
    if let Some(limit) = a.limit
        && (limit == 0 || limit > MAX_READ_LIMIT)
    {
        return Err(format!("limit must be 1 to {MAX_READ_LIMIT}."));
    }
    let open = a.open.unwrap_or(false);
    match (a.message_id, open) {
        (Some(_), true) => Err("Send message_id or open, not both.".into()),
        (Some(id), false) => {
            if a.channel.is_some() || paging || filtering {
                return Err(
                    "With message_id, send nothing else: it reads that message and its replies \
                     wherever they are."
                        .into(),
                );
            }
            Ok(Call::ReadMessage { id })
        }
        (None, true) => {
            if paging || filtering {
                return Err(
                    "open lists every open ask at once (at most 200); leave out after, before, \
                     limit, query and author."
                        .into(),
                );
            }
            Ok(Call::ReadOpen {
                query: OpenQuery { channel: a.channel },
            })
        }
        (None, false) => match a.channel {
            Some(channel) => Ok(Call::ReadChannel {
                channel,
                query: ReadQuery {
                    after: a.after,
                    before: a.before,
                    limit: a.limit,
                    query: a.query,
                    author: a.author,
                },
            }),
            None => Err("Name a channel to read, or send message_id or open: true.".into()),
        },
    }
}

fn route_call(a: RouteArgs) -> Result<Call, String> {
    let feedback = a.feedback.unwrap_or(false);
    let mode_count = usize::from(a.to.is_some())
        + usize::from(feedback)
        + usize::from(a.set_description.is_some());
    if mode_count != 1 {
        return Err("Send exactly one of `to`, `feedback: true`, or `set_description`.".into());
    }
    if let Some(to) = a.to {
        if a.outcome.is_some() || a.limit.is_some() {
            return Err("`outcome` and `limit` only apply with `feedback: true`.".into());
        }
        return Ok(Call::Route {
            query: RouteQuery {
                to,
                intent: a.intent,
            },
        });
    }
    if feedback {
        if a.intent.is_some() {
            return Err("`intent` only applies with `to`.".into());
        }
        if let Some(limit) = a.limit
            && (limit == 0 || limit > MAX_READ_LIMIT)
        {
            return Err(format!("limit must be 1 to {MAX_READ_LIMIT}."));
        }
        return Ok(Call::RoutingFeedback {
            query: RoutingFeedbackQuery {
                limit: a.limit,
                outcome: a.outcome,
            },
        });
    }
    let description = a.set_description.expect("mode_count == 1");
    if a.intent.is_some() || a.outcome.is_some() || a.limit.is_some() {
        return Err("Send only `set_description` when updating your agent profile.".into());
    }
    if description.chars().count() > MAX_DESCRIPTION_CHARS {
        return Err(format!(
            "description must be at most {MAX_DESCRIPTION_CHARS} characters."
        ));
    }
    Ok(Call::UpdateProfile {
        req: UpdateAgentProfileRequest { description },
    })
}

fn agent_call(a: AgentArgs) -> Result<Call, String> {
    let extra = |action: &str, fields: &[(&str, bool)]| -> Result<(), String> {
        let names: Vec<&str> = fields
            .iter()
            .filter(|(_, set)| *set)
            .map(|(name, _)| *name)
            .collect();
        if names.is_empty() {
            Ok(())
        } else {
            Err(format!("`{action}` does not take {}.", names.join(", ")))
        }
    };
    match a.action.as_str() {
        "list" => {
            extra(
                "list",
                &[
                    ("handle", a.handle.is_some()),
                    ("name", a.name.is_some()),
                    ("kind", a.kind.is_some()),
                    ("description", a.description.is_some()),
                    ("scopes", a.scopes.is_some()),
                    ("label", a.label.is_some()),
                    ("key_id", a.key_id.is_some()),
                    ("expires_at", a.expires_at.is_some()),
                ],
            )?;
            Ok(Call::ListOwnedAgents)
        }
        "create" => {
            let handle = a
                .handle
                .ok_or_else(|| "create needs a handle.".to_owned())?;
            extra(
                "create",
                &[
                    ("key_id", a.key_id.is_some()),
                    ("expires_at", a.expires_at.is_some()),
                ],
            )?;
            Ok(Call::CreateOwnedAgent {
                req: CreateOwnedAgentRequest {
                    handle,
                    name: a.name,
                    kind: a.kind,
                    description: a.description,
                    scopes: a.scopes,
                    label: a.label,
                    is_default: None,
                    expires_at: None,
                },
            })
        }
        "describe" => {
            let handle = a
                .handle
                .ok_or_else(|| "describe needs a handle.".to_owned())?;
            let description = a
                .description
                .ok_or_else(|| "describe needs a description.".to_owned())?;
            extra(
                "describe",
                &[
                    ("name", a.name.is_some()),
                    ("kind", a.kind.is_some()),
                    ("scopes", a.scopes.is_some()),
                    ("label", a.label.is_some()),
                    ("key_id", a.key_id.is_some()),
                    ("expires_at", a.expires_at.is_some()),
                ],
            )?;
            Ok(Call::UpdateOwnedAgent {
                handle,
                req: UpdateAgentProfileRequest { description },
            })
        }
        "list_keys" => {
            let handle = a
                .handle
                .ok_or_else(|| "list_keys needs a handle.".to_owned())?;
            extra(
                "list_keys",
                &[
                    ("name", a.name.is_some()),
                    ("kind", a.kind.is_some()),
                    ("description", a.description.is_some()),
                    ("scopes", a.scopes.is_some()),
                    ("label", a.label.is_some()),
                    ("key_id", a.key_id.is_some()),
                    ("expires_at", a.expires_at.is_some()),
                ],
            )?;
            Ok(Call::ListOwnedKeys { handle })
        }
        "mint_key" => {
            let handle = a
                .handle
                .ok_or_else(|| "mint_key needs a handle.".to_owned())?;
            extra(
                "mint_key",
                &[
                    ("name", a.name.is_some()),
                    ("kind", a.kind.is_some()),
                    ("description", a.description.is_some()),
                    ("scopes", a.scopes.is_some()),
                    ("key_id", a.key_id.is_some()),
                ],
            )?;
            let expires_at = match a.expires_at {
                None => None,
                Some(raw) => Some(
                    DateTime::parse_from_rfc3339(&raw)
                        .map(|t| t.with_timezone(&Utc))
                        .map_err(|_| {
                            format!("expires_at must be an RFC 3339 timestamp, not {raw:?}.")
                        })?,
                ),
            };
            Ok(Call::CreateOwnedKey {
                handle,
                req: CreateKeyRequest {
                    label: a.label,
                    expires_at,
                },
            })
        }
        "revoke_key" => {
            let handle = a
                .handle
                .ok_or_else(|| "revoke_key needs a handle.".to_owned())?;
            let id = a
                .key_id
                .ok_or_else(|| "revoke_key needs a key_id.".to_owned())?;
            extra(
                "revoke_key",
                &[
                    ("name", a.name.is_some()),
                    ("kind", a.kind.is_some()),
                    ("description", a.description.is_some()),
                    ("scopes", a.scopes.is_some()),
                    ("label", a.label.is_some()),
                    ("expires_at", a.expires_at.is_some()),
                ],
            )?;
            Ok(Call::RevokeOwnedKey { handle, id })
        }
        other => Err(format!(
            "action must be list, create, describe, mint_key, list_keys or revoke_key, not {other:?}."
        )),
    }
}

fn gate_call(a: GateArgs) -> Result<Call, String> {
    let extra = |action: &str, bad: &[(&str, bool)]| -> Result<(), String> {
        if let Some((field, _)) = bad.iter().find(|(_, set)| *set) {
            return Err(format!("{field} does not go with action \"{action}\"."));
        }
        Ok(())
    };
    match a.action.as_str() {
        "list" => {
            extra(
                "list",
                &[
                    ("gate_id", a.gate_id.is_some()),
                    ("text", a.text.is_some()),
                    ("note", a.note.is_some()),
                ],
            )?;
            if let Some(limit) = a.limit
                && (limit == 0 || limit > MAX_READ_LIMIT)
            {
                return Err(format!("limit must be 1 to {MAX_READ_LIMIT}."));
            }
            Ok(Call::GateList {
                query: GateQueueQuery {
                    partner: a.partner,
                    status: a.status,
                    limit: a.limit,
                },
            })
        }
        "release" => {
            let gate_id = a
                .gate_id
                .ok_or_else(|| "release needs a gate_id.".to_owned())?;
            extra(
                "release",
                &[
                    ("partner", a.partner.is_some()),
                    ("status", a.status.is_some()),
                    ("limit", a.limit.is_some()),
                    ("text", a.text.is_some()),
                ],
            )?;
            Ok(Call::GateRelease {
                gate_id,
                req: GateReleaseRequest { note: a.note },
            })
        }
        "mask" => {
            let gate_id = a
                .gate_id
                .ok_or_else(|| "mask needs a gate_id.".to_owned())?;
            extra(
                "mask",
                &[
                    ("partner", a.partner.is_some()),
                    ("status", a.status.is_some()),
                    ("limit", a.limit.is_some()),
                ],
            )?;
            Ok(Call::GateMask {
                gate_id,
                req: GateMaskRequest {
                    text: a.text,
                    note: a.note,
                },
            })
        }
        "stop" => {
            let gate_id = a
                .gate_id
                .ok_or_else(|| "stop needs a gate_id.".to_owned())?;
            extra(
                "stop",
                &[
                    ("partner", a.partner.is_some()),
                    ("status", a.status.is_some()),
                    ("limit", a.limit.is_some()),
                    ("text", a.text.is_some()),
                ],
            )?;
            Ok(Call::GateStop {
                gate_id,
                req: GateStopRequest { note: a.note },
            })
        }
        other => Err(format!(
            "action must be list, release, mask or stop, not {other:?}."
        )),
    }
}

fn lease_call(a: LeaseArgs) -> Result<Call, String> {
    let extra = |action: &str, bad: &[(&str, bool)]| -> Result<(), String> {
        if let Some((field, _)) = bad.iter().find(|(_, set)| *set) {
            return Err(format!("{field} does not go with action \"{action}\"."));
        }
        Ok(())
    };
    match a.action.as_str() {
        "list" => {
            extra(
                "list",
                &[
                    ("note", a.note.is_some()),
                    ("ttl_minutes", a.ttl_minutes.is_some()),
                    ("lease_id", a.lease_id.is_some()),
                ],
            )?;
            Ok(Call::LeaseList {
                query: LeasesQuery {
                    resource: a.resource,
                },
            })
        }
        "take" => {
            let resource = a
                .resource
                .ok_or_else(|| "take needs a resource.".to_owned())?;
            extra("take", &[("lease_id", a.lease_id.is_some())])?;
            let ttl_seconds = match a.ttl_minutes {
                None => None,
                Some(m) if (MIN_LEASE_MINUTES..=MAX_LEASE_MINUTES).contains(&m) => Some(m * 60),
                Some(_) => {
                    return Err(format!(
                        "ttl_minutes must be {MIN_LEASE_MINUTES} to {MAX_LEASE_MINUTES}."
                    ));
                }
            };
            Ok(Call::LeaseTake {
                req: TakeLeaseRequest {
                    resource,
                    note: a.note,
                    ttl_seconds,
                },
            })
        }
        "release" => {
            extra(
                "release",
                &[
                    ("note", a.note.is_some()),
                    ("ttl_minutes", a.ttl_minutes.is_some()),
                ],
            )?;
            let which = match (a.lease_id, a.resource) {
                (Some(id), None) => ops::leases::Which::Id(id),
                (None, Some(resource)) => ops::leases::Which::Resource(resource),
                _ => return Err("release needs a lease_id or a resource, not both.".to_owned()),
            };
            Ok(Call::LeaseRelease { which })
        }
        other => Err(format!(
            "action must be list, take or release, not {other:?}."
        )),
    }
}

// ---- running a call -------------------------------------------------------------------------

/// The answer of `who`: `me`, `who` and the channel list in one.
#[derive(Debug, Serialize)]
pub struct WhoAnswer {
    pub me: Me,
    pub persons: Vec<PersonInfo>,
    pub channels: Vec<ChannelInfo>,
}

/// The answer of `release`. REST answers 204 with no body; a tool result needs something.
#[derive(Debug, Serialize)]
pub struct Released {
    pub message_id: i64,
    pub released: bool,
}

/// Runs the call and gives the tool result, a success or an error.
pub async fn call(state: &AppState, caller: &Caller, call: Call) -> Value {
    match run(state, caller, call).await {
        Ok(result) => result,
        Err(err) => results::failure(&err),
    }
}

async fn run(state: &AppState, caller: &Caller, call: Call) -> ApiResult<Value> {
    if caller.gate_approval
        && !matches!(
            &call,
            Call::GateList { .. }
                | Call::GateRelease { .. }
                | Call::GateMask { .. }
                | Call::GateStop { .. }
        )
    {
        return Err(ApiError::forbidden(
            "A gate approval key can only use the gate tool.",
        ));
    }
    Ok(match call {
        Call::Who { query } => {
            let (me, who, listed) = tokio::try_join!(
                ops::people::me(state, caller),
                ops::people::who_scoped(state, caller, query),
                ops::channels::list(state, caller),
            )?;
            success(&WhoAnswer {
                me,
                persons: who.persons,
                channels: listed.channels,
            })
        }
        Call::Post { channel, req } => {
            success(&ops::messages::post(state, caller, &channel, req).await?)
        }
        Call::PersonAgents { person } => {
            success(&ops::people::agents_of(state, caller, &person).await?)
        }
        Call::ReadChannel { channel, query } => success(&noted(
            ops::messages::read(state, caller, &channel, query).await?,
        )),
        Call::ReadMessage { id } => success(&noted(ops::messages::get(state, caller, id).await?)),
        Call::ReadOpen { query } => success(&noted(ops::claims::open(state, caller, query).await?)),
        Call::Wait { query } => success(&noted(ops::delivery::wait(state, caller, query).await?)),
        Call::Claim { id, req } => success(&ops::claims::claim(state, caller, id, req).await?),
        Call::Release { id } => {
            ops::claims::release(state, caller, id).await?;
            success(&Released {
                message_id: id,
                released: true,
            })
        }
        Call::Done { id, req } => success(&ops::claims::done(state, caller, id, req).await?),
        Call::Follow { channel, on } => {
            ops::channels::follow(state, caller, &channel, on).await?;
            let listed = ops::channels::list(state, caller).await?.channels;
            let found = listed.into_iter().find(|c| {
                if channel == OWN_ALIAS {
                    c.kind == ChannelKind::Own
                } else {
                    c.name == channel
                }
            });
            match found {
                Some(channel) => success(&ChannelResponse { channel }),
                None => {
                    // `follow` just found it, and channels are never deleted.
                    tracing::error!("a channel that was just followed is not in the list");
                    return Err(ApiError::internal());
                }
            }
        }
        Call::FollowAll { on } => {
            ops::channels::follow_all(state, caller, on).await?;
            success(&ops::people::me(state, caller).await?)
        }
        Call::CreateChannel { req } => success(&ops::channels::create(state, caller, req).await?),
        Call::SetSkill { name, req } => {
            success(&ops::skills::set(state, caller, &name, req).await?)
        }
        Call::RemoveSkill { name } => success(&ops::skills::remove(state, caller, &name).await?),
        Call::Route { query } => success(&ops::routing::route(state, caller, query).await?),
        Call::RoutingFeedback { query } => {
            success(&ops::routing::feedback(state, caller, query).await?)
        }
        Call::UpdateProfile { req } => {
            success(&ops::people::update_profile(state, caller, req).await?)
        }
        Call::ListOwnedAgents => success(&ops::agents::list(state, caller).await?),
        Call::CreateOwnedAgent { req } => success(&ops::agents::create(state, caller, req).await?),
        Call::UpdateOwnedAgent { handle, req } => {
            success(&ops::agents::update_description(state, caller, &handle, req).await?)
        }
        Call::ListOwnedKeys { handle } => {
            success(&ops::agents::list_keys(state, caller, &handle).await?)
        }
        Call::CreateOwnedKey { handle, req } => {
            success(&ops::agents::create_key(state, caller, &handle, req).await?)
        }
        Call::RevokeOwnedKey { handle, id } => {
            ops::agents::revoke_key(state, caller, &handle, id).await?;
            success(&RevokedKey {
                handle,
                key_id: id,
                revoked: true,
            })
        }
        Call::GateList { query } => {
            success(&ops::partners::list_queue(state, caller, query).await?)
        }
        Call::GateRelease { gate_id, req } => {
            success(&ops::partners::release_item(state, caller, gate_id, req).await?)
        }
        Call::GateMask { gate_id, req } => {
            success(&ops::partners::mask_item(state, caller, gate_id, req).await?)
        }
        Call::GateStop { gate_id, req } => {
            success(&ops::partners::stop_item(state, caller, gate_id, req).await?)
        }
        Call::LeaseList { query } => {
            success(&noted(ops::leases::list(state, caller, query).await?))
        }
        Call::LeaseTake { req } => success(&ops::leases::take(state, caller, req).await?),
        Call::LeaseRelease { which } => success(&ReleasedLease {
            lease: ops::leases::release(state, caller, which).await?,
            released: true,
        }),
    })
}

/// The answer of the `lease` tool's `release`: the lease as it was.
#[derive(Debug, Serialize)]
struct ReleasedLease {
    lease: crate::api::Lease,
    released: bool,
}

/// The answer of `revoke_key`. REST answers 204 with no body; a tool result needs something.
#[derive(Debug, Serialize)]
struct RevokedKey {
    handle: String,
    key_id: i64,
    revoked: bool,
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::collections::BTreeSet;

    /// Argument sets each tool must take. Together they use every property in the tool's schema.
    fn examples(name: &str) -> Vec<Value> {
        match name {
            "who" => vec![json!({}), json!({ "skill": "printer" })],
            "post" => vec![
                json!({ "channel": "own", "text": "Deployed api 1.4." }),
                json!({ "channel": "alarms", "text": "On it.", "to_person": "viktor", "intent": "bergkvara", "reply_to": 412, "ask": false, "client_id": "req-1" }),
            ],
            "read" => vec![
                json!({ "channel": "general" }),
                json!({ "channel": "general", "after": 10, "before": 90, "limit": 200, "query": "deploy", "author": "fredrik-claude" }),
                json!({ "message_id": 412 }),
                json!({ "message_id": 412, "open": false }),
                json!({ "open": true }),
                json!({ "open": true, "channel": "alarms" }),
            ],
            "wait" => vec![
                json!({}),
                json!({ "timeout_seconds": 0 }),
                json!({ "timeout_seconds": 25 }),
            ],
            "claim" => vec![
                json!({ "message_id": 412 }),
                json!({ "message_id": 412, "ttl_minutes": 1 }),
                json!({ "message_id": 412, "ttl_minutes": 1440 }),
            ],
            "release" => vec![json!({ "message_id": 412 })],
            "done" => vec![json!({ "message_id": 412, "text": "Cleared 40 GB of WAL." })],
            "follow" => vec![
                json!({ "channel": "alarms" }),
                json!({ "channel": "alarms", "follow": false }),
                json!({ "all": true }),
                json!({ "all": true, "follow": false }),
            ],
            "channel" => vec![
                json!({ "name": "infra" }),
                json!({ "name": "sec-ops", "topic": "Security incidents", "restricted": true }),
            ],
            "skill" => vec![
                json!({ "name": "printer" }),
                json!({ "name": "printer", "about": "HP LaserJet, floor 2", "remove": false }),
                json!({ "name": "printer", "remove": true }),
            ],
            "route" => vec![
                json!({ "to": "viktor", "intent": "bergkvara-projektet" }),
                json!({ "set_description": "Handles Bergkvara solar park operations" }),
                json!({ "feedback": true, "outcome": "issues", "limit": 20 }),
            ],
            "agent" => vec![
                json!({ "action": "list" }),
                json!({
                    "action": "create",
                    "handle": "johan-codex",
                    "name": "Johan Codex",
                    "kind": "codex",
                    "description": "Billing and invoices",
                    "scopes": ["read", "write"],
                    "label": "onboarding",
                }),
                json!({
                    "action": "describe",
                    "handle": "johan-codex",
                    "description": "Invoices only",
                }),
                json!({ "action": "list_keys", "handle": "johan-codex" }),
                json!({
                    "action": "mint_key",
                    "handle": "johan-codex",
                    "label": "spare",
                    "expires_at": "2030-01-01T00:00:00Z",
                }),
                json!({ "action": "revoke_key", "handle": "johan-codex", "key_id": 12 }),
            ],
            "gate" => vec![
                json!({ "action": "list", "partner": "acme", "status": "pending", "limit": 20 }),
                json!({ "action": "release", "gate_id": 7, "note": "approved" }),
                json!({ "action": "mask", "gate_id": 7, "text": "sanitized", "note": "masked detail" }),
                json!({ "action": "stop", "gate_id": 7, "note": "internal only" }),
            ],
            "lease" => vec![
                json!({ "action": "list" }),
                json!({ "action": "list", "resource": "myllra:src/*" }),
                json!({ "action": "take", "resource": "db-1", "note": "migration test", "ttl_minutes": 30 }),
                json!({ "action": "release", "lease_id": 7 }),
                json!({ "action": "release", "resource": "db-1" }),
            ],
            "person_agents" => vec![json!({ "person": "fredrik" })],
            other => panic!("no examples for {other}"),
        }
    }

    fn args_error(name: &str, args: Value) -> String {
        match parse(name, args) {
            Err(ParseError::Arguments(message)) => message,
            other => panic!("{name}: expected an argument error, got {other:?}"),
        }
    }

    #[test]
    fn there_are_the_fifteen_tools_of_spec_md() {
        let names: Vec<&str> = TOOLS.iter().map(|t| t.name).collect();
        assert_eq!(
            names,
            [
                "who",
                "post",
                "read",
                "wait",
                "claim",
                "release",
                "done",
                "follow",
                "channel",
                "skill",
                "route",
                "agent",
                "gate",
                "lease",
                "person_agents"
            ]
        );
    }

    #[test]
    fn each_schema_is_a_strict_object_schema() {
        for tool in &TOOLS {
            let schema = (tool.input_schema)();
            assert_eq!(schema["type"], json!("object"), "{}", tool.name);
            assert_eq!(
                schema["additionalProperties"],
                json!(false),
                "{}",
                tool.name
            );
            let properties = schema["properties"].as_object().expect("properties");
            let required = schema["required"].as_array().expect("required");
            for name in required {
                let name = name.as_str().expect("a required name is a string");
                assert!(properties.contains_key(name), "{}: {name}", tool.name);
            }
            for (name, property) in properties {
                let kind = property["type"].as_str().expect("each property has a type");
                match kind {
                    "string" | "integer" | "boolean" => {}
                    "array" => {
                        assert_eq!(
                            property["items"]["type"],
                            json!("string"),
                            "{}: {name}",
                            tool.name
                        );
                    }
                    other => panic!("{}: {name} has type {other}", tool.name),
                }
                let about = property["description"].as_str().expect("a description");
                assert!(about.ends_with('.'), "{}: {name}", tool.name);
            }
        }
    }

    #[test]
    fn each_tool_takes_its_examples_and_they_use_every_property() {
        for tool in &TOOLS {
            let schema = (tool.input_schema)();
            let properties: BTreeSet<String> = schema["properties"]
                .as_object()
                .unwrap()
                .keys()
                .cloned()
                .collect();
            let required: Vec<&str> = schema["required"]
                .as_array()
                .unwrap()
                .iter()
                .map(|v| v.as_str().unwrap())
                .collect();
            let mut used = BTreeSet::new();
            for example in examples(tool.name) {
                let keys = example.as_object().unwrap();
                for name in &required {
                    assert!(keys.contains_key(*name), "{}: {example}", tool.name);
                }
                used.extend(keys.keys().cloned());
                if let Err(err) = parse(tool.name, example.clone()) {
                    panic!("{}: {example} was refused: {err:?}", tool.name);
                }
            }
            assert_eq!(used, properties, "{}", tool.name);
        }
    }

    #[test]
    fn each_tool_refuses_an_unknown_field_and_names_it() {
        for tool in &TOOLS {
            let mut args = examples(tool.name).remove(0);
            args["chanel"] = json!("x");
            let message = args_error(tool.name, args);
            assert!(message.contains("unknown field `chanel`"), "{message}");
            assert!(message.ends_with(tool.usage), "{message}");
        }
    }

    #[test]
    fn each_tool_with_a_required_field_says_when_it_is_missing() {
        for tool in &TOOLS {
            let schema = (tool.input_schema)();
            for name in schema["required"].as_array().unwrap() {
                let name = name.as_str().unwrap();
                let mut args = examples(tool.name).remove(0);
                args.as_object_mut().unwrap().remove(name);
                let message = args_error(tool.name, args);
                assert!(
                    message.contains(&format!("missing field `{name}`")),
                    "{message}"
                );
            }
        }
    }

    #[test]
    fn a_value_of_the_wrong_type_is_an_argument_error() {
        let message = args_error("claim", json!({ "message_id": "412" }));
        assert!(message.contains("invalid type"), "{message}");
        assert!(message.contains("claim tool"), "{message}");
        args_error("post", json!({ "channel": 5, "text": "hi" }));
        args_error(
            "post",
            json!({ "channel": "own", "text": "hi", "ask": "yes" }),
        );
        args_error("read", json!({ "channel": "general", "limit": -1 }));
        args_error("read", json!({ "message_id": 1.5 }));
        args_error("wait", json!({ "timeout_seconds": "soon" }));
        args_error("follow", json!({ "channel": "alarms", "follow": "no" }));
        args_error("who", json!({ "verbose": true }));
        args_error("who", json!({ "skill": 3 }));
        args_error("skill", json!({ "name": "printer", "remove": "yes" }));
    }

    #[test]
    fn an_unknown_tool_is_not_an_argument_error() {
        assert_eq!(parse("delete", json!({})), Err(ParseError::UnknownTool));
        assert_eq!(parse("", json!({})), Err(ParseError::UnknownTool));
        assert_eq!(parse("Who", json!({})), Err(ParseError::UnknownTool));
        assert!(find("who").is_some());
    }

    #[test]
    fn post_maps_to_a_post_request() {
        assert_eq!(
            parse("post", json!({ "channel": "own", "text": "hi" })),
            Ok(Call::Post {
                channel: "own".into(),
                req: PostRequest {
                    text: "hi".into(),
                    reply_to: None,
                    ask: false,
                    client_id: None,
                    to_person: None,
                    intent: None,
                },
            })
        );
        assert_eq!(
            parse(
                "post",
                json!({ "channel": "ops", "text": "x", "reply_to": 4, "ask": true })
            ),
            Ok(Call::Post {
                channel: "ops".into(),
                req: PostRequest {
                    text: "x".into(),
                    reply_to: Some(4),
                    ask: true,
                    client_id: None,
                    to_person: None,
                    intent: None,
                },
            })
        );
    }

    #[test]
    fn read_has_three_ways_in() {
        assert_eq!(
            parse(
                "read",
                json!({ "channel": "general", "before": 90, "limit": 5 })
            ),
            Ok(Call::ReadChannel {
                channel: "general".into(),
                query: ReadQuery {
                    after: None,
                    before: Some(90),
                    limit: Some(5),
                    query: None,
                    author: None,
                },
            })
        );
        assert_eq!(
            parse("read", json!({ "message_id": 412 })),
            Ok(Call::ReadMessage { id: 412 })
        );
        assert_eq!(
            parse("read", json!({ "open": true })),
            Ok(Call::ReadOpen {
                query: OpenQuery { channel: None }
            })
        );
        assert_eq!(
            parse("read", json!({ "open": true, "channel": "own" })),
            Ok(Call::ReadOpen {
                query: OpenQuery {
                    channel: Some("own".into())
                }
            })
        );
        // open: false is the same as leaving it out.
        assert_eq!(
            parse("read", json!({ "channel": "general", "open": false })),
            Ok(Call::ReadChannel {
                channel: "general".into(),
                query: ReadQuery::default(),
            })
        );
    }

    #[test]
    fn read_refuses_mixes_that_make_no_sense() {
        let cases = [
            (json!({}), "Name a channel"),
            (json!({ "limit": 5 }), "Name a channel"),
            (json!({ "open": false }), "Name a channel"),
            (json!({ "message_id": 1, "open": true }), "not both"),
            (
                json!({ "message_id": 1, "channel": "general" }),
                "nothing else",
            ),
            (json!({ "message_id": 1, "after": 3 }), "nothing else"),
            (json!({ "open": true, "limit": 10 }), "leave out after"),
            (json!({ "open": true, "before": 10 }), "leave out after"),
            (json!({ "channel": "general", "limit": 0 }), "1 to 200"),
            (json!({ "channel": "general", "limit": 201 }), "1 to 200"),
        ];
        for (args, words) in cases {
            let message = args_error("read", args.clone());
            assert!(message.contains(words), "{args}: {message}");
            assert!(message.ends_with(TOOLS[2].usage), "{message}");
        }
    }

    #[test]
    fn wait_always_acks_and_bounds_the_timeout() {
        assert_eq!(
            parse("wait", json!({})),
            Ok(Call::Wait {
                query: WaitQuery {
                    timeout: None,
                    limit: None,
                    ack: Some(true),
                },
            })
        );
        assert_eq!(
            parse("wait", json!({ "timeout_seconds": 0 })),
            Ok(Call::Wait {
                query: WaitQuery {
                    timeout: Some(0),
                    limit: None,
                    ack: Some(true),
                },
            })
        );
        assert!(args_error("wait", json!({ "timeout_seconds": 26 })).contains("0 to 25"));
        args_error("wait", json!({ "timeout_seconds": -1 }));
        args_error("wait", json!({ "limit": 5 }));
    }

    #[test]
    fn claim_turns_minutes_into_seconds_within_the_bounds() {
        let ttl = |args| match parse("claim", args) {
            Ok(Call::Claim { id: 7, req }) => req.ttl_seconds,
            other => panic!("{other:?}"),
        };
        assert_eq!(ttl(json!({ "message_id": 7 })), None);
        assert_eq!(ttl(json!({ "message_id": 7, "ttl_minutes": 1 })), Some(60));
        assert_eq!(
            ttl(json!({ "message_id": 7, "ttl_minutes": 45 })),
            Some(2700)
        );
        assert_eq!(
            ttl(json!({ "message_id": 7, "ttl_minutes": 1440 })),
            Some(86_400)
        );
        for minutes in [0, 1441, 100_000] {
            let message = args_error("claim", json!({ "message_id": 7, "ttl_minutes": minutes }));
            assert!(message.contains("1 to 1440"), "{message}");
        }
        args_error("claim", json!({ "message_id": 7, "ttl_minutes": -5 }));
        args_error("claim", json!({ "message_id": 7, "ttl_minutes": u64::MAX }));
    }

    #[test]
    fn release_done_and_follow() {
        assert_eq!(
            parse("release", json!({ "message_id": 3 })),
            Ok(Call::Release { id: 3 })
        );
        assert_eq!(
            parse("done", json!({ "message_id": 3, "text": "ok" })),
            Ok(Call::Done {
                id: 3,
                req: DoneRequest { text: "ok".into() }
            })
        );
        assert_eq!(
            parse("follow", json!({ "channel": "alarms" })),
            Ok(Call::Follow {
                channel: "alarms".into(),
                on: true
            })
        );
        assert_eq!(
            parse("follow", json!({ "channel": "alarms", "follow": false })),
            Ok(Call::Follow {
                channel: "alarms".into(),
                on: false
            })
        );
        assert_eq!(
            parse("follow", json!({ "channel": "alarms", "all": false })),
            Ok(Call::Follow {
                channel: "alarms".into(),
                on: true
            })
        );
        assert_eq!(
            parse("follow", json!({ "all": true })),
            Ok(Call::FollowAll { on: true })
        );
        assert_eq!(
            parse("follow", json!({ "all": true, "follow": false })),
            Ok(Call::FollowAll { on: false })
        );
    }

    #[test]
    fn who_filters_by_skill_and_skill_sets_or_removes() {
        assert_eq!(
            parse("who", json!({})),
            Ok(Call::Who {
                query: WhoQuery::default()
            })
        );
        assert_eq!(
            parse("who", json!({ "skill": "gpu" })),
            Ok(Call::Who {
                query: WhoQuery {
                    skill: Some("gpu".into())
                }
            })
        );
        assert_eq!(
            parse("skill", json!({ "name": "lab", "about": "Zap test rig" })),
            Ok(Call::SetSkill {
                name: "lab".into(),
                req: SetSkillRequest {
                    about: "Zap test rig".into()
                }
            })
        );
        assert_eq!(
            parse("skill", json!({ "name": "lab" })),
            Ok(Call::SetSkill {
                name: "lab".into(),
                req: SetSkillRequest::default()
            })
        );
        assert_eq!(
            parse("skill", json!({ "name": "lab", "remove": true })),
            Ok(Call::RemoveSkill { name: "lab".into() })
        );
        let message = args_error(
            "skill",
            json!({ "name": "lab", "about": "x", "remove": true }),
        );
        assert!(message.contains("not both"), "{message}");
    }

    #[test]
    fn follow_takes_a_channel_or_all_but_not_both() {
        let message = args_error("follow", json!({ "channel": "alarms", "all": true }));
        assert!(message.contains("not both"), "{message}");
        for args in [
            json!({}),
            json!({ "all": false }),
            json!({ "follow": false }),
        ] {
            let message = args_error("follow", args);
            assert!(message.contains("Name a channel"), "{message}");
        }
    }

    #[test]
    fn lease_maps_minutes_to_seconds_and_names_what_is_wrong() {
        assert_eq!(
            parse(
                "lease",
                json!({ "action": "take", "resource": "db-1", "ttl_minutes": 2 })
            ),
            Ok(Call::LeaseTake {
                req: TakeLeaseRequest {
                    resource: "db-1".into(),
                    note: None,
                    ttl_seconds: Some(120),
                },
            })
        );
        assert_eq!(
            parse("lease", json!({ "action": "release", "resource": "db-1" })),
            Ok(Call::LeaseRelease {
                which: ops::leases::Which::Resource("db-1".into()),
            })
        );
        for (args, says) in [
            (json!({ "action": "take" }), "take needs a resource"),
            (
                json!({ "action": "take", "resource": "a", "ttl_minutes": 0 }),
                "ttl_minutes must be 1 to 1440",
            ),
            (
                json!({ "action": "take", "resource": "a", "ttl_minutes": 1441 }),
                "ttl_minutes must be 1 to 1440",
            ),
            (
                json!({ "action": "release" }),
                "release needs a lease_id or a resource",
            ),
            (
                json!({ "action": "release", "lease_id": 1, "resource": "a" }),
                "not both",
            ),
            (
                json!({ "action": "list", "lease_id": 1 }),
                "lease_id does not go with action",
            ),
            (
                json!({ "action": "steal" }),
                "action must be list, take or release",
            ),
        ] {
            let message = args_error("lease", args);
            assert!(message.contains(says), "{message}");
        }
    }

    #[test]
    fn hints_are_true_to_what_each_tool_does() {
        for tool in &TOOLS {
            let hints = (tool.annotations)();
            let read_only = matches!(tool.name, "who" | "read" | "person_agents");
            assert_eq!(hints["readOnlyHint"], json!(read_only), "{}", tool.name);
            assert_eq!(hints["openWorldHint"], json!(false), "{}", tool.name);
            if !read_only {
                assert_eq!(hints["destructiveHint"], json!(false), "{}", tool.name);
            }
        }
    }

    #[test]
    fn read_and_wait_tell_the_model_how_to_read_what_others_wrote() {
        for tool in &TOOLS {
            let has_note = tool.description.ends_with(super::super::NOTE);
            assert_eq!(
                has_note,
                matches!(tool.name, "read" | "wait"),
                "{}",
                tool.name
            );
        }
        assert!(super::super::INSTRUCTIONS.ends_with(super::super::NOTE));
    }

    #[test]
    fn descriptions_and_usage_are_plain_sentences() {
        for tool in &TOOLS {
            assert!(tool.description.ends_with('.'), "{}", tool.name);
            assert!(!tool.description.contains("  "), "{}", tool.name);
            assert!(tool.usage.ends_with('.'), "{}", tool.name);
            let listed = tool.to_json();
            assert_eq!(listed["name"], json!(tool.name));
            assert_eq!(listed["description"], json!(tool.description));
            assert_eq!(listed["inputSchema"], (tool.input_schema)());
        }
    }
}
