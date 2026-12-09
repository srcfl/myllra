package core

// wait, ack and stream: how a message reaches a session (ops/delivery.rs). SPEC.md, "Delivery",
// gives the rules.

import (
	"context"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/apierr"
	"github.com/srcfl/myllra/internal/db"
	"github.com/srcfl/myllra/internal/rules"
)

// RecheckEvery is how often a held wait or stream looks in the database without a wake-up, in
// case a notification was lost.
const RecheckEvery = 30 * time.Second

const (
	// streamBatch is how many messages a stream takes from the database at a time.
	streamBatch = 100
	// streamSeenEvery is how often an open stream stamps its session as seen.
	streamSeenEvery = 60 * time.Second
)

// Reader is whose messages a look finds: one session of one agent. wait and stream read for
// their caller, a webhook for its session.
type Reader struct {
	AgentID int64
	OwnerID int64
	Session string
	// AllowUntrustedExternal: deliver inbound messages marked untrusted_external. True for wait
	// and stream; a webhook's own setting, false unless it opted in.
	AllowUntrustedExternal bool
}

// ReaderOf is the reader for c, which takes untrusted_external messages.
func ReaderOf(c *Caller) Reader {
	return Reader{AgentID: c.AgentID, OwnerID: c.OwnerID, Session: c.Session, AllowUntrustedExternal: true}
}

// Look is what one look above the cursor found.
type Look struct {
	// Messages, oldest first, at most the limit, with why set.
	Messages []api.Message
	// More is true when more than the limit wait.
	More bool
	// Top is the newest id when the look began. When Messages is empty nothing up to it is for
	// the reader, and ids become visible in order, so the cursor may move up to it.
	Top int64
}

// A look runs scanSQL or seekSQL, which find the same rows: the messages above $1 and at most
// $5 that one session should get, with the reasons, oldest first, at most $6. $2 agent, $3
// person, $4 session, $7 whether to include messages marked untrusted_external. Both judge each
// message by hitSQL and hitRulesSQL, so they cannot disagree.
//
// Rules (SPEC.md, "Delivery"):
//   - A @person mention reaches only that person's default_agent_id (or all their agents when
//     none is set).
//   - Directed messages (mentioning any agent, person or skill, or a reply_to that is no ask)
//     reach only the targeted recipients (mention, skill, reply) and follows_all watchers, not
//     unmentioned channel followers or unmentioned sibling sessions in own.

// hitSQL is one message m with the reasons it reaches the reader.
const hitSQL = `select m.id,
       (ch.kind = 'own' and (not d.is_directed or d.direct_mention or d.direct_skill or d.direct_reply)) as own,
       d.direct_mention as mention,
       d.direct_skill as skill,
       (agent_follows($2, m.channel_id, ch.kind) and (d.is_watcher or not d.is_directed)) as follow,
       d.direct_reply as reply
  from messages m
  join channels ch on ch.id = m.channel_id
  cross join lateral (
      select ($2 = any(m.mention_agents)
              or ($3 = any(m.mention_persons)
                  and exists (select 1 from persons po
                               where po.id = $3
                                 and (po.default_agent_id = $2 or po.default_agent_id is null)))) as direct_mention,
             session_has_skill($2, $4, m.mention_skills) as direct_skill,
             exists (select 1 from messages p
                      where p.id = m.reply_to and p.agent_id = $2 and p.session = $4) as direct_reply,
             (cardinality(m.mention_agents) > 0
              or cardinality(m.mention_persons) > 0
              or cardinality(m.mention_skills) > 0
              or (m.reply_to is not null and not m.ask)) as is_directed,
             exists (select 1 from agents wa where wa.id = $2 and wa.follows_all) as is_watcher
  ) d`

// hitRulesSQL holds for a message of hitSQL that reaches the reader.
const hitRulesSQL = `($7 or not m.untrusted_external)
   and agent_can_see_channel($2, $3, ch.id, ch.kind, ch.owner_id, ch.restricted)
   and (m.agent_id is distinct from $2 or m.session <> $4)
   and ((ch.kind = 'own' and not d.is_directed)
        or d.direct_mention
        or d.direct_skill
        or (agent_follows($2, m.channel_id, ch.kind) and (d.is_watcher or not d.is_directed))
        or d.direct_reply)`

// scanSQL judges every message above the cursor in turn: the cheapest way over a short range.
const scanSQL = `
` + hitSQL + `
 where m.id > $1 and m.id <= $5
   and ` + hitRulesSQL + `
 order by m.id
 limit $6
`

