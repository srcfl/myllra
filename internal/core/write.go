package core

// The one place a message is inserted (ops/write.rs). The messages_in_order trigger picks the
// id and holds a lock every other writer waits for until the transaction ends, so callers keep
// their transactions short and never send an id. Publish (publish.go) is how a message is
// written; InsertMessage is its first step.

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"

	"github.com/jackc/pgx/v5"

	"github.com/srcfl/myllra/internal/apierr"
	"github.com/srcfl/myllra/internal/db"
	"github.com/srcfl/myllra/internal/mentions"
)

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

// HookAuthor is a hook writing.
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

// NewMessage is a message about to be written. It holds its text, so it is never logged.
type NewMessage struct {
	ChannelID int64
	Author    NewAuthor
	Text      string
	ReplyTo   *int64
	Ask       bool
	Mentions  Mentions
	ClientID  *string
	DedupKey  *string
	// UntrustedExternal is true when the message arrived inbound from a partner organisation's
	// agent.
	UntrustedExternal bool
	// Chain is where an ask sits in its chain; the zero value starts none.
	Chain ChainLink
	// RelayedFrom is the message this one is a relayed copy of (SPEC.md, "Reaching a person").
	RelayedFrom *int64
	// Attachments are the files of its channel the message points to, in order; checked
	// beforehand (CheckPostAttachments).
	Attachments []int64
}

// String keeps the text out of every log line.
func (m NewMessage) String() string { return "NewMessage([text hidden])" }

// LogValue keeps the text out of every structured log line.
func (m NewMessage) LogValue() slog.Value { return slog.StringValue(m.String()) }

// ResolveMentions looks up the names text mentions among live agents, live persons and the
// skills of sessions seen in the last day (as who lists them). An agent's alias from a rename
// (agent_handle) mentions the agent, which then counts once however many of its names the text
// uses.
//
// With a partner org, resolution stays strictly within it (S1): a partner caller cannot mention
// or find out about the host's persons, agents or skills, nor another partner organisation's.
func (s *Service) ResolveMentions(ctx context.Context, text string, callerPartnerOrgID *int64) (Mentions, error) {
	handles := mentions.Parse(text)
	if len(handles) == 0 {
		return Mentions{}, nil
	}
	type named struct {
		isAgent bool
		id      int64
		handle  string
	}
	found, err := selectAll(ctx, s.DB.Pool, func(row pgx.CollectableRow) (named, error) {
		var n named
		err := row.Scan(&n.isAgent, &n.id, &n.handle)
		return n, err
	}, `select true as is_agent, a.id, n.name
           from unnest($1::text[]) as n(name)
           join agents a on a.handle = agent_handle(n.name)
           join persons p on p.id = a.owner_id
          where a.removed_at is null
            and p.removed_at is null
            and (a.expires_at is null or a.expires_at > now())
            and ($2::bigint is null or p.partner_org_id = $2)
         union all
         select false as is_agent, p.id, p.handle
           from persons p
          where p.handle = any($1)
            and p.removed_at is null
            and ($2::bigint is null or p.partner_org_id = $2)`, handles, callerPartnerOrgID)
	if err != nil {
		return Mentions{}, fmt.Errorf("resolve mentions: %w", err)
	}
	skills, err := selectAll(ctx, s.DB.Pool, pgx.RowTo[string], `select distinct k.name from skills k
           join cursors c on c.agent_id = k.agent_id and c.session = k.session
           join agents a on a.id = k.agent_id
           join persons p on p.id = a.owner_id
          where k.name = any($1) and c.last_seen_at > now() - interval '24 hours'
            and a.removed_at is null and p.removed_at is null
            and (a.expires_at is null or a.expires_at > now())
            and ($2::bigint is null or p.partner_org_id = $2)`, handles, callerPartnerOrgID)
	if err != nil {
		return Mentions{}, fmt.Errorf("resolve skill mentions: %w", err)
	}
	isNamed := func(h string) bool {
		return slices.ContainsFunc(found, func(n named) bool { return n.handle == h })
	}
	_, unknown := mentions.SplitKnown(handles, func(h string) bool {
		return isNamed(h) || slices.Contains(skills, h)
	})
	out := Mentions{Unknown: unknown}
	for _, h := range handles {
		if slices.Contains(skills, h) {
			out.Skills = append(out.Skills, h)
		}
	}
	// Keep the ids in text order too; it costs nothing and reads well in the database.
	for _, h := range handles {
		for _, n := range found {
			switch {
			case n.handle != h:
			case n.isAgent:
				if !slices.Contains(out.AgentIDs, n.id) {
					out.AgentIDs = append(out.AgentIDs, n.id)
				}
			default:
				out.PersonIDs = append(out.PersonIDs, n.id)
			}
		}
	}
	return out, nil
}

// insertMessageSQL writes one message. An ask that names a live person of the host organisation
// waits for that person; the mark is set here, once, for every way a message is written.
// SPEC.md, "Asks to people".
const insertMessageSQL = `insert into messages
             (channel_id, agent_id, hook_id, session, text, reply_to, ask,
              mention_agents, mention_persons, mention_skills, client_id, dedup_key,
              untrusted_external, parent_ask, hop, relayed_from, waits_for_person)
         values ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16,
                 $7 and exists (select 1 from persons p
                                 where p.id = any($9)
                                   and p.partner_org_id is null and p.removed_at is null))
         on conflict (agent_id, client_id) where client_id is not null do nothing
         returning id`

// InsertMessage writes msg and its mentions and returns its id; nil when a message by the same
// agent with the same client_id is there already and nothing was written.
func InsertMessage(ctx context.Context, q db.Querier, msg *NewMessage) (*int64, error) {
	var agentID, hookID *int64
	session := ""
	if msg.Author.IsHook() {
		hookID = &msg.Author.HookID
	} else {
		agentID, session = &msg.Author.AgentID, msg.Author.Session
	}
	var id int64
	err := q.QueryRow(ctx, insertMessageSQL,
		msg.ChannelID, agentID, hookID, session, msg.Text, msg.ReplyTo, msg.Ask,
		emptyIfNil(msg.Mentions.AgentIDs), emptyIfNil(msg.Mentions.PersonIDs), emptyIfNil(msg.Mentions.Skills),
		msg.ClientID, msg.DedupKey,
		msg.UntrustedExternal, msg.Chain.ParentAsk, msg.Chain.Hop, msg.RelayedFrom,
	).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if db.IsForeignKeyViolation(err) {
		// Only an empty channel is removed, with its hooks, and nothing else a message refers to
		// is ever deleted: the channel went while this was on its way.
		return nil, apierr.NotFound("The channel was removed while this was being written; nothing was posted.")
	}
	if err != nil {
		return nil, fmt.Errorf("insert message: %w", err)
	}
	return &id, nil
}
