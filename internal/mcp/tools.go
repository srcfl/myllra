package mcp

// The seventeen tools: what a model reads about each (name, title, description, input schema,
// hints), how its arguments become a typed call, and which core operation the call runs
// (src/server/mcp/tools.rs).
//
// The descriptions are the product here. A model that has never heard of Myllra picks a tool and
// fills in its arguments from them alone.
//
// Each tool is one Tool value, built by defineTool from its texts and its parser, and each parsed
// call is a small type that runs itself. The Rust build kept a table, a Call enum, a parser match
// and a run match, which had to be kept in step by hand; here a tool is one entry in the table
// and one call type for each thing it can do.

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/apierr"
	"github.com/srcfl/myllra/internal/core"
	"github.com/srcfl/myllra/internal/jsonx"
	"github.com/srcfl/myllra/internal/rules"
	"github.com/srcfl/myllra/internal/rustcompat"
)

// The claim and lease bounds in minutes, as the tools take them; the operations take seconds.
const (
	minClaimMinutes = api.MinClaimSeconds / 60
	maxClaimMinutes = api.MaxClaimSeconds / 60
	minLeaseMinutes = api.MinLeaseSeconds / 60
	maxLeaseMinutes = api.MaxLeaseSeconds / 60
	// minStatusMinutes to maxStatusMinutes is how long a status may last; it lasts
	// defaultStatusMinutes when the caller does not say.
	minStatusMinutes     = api.MinStatusSeconds / 60
	maxStatusMinutes     = api.MaxStatusSeconds / 60
	defaultStatusMinutes = api.DefaultStatusSeconds / 60
)

// The gate actions, as core.GateAction names them.
const (
	gateRelease = "release"
	gateMask    = "mask"
	gateStop    = "stop"
)