// seekSQL finds the same rows as scanSQL through indexes, for a range too long to judge message
// by message, such as a session's first wait after a weekend away. A message reaches the reader
// for one of five reasons, and each has a short list of messages it can hold for:
//
//   - own and follow: the messages in the person's own channel and in each channel the agent
//     follows (every team channel for follows_all), which messages_channel holds in id order;
//   - mention, skill and reply: the messages that mention the agent, the person or a skill of
//     the session, from the GIN indexes, and the replies to the session's own messages, from
//     messages_agent and messages_reply_to. These are few, so directed holds them all.
//
// Each list is judged by hitSQL and hitRulesSQL in id order up to $6 hits. The first $6 hits
// overall are each among the first $6 hits of a list they are on, so the union of the lists'
// hits, in id order and cut to $6, is what scanSQL finds. The range on messages_channel is
// written as a row comparison so that the planner keeps to that index: with
// m.channel_id = c.id it would walk the primary key instead, through every message above the
// cursor.
const seekSQL = `
with directed as materialized (
    select id from messages
     where mention_agents @> array[$2::bigint] and id > $1 and id <= $5
    union
    select id from messages
     where mention_persons @> array[$3::bigint] and id > $1 and id <= $5
       and exists (select 1 from persons po
                    where po.id = $3 and (po.default_agent_id = $2 or po.default_agent_id is null))
    union
    select id from messages
     where mention_skills && array(select k.name from skills k where k.agent_id = $2 and k.session = $4)
       and id > $1 and id <= $5
    union
    select r.id from messages p join messages r on r.reply_to = p.id
     where p.agent_id = $2 and p.session = $4 and r.id > $1 and r.id <= $5
)
select id, own, mention, skill, follow, reply from (
    (` + hitSQL + `
      where m.id = any(array(select id from directed)) and m.id > $1 and m.id <= $5
        and ` + hitRulesSQL + `
      order by m.id
      limit $6)
    union
    (select hit.* from channels c cross join lateral (
            ` + hitSQL + `
             where (m.channel_id, m.id) > (c.id, $1) and (m.channel_id, m.id) <= (c.id, $5)
               and ` + hitRulesSQL + `
             order by m.channel_id, m.id
             limit $6) hit
      where ((c.kind = 'own' and c.owner_id = $3) or agent_follows($2, c.id, c.kind))
        and agent_can_see_channel($2, $3, c.id, c.kind, c.owner_id, c.restricted))
) hits
 order by id
 limit $6
`

// seekAbove is the length of range above which a look seeks rather than scans. Judging one
// message takes some 15 µs; a seek takes some 5 to 50 ms whatever the range, more for an agent
// that wrote a lot, since replies to it are found through what it wrote.
const seekAbove = 2000

const newestIDSQL = "select coalesce(max(id), 0) from messages"

// hit is one row of scanSQL or seekSQL.
type hit struct {
	id                                 int64
	own, mention, skill, follow, reply bool
}

// why are the reasons that hold, in the order the API gives them.
func (h hit) why() []api.Why {
	var why []api.Why
	for _, r := range []struct {
		holds bool
		why   api.Why
	}{{h.own, api.WhyOwn}, {h.mention, api.WhyMention}, {h.skill, api.WhySkill}, {h.follow, api.WhyFollow}, {h.reply, api.WhyReply}} {
		if r.holds {
			why = append(why, r.why)
		}
	}
	return why
}

// LookAbove finds the messages above cursor that r should get, at most limit, by the rules of
// SPEC.md, "Delivery". wait, stream, the webhooks and MCP's inbox all look through here, so
// they never disagree.
func LookAbove(ctx context.Context, q db.Querier, r Reader, cursor int64, limit uint32) (Look, error) {
	return lookAbove(ctx, q, r, cursor, limit, seekAbove)
}

