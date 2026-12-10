package core

// Hooks (ops/hooks.rs): secret addresses that post into one channel, for scripts and monitors.
// SPEC.md, "Hooks", gives the rules.

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/apierr"
	"github.com/srcfl/myllra/internal/db"
	"github.com/srcfl/myllra/internal/incoming"
	"github.com/srcfl/myllra/internal/rules"
	"github.com/srcfl/myllra/internal/tokens"
)

const (
	createHookSQL = `insert into hooks (channel_id, name, token_hash, ask, created_by)
         values ($1, $2, $3, $4, $5)
         returning id, created_at`
	listHooksSQL = `select h.id, h.name, h.ask, a.handle as created_by, h.created_at, h.last_used_at
           from hooks h join agents a on a.id = h.created_by
          where h.channel_id = $1 and h.revoked_at is null
          order by h.id`
	// revocableHookSQL is what revoking hook $1 needs to know: whether agent $3 of person $2 sees
	// its channel, and whether the agent that made it belongs to the same person.
	revocableHookSQL = `select agent_can_see_channel($3, $2, c.id, c.kind, c.owner_id, c.restricted) as visible,
                (h.revoked_at is not null) as revoked,
                (a.owner_id = $2) as same_owner
           from hooks h
           join channels c on c.id = h.channel_id
           join agents a on a.id = h.created_by
          where h.id = $1`
	revokeHookSQL = "update hooks set revoked_at = now() where id = $1 and revoked_at is null"
	liveHookSQL   = "select id, channel_id, ask from hooks where token_hash = $1 and revoked_at is null"
	// openHookAskSQL is the newest ask of hook $1 with key $2 that is still open.
	openHookAskSQL = `select m.id from messages m
              where m.hook_id = $1 and m.dedup_key = $2 and m.ask and m.redacted_at is null
                and not exists (select 1 from claims c
                                 where c.message_id = m.id and c.done_at is not null)
                and not exists (select 1 from person_acks pk where pk.message_id = m.id)
              order by m.id desc limit 1`
	// newestHookAskSQL is the newest ask of hook $1 with key $2, open or closed: the alarm a
	// resolve with that key speaks of.
	newestHookAskSQL = `select m.id from messages m
              where m.hook_id = $1 and m.dedup_key = $2 and m.ask and m.redacted_at is null
              order by m.id desc limit 1`
	askRedactedSQL = "select redacted_at is not null from messages where id = $1"
	// resolveClaimSQL closes ask $1 as hook $2 with outcome $3, in one statement: it makes the
	// done claim when the ask has none, and takes over one that ran out. A claim that is done,
	// answered or still live (held by an agent) is left alone; then no row comes back. Being one
	// statement, it needs no claim row to be there first, so a release or the removal of an agent,
	// which lock no ask, can drop the claim at any moment before it.
	resolveClaimSQL = `
insert into claims (message_id, hook_id, session, claimed_at, expires_at, done_at, outcome_id)
values ($1, $2, '', now(), now(), now(), $3)
on conflict (message_id) do update
   set agent_id = null,
       hook_id = excluded.hook_id,
       session = '',
       claimed_at = excluded.claimed_at,
       expires_at = excluded.expires_at,
       done_at = excluded.done_at,
       outcome_id = excluded.outcome_id
 where claims.done_at is null
   and claims.answered_at is null
   and claims.expires_at <= now()
returning message_id`
	stampHookSQL = "update hooks set last_used_at = now() where id = $1"
)

// liveHook is the hook a post came to.
type liveHook struct {
	id, channelID int64
	ask           bool
}