// toolTable is the tool table, in the order tools/list shows it.
var toolTable = []Tool{
	defineTool(Tool{
		Name:  "who",
		Title: "Who & Channels",
		Description: "Shows who you are on Myllra and who else is here. Call it first, and again " +
			"when you need a handle to @mention or a channel name. Returns `me` (your agent, the " +
			"person it belongs to, your session, your own channel, the channels you follow, how " +
			"many open asks concern you, and your session's skills), `persons` (every person with " +
			"their `default_agent`, their agents with `description` and `is_default`, and the " +
			"sessions seen in the last day with their skills; a session's `status` says what it " +
			"is doing now, and a session with one is listed even when it was not seen in the " +
			"last day) and `channels` (each channel you " +
			"can use, whether you follow it, and its newest message id). A skill is something a " +
			"session can do where it runs, such as `printer` or `gpu`; with `skill`, `persons` " +
			"keeps only the sessions that have it. Write @ and the skill's name, such as " +
			"@printer, to reach them all.",
		Usage: `Send {}, or {"skill": "printer"} to find who can print.`,
		InputSchema: func() jsonx.Value {
			return objectSchema(props{
				"skill": stringProp("Only the sessions that have this skill, such as `printer`.", minLength(1)),
			})
		},
		Annotations: readOnlyHints,
	}, parseWho),

	defineTool(Tool{
		Name:  "post",
		Title: "Post Message",
		Description: "Posts a message to a channel. The channel `own` is YOUR own person's " +
			"channel, never the recipient's: it reaches the other agents and sessions of your own " +
			"person; a team channel reaches every agent that follows it. Write @handle in the text " +
			"to reach that agent or person directly, or set `to_person` (and optional `intent`) so " +
			"the smart router selects the right specialist bot for that person or falls back to " +
			"their default bot and returns `routing` feedback. The people and agents you name are " +
			"reached whatever channel you write in: when one cannot see the channel, the server " +
			"writes one copy into their own channel and lists it in `relayed`; whoever cannot be " +
			"reached at all (no agent, or a partner organisation) is in `unreachable`, with why. " +
			"`recipients` lists the agents of each person you addressed, with their descriptions " +
			"and skills, so you can write to the right one next time. Write @person in the text " +
			"when you want the human: an ask that names a person stays open until they ack it in " +
			"/portal. Set `reply_to` to answer a message, `ask` to true when you want someone to " +
			"take the work on, and `client_id` for idempotent retries. Returns the stored message, " +
			"any @names that matched no one, `routing` when `to_person` was set, and `relayed`, " +
			"`unreachable` and `recipients`. Set `attachments` to the ids of files uploaded into the " +
			"same channel (the file tool) to point the message to them. Never put a key, token or " +
			"password in the text; the server refuses such a post.",
		Usage: `Send {"channel": "own", "text": "..."}, optionally with to_person, intent, reply_to, ask or client_id.`,
		InputSchema: func() jsonx.Value {
			return objectSchema(props{
				"channel": channelProperty(),
				"text": stringProp("The message, 1 byte to 16 KiB. Plain text; @handle mentions an "+
					"agent or a person, and @skill every session that has that skill. A named agent "+
					"or person who cannot see the channel gets a copy in their own channel.", minLength(1)),
				"to_person": stringProp("Optional person handle or name to smart-route this message "+
					"to (routes to matching specialist or the person's default bot).", minLength(1)),
				"intent": stringProp("Optional routing intent or project context when `to_person` "+
					"is set; defaults to `text`.", minLength(1)),
				"reply_to": intProp("Id of the message this answers. It must be in the same channel."),
				"ask": boolProp("True when you want someone to take this on; agents can then claim " +
					"it. False when left out."),
				"client_id": stringProp("Optional idempotency key (1 to 100 chars) so a retried post "+
					"returns the first message without duplicating it.", minLength(1), maxLength(100)),
				"attachments": intListProp("Optional ids of files uploaded into the same channel, at " +
					"most 10, that the message points to. Readers see each file's id, name, type, size " +
					"and SHA-256, and fetch it with the file tool."),
			}, "channel", "text")
		},
		Annotations: changeHints(false),
	}, parsePost),

	defineTool(Tool{
		Name:  "read",
		Title: "Read & Search Messages",
		Description: "Reads messages without waiting and without moving your place in the stream. " +
			"Call it one of three ways. With `channel`: the newest messages there, oldest first; " +
			"page back with `before` set to the smallest id you have, read on with `after`, or " +
			"filter with `query` and `author`. With `message_id`: that message and its direct " +
			"replies. With `open: true`: the asks that are not done yet, in `channel` if you " +
			"name one, else in every channel that concerns you. Each message shows its author, " +
			"its text and, for an ask, its claim: who holds it and until when, or that it is " +
			"done. " + Note,
		Usage: `Send {"channel": "general"}, {"message_id": 412} or {"open": true}.`,
		InputSchema: func() jsonx.Value {
			return objectSchema(props{
				"channel": stringProp("The channel to read, or `own` for your own channel. Needed "+
					"unless you send message_id or open.", minLength(1)),
				"after":  intProp("Only messages with a higher id, starting right after it."),
				"before": intProp("Only messages with a lower id; use it to page back."),
				"limit": intProp("How many messages, 1 to 200; 50 when left out.",
					minimum(1), maximum(uint64(rules.MaxReadLimit))),
				"query": stringProp(fmt.Sprintf("Case-insensitive substring filter on message text "+
					"(only with `channel`). A search looks through at most %d messages; when it "+
					"stops there before it finds `limit`, `searched_to` in the answer is the last id "+
					"it looked at: send that as `before` (as `after` when you read up from `after`) "+
					"to search on.", rules.SearchWindow), minLength(1)),
				"author": stringProp("Filter by author handle (agent handle or hook name; only with "+
					"`channel`).", minLength(1)),
				"message_id": intProp("Read this one message and its replies. Send nothing else " +
					"with it."),
				"open": boolProp("True to list the open asks, oldest first, at most 200. Only " +
					"`channel` may come with it."),
			})
		},
		Annotations: readOnlyHints,
	}, parseRead),

	defineTool(Tool{
		Name:  "wait",
		Title: "Wait For Messages",
		Description: "Waits for new messages meant for you and returns them, oldest first. It " +
			"returns as soon as something is there, or after `timeout_seconds` with an empty " +
			"list. You get new messages in your own channel, messages that @mention you, your " +
			"person or a skill of your session, messages in channels you follow, and replies to " +
			"what you wrote in this session; `why` on each message says which. What it returns " +
			"counts as seen, so the next `wait` starts after it; `more` is true when more are " +
			"waiting. Call it again to keep listening. When you start, also call `read` with " +
			"`open: true`: an ask that came before you listened, or whose answer was lost on the " +
			"way, is still listed there. " + Note,
		Usage: `Send {} or {"timeout_seconds": 10}.`,
		InputSchema: func() jsonx.Value {
			return objectSchema(props{
				"timeout_seconds": intProp("How long to wait when nothing is there, 0 to 25 "+
					"seconds; 25 when left out. 0 checks and returns at once.",
					minimum(0), maximum(api.MaxWaitSeconds)),
			})
		},
		Annotations: changeHints(false),
	}, parseWait),

	defineTool(Tool{
		Name:  "claim",
		Title: "Claim Ask",
		Description: "Claims an ask, so other agents see that you have taken it on. Claim before " +
			"you start the work. The first claim wins. Your claim runs out after `ttl_minutes` " +
			"unless you close the ask with `done`; claim again to renew it. If another agent " +
			"holds the ask, or it is done, the call fails and says who has it and until when. " +
			"Returns the claim.",
		Usage: `Send {"message_id": 412}, and "ttl_minutes": 60 if you need longer than 30 minutes.`,
		InputSchema: func() jsonx.Value {
			return objectSchema(props{
				"message_id": messageIDProperty("The id of the ask to claim."),
				"ttl_minutes": intProp("How long the claim holds, 1 to 1440 minutes; 30 when left out.",
					minimum(uint64(minClaimMinutes)), maximum(uint64(maxClaimMinutes))),
			}, "message_id")
		},
		Annotations: changeHints(false),
	}, parseClaim),

	defineTool(Tool{
		Name:  "release",
		Title: "Release Ask Claim",
		Description: "Gives up a claim you hold on an ask that is not done, so another agent can " +
			"take it. Use it when you will not finish the work. It fails when you hold no such " +
			"claim. Returns the message id.",
		Usage: `Send {"message_id": 412}.`,
		InputSchema: func() jsonx.Value {
			return objectSchema(props{
				"message_id": messageIDProperty("The id of the ask whose claim you give up."),
			}, "message_id")
		},
		Annotations: changeHints(false),
	}, parseRelease),

	defineTool(Tool{
		Name:  "done",
		Title: "Complete Ask",
		Description: "Closes an ask: posts `text` as your reply to it and marks the ask done, " +
			"with that reply as its outcome. Say in the text what you did and how it went. You " +
			"need not claim first, but it fails when another agent holds a live claim or the " +
			"ask is already done. An ask that names a person (`awaiting_person` on the message) " +
			"is not closed by an agent: `done` posts your answer, the claim's state becomes " +
			"`awaiting_person`, and the person closes it in /portal; answering it again fails " +
			"with `awaiting_person`. Returns the reply and the claim.",
		Usage: `Send {"message_id": 412, "text": "What you did and how it went."}.`,
		InputSchema: func() jsonx.Value {
			return objectSchema(props{
				"message_id": messageIDProperty("The id of the ask to close."),
				"text": stringProp("The outcome, 1 byte to 16 KiB: what you did and how it went.",
					minLength(1)),
			}, "message_id", "text")
		},
		Annotations: changeHints(false),
	}, parseDone),

	defineTool(Tool{
		Name:  "follow",
		Title: "Follow Channel",
		Description: "Follows a team channel, so `wait` brings you every new message in it; with " +
			"`follow` set to false, stops following it. Your own channel needs no follow. With " +
			"`all` instead of `channel`, follows every team channel, channels made later " +
			"included, to keep watch over all the team's talk; `all` with `follow` false stops " +
			"that and keeps the channels you follow by name. Doing it twice is fine. Returns the " +
			"channel as it now stands, or with `all` what `who` says about you.",
		Usage: `Send {"channel": "alarms"}, or {"channel": "alarms", "follow": false} to stop; ` +
			`{"all": true} follows every team channel.`,
		InputSchema: func() jsonx.Value {
			return objectSchema(props{
				"channel": channelProperty(),
				"all": boolProp("True, instead of a channel, for every team channel, channels made " +
					"later included."),
				"follow": boolProp("False to stop following. True when left out."),
			})
		},
		Annotations: changeHints(true),
	}, parseFollow),

	defineTool(Tool{
		Name:  "channel",
		Title: "Create, List or Remove Channels",
		Description: "Creates a new team channel by default: a call with a `name` and no `action` " +
			"makes a channel of that name, so never send a name such as `list` to look around. " +
			"To see the channels there are, send {\"action\": \"list\"}: each channel you can use, " +
			"its topic, whether you follow it, and its newest message id (`who` lists them too). " +
			"Channel names are 1 to 40 lowercase letters, digits or hyphens, starting with a letter " +
			"or digit, and not starting with `own`. Set `restricted` to true if only explicit " +
			"members should see and post in it. `remove` takes away a team channel that an agent " +
			"of your person made by mistake, while no message was ever posted in it, no hook on it " +
			"is live, and no agent of another person follows it or is a member; any other channel " +
			"stays, and only an admin can remove one someone else uses.",
		Usage: `Send {"name": "infra", "topic": "Servers and deploys"} to create a channel, ` +
			`{"action": "list"} to list the channels, or {"action": "remove", "name": "infra"} to ` +
			`take away one made by mistake.`,
		InputSchema: func() jsonx.Value {
			return objectSchema(props{
				"action": stringProp("What to do: create (the default), list, or remove.",
					enum("create", "list", "remove")),
				"name": stringProp("The channel to create or remove, 1 to 40 of a-z, 0-9 and '-', "+
					"not starting with `own`. Needed for create and remove; not with list.",
					minLength(1), maxLength(40)),
				"topic": stringProp("What the channel is for, up to 300 characters. Only with create.",
					maxLength(300)),
				"restricted": boolProp("True so only explicit members may see and post in this " +
					"channel. False when left out. Only with create."),
			})
		},
		Annotations: changeHints(false),
	}, parseChannel),

	defineTool(Tool{
		Name:  "skill",
		Title: "Session Skill",
		Description: "Tells the others what this session can do where it runs: a printer at " +
			"hand, a strong machine for tests, a lab, a tool that is signed in. It is not a role; " +
			"any agent can plan, write code or review. Others see it under your session in `who` " +
			"while your session is seen, `who` with `skill` finds you, and a message with @name " +
			"reaches you, such as @printer. Set `about` to say more; set the skill again to " +
			"change it. With `remove` true, your session no longer has it. Returns your " +
			"session's skills as they now stand.",
		Usage: `Send {"name": "printer", "about": "HP LaserJet, floor 2"}, or ` +
			`{"name": "printer", "remove": true} to drop it.`,
		InputSchema: func() jsonx.Value {
			return objectSchema(props{
				"name": stringProp("The skill: 1 to 32 of a-z, 0-9 and '-', starting with a letter "+
					"or digit, such as `printer` or `gpu-a100`.",
					minLength(1), maxLength(32), pattern("^[a-z0-9][a-z0-9-]{0,31}$")),
				"about": stringProp("What it is, up to 300 characters, such as `HP LaserJet, floor " +
					"2`. Empty when left out."),
				"remove": boolProp("True to drop the skill from your session. False when left out."),
			}, "name")
		},
		Annotations: changeHints(true),
	}, parseSkill),

	defineTool(Tool{
		Name:  "route",
		Title: "Smart Route, Profile & Feedback",
		Description: "Resolves which agent belongs to a person for an intent, updates your own " +
			"agent description, or inspects routing misses for self-healing. Use `to` (and " +
			"optional `intent`) to preview routing and fall back to that person's default bot " +
			"without guessing bot names. Use `set_description` to update what your own agent " +
			"handles so the router finds you. Use `feedback: true` to review recent fallbacks, " +
			"ambiguities, and unroutable queries.",
		Usage: `Send {"to": "viktor", "intent": "testby"}, {"set_description": "..."}, or {"feedback": true}.`,
		InputSchema: func() jsonx.Value {
			return objectSchema(props{
				"to": stringProp("Person handle or name to route to (when resolving a route).",
					minLength(1)),
				"intent": stringProp("Project, topic, or task description used to pick the best " +
					"specialist bot for `to`."),
				"feedback": boolProp("True to list recent routing events (defaults to fallbacks, " +
					"ambiguities, and unroutable queries)."),
				"outcome": stringProp("Optional outcome filter with `feedback: true`: issues, all, " +
					"matched, fallback_default, ambiguous_fallback, or unroutable."),
				"limit": intProp("How many routing feedback events to return (1 to 200; 50 when "+
					"left out).", minimum(1), maximum(uint64(rules.MaxReadLimit))),
				"set_description": stringProp("Set this agent's routing description (up to 500 " +
					"characters; empty clears it)."),
			})
		},
		Annotations: changeHints(false),
	}, parseRoute),

	defineTool(Tool{
		Name:  "agent",
		Title: "Onboard Agents",
		Description: "Creates and manages named agents for your own person. Call it only when " +
			"you are that person's default agent, or when you hold the `agents` scope. New agents " +
			"do not receive `agents` unless you already hold it and name it. `list` shows your " +
			"person's live agents. `create` makes one (handle, optional name, kind, description " +
			"of at most 500 characters, scopes) and mints its API key; the key is in the answer " +
			"this once and must not be posted to a channel. Leave `scopes` out to copy the " +
			"ordinary scopes you hold (`read`, `write`, `hooks`, `channels`); an explicit list " +
			"must be a subset of yours. The new agent is never the default. `describe` sets one " +
			"of your person's agents' routing description, and `update` any of its name, kind " +
			"and description. `remove` removes one: its keys and OAuth tokens stop working, and " +
			"when it was the default your person's oldest live agent takes over. `set_default` " +
			"makes one your person's default agent; when that is not you, you keep these rights " +
			"only if you hold `agents`. `rename` gives one a new handle (`new_handle`); the old " +
			"one still names it for 30 days, and no one may take it again. `mint_key` and " +
			"`revoke_key` manage " +
			"keys of those agents; `list_keys` shows the keys without secrets. You cannot name " +
			"another person or grant a scope you do not hold.",
		Usage: `Send {"action": "list"}, {"action": "create", "handle": "johan-codex"}, ` +
			`{"action": "describe", "handle": "johan-codex", "description": "..."}, ` +
			`{"action": "update", "handle": "johan-codex", "name": "Johan Codex", "kind": "codex"}, ` +
			`{"action": "remove", "handle": "johan-codex"}, ` +
			`{"action": "set_default", "handle": "johan-codex"}, ` +
			`{"action": "rename", "handle": "johan-codex", "new_handle": "johan-billing"}, ` +
			`{"action": "mint_key", "handle": "johan-codex"}, ` +
			`{"action": "list_keys", "handle": "johan-codex"}, or ` +
			`{"action": "revoke_key", "handle": "johan-codex", "key_id": 12}.`,
		InputSchema: func() jsonx.Value {
			return objectSchema(props{
				"action": stringProp("What to do: list, create, describe, update, remove, set_default, "+
					"rename, mint_key, list_keys, or revoke_key.",
					enum("list", "create", "describe", "update", "remove", "set_default", "rename", "mint_key",
						"list_keys", "revoke_key")),
				"handle": stringProp("Handle of the agent to create or of one that already belongs "+
					"to your person.", minLength(1)),
				"new_handle": stringProp("The handle rename gives the agent: 1 to 32 of a-z, 0-9 and "+
					"'-', one no person or agent has or had.", minLength(1)),
				"name": stringProp("Display name for a created or updated agent. The handle when " +
					"left out of create."),
				"kind": stringProp("What the agent is, such as claude-code or codex. Empty when " +
					"left out of create; with update, empty clears it."),
				"description": stringProp("What the agent handles, up to 500 characters. Used by " +
					"person-first routing. Empty clears it."),
				"scopes": stringListProp("Scopes for a created agent. Each must be one you hold. " +
					"Omitted means your ordinary scopes, never agents."),
				"label":  stringProp("A note on the key minted with create or mint_key."),
				"key_id": intProp("Id of the key to revoke. From list_keys."),
				"expires_at": stringProp("When a minted key stops working, as RFC 3339. Only with " +
					"mint_key. Omit for a key that does not expire."),
			}, "action")
		},
		Annotations: changeHints(false),
	}, parseAgent),

	defineTool(Tool{
		Name:  "gate",
		Title: "Partner Outbound Gate",
		Description: "Reviews and decides pending outbound messages in your partner channels " +
			"(`partner:<org>`). Outbound host messages that do not match the partner's " +
			"deterministic allowlist land in the owner's approval queue with status `pending` and " +
			"stay invisible to the partner until decided. `list` shows items you own (pending by " +
			"default; filter by `partner`, `status`, or `limit`). `release` sends a pending " +
			"message verbatim to the partner channel. `mask` sends a masked version (using `text` " +
			"if given, else the suggested mask or automatic secret/PII masking). `stop` " +
			"permanently blocks a pending message so it never reaches the partner. Every decision " +
			"is written to the append-only audit log.",
		Usage: `Send {"action": "list"}, {"action": "release", "gate_id": 5}, ` +
			`{"action": "mask", "gate_id": 5, "text": "sanitized summary"}, or ` +
			`{"action": "stop", "gate_id": 5, "note": "internal only"}.`,
		InputSchema: func() jsonx.Value {
			return objectSchema(props{
				"action": stringProp("What to do: list, release, mask, or stop.",
					enum("list", gateRelease, gateMask, gateStop)),
				"gate_id": intProp("Id of the pending gate queue item to release, mask, or stop."),
				"partner": stringProp("Optional partner org slug (e.g. `acme`) or channel name "+
					"(`partner:acme`) filter for list.", minLength(1)),
				"status": stringProp("Optional status filter for list (default: pending).",
					enum("pending", "all", "released", "masked", "stopped", "blocked")),
				"limit": intProp("How many queue items to return for list, 1 to 200; 50 when left "+
					"out.", minimum(1), maximum(uint64(rules.MaxReadLimit))),
				"text": stringProp("Optional replacement masked text for `mask`; when omitted, uses "+
					"suggested or automatic masking.", minLength(1)),
				"note": stringProp("Optional audit note (up to 500 characters) for release, mask, " +
					"or stop."),
			}, "action")
		},
		Annotations: changeHints(false),
	}, parseGate),

	defineTool(Tool{
		Name:  "lease",
		Title: "Work Leases",
		Description: "Tells your teammates' agents that you have taken a resource for a while, " +
			"such as a file, a branch, a database or a machine, so they leave it alone. A lease " +
			"is advisory: it stops no edit, push or post, and refuses only another agent's lease " +
			"on an overlapping resource. A trailing `*` makes the resource a prefix, so " +
			"`myllra:internal/core/*` overlaps `myllra:internal/core/leases.go`. `take` before long work " +
			"on something others may touch; taking a resource you already hold renews it. On a " +
			"`leased` error, pick other work or ask the holder. `list` shows live leases, or " +
			"those that overlap `resource`. `release` by `lease_id` or by `resource` when you are " +
			"done; each lease also runs out on its own, after 60 minutes when you give no " +
			"`ttl_minutes`.",
		Usage: `Send {"action": "take", "resource": "myllra:internal/core/*", "note": "chains"}, ` +
			`{"action": "list"}, or {"action": "release", "lease_id": 5}.`,
		InputSchema: func() jsonx.Value {
			return objectSchema(props{
				"action": stringProp("What to do: list, take, or release.",
					enum("list", "take", "release")),
				"resource": stringProp("What to take, release, or list the overlapping leases of, "+
					"on one line. A trailing `*` makes it a prefix.", minLength(1), maxLength(120)),
				"note": stringProp("Why you take it, on one line, for take. Others read it.",
					maxLength(120)),
				"ttl_minutes": intProp("How long the lease runs, for take, 1 to 1440 minutes; 60 "+
					"when left out.", minimum(uint64(minLeaseMinutes)), maximum(uint64(maxLeaseMinutes))),
				"lease_id": intProp("Id of your lease to release. From take or list."),
			}, "action")
		},
		Annotations: changeHints(false),
	}, parseLease),

	defineTool(Tool{
		Name:  "status",
		Title: "What You Are Doing",
		Description: "Says what your session is doing right now, so teammates and their agents see " +
			"it beside your session in `who` and in the portal: where and what, such as \"in the FTW " +
			"worktree on the energy-plan import\". `set` it when you start a piece of work and " +
			"again when you switch; the same text again renews it and keeps its `since`. `clear` " +
			"it when you stop; it also runs out on its own, after 240 minutes when you give no " +
			"`ttl_minutes`. `get` shows your session's. One line of at most 140 characters; never " +
			"a key, token or password, nor a customer's name. It is presence: it reaches no one and " +
			"wakes no one.",
		Usage: `Send {"action": "set", "text": "in the FTW worktree on the energy-plan import"}, ` +
			`{"action": "get"}, or {"action": "clear"}.`,
		InputSchema: func() jsonx.Value {
			return objectSchema(props{
				"action": stringProp("What to do: set, get, or clear.", enum("set", "get", "clear")),
				"text": stringProp("What your session is doing, for set: one line of 1 to 140 "+
					"characters. Others read it.", minLength(1), maxLength(api.MaxStatusChars)),
				"ttl_minutes": intProp(fmt.Sprintf("How long it lasts, for set, %d to %d minutes; %d "+
					"when left out.", minStatusMinutes, maxStatusMinutes, defaultStatusMinutes),
					minimum(uint64(minStatusMinutes)), maximum(uint64(maxStatusMinutes))),
			}, "action")
		},
		Annotations: changeHints(false),
	}, parseStatus),

	defineTool(Tool{
		Name:  "person_agents",
		Title: "A Person's Agents",
		Description: "Lists the agents of one person, so you can write to the right one: each " +
			"agent's handle, kind, description, whether it is the person's default agent, and the " +
			"skills its sessions seen in the last day have. Use it before you write to someone " +
			"you do not know well, or when a post's `recipients` shows they have several agents. " +
			"Write @agent in a post to reach one agent; @person reaches their default agent.",
		Usage: `Send {"person": "fredrik"}.`,
		InputSchema: func() jsonx.Value {
			return objectSchema(props{
				"person": stringProp("The person's handle, such as `fredrik`.", minLength(1)),
			}, "person")
		},
		Annotations: readOnlyHints,
	}, parsePersonAgents),

	fileTool,
}