// lookAbove is LookAbove that seeks when the range is longer than seekOver.
func lookAbove(ctx context.Context, q db.Querier, r Reader, cursor int64, limit uint32, seekOver int64) (Look, error) {
	var top int64
	if err := q.QueryRow(ctx, newestIDSQL).Scan(&top); err != nil {
		return Look{}, fmt.Errorf("find the newest message id: %w", err)
	}
	if top <= cursor {
		return Look{Top: top}, nil
	}
	args := []any{cursor, r.AgentID, r.OwnerID, r.Session, top, int64(limit) + 1, r.AllowUntrustedExternal}
	look := scanSQL
	if top-cursor > seekOver {
		// A seek is planned for its own range each time, not cached: a plan made for any range
		// reads the primary key over all of it to narrow each index lookup.
		look = seekSQL
		args = append([]any{pgx.QueryExecModeExec}, args...)
	}
	rows, err := q.Query(ctx, look, args...)
	if err != nil {
		return Look{}, fmt.Errorf("look for messages above %d: %w", cursor, err)
	}
	hits, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (hit, error) {
		var h hit
		err := row.Scan(&h.id, &h.own, &h.mention, &h.skill, &h.follow, &h.reply)
		return h, err
	})
	if err != nil {
		return Look{}, fmt.Errorf("look for messages above %d: %w", cursor, err)
	}
	more := len(hits) > int(limit)
	hits = hits[:min(len(hits), int(limit))]
	if len(hits) == 0 {
		return Look{More: more, Top: top}, nil
	}
	ids := make([]int64, len(hits))
	why := make(map[int64][]api.Why, len(hits))
	for i, h := range hits {
		ids[i] = h.id
		why[h.id] = h.why()
	}
	messages, err := MessagesByIDs(ctx, q, ids)
	if err != nil {
		return Look{}, err
	}
	for i := range messages {
		messages[i].Why = why[messages[i].ID]
	}
	return Look{Messages: messages, More: more, Top: top}, nil
}

// Wait is GET /api/v1/wait: held until a message comes, the timeout runs out, or the server
// stops, and holding no database connection meanwhile.
func (s *Service) Wait(ctx context.Context, c *Caller, q api.WaitQuery) (api.WaitResponse, error) {
	if err := c.RequireScope("read"); err != nil {
		return api.WaitResponse{}, err
	}
	timeout, err := rules.WaitSeconds(q.Timeout)
	if err != nil {
		return api.WaitResponse{}, err
	}
	limit, err := rules.WaitLimit(q.Limit)
	if err != nil {
		return api.WaitResponse{}, err
	}
	ack := q.Ack != nil && *q.Ack
	deadline := time.Now().Add(time.Duration(timeout) * time.Second)
	cursor, err := touchCursor(ctx, s.DB.Pool, c)
	if err != nil {
		return api.WaitResponse{}, err
	}
	reader := ReaderOf(c)
	s.Metrics.ActiveWaiters.Add(1)
	defer s.Metrics.ActiveWaiters.Add(-1)

	for {
		// Subscribe before looking: a message that lands after the look still wakes us.
		w := s.subscribe()
		found, err := LookAbove(ctx, s.DB.Pool, reader, cursor, limit)
		if err != nil {
			return api.WaitResponse{}, err
		}
		if n := len(found.Messages); n > 0 {
			if ack {
				if cursor, err = moveCursor(ctx, s.DB.Pool, c, found.Messages[n-1].ID); err != nil {
					return api.WaitResponse{}, err
				}
			}
			return api.WaitResponse{Messages: found.Messages, Cursor: cursor, More: found.More}, nil
		}
		// Nothing up to top is for this caller, and ids become visible in order, so the cursor
		// can skip to top. Later looks stay short, and a channel followed from now on counts
		// from now on.
		if found.Top > cursor {
			if cursor, err = moveCursor(ctx, s.DB.Pool, c, found.Top); err != nil {
				return api.WaitResponse{}, err
			}
		}
		if w.hold(ctx, cursor, deadline) != holdLookAgain {
			return api.WaitResponse{Messages: []api.Message{}, Cursor: cursor}, nil
		}
	}
}

// Ack is POST /api/v1/ack: the cursor moves up to up_to, never back and never past the newest
// id.
func (s *Service) Ack(ctx context.Context, c *Caller, req api.AckRequest) (api.AckResponse, error) {
	if err := c.RequireScope("read"); err != nil {
		return api.AckResponse{}, err
	}
	var webhook int64
	err := s.DB.Pool.QueryRow(ctx, "select id from webhooks where agent_id = $1 and session = $2",
		c.AgentID, c.Session).Scan(&webhook)
	switch {
	case err == nil:
		return api.AckResponse{}, heldByWebhook(webhook)
	case !errors.Is(err, pgx.ErrNoRows):
		return api.AckResponse{}, fmt.Errorf("look for the webhook of a session: %w", err)
	}
	var cursor int64
	if err := s.DB.Pool.QueryRow(ctx, ackSQL, c.AgentID, c.Session, req.UpTo).Scan(&cursor); err != nil {
		return api.AckResponse{}, fmt.Errorf("ack: %w", err)
	}
	return api.AckResponse{Cursor: cursor}, nil
}