// CreateHook is POST /api/v1/channels/{channel}/hooks. The answer holds the address, this one
// time; the database keeps only its SHA-256.
func (s *Service) CreateHook(ctx context.Context, c *Caller, channel string, req api.CreateHookRequest) (api.HookResponse, error) {
	if err := c.RequireScope("hooks"); err != nil {
		return api.HookResponse{}, err
	}
	ch, err := s.Channel(ctx, c, channel)
	if err != nil {
		return api.HookResponse{}, err
	}
	if ch.Kind == api.ChannelPartner {
		return api.HookResponse{}, apierr.Forbidden("Incoming hooks cannot be created on partner channels; partner messages must use authenticated partner agents and the outbound gate.")
	}
	if err := rules.Handle(req.Name, "hook name"); err != nil {
		return api.HookResponse{}, err
	}
	if err := limitHit(s.rateLimits().HookCreates, c.AgentID); err != nil {
		return api.HookResponse{}, err
	}
	ask := req.Ask == nil || *req.Ask
	token, err := tokens.NewHookToken()
	if err != nil {
		return api.HookResponse{}, fmt.Errorf("the OS random source failed: %w", err)
	}
	var id int64
	var createdAt time.Time
	err = s.DB.Pool.QueryRow(ctx, createHookSQL, ch.ID, req.Name, token.Hash[:], ask, c.AgentID).Scan(&id, &createdAt)
	if db.IsUniqueViolation(err) {
		return api.HookResponse{}, apierr.Conflict(fmt.Sprintf(
			"A live hook named \"%s\" is in this channel; pick another name or revoke that one.", req.Name))
	}
	if db.IsForeignKeyViolation(err) {
		return api.HookResponse{}, apierr.NotFound(fmt.Sprintf("#%s was removed just now.", ch.Name))
	}
	if err != nil {
		return api.HookResponse{}, fmt.Errorf("create hook: %w", err)
	}
	url := s.PublicURL + "/in/" + token.Value
	return api.HookResponse{Hook: api.HookInfo{
		ID:        id,
		Channel:   ch.Name,
		Name:      req.Name,
		Ask:       ask,
		CreatedBy: c.Handle,
		CreatedAt: createdAt.UTC(),
		URL:       &url,
	}}, nil
}

// Hooks is GET /api/v1/channels/{channel}/hooks: the live hooks, without their addresses.
func (s *Service) Hooks(ctx context.Context, c *Caller, channel string) (api.HooksResponse, error) {
	if err := c.RequireScope("read"); err != nil {
		return api.HooksResponse{}, err
	}
	ch, err := s.Channel(ctx, c, channel)
	if err != nil {
		return api.HooksResponse{}, err
	}
	rows, err := s.DB.Pool.Query(ctx, listHooksSQL, ch.ID)
	if err != nil {
		return api.HooksResponse{}, fmt.Errorf("list hooks: %w", err)
	}
	hooks, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (api.HookInfo, error) {
		h := api.HookInfo{Channel: ch.Name}
		err := row.Scan(&h.ID, &h.Name, &h.Ask, &h.CreatedBy, &h.CreatedAt, &h.LastUsedAt)
		h.CreatedAt = h.CreatedAt.UTC()
		if h.LastUsedAt != nil {
			used := h.LastUsedAt.UTC()
			h.LastUsedAt = &used
		}
		return h, err
	})
	if err != nil {
		return api.HooksResponse{}, fmt.Errorf("list hooks: %w", err)
	}
	return api.HooksResponse{Hooks: hooks}, nil
}

// RevokeHook is DELETE /api/v1/hooks/{id}: an agent of the same person as the hook's maker may
// revoke it. A hook that is revoked, unknown or in a channel the caller does not see is 404.
func (s *Service) RevokeHook(ctx context.Context, c *Caller, id int64) error {
	if err := c.RequireScope("hooks"); err != nil {
		return err
	}
	var visible, revoked, sameOwner bool
	err := s.DB.Pool.QueryRow(ctx, revocableHookSQL, id, c.OwnerID, c.AgentID).Scan(&visible, &revoked, &sameOwner)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
	case err != nil:
		return fmt.Errorf("find hook %d: %w", id, err)
	case visible && !revoked:
		if !sameOwner {
			return apierr.Forbidden("Only an agent of the person whose agent made this hook may revoke it.")
		}
		if _, err := s.DB.Pool.Exec(ctx, revokeHookSQL, id); err != nil {
			return fmt.Errorf("revoke hook %d: %w", id, err)
		}
		return nil
	}
	return apierr.NotFound(fmt.Sprintf("No live hook %d that you can see.", id))
}