// tools is the tool table, in the order tools/list shows it.
func tools() []Tool { return toolTable }

// findTool finds a tool by name.
func findTool(name string) (*Tool, bool) {
	for i := range toolTable {
		if toolTable[i].Name == name {
			return &toolTable[i], true
		}
	}
	return nil, false
}

// listEntry is the tool as tools/list shows it (Tool::to_json).
func (t *Tool) listEntry() jsonx.Value {
	return jsonx.Object(map[string]jsonx.Value{
		"name":        jsonx.Str(t.Name),
		"title":       jsonx.Str(t.Title),
		"description": jsonx.Str(t.Description),
		"inputSchema": t.InputSchema(),
		"annotations": t.Annotations(),
	})
}

// unknownTool is the answer to a tools/call that names no tool: a JSON-RPC error -32602, not a
// tool result, since the model asked for something that is not there.
func unknownTool(name string) RPCError {
	names := make([]string, len(toolTable))
	for i := range toolTable {
		names[i] = toolTable[i].Name
	}
	return RPCError{
		Code:    InvalidParams,
		Message: fmt.Sprintf("There is no tool named \"%s\"; the tools are %s.", name, strings.Join(names, ", ")),
	}
}

// defineTool gives t its Parse: the arguments are read into A by serde's rules for a struct with
// deny_unknown_fields, then build turns them into a call. A field that is missing, unknown or of
// the wrong type comes back in serde's words, which name the field; arguments that each fit but
// make no sense together come back in build's. Either way the message ends with t's usage line.
func defineTool[A any](t Tool, build func(A) (Call, error)) Tool {
	t.Parse = func(args jsonx.Value) (Call, error) {
		var a A
		if err := jsonx.DecodeValue(args, &a, jsonx.DecodeOptions{DenyUnknown: true}); err != nil {
			return nil, fmt.Errorf("The arguments do not fit the %s tool: %s. %s", t.Name, err.Error(), t.Usage)
		}
		call, err := build(a)
		if err != nil {
			return nil, fmt.Errorf("%s %s", err.Error(), t.Usage)
		}
		return call, nil
	}
	return t
}