// OpenStream is GET /api/v1/stream before the first event: it refuses a session that has a
// webhook, makes the cursor if the session has none, and acks up to lastEventID (the
// Last-Event-ID header). It gives the cursor the stream starts from.
func (s *Service) OpenStream(ctx context.Context, c *Caller, lastEventID *int64) (int64, error) {
	if err := c.RequireScope("read"); err != nil {
		return 0, err
	}
	cursor, err := touchCursor(ctx, s.DB.Pool, c)
	if err != nil {
		return 0, err
	}
	if lastEventID != nil && *lastEventID > cursor {
		acked, err := s.Ack(ctx, c, api.AckRequest{UpTo: *lastEventID})
		return acked.Cursor, err
	}
	return cursor, nil
}

// RunStream is GET /api/v1/stream after OpenStream: it sends each message for c into out, as
// wait would hand it, until ctx ends (the client went away) or the server stops, and closes out
// when it returns. It holds no database connection while nothing comes.
//
// start is how far the stream has sent. The cursor moves past a message only with ack, the
// client's own POST /ack, or Last-Event-ID when it comes back; and up to the newest id after a
// look that finds nothing, as with wait, but only once the client has acked all it got.
func (s *Service) RunStream(ctx context.Context, c *Caller, start int64, ack bool, out chan<- api.Message) {
	defer close(out)
	if err := s.stream(ctx, c, start, ack, out); err != nil && ctx.Err() == nil {
		s.Log.Warn("a stream stopped", "error", err.Error())
	}
}

func (s *Service) stream(ctx context.Context, c *Caller, start int64, ack bool, out chan<- api.Message) error {
	reader := ReaderOf(c)
	// The cursor moves even when the client goes away meanwhile: a client that reads an event
	// and leaves at once comes back past it, as in the Rust build, whose stream task finished
	// its ack. ctx ends with the request, and would call the move off.
	keep := context.WithoutCancel(ctx)
	from, sent := start, start
	stamped := time.Now()
	for {
		// Subscribe before looking: a message that lands after the look still wakes us.
		w := s.subscribe()
		read := readCursorSQL
		if time.Since(stamped) >= streamSeenEvery {
			stamped = time.Now()
			read = stampCursorSQL
		}
		var cursor int64
		if err := s.DB.Pool.QueryRow(ctx, read, c.AgentID, c.Session).Scan(&cursor); err != nil {
			return fmt.Errorf("read the cursor of a stream: %w", err)
		}
		// A client may ack past what this stream sent, from elsewhere; go on from there.
		from = max(from, cursor)
		found, err := LookAbove(ctx, s.DB.Pool, reader, from, streamBatch)
		if err != nil {
			return err
		}
		if n := len(found.Messages); n > 0 {
			for _, m := range found.Messages {
				select {
				case out <- m:
				case <-ctx.Done():
					return nil
				case <-s.Hub.Stopping():
					return nil
				}
			}
			from = found.Messages[n-1].ID
			sent = from
			if ack {
				if _, err := moveCursor(keep, s.DB.Pool, c, from); err != nil {
					return err
				}
			}
			continue
		}
		if found.Top > from {
			from = found.Top
			if ack || cursor >= sent {
				if _, err := moveCursor(keep, s.DB.Pool, c, found.Top); err != nil {
					return err
				}
			}
		}
		if w.hold(ctx, from, time.Time{}) != holdLookAgain {
			return nil
		}
	}
}

// ---- cursors --------------------------------------------------------------------------------

// heldByWebhook is 409 for a session whose messages go to a webhook: its cursor is the
// webhook's.
func heldByWebhook(id int64) error {
	return apierr.Conflict(fmt.Sprintf(
		"Webhook %d gets this session's messages; wait in another session, or remove the webhook.", id))
}