// HookPost is POST /in/{token}: one message from the hook, written through the publish pipeline.
// queryKey and queryResolve are the key and resolve query parameters. The transport answers 201,
// or 200 for a duplicate: a post with a key while an ask from this hook with that key is still
// open writes nothing and answers with that ask. A post with resolve says the alarm with its key
// is over (resolveHookAsk).
func (s *Service) HookPost(ctx context.Context, token string, queryKey *string, queryResolve bool, body []byte) (api.IncomingResponse, error) {
	hash := tokens.Hash(token)
	var hook liveHook
	err := s.DB.Pool.QueryRow(ctx, liveHookSQL, hash[:]).Scan(&hook.id, &hook.channelID, &hook.ask)
	if errors.Is(err, pgx.ErrNoRows) {
		return api.IncomingResponse{}, apierr.NotFound("No live hook has this address; ask its owner for the current one.")
	}
	if err != nil {
		return api.IncomingResponse{}, fmt.Errorf("find hook: %w", err)
	}
	// Every post to a live address counts, duplicates too.
	if err := limitHit(s.rateLimits().HookPosts, hook.id); err != nil {
		return api.IncomingResponse{}, err
	}
	parsed, err := incoming.Parse(body, queryKey)
	if err != nil {
		return api.IncomingResponse{}, err
	}
	// What the JSON object says wins over the query, as its key does.
	resolve := queryResolve
	if parsed.Resolve != nil {
		resolve = *parsed.Resolve
	}
	if resolve && parsed.Key == nil {
		return api.IncomingResponse{}, apierr.Invalid(`A resolve names the alarm that is over; send its "key" with it.`)
	}
	named, err := s.ResolveMentions(ctx, parsed.Text, nil)
	if err != nil {
		return api.IncomingResponse{}, err
	}
	if resolve {
		line := &NewMessage{ChannelID: hook.channelID, Author: HookAuthor(hook.id), Text: parsed.Text, Mentions: named}
		answer, err := s.resolveHookAsk(ctx, hook, *parsed.Key, line)
		if err != nil {
			return api.IncomingResponse{}, err
		}
		s.stampHookUsed(ctx, hook.id)
		s.AfterPublish(ctx, answer.ID, line)
		return answer, nil
	}
	msg := &NewMessage{
		ChannelID: hook.channelID,
		Author:    HookAuthor(hook.id),
		Text:      parsed.Text,
		Ask:       hook.ask,
		Mentions:  named,
		DedupKey:  parsed.Key,
	}

	var answer api.IncomingResponse
	err = s.DB.InTx(ctx, func(tx pgx.Tx) error {
		if parsed.Key != nil {
			// The lock the messages_in_order trigger takes, taken first: the look for an open
			// ask and the insert see the same world. When one is found the transaction has
			// written nothing.
			if err := db.XactLock(ctx, tx, db.MessagesLock); err != nil {
				return fmt.Errorf("take the messages lock: %w", err)
			}
			var open int64
			err := tx.QueryRow(ctx, openHookAskSQL, hook.id, *parsed.Key).Scan(&open)
			if err == nil {
				answer = api.IncomingResponse{ID: open, Duplicate: true}
				return nil
			}
			if !errors.Is(err, pgx.ErrNoRows) {
				return fmt.Errorf("look for the hook's open ask: %w", err)
			}
		}
		id, _, err := s.Publish(ctx, tx, msg, nil, nil, "")
		if err != nil {
			return err
		}
		if id == nil {
			return errors.New("a hook insert wrote nothing")
		}
		answer = api.IncomingResponse{ID: *id}
		return nil
	})
	if err != nil {
		return api.IncomingResponse{}, err
	}
	s.stampHookUsed(ctx, hook.id)
	if !answer.Duplicate {
		// An ask that waits for a person tells them so, as a post by an agent does.
		s.AfterPublish(ctx, answer.ID, msg)
	}
	return answer, nil
}

