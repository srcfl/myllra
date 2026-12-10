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
	stampHookSQL = "update hooks set last_used_at = now() where id = $1"
)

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
// queryKey is the key query parameter. The transport answers 201, or 200 for a duplicate: a post
// with a key while an ask from this hook with that key is still open writes nothing and answers
// with that ask.
func (s *Service) HookPost(ctx context.Context, token string, queryKey *string, body []byte) (api.IncomingResponse, error) {
	hash := tokens.Hash(token)
	var hook struct {
		id, channelID int64
		ask           bool
	}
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
	named, err := s.ResolveMentions(ctx, parsed.Text, nil)
	if err != nil {
		return api.IncomingResponse{}, err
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

// stampHookUsed runs outside the insert's transaction, which must stay short. A failure only
// goes to the log.
func (s *Service) stampHookUsed(ctx context.Context, hookID int64) {
	if _, err := s.DB.Pool.Exec(ctx, stampHookSQL, hookID); err != nil {
		s.Log.Warn("could not stamp the hook as used", "error", err.Error())
	}
}