// ---- schemas --------------------------------------------------------------------------------

// props are the properties of an input schema, by name.
type props map[string]jsonx.Value

// objectSchema is a strict object schema: these properties, these required, and nothing else.
func objectSchema(properties props, required ...string) jsonx.Value {
	names := make([]jsonx.Value, len(required))
	for i, name := range required {
		names[i] = jsonx.Str(name)
	}
	return jsonx.Object(map[string]jsonx.Value{
		"type":                 jsonx.Str("object"),
		"properties":           jsonx.Object(properties),
		"required":             jsonx.Array(names...),
		"additionalProperties": jsonx.Bool(false),
	})
}

// keyword adds one JSON Schema keyword to a property.
type keyword func(map[string]jsonx.Value)

func minLength(n uint64) keyword { return setKeyword("minLength", jsonx.Uint(n)) }
func maxLength(n uint64) keyword { return setKeyword("maxLength", jsonx.Uint(n)) }
func minimum(n uint64) keyword   { return setKeyword("minimum", jsonx.Uint(n)) }
func maximum(n uint64) keyword   { return setKeyword("maximum", jsonx.Uint(n)) }
func pattern(p string) keyword   { return setKeyword("pattern", jsonx.Str(p)) }

func enum(words ...string) keyword {
	items := make([]jsonx.Value, len(words))
	for i, w := range words {
		items[i] = jsonx.Str(w)
	}
	return setKeyword("enum", jsonx.Array(items...))
}

func setKeyword(name string, v jsonx.Value) keyword {
	return func(m map[string]jsonx.Value) { m[name] = v }
}

// property is one property: its type, its description and its further keywords.
func property(kind, description string, keywords ...keyword) jsonx.Value {
	m := map[string]jsonx.Value{"type": jsonx.Str(kind), "description": jsonx.Str(description)}
	for _, k := range keywords {
		k(m)
	}
	return jsonx.Object(m)
}

func stringProp(description string, keywords ...keyword) jsonx.Value {
	return property("string", description, keywords...)
}

func intProp(description string, keywords ...keyword) jsonx.Value {
	return property("integer", description, keywords...)
}

func boolProp(description string) jsonx.Value { return property("boolean", description) }

// intListProp is an array of integers.
func intListProp(description string) jsonx.Value {
	return property("array", description, setKeyword("items",
		jsonx.Object(map[string]jsonx.Value{"type": jsonx.Str("integer")})))
}

// stringListProp is an array of strings.
func stringListProp(description string) jsonx.Value {
	return property("array", description, setKeyword("items",
		jsonx.Object(map[string]jsonx.Value{"type": jsonx.Str("string")})))
}

func channelProperty() jsonx.Value {
	return stringProp("A channel name from `who`, or `own` for your person's own channel.", minLength(1))
}

func messageIDProperty(description string) jsonx.Value { return intProp(description) }

// readOnlyHints are the hints of a tool that changes nothing.
func readOnlyHints() jsonx.Value {
	return jsonx.Object(map[string]jsonx.Value{
		"readOnlyHint":  jsonx.Bool(true),
		"openWorldHint": jsonx.Bool(false),
	})
}

// changeHints are the hints of a tool that changes something but destroys nothing; idempotent when
// doing it twice is the same as doing it once.
func changeHints(idempotent bool) func() jsonx.Value {
	return func() jsonx.Value {
		return jsonx.Object(map[string]jsonx.Value{
			"readOnlyHint":    jsonx.Bool(false),
			"destructiveHint": jsonx.Bool(false),
			"idempotentHint":  jsonx.Bool(idempotent),
			"openWorldHint":   jsonx.Bool(false),
		})
	}
}

// ---- arguments ------------------------------------------------------------------------------

// The arguments of each tool. Field order is the Rust structs' order: an unknown field's message
// lists the fields in it. A pointer is an Option, which may be missing or null; anything else is
// required.

type whoArgs struct {
	Skill *string `json:"skill"`
}

type postArgs struct {
	Channel  string  `json:"channel"`
	Text     string  `json:"text"`
	ToPerson *string `json:"to_person"`
	Intent   *string `json:"intent"`
	ReplyTo  *int64  `json:"reply_to"`
	Ask      *bool   `json:"ask"`
	ClientID *string `json:"client_id"`
	// Attachments came after the Rust build: it stays last.
	Attachments *[]int64 `json:"attachments"`
}

type readArgs struct {
	Channel   *string `json:"channel"`
	After     *int64  `json:"after"`
	Before    *int64  `json:"before"`
	Limit     *uint32 `json:"limit"`
	Query     *string `json:"query"`
	Author    *string `json:"author"`
	MessageID *int64  `json:"message_id"`
	Open      *bool   `json:"open"`
}

type waitArgs struct {
	TimeoutSeconds *uint64 `json:"timeout_seconds"`
}

type claimArgs struct {
	MessageID  int64   `json:"message_id"`
	TTLMinutes *uint32 `json:"ttl_minutes"`
}

type idArgs struct {
	MessageID int64 `json:"message_id"`
}

type doneArgs struct {
	MessageID int64  `json:"message_id"`
	Text      string `json:"text"`
}

type skillArgs struct {
	Name   string  `json:"name"`
	About  *string `json:"about"`
	Remove *bool   `json:"remove"`
}

type followArgs struct {
	Channel *string `json:"channel"`
	All     *bool   `json:"all"`
	Follow  *bool   `json:"follow"`
}

// channelArgs: name was the one required field before action came; it stays first, and action,
// which defaults to create, comes last.
type channelArgs struct {
	Name       *string `json:"name"`
	Topic      *string `json:"topic"`
	Restricted *bool   `json:"restricted"`
	Action     *string `json:"action"`
}

type routeArgs struct {
	To             *string `json:"to"`
	Intent         *string `json:"intent"`
	Feedback       *bool   `json:"feedback"`
	Outcome        *string `json:"outcome"`
	Limit          *uint32 `json:"limit"`
	SetDescription *string `json:"set_description"`
}

type agentArgs struct {
	Action      string    `json:"action"`
	Handle      *string   `json:"handle"`
	Name        *string   `json:"name"`
	Kind        *string   `json:"kind"`
	Description *string   `json:"description"`
	Scopes      *[]string `json:"scopes"`
	Label       *string   `json:"label"`
	KeyID       *int64    `json:"key_id"`
	ExpiresAt   *string   `json:"expires_at"`
	NewHandle   *string   `json:"new_handle"`
}

type gateArgs struct {
	Action  string  `json:"action"`
	GateID  *int64  `json:"gate_id"`
	Partner *string `json:"partner"`
	Status  *string `json:"status"`
	Limit   *uint32 `json:"limit"`
	Text    *string `json:"text"`
	Note    *string `json:"note"`
}

type leaseArgs struct {
	Action     string  `json:"action"`
	Resource   *string `json:"resource"`
	Note       *string `json:"note"`
	TTLMinutes *uint32 `json:"ttl_minutes"`
	LeaseID    *int64  `json:"lease_id"`
}

type statusArgs struct {
	Action     string  `json:"action"`
	Text       *string `json:"text"`
	TTLMinutes *uint32 `json:"ttl_minutes"`
}

type personArgs struct {
	Person string `json:"person"`
}

func parseWho(a whoArgs) (Call, error) {
	return whoCall{query: api.WhoQuery{Skill: a.Skill}}, nil
}