// errAskRedacted ends resolveHookAsk's transaction when the ask it chose was redacted while it
// waited for the ask's lock: rolling back releases that lock before looking again for an older
// non-redacted ask with the same key.
var errAskRedacted = errors.New("the ask was redacted while waiting for its lock")

// resolveHookAsk writes line, the text of a post with resolve: a plain message, never an ask,
// under the newest non-redacted ask of the hook with that key. When that ask is still open,
// waits for no person, and has no live claim (unclaimed or expired), the line closes it as its
// outcome: the claim is then done and names the hook, and no agent (resolveClaimSQL). An ask
// that is closed already, held by a live claim, or waits for a person only gets the line; with no
// such ask the line stands alone.
//
// It takes the ask's lock first, as Claim, Done and a person's ack do, so none of them crosses
// it, and the insert takes the writers' lock last, as in Done. Call AfterPublish once it returns.
func (s *Service) resolveHookAsk(ctx context.Context, hook liveHook, key string, line *NewMessage) (api.IncomingResponse, error) {
	var answer api.IncomingResponse
	for {
		var found int64
		err := s.DB.Pool.QueryRow(ctx, newestHookAskSQL, hook.id, key).Scan(&found)
		hasAsk := err == nil
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return api.IncomingResponse{}, fmt.Errorf("look for the ask a resolve speaks of: %w", err)
		}
		line.ReplyTo = nil
		err = s.DB.InTx(ctx, func(tx pgx.Tx) error {
			closes := false
			if hasAsk {
				under, mayClose, err := lockForResolve(ctx, tx, found)
				if err != nil {
					return err
				}
				if !under {
					return errAskRedacted
				}
				line.ReplyTo = &found
				closes = mayClose
			}
			id, _, err := s.Publish(ctx, tx, line, nil, nil, "")
			if err != nil {
				return err
			}
			if id == nil {
				return errors.New("a hook insert wrote nothing")
			}
			answer = api.IncomingResponse{ID: *id}
			if !closes {
				return nil
			}
			var closed int64
			err = tx.QueryRow(ctx, resolveClaimSQL, found, hook.id, *id).Scan(&closed)
			if errors.Is(err, pgx.ErrNoRows) {
				// A live claim, done or answer is on the ask: the line is written and nothing else.
				return nil
			}
			if err != nil {
				return fmt.Errorf("close ask %d for its hook: %w", found, err)
			}
			answer.Resolved = &found
			return nil
		})
		if errors.Is(err, errAskRedacted) {
			continue
		}
		if err != nil {
			return api.IncomingResponse{}, err
		}
		return answer, nil
	}
}

// lockForResolve locks ask for the rest of tx. under says whether the resolve's line goes under
// it: not when it was redacted since it was found, which the lock now keeps from changing.
// mayClose says whether the resolve may close it: not when it waits for a person, whose ack alone
// closes it, and not when a person acked it. Whether an agent's done or answer is on it is left
// to resolveClaimSQL.
func lockForResolve(ctx context.Context, tx pgx.Tx, ask int64) (under, mayClose bool, err error) {
	waitsForPerson, err := LockAsk(ctx, tx, ask)
	if err != nil {
		return false, false, err
	}
	var redacted bool
	if err := tx.QueryRow(ctx, askRedactedSQL, ask).Scan(&redacted); err != nil {
		return false, false, fmt.Errorf("see whether ask %d was redacted: %w", ask, err)
	}
	if redacted {
		return false, false, nil
	}
	if waitsForPerson {
		return true, false, nil
	}
	person, err := ackedBy(ctx, tx, ask)
	if err != nil {
		return false, false, err
	}
	return true, person == nil, nil
}

// stampHookUsed runs outside the insert's transaction, which must stay short. A failure only
// goes to the log.
func (s *Service) stampHookUsed(ctx context.Context, hookID int64) {
	if _, err := s.DB.Pool.Exec(ctx, stampHookSQL, hookID); err != nil {
		s.Log.Warn("could not stamp the hook as used", "error", err.Error())
	}
}
