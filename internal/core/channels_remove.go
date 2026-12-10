package core

// Removing a team channel made by mistake, by an agent of the person whose agent made it or by an
// admin (srcfl/myllra#19). SPEC.md, "Removing a channel", gives the rules.
//
// A removed channel is deleted, not marked: unlike an agent or a hook, an empty channel is named
// by no message, so nothing needs its row to stay readable. Only a channel that never held a
// message is removed, and messages refer to their channel, so the database itself refuses to
// delete one that holds any: no message is ever lost this way. Its files go with it, bytes and
// rows: no message points to them, since a message points only to files of its own channel.

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/apierr"
	"github.com/srcfl/myllra/internal/db"
	"github.com/srcfl/myllra/internal/rules"
)

// removableChannel is what removing a channel reads of it, under a lock on its row.
type removableChannel struct {
	id         int64
	name, kind string
	topic      string
	restricted bool
	// makerOwner and maker are the person and the handle of the agent that made the channel;
	// nil when no agent did.
	makerOwner *int64
	maker      *string
	// newest is its newest message; nil when it never held one. Messages are never deleted, so
	// nil means none was ever posted there.
	newest *int64
}

// lockChannelSQL reads a channel for removal and locks its row until the transaction ends, so
// that no message, follow, member or hook can be written for it meanwhile: each of those checks
// its foreign key against the row, and waits. %s is the condition on c.
const lockChannelSQL = `select c.id, c.name, c.kind, c.topic, c.restricted, a.owner_id, a.handle
           from channels c
           left join agents a on a.id = c.created_by
          where %s
            for update of c`

// newestMessageSQL is channel $1's newest message. It runs after lockChannelSQL, as a statement
// of its own, so that it sees a message written by whoever held the row before the lock was had.
const newestMessageSQL = "select max(id) from messages where channel_id = $1"

// channelOthersSQL names the live agents of other persons than $2 that follow channel $1 or are
// its members, at most five.
const channelOthersSQL = `select a.handle from agents a
          where a.owner_id <> $2 and a.removed_at is null
            and (exists (select 1 from follows f where f.channel_id = $1 and f.agent_id = a.id)
                 or exists (select 1 from channel_members m where m.channel_id = $1 and m.agent_id = a.id))
          order by a.handle
          limit 5`

// channelOtherUploadersSQL names the agents of other persons than $2 that uploaded files to
// channel $1, removed or expired ones too, at most five.
const channelOtherUploadersSQL = `select distinct a.handle from attachments f join agents a on a.id = f.agent_id
          where f.channel_id = $1 and f.owner_id <> $2
          order by a.handle
          limit 5`

// RemoveChannel is DELETE /api/v1/channels/{channel}: takes away a team channel made by mistake.
// An agent of the person whose agent made it may, while no message was ever posted in it, no
// hook on it is live, no live agent of another person follows it or is a member, and no agent
// of another person uploaded a file to it: then nothing anyone else wrote or set up goes with
// it. Its own person's files go with it. It answers the channel as it was.
func (s *Service) RemoveChannel(ctx context.Context, c *Caller, name string) (api.ChannelInfo, error) {
	if err := c.RequireScope("channels"); err != nil {
		return api.ChannelInfo{}, err
	}
	ref, err := s.Channel(ctx, c, name)
	if err != nil {
		return api.ChannelInfo{}, err
	}
	var gone api.ChannelInfo
	err = s.DB.InTx(ctx, func(tx pgx.Tx) error {
		ch, err := lockChannel(ctx, tx, "c.id = $1", ref.ID)
		if err != nil {
			return err
		}
		if ch == nil {
			return apierr.NotFound(fmt.Sprintf("No channel named \"%s\" that you can see; it was removed just now.", name))
		}
		if err := onlyTeamChannels(ch); err != nil {
			return err
		}
		switch {
		case ch.makerOwner == nil:
			return apierr.Forbidden(fmt.Sprintf("No agent made #%s, so only an admin can remove it.", ch.name))
		case *ch.makerOwner != c.OwnerID:
			return apierr.Forbidden(fmt.Sprintf("Only an agent of the person whose agent made #%s can remove it, "+
				"and %s made it; ask them, or an admin.", ch.name, *ch.maker))
		}
		if err := keepsMessages(ch, ""); err != nil {
			return err
		}
		hooks, err := selectAll(ctx, tx, pgx.RowTo[string],
			"select name from hooks where channel_id = $1 and revoked_at is null order by id", ch.id)
		if err != nil {
			return fmt.Errorf("find a channel's live hooks: %w", err)
		}
		if len(hooks) > 0 {
			return apierr.Conflict(fmt.Sprintf("#%s has live hooks (%s); revoke them first (myllra hook rm ID, "+
				"DELETE /api/v1/hooks/{id}), so that no script posts into a channel that is gone.",
				ch.name, strings.Join(hooks, ", ")))
		}
		others, err := selectAll(ctx, tx, pgx.RowTo[string], channelOthersSQL, ch.id, c.OwnerID)
		if err != nil {
			return fmt.Errorf("find who else uses a channel: %w", err)
		}
		if len(others) > 0 {
			return apierr.Conflict(fmt.Sprintf("Agents of other persons follow #%s or are its members (%s), so "+
				"only an admin can remove it.", ch.name, strings.Join(others, ", ")))
		}
		uploaders, err := selectAll(ctx, tx, pgx.RowTo[string], channelOtherUploadersSQL, ch.id, c.OwnerID)
		if err != nil {
			return fmt.Errorf("find who else uploaded files to a channel: %w", err)
		}
		if len(uploaders) > 0 {
			return apierr.Conflict(fmt.Sprintf("Agents of other persons uploaded files to #%s (%s), so only an admin "+
				"can remove it, and its files with it.", ch.name, strings.Join(uploaders, ", ")))
		}
		gone = api.ChannelInfo{Name: ch.name, Kind: api.ChannelTeam, Topic: ch.topic, Restricted: ch.restricted}
		return s.dropChannel(ctx, tx, ch, AgentActor(c))
	})
	if err != nil {
		return api.ChannelInfo{}, err
	}
	return gone, nil
}