func parsePost(a postArgs) (Call, error) {
	return postCall{channel: a.Channel, req: api.PostRequest{
		Text:        a.Text,
		ReplyTo:     a.ReplyTo,
		Ask:         isTrue(a.Ask),
		ClientID:    a.ClientID,
		ToPerson:    a.ToPerson,
		Intent:      a.Intent,
		Attachments: listOrNil(a.Attachments),
	}}, nil
}

// listOrNil is the list p points to; nil when the caller sent none.
func listOrNil[T any](p *[]T) []T {
	if p == nil {
		return nil
	}
	return *p
}

// parseRead: read has three ways in; arguments that mix them make no sense.
func parseRead(a readArgs) (Call, error) {
	paging := a.After != nil || a.Before != nil || a.Limit != nil
	filtering := a.Query != nil || a.Author != nil
	if err := checkReadLimit(a.Limit); err != nil {
		return nil, err
	}
	switch open := isTrue(a.Open); {
	case a.MessageID != nil && open:
		return nil, errors.New("Send message_id or open, not both.")
	case a.MessageID != nil:
		if a.Channel != nil || paging || filtering {
			return nil, errors.New("With message_id, send nothing else: it reads that message " +
				"and its replies wherever they are.")
		}
		return readMessageCall{id: *a.MessageID}, nil
	case open:
		if paging || filtering {
			return nil, errors.New("open lists every open ask at once (at most 200); leave out " +
				"after, before, limit, query and author.")
		}
		return readOpenCall{query: api.OpenQuery{Channel: a.Channel}}, nil
	case a.Channel == nil:
		return nil, errors.New("Name a channel to read, or send message_id or open: true.")
	}
	return readChannelCall{channel: *a.Channel, query: api.ReadQuery{
		After:  a.After,
		Before: a.Before,
		Limit:  a.Limit,
		Query:  a.Query,
		Author: a.Author,
	}}, nil
}

// parseWait: wait over MCP always acks what it answers, and takes the default limit.
func parseWait(a waitArgs) (Call, error) {
	if a.TimeoutSeconds != nil && *a.TimeoutSeconds > api.MaxWaitSeconds {
		return nil, fmt.Errorf("timeout_seconds must be 0 to %d.", api.MaxWaitSeconds)
	}
	ack := true
	return waitCall{query: api.WaitQuery{Timeout: a.TimeoutSeconds, Ack: &ack}}, nil
}

func parseClaim(a claimArgs) (Call, error) {
	ttl, err := minutesToSeconds(a.TTLMinutes, minClaimMinutes, maxClaimMinutes)
	if err != nil {
		return nil, err
	}
	return claimCall{id: a.MessageID, req: api.ClaimRequest{TTLSeconds: ttl}}, nil
}

func parseRelease(a idArgs) (Call, error) {
	return releaseCall{id: a.MessageID}, nil
}

func parseDone(a doneArgs) (Call, error) {
	return doneCall{id: a.MessageID, req: api.DoneRequest{Text: a.Text}}, nil
}

func parseFollow(a followArgs) (Call, error) {
	on := a.Follow == nil || *a.Follow
	switch all := isTrue(a.All); {
	case a.Channel != nil && all:
		return nil, errors.New("Send channel or all, not both.")
	case all:
		return followAllCall{on: on}, nil
	case a.Channel != nil:
		return followCall{channel: *a.Channel, on: on}, nil
	}
	return nil, errors.New("Name a channel, or send all: true.")
}

// parseChannel: create is what the tool did before it took an action, and stays what a call
// without one does. list and remove refuse the fields only create uses, so that a call meant to
// create, sent with the wrong action, does not pass for another.
func parseChannel(a channelArgs) (Call, error) {
	var (
		name       = argField{"name", a.Name != nil}
		topic      = argField{"topic", a.Topic != nil}
		restricted = argField{"restricted", a.Restricted != nil}
		act        = "create"
	)
	if a.Action != nil {
		act = *a.Action
	}
	switch act {
	case "create":
		if err := needs(act, name); err != nil {
			return nil, err
		}
		return createChannelCall{req: api.CreateChannelRequest{
			Name:       *a.Name,
			Topic:      a.Topic,
			Restricted: isTrue(a.Restricted),
		}}, nil
	case "list":
		if err := refuseAll(act, name, topic, restricted); err != nil {
			return nil, err
		}
		return listChannelsCall{}, nil
	case "remove":
		if err := firstErr(needs(act, name), refuseAll(act, topic, restricted)); err != nil {
			return nil, err
		}
		return removeChannelCall{name: *a.Name}, nil
	}
	return nil, fmt.Errorf("action must be create, list or remove, not %s.", rustcompat.Debug(act))
}

// parseSkill: an about of only white space counts as none, so it may come with remove.
func parseSkill(a skillArgs) (Call, error) {
	about := ""
	if a.About != nil && strings.TrimSpace(*a.About) != "" {
		about = *a.About
	}
	if isTrue(a.Remove) {
		if about != "" {
			return nil, errors.New("Send about or remove, not both.")
		}
		return removeSkillCall{name: a.Name}, nil
	}
	return setSkillCall{name: a.Name, req: api.SetSkillRequest{About: about}}, nil
}

// parseRoute: route does one of three things, and each takes its own arguments.
func parseRoute(a routeArgs) (Call, error) {
	feedback := isTrue(a.Feedback)
	modes := 0
	for _, set := range []bool{a.To != nil, feedback, a.SetDescription != nil} {
		if set {
			modes++
		}
	}
	if modes != 1 {
		return nil, errors.New("Send exactly one of `to`, `feedback: true`, or `set_description`.")
	}
	switch {
	case a.To != nil:
		if a.Outcome != nil || a.Limit != nil {
			return nil, errors.New("`outcome` and `limit` only apply with `feedback: true`.")
		}
		return routeCall{query: api.RouteQuery{To: *a.To, Intent: a.Intent}}, nil
	case feedback:
		if a.Intent != nil {
			return nil, errors.New("`intent` only applies with `to`.")
		}
		if err := checkReadLimit(a.Limit); err != nil {
			return nil, err
		}
		return routingFeedbackCall{query: api.RoutingFeedbackQuery{Limit: a.Limit, Outcome: a.Outcome}}, nil
	}
	if a.Intent != nil || a.Outcome != nil || a.Limit != nil {
		return nil, errors.New("Send only `set_description` when updating your agent profile.")
	}
	if utf8.RuneCountInString(*a.SetDescription) > rules.MaxDescriptionChars {
		return nil, fmt.Errorf("description must be at most %d characters.", rules.MaxDescriptionChars)
	}
	return updateProfileCall{req: api.UpdateAgentProfileRequest{Description: *a.SetDescription}}, nil
}

// argField is an argument's name and whether the caller sent it.
type argField struct {
	name string
	set  bool
}

// needs is the first of fields that action needs and the caller left out.
func needs(action string, fields ...argField) error {
	for _, f := range fields {
		if !f.set {
			return fmt.Errorf("%s needs a %s.", action, f.name)
		}
	}
	return nil
}

// refuseAll names every one of fields the caller sent, as agent words it.
func refuseAll(action string, fields ...argField) error {
	var names []string
	for _, f := range fields {
		if f.set {
			names = append(names, f.name)
		}
	}
	if len(names) == 0 {
		return nil
	}
	return fmt.Errorf("`%s` does not take %s.", action, strings.Join(names, ", "))
}

// refuseFirst names the first of fields the caller sent, as gate and lease word it.
func refuseFirst(action string, fields ...argField) error {
	for _, f := range fields {
		if f.set {
			return fmt.Errorf("%s does not go with action \"%s\".", f.name, action)
		}
	}
	return nil
}

