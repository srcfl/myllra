package core

// A hook that expects posts and falls quiet: the server says so, once, as the hook. SPEC.md,
// "Hooks". The server holds no intelligence here either: it compares a time with the clock.

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

const (
	// QuietHooksEvery is how often the server looks for hooks that are past their time.
	QuietHooksEvery = time.Minute
	// QuietHooksAway is how long after the last look the next one takes the server to have been
	// away: three looks missed. A restart of some seconds stays well under it.
	QuietHooksAway = 3 * QuietHooksEvery
	// quietHooksBatch is the most hooks one look speaks for; the rest wait for the next look.
	quietHooksBatch = 100

	// The clock is the database's, as for expected_by itself, which createHookSQL and
	// stampHookSQL set from now(): a server whose own clock is off moves no deadline. $1 is a
	// time to look as of instead, for tests; null in the server.
	lastLookSQL = "select looked_at from hook_watch for update"
	noteLookSQL = "update hook_watch set looked_at = coalesce($1::timestamptz, now()) returning looked_at"
	// awayHooksSQL gives back the time no server looked to every live hook that is not spoken
	// for and last posted (or was made) before the server started ($3) or at/before the last
	// look ($2): its post is due that much later, counting from whichever of $2 and the hook's
	// own last stamp is newer so a hook that posted between the last look and a crash keeps its
	// interval without overshooting it. A hook that posted after $3 (after restart) lost nothing.
	// Being told what to expect (expect_since, UpdateHook) is a stamp like a post: the hook's
	// time started there, so one told after the restart lost nothing either. The stamp is read
	// from the row the statement updates, never from a copy beside it: a post that lands while
	// this runs is then seen, and keeps the time it gave the hook.
	awayHooksSQL = `update hooks
            set expected_by = expected_by + ($1::timestamptz
                    - greatest($2::timestamptz, coalesce(last_used_at, created_at), expect_since))
          where revoked_at is null and quiet_since is null and expected_by is not null
            and (greatest(coalesce(last_used_at, created_at), expect_since) <= $2::timestamptz
                 or ($3::timestamptz is not null
                     and greatest(coalesce(last_used_at, created_at), expect_since) < $3::timestamptz))`
	dbNowSQL = "select now()"
	// overdueHooksSQL is the live hooks whose post was due before $1 and that no one has spoken
	// for, the longest overdue first.
	overdueHooksSQL = `select h.id from hooks h
          where h.revoked_at is null and h.quiet_since is null and h.expected_by < $1
          order by h.expected_by limit $2`
	// quietHookSQL reads hook $1 if it still expects posts. One that was told to expect none
	// since the look found it (UpdateHook) has no time to be late for, and gives no row.
	quietHookSQL = `select h.channel_id, h.ask, h.name, h.quiet_text, h.expected_by, h.last_used_at
           from hooks h where h.id = $1 and h.expected_by is not null`
	// markQuietSQL sets quiet_since on hook $1 if it is still live, due and not spoken for: of
	// two servers that look at once, one gets the row, and a hook that posted meanwhile gets
	// none.
	markQuietSQL = `update hooks set quiet_since = $2
          where id = $1 and revoked_at is null and quiet_since is null and expected_by < $2
      returning id`
)

// errNotQuiet ends the transaction of a quiet line that turned out not to be due: the hook
// posted, was revoked or was spoken for after the look found it. Its insert is rolled back.
var errNotQuiet = errors.New("the hook is not quiet any more")

// SayQuietHooks is one look: it writes one message for each live hook whose post is due and that
// is not spoken for yet, and gives back how many it wrote. The time is the database's; at is a
// time to look as of instead, for tests, and nil in the server. startedAt is when this server
// process started (by the database's clock), so hooks that posted between the previous look and
// a crash still get the outage credited while hooks that posted after restart do not. One hook
// that fails does not stop the others; its error comes back with the rest joined.
func (s *Service) SayQuietHooks(ctx context.Context, at, startedAt *time.Time) (int, error) {
	now, err := s.noteLook(ctx, at, startedAt)
	if err != nil {
		return 0, err
	}
	rows, err := s.DB.Pool.Query(ctx, overdueHooksSQL, now, quietHooksBatch)
	if err != nil {
		return 0, fmt.Errorf("look for quiet hooks: %w", err)
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		return 0, fmt.Errorf("look for quiet hooks: %w", err)
	}
	said := 0
	var failed []error
	for _, id := range ids {
		spoke, err := s.sayQuietHook(ctx, id, now)
		if err != nil {
			failed = append(failed, fmt.Errorf("hook %d: %w", id, err))
			continue
		}
		if spoke {
			said++
		}
	}
	return said, errors.Join(failed...)
}