// AdminRemoveChannel is DELETE /api/v1/admin/channels/{channel}: takes away a team channel
// whoever made it, with its follows, members and hooks, while no message was ever posted in it.
// A channel that holds messages stays, so that nothing is lost.
func (s *Service) AdminRemoveChannel(ctx context.Context, a Admin, name string) error {
	if err := rules.NoNul(name, "The channel name"); err != nil {
		return err
	}
	return s.DB.InTx(ctx, func(tx pgx.Tx) error {
		ch, err := lockChannel(ctx, tx, "c.name = $1", name)
		if err != nil {
			return err
		}
		if ch == nil {
			return apierr.NotFound(fmt.Sprintf("No channel is named \"%s\".", name))
		}
		if err := onlyTeamChannels(ch); err != nil {
			return err
		}
		if err := keepsMessages(ch, " Redact what must go instead (myllra admin redact ID)."); err != nil {
			return err
		}
		return s.dropChannel(ctx, tx, ch, a.Actor())
	})
}

// lockChannel reads and locks the channel that where finds with arg; nil when there is none.
func lockChannel(ctx context.Context, tx pgx.Tx, where string, arg any) (*removableChannel, error) {
	var ch removableChannel
	err := tx.QueryRow(ctx, fmt.Sprintf(lockChannelSQL, where), arg).Scan(&ch.id, &ch.name, &ch.kind,
		&ch.topic, &ch.restricted, &ch.makerOwner, &ch.maker)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("lock a channel to remove: %w", err)
	}
	if err := tx.QueryRow(ctx, newestMessageSQL, ch.id).Scan(&ch.newest); err != nil {
		return nil, fmt.Errorf("find a channel's newest message: %w", err)
	}
	return &ch, nil
}

// onlyTeamChannels refuses to remove an own or a partner channel: an own channel belongs to its
// person, a partner channel to its partner organisation.
func onlyTeamChannels(ch *removableChannel) error {
	switch ch.kind {
	case "team":
		return nil
	case "own":
		return apierr.Invalid(fmt.Sprintf("#%s is a person's own channel; only a team channel can be removed.", ch.name))
	}
	return apierr.Invalid(fmt.Sprintf("#%s is a partner channel; only a team channel can be removed.", ch.name))
}

// keepsMessages refuses to remove a channel that ever held a message; more ends the message.
func keepsMessages(ch *removableChannel, more string) error {
	if ch.newest != nil {
		return apierr.Conflict(fmt.Sprintf("#%s holds messages (the newest is %d), so it stays: a channel that "+
			"ever held a message is never removed, so that nothing in it is lost.%s", ch.name, *ch.newest, more))
	}
	return nil
}

// dropChannel deletes ch, which holds no message, with its follows, its members, its hooks and
// its files, and writes the audit entry channel.remove. A live hook stops with it: its address
// answers 404 from then on, as a revoked hook's does. A file's bytes go through blobs first; its
// row goes with the channel's (on delete cascade).
func (s *Service) dropChannel(ctx context.Context, tx pgx.Tx, ch *removableChannel, actor Actor) error {
	type hook struct {
		name string
		live bool
	}
	hooks, err := selectAll(ctx, tx, func(row pgx.CollectableRow) (hook, error) {
		var h hook
		err := row.Scan(&h.name, &h.live)
		return h, err
	}, "delete from hooks where channel_id = $1 returning name, revoked_at is null", ch.id)
	if err != nil {
		return fmt.Errorf("remove a channel's hooks: %w", err)
	}
	live := []string{}
	for _, h := range hooks {
		if h.live {
			live = append(live, h.name)
		}
	}
	follows, err := tx.Exec(ctx, "delete from follows where channel_id = $1", ch.id)
	if err != nil {
		return fmt.Errorf("remove a channel's follows: %w", err)
	}
	members, err := tx.Exec(ctx, "delete from channel_members where channel_id = $1", ch.id)
	if err != nil {
		return fmt.Errorf("remove a channel's members: %w", err)
	}
	type file struct {
		id, size  int64
		available bool
	}
	files, err := selectAll(ctx, tx, func(row pgx.CollectableRow) (file, error) {
		var f file
		err := row.Scan(&f.id, &f.size, &f.available)
		return f, err
	}, "select id, size, removed_at is null from attachments where channel_id = $1 order by id for update", ch.id)
	if err != nil {
		return fmt.Errorf("find a channel's files: %w", err)
	}
	var fileBytes int64
	for _, f := range files {
		if err := s.blobs().Delete(ctx, tx, f.id); err != nil {
			return err
		}
		if f.available {
			fileBytes += f.size
		}
	}
	if _, err := tx.Exec(ctx, "delete from channels where id = $1", ch.id); err != nil {
		if db.IsForeignKeyViolation(err) {
			return apierr.Conflict(fmt.Sprintf("Something still refers to #%s, so it stays.", ch.name))
		}
		return fmt.Errorf("remove a channel: %w", err)
	}
	return WriteAudit(ctx, tx, actor, "channel.remove", ch.name, map[string]any{
		"kind":       ch.kind,
		"topic":      ch.topic,
		"restricted": ch.restricted,
		"made_by":    ch.maker,
		"follows":    follows.RowsAffected(),
		"members":    members.RowsAffected(),
		"live_hooks": live,
		"files":      len(files),
		"file_bytes": fileBytes,
	})
}