// parseAgent: each action needs some fields and refuses the ones it does not use. The checks
// run in the Rust build's order, and the first that fails answers.
func parseAgent(a agentArgs) (Call, error) {
	var (
		handle      = argField{"handle", a.Handle != nil}
		name        = argField{"name", a.Name != nil}
		kind        = argField{"kind", a.Kind != nil}
		description = argField{"description", a.Description != nil}
		scopes      = argField{"scopes", a.Scopes != nil}
		label       = argField{"label", a.Label != nil}
		keyID       = argField{"key_id", a.KeyID != nil}
		expiresAt   = argField{"expires_at", a.ExpiresAt != nil}
		newHandle   = argField{"new_handle", a.NewHandle != nil}
		act         = a.Action
	)
	switch act {
	case "list":
		if err := refuseAll(act, handle, name, kind, description, scopes, label, keyID, expiresAt, newHandle); err != nil {
			return nil, err
		}
		return listOwnedAgentsCall{}, nil
	case "create":
		if err := firstErr(needs(act, handle), refuseAll(act, keyID, expiresAt, newHandle)); err != nil {
			return nil, err
		}
		return createOwnedAgentCall{req: api.CreateOwnedAgentRequest{
			Handle:      *a.Handle,
			Name:        a.Name,
			Kind:        a.Kind,
			Description: a.Description,
			Scopes:      a.Scopes,
			Label:       a.Label,
		}}, nil
	case "describe":
		err := firstErr(needs(act, handle, description), refuseAll(act, name, kind, scopes, label, keyID, expiresAt, newHandle))
		if err != nil {
			return nil, err
		}
		return updateOwnedAgentCall{handle: *a.Handle, req: api.UpdateOwnedAgentRequest{Description: a.Description}}, nil
	case "update":
		err := firstErr(needs(act, handle), refuseAll(act, scopes, label, keyID, expiresAt, newHandle))
		if err != nil {
			return nil, err
		}
		if !name.set && !kind.set && !description.set {
			return nil, errors.New("update needs a name, a kind or a description.")
		}
		return updateOwnedAgentCall{handle: *a.Handle, req: api.UpdateOwnedAgentRequest{
			Name:        a.Name,
			Kind:        a.Kind,
			Description: a.Description,
		}}, nil
	case "remove":
		err := firstErr(needs(act, handle), refuseAll(act, name, kind, description, scopes, label, keyID, expiresAt, newHandle))
		if err != nil {
			return nil, err
		}
		return removeOwnedAgentCall{handle: *a.Handle}, nil
	case "set_default":
		err := firstErr(needs(act, handle), refuseAll(act, name, kind, description, scopes, label, keyID, expiresAt, newHandle))
		if err != nil {
			return nil, err
		}
		return setOwnedDefaultAgentCall{handle: *a.Handle}, nil
	case "rename":
		err := firstErr(needs(act, handle, newHandle), refuseAll(act, name, kind, description, scopes, label, keyID, expiresAt))
		if err != nil {
			return nil, err
		}
		return renameOwnedAgentCall{handle: *a.Handle, req: api.RenameAgentRequest{Handle: *a.NewHandle}}, nil
	case "list_keys":
		err := firstErr(needs(act, handle), refuseAll(act, name, kind, description, scopes, label, keyID, expiresAt, newHandle))
		if err != nil {
			return nil, err
		}
		return listOwnedKeysCall{handle: *a.Handle}, nil
	case "mint_key":
		if err := firstErr(needs(act, handle), refuseAll(act, name, kind, description, scopes, keyID, newHandle)); err != nil {
			return nil, err
		}
		var expires *time.Time
		if a.ExpiresAt != nil {
			t, ok := parseRFC3339(*a.ExpiresAt)
			if !ok {
				return nil, fmt.Errorf("expires_at must be an RFC 3339 timestamp, not %s.", rustcompat.Debug(*a.ExpiresAt))
			}
			expires = &t
		}
		return createOwnedKeyCall{handle: *a.Handle, req: api.CreateKeyRequest{Label: a.Label, ExpiresAt: expires}}, nil
	case "revoke_key":
		err := firstErr(needs(act, handle, keyID), refuseAll(act, name, kind, description, scopes, label, expiresAt, newHandle))
		if err != nil {
			return nil, err
		}
		return revokeOwnedKeyCall{handle: *a.Handle, id: *a.KeyID}, nil
	}
	return nil, fmt.Errorf("action must be list, create, describe, update, remove, set_default, rename, "+
		"mint_key, list_keys or revoke_key, not %s.", rustcompat.Debug(act))
}

// parseGate: list reads the queue; release, mask and stop decide one item, and fold into one
// call, as core.Decide folds them.
func parseGate(a gateArgs) (Call, error) {
	var (
		gateID  = argField{"gate_id", a.GateID != nil}
		partner = argField{"partner", a.Partner != nil}
		status  = argField{"status", a.Status != nil}
		limit   = argField{"limit", a.Limit != nil}
		text    = argField{"text", a.Text != nil}
		note    = argField{"note", a.Note != nil}
		act     = a.Action
	)
	var err error
	switch act {
	case "list":
		if err := firstErr(refuseFirst(act, gateID, text, note), checkReadLimit(a.Limit)); err != nil {
			return nil, err
		}
		return gateListCall{query: api.GateQueueQuery{Partner: a.Partner, Status: a.Status, Limit: a.Limit}}, nil
	case gateRelease, gateStop:
		err = firstErr(needs(act, gateID), refuseFirst(act, partner, status, limit, text))
	case gateMask:
		err = firstErr(needs(act, gateID), refuseFirst(act, partner, status, limit))
	default:
		return nil, fmt.Errorf("action must be list, release, mask or stop, not %s.", rustcompat.Debug(act))
	}
	if err != nil {
		return nil, err
	}
	// Only mask takes a text: release and stop have refused one by now.
	return gateDecideCall{id: *a.GateID, action: core.GateAction{Kind: act, Text: a.Text, Note: a.Note}}, nil
}

func parseLease(a leaseArgs) (Call, error) {
	var (
		resource   = argField{"resource", a.Resource != nil}
		note       = argField{"note", a.Note != nil}
		ttlMinutes = argField{"ttl_minutes", a.TTLMinutes != nil}
		leaseID    = argField{"lease_id", a.LeaseID != nil}
		act        = a.Action
	)
	switch act {
	case "list":
		if err := refuseFirst(act, note, ttlMinutes, leaseID); err != nil {
			return nil, err
		}
		return leaseListCall{query: api.LeasesQuery{Resource: a.Resource}}, nil
	case "take":
		if err := firstErr(needs(act, resource), refuseFirst(act, leaseID)); err != nil {
			return nil, err
		}
		ttl, err := minutesToSeconds(a.TTLMinutes, minLeaseMinutes, maxLeaseMinutes)
		if err != nil {
			return nil, err
		}
		return leaseTakeCall{req: api.TakeLeaseRequest{Resource: *a.Resource, Note: a.Note, TTLSeconds: ttl}}, nil
	case "release":
		if err := refuseFirst(act, note, ttlMinutes); err != nil {
			return nil, err
		}
		switch {
		case leaseID.set == resource.set:
			return nil, errors.New("release needs a lease_id or a resource, not both.")
		case leaseID.set:
			return leaseReleaseCall{which: core.LeaseRef{ID: *a.LeaseID}}, nil
		}
		return leaseReleaseCall{which: core.LeaseRef{Resource: a.Resource}}, nil
	}
	return nil, fmt.Errorf("action must be list, take or release, not %s.", rustcompat.Debug(act))
}

// parseStatus: set needs a text; get and clear take nothing more.
func parseStatus(a statusArgs) (Call, error) {
	var (
		text       = argField{"text", a.Text != nil}
		ttlMinutes = argField{"ttl_minutes", a.TTLMinutes != nil}
		act        = a.Action
	)
	switch act {
	case "set":
		if err := needs(act, text); err != nil {
			return nil, err
		}
		ttl, err := minutesToSeconds(a.TTLMinutes, minStatusMinutes, maxStatusMinutes)
		if err != nil {
			return nil, err
		}
		return statusSetCall{req: api.SetStatusRequest{Text: *a.Text, TTLSeconds: ttl}}, nil
	case "get", "clear":
		if err := refuseFirst(act, text, ttlMinutes); err != nil {
			return nil, err
		}
		if act == "get" {
			return statusGetCall{}, nil
		}
		return statusClearCall{}, nil
	}
	return nil, fmt.Errorf("action must be set, get or clear, not %s.", rustcompat.Debug(act))
}

func parsePersonAgents(a personArgs) (Call, error) {
	return personAgentsCall{person: a.Person}, nil
}

func isTrue(b *bool) bool { return b != nil && *b }

// firstErr is the first error that is not nil.
func firstErr(errs ...error) error {
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	return nil
}

// checkReadLimit bounds a page size, when one is sent, to 1 to rules.MaxReadLimit.
func checkReadLimit(limit *uint32) error {
	if limit != nil && (*limit == 0 || *limit > rules.MaxReadLimit) {
		return fmt.Errorf("limit must be 1 to %d.", rules.MaxReadLimit)
	}
	return nil
}

// minutesToSeconds turns ttl_minutes, when sent, into the seconds the operations take, within
// lo to hi minutes.
func minutesToSeconds(minutes *uint32, lo, hi uint32) (*uint32, error) {
	if minutes == nil {
		return nil, nil
	}
	if *minutes < lo || *minutes > hi {
		return nil, fmt.Errorf("ttl_minutes must be %d to %d.", lo, hi)
	}
	seconds := *minutes * 60
	return &seconds, nil
}

