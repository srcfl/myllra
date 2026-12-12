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
	// createHookSQL: $6 is expect_every in seconds and $7 the quiet text, both null for a hook
	// that expects no posts; then expected_by is null too.
	createHookSQL = `insert into hooks (channel_id, name, token_hash, ask, created_by,
                            expect_every_secs, expected_by, quiet_text)
         values ($1, $2, $3, $4, $5, $6::integer, now() + $6::integer * interval '1 second', $7)
         returning id, created_at, expected_by`
	listHooksSQL = `select h.id, h.name, h.ask, a.handle as created_by, h.created_at, h.last_used_at,
                h.expect_every_secs, h.expected_by, h.quiet_since, h.quiet_text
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
	// changeableHookSQL is what changing live hook $1 needs to know, as revocableHookSQL for
	// revoking it, and whether it expects posts now. It holds the hook's row until the change is
	// written, so that two changes at once see each other. No key changes, so the lock is the
	// kind that lets a post to the hook go on: writing a message only needs the hook to stay.
	changeableHookSQL = `select agent_can_see_channel($3, $2, c.id, c.kind, c.owner_id, c.restricted) as visible,
                (a.owner_id = $2) as same_owner,
                (h.expect_every_secs is not null) as expects
           from hooks h
           join channels c on c.id = h.channel_id
           join agents a on a.id = h.created_by
          where h.id = $1 and h.revoked_at is null
            for no key update of h`
	// changeHookSQL writes what hook $1 expects from now on. $2 is expect_every in seconds: null
	// leaves the interval as it is, 0 takes it away with all that hangs on it, and any other
	// value starts the hook's time now, as making it did. A silence the server has spoken for
	// stays spoken for: only the hook's own post ends it. $3 says whether a quiet text was sent
	// and $4 is that text, empty to take it away.
	changeHookSQL = `update hooks
            set expect_every_secs = case when $2::integer is null then expect_every_secs else nullif($2::integer, 0) end,
                expected_by = case when $2::integer is null then expected_by
                                   when $2::integer = 0 then null
                                   else now() + $2::integer * interval '1 second' end,
                expect_since = case when $2::integer is null then expect_since
                                    when $2::integer = 0 then null
                                    else now() end,
                quiet_since = case when $2::integer = 0 then null else quiet_since end,
                quiet_text = case when $2::integer = 0 then null
                                  when $3::boolean then nullif($4::text, '')
                                  else quiet_text end
          where id = $1`
	hookInfoSQL = `select h.id, c.name, h.name, h.ask, a.handle, h.created_at, h.last_used_at,
                h.expect_every_secs, h.expected_by, h.quiet_since, h.quiet_text
           from hooks h
           join channels c on c.id = h.channel_id
           join agents a on a.id = h.created_by
          where h.id = $1`
	liveHookSQL = `select id, channel_id, ask, expect_every_secs is not null
                    from hooks where token_hash = $1 and revoked_at is null`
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
	// stampHookSQL marks hook $1 as used now. For a hook that expects posts, the next is due
	// within $2 seconds, or within its own interval when $2 is null, and its silence is over.
	stampHookSQL = `update hooks
            set last_used_at = now(),
                expected_by = case when expect_every_secs is not null
                                   then now() + coalesce($2::integer, expect_every_secs) * interval '1 second' end,
                quiet_since = null
          where id = $1`
	liveHookIDSQL = "select id from hooks where token_hash = $1 and revoked_at is null"
)

// liveHook is the hook a post came to.
type liveHook struct {
	id, channelID int64
	ask           bool
	// expects is true for a hook made with expect_every: its stamp moves expected_by and
	// ends its silence, so it is part of the post and not a note beside it.
	expects bool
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
	if err := rules.HookSeconds(req.ExpectEvery, "expect_every"); err != nil {
		return api.HookResponse{}, err
	}
	if req.QuietText != nil {
		if req.ExpectEvery == nil {
			return api.HookResponse{}, apierr.Invalid("quiet_text is what the hook says when a post is late; send expect_every with it.")
		}
		// It is posted as the hook one day, so it follows the rules for a post now.
		if err := rules.Text(*req.QuietText); err != nil {
			return api.HookResponse{}, err
		}
		if err := RefuseSecrets(*req.QuietText); err != nil {
			return api.HookResponse{}, err
		}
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
	var expectedBy *time.Time
	err = s.DB.Pool.QueryRow(ctx, createHookSQL, ch.ID, req.Name, token.Hash[:], ask, c.AgentID,
		req.ExpectEvery, req.QuietText).Scan(&id, &createdAt, &expectedBy)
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
		ID:          id,
		Channel:     ch.Name,
		Name:        req.Name,
		Ask:         ask,
		CreatedBy:   c.Handle,
		CreatedAt:   createdAt.UTC(),
		ExpectEvery: req.ExpectEvery,
		ExpectedBy:  timeInUTC(expectedBy),
		QuietText:   req.QuietText,
		URL:         &url,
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
		err := row.Scan(&h.ID, &h.Name, &h.Ask, &h.CreatedBy, &h.CreatedAt, &h.LastUsedAt,
			&h.ExpectEvery, &h.ExpectedBy, &h.QuietSince, &h.QuietText)
		h.CreatedAt = h.CreatedAt.UTC()
		if h.LastUsedAt != nil {
			used := h.LastUsedAt.UTC()
			h.LastUsedAt = &used
		}
		h.ExpectedBy, h.QuietSince = timeInUTC(h.ExpectedBy), timeInUTC(h.QuietSince)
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

// UpdateHook is PATCH /api/v1/hooks/{id}: what a live hook expects from now on, with the address
// it has. Who may revoke a hook may change it, and a hook that is revoked, unknown or in a channel
// the caller does not see is 404. The answer is the hook as it stands, without its address.
func (s *Service) UpdateHook(ctx context.Context, c *Caller, id int64, req api.UpdateHookRequest) (api.HookResponse, error) {
	if err := c.RequireScope("hooks"); err != nil {
		return api.HookResponse{}, err
	}
	if req.ExpectEvery == nil && req.QuietText == nil {
		return api.HookResponse{}, apierr.Invalid("Nothing to change; send expect_every, quiet_text or both.")
	}
	takesAway := req.ExpectEvery != nil && *req.ExpectEvery == 0
	if !takesAway {
		if err := rules.HookSeconds(req.ExpectEvery, "expect_every"); err != nil {
			return api.HookResponse{}, err
		}
	}
	if req.QuietText != nil && *req.QuietText != "" {
		// It is posted as the hook one day, so it follows the rules for a post now.
		if err := rules.Text(*req.QuietText); err != nil {
			return api.HookResponse{}, err
		}
		if err := RefuseSecrets(*req.QuietText); err != nil {
			return api.HookResponse{}, err
		}
	}
	if err := limitHit(s.rateLimits().HookCreates, c.AgentID); err != nil {
		return api.HookResponse{}, err
	}
	var hook api.HookInfo
	err := s.DB.InTx(ctx, func(tx pgx.Tx) error {
		var visible, sameOwner, expects bool
		err := tx.QueryRow(ctx, changeableHookSQL, id, c.OwnerID, c.AgentID).Scan(&visible, &sameOwner, &expects)
		if errors.Is(err, pgx.ErrNoRows) || (err == nil && !visible) {
			return apierr.NotFound(fmt.Sprintf("No live hook %d that you can see.", id))
		}
		if err != nil {
			return fmt.Errorf("find hook %d: %w", id, err)
		}
		if !sameOwner {
			return apierr.Forbidden("Only an agent of the person whose agent made this hook may change it.")
		}
		if req.QuietText != nil && (takesAway || (req.ExpectEvery == nil && !expects)) {
			return apierr.Invalid("quiet_text is what the hook says when a post is late; it needs a hook that expects posts, so send expect_every with it.")
		}
		var text string
		if req.QuietText != nil {
			text = *req.QuietText
		}
		if _, err := tx.Exec(ctx, changeHookSQL, id, req.ExpectEvery, req.QuietText != nil, text); err != nil {
			return fmt.Errorf("change hook %d: %w", id, err)
		}
		err = tx.QueryRow(ctx, hookInfoSQL, id).Scan(&hook.ID, &hook.Channel, &hook.Name, &hook.Ask, &hook.CreatedBy,
			&hook.CreatedAt, &hook.LastUsedAt, &hook.ExpectEvery, &hook.ExpectedBy, &hook.QuietSince, &hook.QuietText)
		if err != nil {
			return fmt.Errorf("read hook %d back: %w", id, err)
		}
		return nil
	})
	if err != nil {
		return api.HookResponse{}, err
	}
	hook.CreatedAt = hook.CreatedAt.UTC()
	hook.LastUsedAt, hook.ExpectedBy, hook.QuietSince = timeInUTC(hook.LastUsedAt), timeInUTC(hook.ExpectedBy), timeInUTC(hook.QuietSince)
	return api.HookResponse{Hook: hook}, nil
}

// HookPost is POST /in/{token}: one message from the hook, written through the publish pipeline.
// queryKey and queryResolve are the key and resolve query parameters. The transport answers 201,
// or 200 for a duplicate: a post with a key while an ask from this hook with that key is still
// open writes nothing and answers with that ask. A post with resolve says the alarm with its key
// is over (resolveHookAsk).
func (s *Service) HookPost(ctx context.Context, token string, queryKey *string, queryResolve bool, body []byte) (api.IncomingResponse, error) {
	hash := tokens.Hash(token)
	var hook liveHook
	err := s.DB.Pool.QueryRow(ctx, liveHookSQL, hash[:]).Scan(&hook.id, &hook.channelID, &hook.ask, &hook.expects)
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
		s.stampHookUsed(ctx, hook)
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
	write := func(tx pgx.Tx) error {
		if parsed.Key != nil {
			// The lock the messages_in_order trigger takes, taken first: the look for an open
			// ask and the insert see the same world. When one is found the transaction has
			// written no message.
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
	}
	err = s.DB.InTx(ctx, func(tx pgx.Tx) error {
		if err := write(tx); err != nil {
			return err
		}
		return stampExpecting(ctx, tx, hook)
	})
	if err != nil {
		return api.IncomingResponse{}, err
	}
	s.stampHookUsed(ctx, hook)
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
// it, and the insert takes the writers' lock after it, as in Done. The row of a hook that expects
// posts comes last (stampExpecting). Call AfterPublish once it returns.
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
		write := func(tx pgx.Tx) error {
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
		}
		err = s.DB.InTx(ctx, func(tx pgx.Tx) error {
			if err := write(tx); err != nil {
				return err
			}
			return stampExpecting(ctx, tx, hook)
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

// stampExpecting stamps a hook that expects posts in tx, so the stamp commits with the post, a
// duplicate or a resolve too; it does nothing for another hook. The server's look for quiet hooks
// takes the same two locks in the same order (the writers' lock at its insert, then the hook's
// row), so it either sees this post's stamp and says nothing, or has spoken before the post was
// written. And a stamp that fails fails the post, instead of leaving the hook marked quiet with
// only a line in the log. Call it last in tx, after the insert.
func stampExpecting(ctx context.Context, tx pgx.Tx, hook liveHook) error {
	if !hook.expects {
		return nil
	}
	if _, err := tx.Exec(ctx, stampHookSQL, hook.id, nil); err != nil {
		return fmt.Errorf("stamp hook %d: %w", hook.id, err)
	}
	return nil
}

// stampHookUsed marks a hook that expects no posts as used: only last_used_at, which nothing
// depends on. It runs outside the insert's transaction, which must stay short, and a failure
// only goes to the log. A hook that expects posts was stamped with its post (stampExpecting).
func (s *Service) stampHookUsed(ctx context.Context, hook liveHook) {
	if hook.expects {
		return
	}
	if _, err := s.DB.Pool.Exec(ctx, stampHookSQL, hook.id, nil); err != nil {
		s.Log.Warn("could not stamp the hook as used", "error", err.Error())
	}
}

// HookPulse is POST /in/{token}?pulse=true: the hook says it is alive and writes nothing. It
// counts as a post in every other way: the hook is used now, its next post is due within its
// interval, or within next seconds when the pulse names a time, and its silence is over. A hook
// that expects no posts takes a pulse too; next then changes nothing. next is the query parameter
// as it came, read only here: a post that is no pulse may send anything under that name.
func (s *Service) HookPulse(ctx context.Context, token string, next *string) error {
	hash := tokens.Hash(token)
	var id int64
	err := s.DB.Pool.QueryRow(ctx, liveHookIDSQL, hash[:]).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return apierr.NotFound("No live hook has this address; ask its owner for the current one.")
	}
	if err != nil {
		return fmt.Errorf("find hook: %w", err)
	}
	if err := limitHit(s.rateLimits().HookPosts, id); err != nil {
		return err
	}
	seconds, err := rules.HookNext(next)
	if err != nil {
		return err
	}
	// The stamp is all a pulse does, so its failure is the caller's.
	if _, err := s.DB.Pool.Exec(ctx, stampHookSQL, id, seconds); err != nil {
		return fmt.Errorf("stamp hook %d: %w", id, err)
	}
	return nil
}