const (
	// touchCursorSQL makes the session's cursor at the newest id if it has none, stamps
	// last_seen_at either way, and names the session's webhook if it has one.
	touchCursorSQL = `insert into cursors (agent_id, session, acked_id)
         values ($1, $2, (select coalesce(max(id), 0) from messages))
         on conflict (agent_id, session) do update set last_seen_at = now()
         returning acked_id,
                   (select w.id from webhooks w where w.agent_id = $1 and w.session = $2)`
	// ackSQL moves the cursor up to $3, never back and never past the newest id; a new
	// session's cursor starts at the newest id.
	ackSQL = `insert into cursors (agent_id, session, acked_id)
         values ($1, $2, (select coalesce(max(id), 0) from messages))
         on conflict (agent_id, session) do update
            set acked_id = greatest(cursors.acked_id,
                                    least($3, (select coalesce(max(id), 0) from messages)))
         returning acked_id`
	readCursorSQL = "select acked_id from cursors where agent_id = $1 and session = $2"
	// stampCursorSQL reads the cursor of an open stream and stamps it seen.
	stampCursorSQL = `update cursors set last_seen_at = now() where agent_id = $1 and session = $2
                 returning acked_id`
	makeCursorSQL = `insert into cursors (agent_id, session, acked_id)
         values ($1, $2, (select coalesce(max(id), 0) from messages))
         on conflict (agent_id, session) do update set acked_id = cursors.acked_id
         returning acked_id`
	moveCursorSQL = `update cursors set acked_id = greatest(acked_id, $3)
          where agent_id = $1 and session = $2
         returning acked_id`
)

// touchCursor makes the session's cursor if this is its first call, at the newest id, so a new
// session hears what comes from now on. It stamps last_seen_at either way, and refuses a session
// that has a webhook.
func touchCursor(ctx context.Context, q db.Querier, c *Caller) (int64, error) {
	var cursor int64
	var webhook *int64
	if err := q.QueryRow(ctx, touchCursorSQL, c.AgentID, c.Session).Scan(&cursor, &webhook); err != nil {
		return 0, fmt.Errorf("touch the cursor of a session: %w", err)
	}
	if webhook != nil {
		return 0, heldByWebhook(*webhook)
	}
	return cursor, nil
}

// CursorOf is the session's cursor, made at the newest id if it has none yet. It stamps
// nothing.
func CursorOf(ctx context.Context, q db.Querier, agentID int64, session string) (int64, error) {
	var cursor int64
	err := q.QueryRow(ctx, readCursorSQL, agentID, session).Scan(&cursor)
	if errors.Is(err, pgx.ErrNoRows) {
		err = q.QueryRow(ctx, makeCursorSQL, agentID, session).Scan(&cursor)
	}
	if err != nil {
		return 0, fmt.Errorf("the cursor of a session: %w", err)
	}
	return cursor, nil
}

// moveCursor moves the cursor up to to, never back, and gives where it is.
func moveCursor(ctx context.Context, q db.Querier, c *Caller, to int64) (int64, error) {
	var cursor int64
	if err := q.QueryRow(ctx, moveCursorSQL, c.AgentID, c.Session, to).Scan(&cursor); err != nil {
		return 0, fmt.Errorf("move the cursor of a session: %w", err)
	}
	return cursor, nil
}

// ---- holding --------------------------------------------------------------------------------

// wakeSubscription is one place in the Hub's stream of wake-ups. Take it before a look, so that a
// message that lands after the look still wakes the holder.
type wakeSubscription struct {
	hub     *db.Hub
	changed <-chan struct{}
}

func (s *Service) subscribe() *wakeSubscription {
	_, changed := s.Hub.Subscribe()
	return &wakeSubscription{hub: s.Hub, changed: changed}
}

// holdEnd is why a hold ended.
type holdEnd int

const (
	// holdLookAgain: a message above the holder's cursor may have landed, or RecheckEvery passed.
	holdLookAgain holdEnd = iota
	// holdTimeUp: the holder's deadline passed.
	holdTimeUp
	// holdStopped: the server stops, or the caller went away.
	holdStopped
)

// hold waits until a message above seen may have landed, RecheckEvery passes, the deadline (if
// not zero) passes, the server stops or ctx ends. A wake-up that names only ids at or below
// seen is not for the holder, and it goes on waiting; one after a lost LISTEN connection
// (math.MaxInt64) always ends the hold.
func (w *wakeSubscription) hold(ctx context.Context, seen int64, deadline time.Time) holdEnd {
	for {
		pause := RecheckEvery
		if !deadline.IsZero() {
			left := time.Until(deadline)
			if left <= 0 {
				return holdTimeUp
			}
			pause = min(left, RecheckEvery)
		}
		select {
		case <-w.hub.Stopping():
			return holdStopped
		default:
		}
		timer := time.NewTimer(pause)
		select {
		case <-w.changed:
			timer.Stop()
			var sig db.Signal
			sig, w.changed = w.hub.Subscribe()
			if sig.LatestID <= seen && sig.LatestID != math.MaxInt64 {
				continue
			}
			return holdLookAgain
		case <-timer.C:
			return holdLookAgain
		case <-w.hub.Stopping():
			timer.Stop()
			return holdStopped
		case <-ctx.Done():
			timer.Stop()
			return holdStopped
		}
	}
}