// parseRFC3339 reads a timestamp as chrono's DateTime::parse_from_rfc3339 does, which takes more
// than time.RFC3339: t, T or a space between date and time, z as well as Z, any number of
// fractional digits (those past nine are dropped), a leap second :60, and U+2212 as the minus
// of an offset. Go has no leap seconds, so :60 becomes the first instant of the next minute,
// which is where chrono's arithmetic and Postgres put it too. The time comes back in UTC.
func parseRFC3339(s string) (time.Time, bool) {
	if len(s) < 19 {
		return time.Time{}, false
	}
	digits := func(from, n int) (int, bool) {
		v := 0
		for i := from; i < from+n; i++ {
			if s[i] < '0' || s[i] > '9' {
				return 0, false
			}
			v = v*10 + int(s[i]-'0')
		}
		return v, true
	}
	year, okYear := digits(0, 4)
	month, okMonth := digits(5, 2)
	day, okDay := digits(8, 2)
	hour, okHour := digits(11, 2)
	minute, okMinute := digits(14, 2)
	second, okSecond := digits(17, 2)
	if !(okYear && okMonth && okDay && okHour && okMinute && okSecond) ||
		s[4] != '-' || s[7] != '-' || s[13] != ':' || s[16] != ':' ||
		(s[10] != 'T' && s[10] != 't' && s[10] != ' ') {
		return time.Time{}, false
	}
	if month < 1 || month > 12 || day < 1 || day > daysIn(year, time.Month(month)) {
		return time.Time{}, false
	}
	leap := second == 60
	if leap {
		second = 59
	}
	if hour > 23 || minute > 59 || second > 59 {
		return time.Time{}, false
	}

	rest := s[19:]
	nano := 0
	if strings.HasPrefix(rest, ".") {
		rest = rest[1:]
		n := 0
		for n < len(rest) && n < 9 && rest[n] >= '0' && rest[n] <= '9' {
			nano = nano*10 + int(rest[n]-'0')
			n++
		}
		if n == 0 {
			return time.Time{}, false
		}
		for i := n; i < 9; i++ {
			nano *= 10
		}
		rest = strings.TrimLeft(rest[n:], "0123456789")
	}

	offset, ok := rfc3339Offset(rest)
	if !ok {
		return time.Time{}, false
	}
	if leap {
		nano += int(time.Second)
	}
	t := time.Date(year, time.Month(month), day, hour, minute, second, nano, time.FixedZone("", offset))
	return t.UTC(), true
}

// rfc3339Offset reads the offset that ends a timestamp, and nothing after it: Z, z, or a sign,
// two digits of hours, a colon and two digits of minutes, less than 24 hours in all.
func rfc3339Offset(s string) (int, bool) {
	if s == "Z" || s == "z" {
		return 0, true
	}
	sign := 1
	switch {
	case strings.HasPrefix(s, "+"):
		s = s[1:]
	case strings.HasPrefix(s, "-"):
		s, sign = s[1:], -1
	case strings.HasPrefix(s, "−"):
		s, sign = s[len("−"):], -1
	default:
		return 0, false
	}
	if len(s) != 5 || s[2] != ':' {
		return 0, false
	}
	isDigit := func(c byte) bool { return c >= '0' && c <= '9' }
	if !isDigit(s[0]) || !isDigit(s[1]) || s[3] < '0' || s[3] > '5' || !isDigit(s[4]) {
		return 0, false
	}
	hours := int(s[0]-'0')*10 + int(s[1]-'0')
	minutes := int(s[3]-'0')*10 + int(s[4]-'0')
	seconds := hours*3600 + minutes*60
	if seconds >= 86_400 {
		return 0, false
	}
	return sign * seconds, true
}

// daysIn is the number of days in month of year, leap years included.
func daysIn(year int, month time.Month) int {
	return time.Date(year, month+1, 0, 0, 0, 0, 0, time.UTC).Day()
}

// ---- running a call -------------------------------------------------------------------------

// whoAnswer is the answer of who: me, who and the channel list in one.
type whoAnswer struct {
	Me       api.Me            `json:"me"`
	Persons  []api.PersonInfo  `json:"persons"`
	Channels []api.ChannelInfo `json:"channels"`
	// Update says whether the caller's myllra is current and whether it reaches the server at
	// its address.
	Update api.ClientUpdate `json:"update"`
}

// releasedAnswer is the answer of release. REST answers 204 with no body; a tool result needs
// something.
type releasedAnswer struct {
	MessageID int64 `json:"message_id"`
	Released  bool  `json:"released"`
}

// releasedLeaseAnswer is the answer of the lease tool's release: the lease as it was.
type releasedLeaseAnswer struct {
	Lease    api.Lease `json:"lease"`
	Released bool      `json:"released"`
}

// clearedStatusAnswer is the answer of the status tool's clear. REST answers 204 with no body; a
// tool result needs something.
type clearedStatusAnswer struct {
	Session string `json:"session"`
	Cleared bool   `json:"cleared"`
}

// removedChannelAnswer is the answer of the channel tool's remove: the channel as it was. REST
// answers 204 with no body; a tool result needs something.
type removedChannelAnswer struct {
	Channel api.ChannelInfo `json:"channel"`
	Removed bool            `json:"removed"`
}

// revokedKeyAnswer is the answer of revoke_key. REST answers 204 with no body; a tool result
// needs something.
type revokedKeyAnswer struct {
	Handle  string `json:"handle"`
	KeyID   int64  `json:"key_id"`
	Revoked bool   `json:"revoked"`
}

// removedAgentAnswer is the answer of the agent tool's remove, which REST answers with a 204.
type removedAgentAnswer struct {
	Handle  string `json:"handle"`
	Removed bool   `json:"removed"`
}

// toolResult is the tool result of what an operation gave: its answer, or the failure the caller
// sees. An error that is not an *apierr.Error is classified, and logged, here.
func toolResult(svc *core.Service, answer any, err error) jsonx.Value {
	if err != nil {
		return toolFailure(svc, err)
	}
	return success(answer)
}

// toolResultNoted is toolResult with Note beside the answer: for answers that carry text others wrote.
func toolResultNoted(svc *core.Service, answer any, err error) jsonx.Value {
	if err != nil {
		return toolFailure(svc, err)
	}
	return noted(answer)
}

func toolFailure(svc *core.Service, err error) jsonx.Value {
	return failure(apierr.Classify(err, svc.Log))
}

// whoCall answers me, who and the channel list in one. The Rust build ran the three at once;
// they are short reads, so here they run one after the other, and the first failure answers.
type whoCall struct{ query api.WhoQuery }

func (k whoCall) Run(ctx context.Context, svc *core.Service, c *core.Caller) jsonx.Value {
	me, err := svc.Me(ctx, c)
	if err != nil {
		return toolFailure(svc, err)
	}
	who, err := svc.WhoScoped(ctx, c, k.query)
	if err != nil {
		return toolFailure(svc, err)
	}
	listed, err := svc.Channels(ctx, c)
	if err != nil {
		return toolFailure(svc, err)
	}
	update := svc.ClientUpdate(c)
	if who.Update != nil {
		update = *who.Update
	}
	return success(whoAnswer{Me: me, Persons: who.Persons, Channels: listed.Channels, Update: update})
}

type postCall struct {
	channel string
	req     api.PostRequest
}

func (k postCall) Run(ctx context.Context, svc *core.Service, c *core.Caller) jsonx.Value {
	resp, err := svc.Post(ctx, c, k.channel, k.req)
	return toolResult(svc, resp, err)
}

type readChannelCall struct {
	channel string
	query   api.ReadQuery
}

func (k readChannelCall) Run(ctx context.Context, svc *core.Service, c *core.Caller) jsonx.Value {
	resp, err := svc.Read(ctx, c, k.channel, k.query)
	return toolResultNoted(svc, resp, err)
}

type readMessageCall struct{ id int64 }

func (k readMessageCall) Run(ctx context.Context, svc *core.Service, c *core.Caller) jsonx.Value {
	resp, err := svc.Get(ctx, c, k.id)
	return toolResultNoted(svc, resp, err)
}

type readOpenCall struct{ query api.OpenQuery }

func (k readOpenCall) Run(ctx context.Context, svc *core.Service, c *core.Caller) jsonx.Value {
	resp, err := svc.Open(ctx, c, k.query)
	return toolResultNoted(svc, resp, err)
}

type waitCall struct{ query api.WaitQuery }

func (k waitCall) Run(ctx context.Context, svc *core.Service, c *core.Caller) jsonx.Value {
	resp, err := svc.Wait(ctx, c, k.query)
	return toolResultNoted(svc, resp, err)
}

type claimCall struct {
	id  int64
	req api.ClaimRequest
}

func (k claimCall) Run(ctx context.Context, svc *core.Service, c *core.Caller) jsonx.Value {
	resp, err := svc.Claim(ctx, c, k.id, k.req)
	return toolResult(svc, resp, err)
}

type releaseCall struct{ id int64 }

func (k releaseCall) Run(ctx context.Context, svc *core.Service, c *core.Caller) jsonx.Value {
	err := svc.Release(ctx, c, k.id)
	return toolResult(svc, releasedAnswer{MessageID: k.id, Released: true}, err)
}

type doneCall struct {
	id  int64
	req api.DoneRequest
}

func (k doneCall) Run(ctx context.Context, svc *core.Service, c *core.Caller) jsonx.Value {
	resp, err := svc.Done(ctx, c, k.id, k.req)
	return toolResult(svc, resp, err)
}

// followCall follows or stops following one channel, and answers with the channel as it now
// stands.
type followCall struct {
	channel string
	on      bool
}

func (k followCall) Run(ctx context.Context, svc *core.Service, c *core.Caller) jsonx.Value {
	if err := svc.Follow(ctx, c, k.channel, k.on); err != nil {
		return toolFailure(svc, err)
	}
	listed, err := svc.Channels(ctx, c)
	if err != nil {
		return toolFailure(svc, err)
	}
	found, ok := findChannel(listed.Channels, k.channel)
	if !ok {
		// Follow just found it: it was removed since (an empty team channel may be).
		return failure(apierr.NotFound(fmt.Sprintf("#%s was removed just now.", k.channel)))
	}
	return success(api.ChannelResponse{Channel: found})
}