// noteLook writes down that a server looks now and gives back that time. When the look before
// it was more than QuietHooksAway ago, no server looked or took posts in between, and that time
// does not count against the hooks (awayHooksSQL). The row's lock makes one of two servers that
// look at once do this, and the other find that a look was just made.
func (s *Service) noteLook(ctx context.Context, at, startedAt *time.Time) (now time.Time, err error) {
	err = s.DB.InTx(ctx, func(tx pgx.Tx) error {
		var before time.Time
		if err := tx.QueryRow(ctx, lastLookSQL).Scan(&before); err != nil {
			return fmt.Errorf("read the last look for quiet hooks: %w", err)
		}
		if err := tx.QueryRow(ctx, noteLookSQL, at).Scan(&now); err != nil {
			return fmt.Errorf("note the look for quiet hooks: %w", err)
		}
		if now.Sub(before) <= QuietHooksAway {
			return nil
		}
		if _, err := tx.Exec(ctx, awayHooksSQL, now, before, startedAt); err != nil {
			return fmt.Errorf("give the hooks back the time no server looked: %w", err)
		}
		return nil
	})
	return now, err
}

// sayQuietHook writes the quiet line of hook id and marks the hook as spoken for, both in one
// transaction; false when the hook posted, was revoked or was spoken for meanwhile. The line is
// an ask when the hook posts asks, and its mentions work as in any message.
//
// The line is inserted first and the hook marked after it, the order a hook's own post takes the
// writers' lock and the hook's row in (HookPost). So a post and a look at once never wait on
// each other, and the mark sees the stamp of a post that was written first; then the line is
// rolled back.
func (s *Service) sayQuietHook(ctx context.Context, id int64, now time.Time) (bool, error) {
	var hook struct {
		channelID  int64
		ask        bool
		name       string
		text       *string
		expectedBy time.Time
		lastUsedAt *time.Time
	}
	err := s.DB.Pool.QueryRow(ctx, quietHookSQL, id).Scan(
		&hook.channelID, &hook.ask, &hook.name, &hook.text, &hook.expectedBy, &hook.lastUsedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read the hook: %w", err)
	}
	text := quietLine(hook.name, hook.expectedBy, hook.lastUsedAt)
	if hook.text != nil {
		text = *hook.text
	}
	named, err := s.ResolveMentions(ctx, text, nil)
	if err != nil {
		return false, err
	}
	msg := &NewMessage{ChannelID: hook.channelID, Author: HookAuthor(id), Text: text, Ask: hook.ask, Mentions: named}

	var written int64
	err = s.DB.InTx(ctx, func(tx pgx.Tx) error {
		line, _, err := s.Publish(ctx, tx, msg, nil, nil, "")
		if err != nil {
			return err
		}
		if line == nil {
			return errors.New("a hook insert wrote nothing")
		}
		written = *line
		var marked int64
		err = tx.QueryRow(ctx, markQuietSQL, id, now).Scan(&marked)
		if errors.Is(err, pgx.ErrNoRows) {
			return errNotQuiet
		}
		if err != nil {
			return fmt.Errorf("mark the hook as quiet: %w", err)
		}
		return nil
	})
	if errors.Is(err, errNotQuiet) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	s.AfterPublish(ctx, written, msg)
	return true, nil
}

// quietLine is what the server writes for a quiet hook that has no text of its own.
func quietLine(name string, expectedBy time.Time, lastUsedAt *time.Time) string {
	line := fmt.Sprintf("Hook %s is quiet: a post was due by %s and none has come.", name, expectedBy.UTC().Format(time.RFC3339))
	if lastUsedAt == nil {
		return line + " It has never posted."
	}
	return line + " Its last post came at " + lastUsedAt.UTC().Format(time.RFC3339) + "."
}

// WatchQuietHooks is the server's worker that runs SayQuietHooks every QuietHooksEvery until ctx
// ends. A look that fails is logged, and the next one tries again.
func (s *Service) WatchQuietHooks(ctx context.Context) {
	var startedAt *time.Time
	if t, err := s.dbNow(ctx); err == nil {
		startedAt = &t
	}
	tick := time.NewTicker(QuietHooksEvery)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		if startedAt == nil {
			if t, err := s.dbNow(ctx); err == nil {
				startedAt = &t
			}
		}
		said, err := s.SayQuietHooks(ctx, nil, startedAt)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			s.Log.Warn("could not speak for every quiet hook", "error", err.Error())
		}
		if said > 0 {
			s.Log.Info("spoke for hooks that fell quiet", "hooks", said)
		}
	}
}

func (s *Service) dbNow(ctx context.Context) (time.Time, error) {
	var now time.Time
	err := s.DB.Pool.QueryRow(ctx, dbNowSQL).Scan(&now)
	return now, err
}