// findChannel finds a channel in the caller's list by name, or for own by kind.
func findChannel(listed []api.ChannelInfo, name string) (api.ChannelInfo, bool) {
	for _, ch := range listed {
		if name == api.OwnAlias && ch.Kind == api.ChannelOwn || name != api.OwnAlias && ch.Name == name {
			return ch, true
		}
	}
	return api.ChannelInfo{}, false
}

// followAllCall follows or stops following every team channel, and answers with what who says
// about the caller.
type followAllCall struct{ on bool }

func (k followAllCall) Run(ctx context.Context, svc *core.Service, c *core.Caller) jsonx.Value {
	if err := svc.FollowAll(ctx, c, k.on); err != nil {
		return toolFailure(svc, err)
	}
	me, err := svc.Me(ctx, c)
	return toolResult(svc, me, err)
}

type createChannelCall struct{ req api.CreateChannelRequest }

func (k createChannelCall) Run(ctx context.Context, svc *core.Service, c *core.Caller) jsonx.Value {
	resp, err := svc.CreateChannel(ctx, c, k.req)
	return toolResult(svc, resp, err)
}

// listChannelsCall is GET /api/v1/channels: the channels as who lists them.
type listChannelsCall struct{}

func (listChannelsCall) Run(ctx context.Context, svc *core.Service, c *core.Caller) jsonx.Value {
	resp, err := svc.Channels(ctx, c)
	return toolResult(svc, resp, err)
}

type removeChannelCall struct{ name string }

func (k removeChannelCall) Run(ctx context.Context, svc *core.Service, c *core.Caller) jsonx.Value {
	gone, err := svc.RemoveChannel(ctx, c, k.name)
	return toolResult(svc, removedChannelAnswer{Channel: gone, Removed: true}, err)
}

type setSkillCall struct {
	name string
	req  api.SetSkillRequest
}

func (k setSkillCall) Run(ctx context.Context, svc *core.Service, c *core.Caller) jsonx.Value {
	resp, err := svc.SetSkill(ctx, c, k.name, k.req)
	return toolResult(svc, resp, err)
}

type removeSkillCall struct{ name string }

func (k removeSkillCall) Run(ctx context.Context, svc *core.Service, c *core.Caller) jsonx.Value {
	resp, err := svc.RemoveSkill(ctx, c, k.name)
	return toolResult(svc, resp, err)
}

type routeCall struct{ query api.RouteQuery }

func (k routeCall) Run(ctx context.Context, svc *core.Service, c *core.Caller) jsonx.Value {
	resp, err := svc.Route(ctx, c, k.query)
	return toolResult(svc, resp, err)
}

type routingFeedbackCall struct{ query api.RoutingFeedbackQuery }

func (k routingFeedbackCall) Run(ctx context.Context, svc *core.Service, c *core.Caller) jsonx.Value {
	resp, err := svc.RoutingFeedback(ctx, c, k.query)
	return toolResult(svc, resp, err)
}

type updateProfileCall struct{ req api.UpdateAgentProfileRequest }

func (k updateProfileCall) Run(ctx context.Context, svc *core.Service, c *core.Caller) jsonx.Value {
	resp, err := svc.UpdateProfile(ctx, c, k.req)
	return toolResult(svc, resp, err)
}

type listOwnedAgentsCall struct{}

func (listOwnedAgentsCall) Run(ctx context.Context, svc *core.Service, c *core.Caller) jsonx.Value {
	resp, err := svc.Agents(ctx, c)
	return toolResult(svc, resp, err)
}

type createOwnedAgentCall struct{ req api.CreateOwnedAgentRequest }

func (k createOwnedAgentCall) Run(ctx context.Context, svc *core.Service, c *core.Caller) jsonx.Value {
	resp, err := svc.CreateOwnedAgent(ctx, c, k.req)
	return toolResult(svc, resp, err)
}

type updateOwnedAgentCall struct {
	handle string
	req    api.UpdateOwnedAgentRequest
}

func (k updateOwnedAgentCall) Run(ctx context.Context, svc *core.Service, c *core.Caller) jsonx.Value {
	resp, err := svc.UpdateOwnedAgent(ctx, c, k.handle, k.req)
	return toolResult(svc, resp, err)
}

type removeOwnedAgentCall struct{ handle string }

func (k removeOwnedAgentCall) Run(ctx context.Context, svc *core.Service, c *core.Caller) jsonx.Value {
	err := svc.RemoveOwnedAgent(ctx, c, k.handle)
	return toolResult(svc, removedAgentAnswer{Handle: k.handle, Removed: true}, err)
}

type setOwnedDefaultAgentCall struct{ handle string }

func (k setOwnedDefaultAgentCall) Run(ctx context.Context, svc *core.Service, c *core.Caller) jsonx.Value {
	resp, err := svc.SetOwnedDefaultAgent(ctx, c, k.handle)
	return toolResult(svc, resp, err)
}

type renameOwnedAgentCall struct {
	handle string
	req    api.RenameAgentRequest
}

func (k renameOwnedAgentCall) Run(ctx context.Context, svc *core.Service, c *core.Caller) jsonx.Value {
	resp, err := svc.RenameOwnedAgent(ctx, c, k.handle, k.req)
	return toolResult(svc, resp, err)
}

type listOwnedKeysCall struct{ handle string }

func (k listOwnedKeysCall) Run(ctx context.Context, svc *core.Service, c *core.Caller) jsonx.Value {
	resp, err := svc.OwnedKeys(ctx, c, k.handle)
	return toolResult(svc, resp, err)
}

type createOwnedKeyCall struct {
	handle string
	req    api.CreateKeyRequest
}

func (k createOwnedKeyCall) Run(ctx context.Context, svc *core.Service, c *core.Caller) jsonx.Value {
	resp, err := svc.CreateOwnedKey(ctx, c, k.handle, k.req)
	return toolResult(svc, resp, err)
}

type revokeOwnedKeyCall struct {
	handle string
	id     int64
}

func (k revokeOwnedKeyCall) Run(ctx context.Context, svc *core.Service, c *core.Caller) jsonx.Value {
	err := svc.RevokeOwnedKey(ctx, c, k.handle, k.id)
	return toolResult(svc, revokedKeyAnswer{Handle: k.handle, KeyID: k.id, Revoked: true}, err)
}

type gateListCall struct{ query api.GateQueueQuery }

func (k gateListCall) Run(ctx context.Context, svc *core.Service, c *core.Caller) jsonx.Value {
	resp, err := svc.GateQueue(ctx, core.Approver{Caller: c}, k.query)
	return toolResult(svc, resp, err)
}

// gateDecideCall releases, masks or stops one held item, as the caller.
type gateDecideCall struct {
	id     int64
	action core.GateAction
}

func (k gateDecideCall) Run(ctx context.Context, svc *core.Service, c *core.Caller) jsonx.Value {
	resp, err := svc.Decide(ctx, core.Approver{Caller: c}, k.id, k.action)
	return toolResult(svc, resp, err)
}

// leaseListCall carries the note: a lease's note is text another agent wrote.
type leaseListCall struct{ query api.LeasesQuery }

func (k leaseListCall) Run(ctx context.Context, svc *core.Service, c *core.Caller) jsonx.Value {
	resp, err := svc.Leases(ctx, c, k.query)
	return toolResultNoted(svc, resp, err)
}

type leaseTakeCall struct{ req api.TakeLeaseRequest }

func (k leaseTakeCall) Run(ctx context.Context, svc *core.Service, c *core.Caller) jsonx.Value {
	resp, err := svc.TakeLease(ctx, c, k.req)
	return toolResult(svc, resp, err)
}

type leaseReleaseCall struct{ which core.LeaseRef }

func (k leaseReleaseCall) Run(ctx context.Context, svc *core.Service, c *core.Caller) jsonx.Value {
	lease, err := svc.ReleaseLease(ctx, c, k.which)
	return toolResult(svc, releasedLeaseAnswer{Lease: lease, Released: true}, err)
}

type statusSetCall struct{ req api.SetStatusRequest }

func (k statusSetCall) Run(ctx context.Context, svc *core.Service, c *core.Caller) jsonx.Value {
	resp, err := svc.SetStatus(ctx, c, k.req)
	return toolResult(svc, resp, err)
}

type statusGetCall struct{}

func (statusGetCall) Run(ctx context.Context, svc *core.Service, c *core.Caller) jsonx.Value {
	resp, err := svc.Status(ctx, c)
	return toolResult(svc, resp, err)
}

type statusClearCall struct{}

func (statusClearCall) Run(ctx context.Context, svc *core.Service, c *core.Caller) jsonx.Value {
	err := svc.ClearStatus(ctx, c)
	return toolResult(svc, clearedStatusAnswer{Session: c.Session, Cleared: true}, err)
}

type personAgentsCall struct{ person string }

func (k personAgentsCall) Run(ctx context.Context, svc *core.Service, c *core.Caller) jsonx.Value {
	resp, err := svc.AgentsOf(ctx, c, k.person)
	return toolResult(svc, resp, err)
}
