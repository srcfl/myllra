package core

// How long files stay (srcfl/myllra#31). SPEC.md, "Attachments", gives the rules:
//   - a channel keeps a file for its own number of days when it has one, else for the server's
//     (MYLLRA_ATTACHMENT_RETENTION_DAYS); 0 keeps files for good;
//   - a file's expiry is created_at and that retention as it stands now, so a changed retention
//     holds for every file of the channel that is still there;
//   - the server's sweep deletes the bytes of a file once it expired, and marks its row expired;
//   - the person who owns a channel may change its retention, and an admin any channel's.

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/apierr"
)

const (
	// AttachmentSweepEvery is how often the server deletes the bytes of files that expired.
	AttachmentSweepEvery = 10 * time.Minute
	// AttachmentSweepFirst is how long after the start the first sweep runs, so that a server
	// that restarts often still sweeps.
	AttachmentSweepFirst = time.Minute
	// AttachmentSweepBatch is the most files one transaction of a sweep takes, so that none
	// holds its locks for long.
	AttachmentSweepBatch = 100
)

// channelOwnerSQL is the person who owns channel ch and may change its file retention: an own
// channel's person, the person whose agent made a team channel (none when no agent did), and the
// host person who owns a partner organisation (none when no one is pinned).
const channelOwnerSQL = `case ch.kind
             when 'own' then ch.owner_id
             when 'team' then (select ma.owner_id from agents ma where ma.id = ch.created_by)
             when 'partner' then (select po.owner_id from partner_orgs po where po.id = ch.partner_org_id)
           end`

// fileRetention is what the API says of a channel whose own retention is days.
func (s *Service) fileRetention(channel string, days *int32) api.FileRetention {
	r := api.FileRetention{Channel: channel, DefaultDays: s.AttachmentRetentionDays(), EffectiveDays: s.retentionDays(days)}
	if days != nil {
		own := uint32(*days)
		r.Days = &own
	}
	return r
}

// FileRetention is GET /api/v1/channels/{channel}/file-retention: how long a channel c may read
// keeps its files.
func (s *Service) FileRetention(ctx context.Context, c *Caller, channel string) (api.FileRetention, error) {
	if err := c.RequireScope("read"); err != nil {
		return api.FileRetention{}, err
	}
	if err := s.partnerGuestOpen(ctx, c); err != nil {
		return api.FileRetention{}, err
	}
	ch, err := s.Channel(ctx, c, channel)
	if err != nil {
		return api.FileRetention{}, err
	}
	var days *int32
	if err := s.DB.Pool.QueryRow(ctx, "select file_retention_days from channels where id = $1", ch.ID).Scan(&days); err != nil {
		return api.FileRetention{}, fmt.Errorf("read a channel's file retention: %w", err)
	}
	return s.fileRetention(ch.Name, days), nil
}

// SetFileRetention is PUT /api/v1/channels/{channel}/file-retention: gives a channel c owns a
// retention of its own.
func (s *Service) SetFileRetention(ctx context.Context, c *Caller, channel string, req api.SetFileRetentionRequest) (api.FileRetention, error) {
	return s.changeFileRetention(ctx, c, channel, &req.Days)
}

// ResetFileRetention is DELETE /api/v1/channels/{channel}/file-retention: a channel c owns takes
// the server's retention again.
func (s *Service) ResetFileRetention(ctx context.Context, c *Caller, channel string) (api.FileRetention, error) {
	return s.changeFileRetention(ctx, c, channel, nil)
}

func (s *Service) changeFileRetention(ctx context.Context, c *Caller, channel string, days *uint32) (api.FileRetention, error) {
	if err := c.RequireScope("channels"); err != nil {
		return api.FileRetention{}, err
	}
	if err := checkRetentionDays(days); err != nil {
		return api.FileRetention{}, err
	}
	if c.PartnerOrgID != nil {
		return api.FileRetention{}, apierr.Forbidden("The host organisation sets how long a partner channel keeps files.")
	}
	ch, err := s.Channel(ctx, c, channel)
	if err != nil {
		return api.FileRetention{}, err
	}
	return s.setFileRetention(ctx, channel, "ch.id = $1", []any{ch.ID}, days, AgentActor(c), func(owner *int64, name string) error {
		if owner == nil || *owner != c.OwnerID {
			return notChannelOwner(name)
		}
		return nil
	})
}

// AdminSetFileRetention is PUT /api/v1/admin/channels/{channel}/file-retention, and with days
// nil DELETE: any channel's retention.
func (s *Service) AdminSetFileRetention(ctx context.Context, a Admin, channel string, days *uint32) (api.FileRetention, error) {
	if err := checkRetentionDays(days); err != nil {
		return api.FileRetention{}, err
	}
	return s.setFileRetention(ctx, channel, "ch.name = $1", []any{channel}, days, a.Actor(), func(*int64, string) error { return nil })
}

// PersonSetFileRetention sets, from the portal, the retention of a channel person owns and may
// read through a live agent; with days nil it takes the server's again.
func (s *Service) PersonSetFileRetention(ctx context.Context, person int64, handle, name, channel string, days *uint32) (api.FileRetention, error) {
	if err := checkRetentionDays(days); err != nil {
		return api.FileRetention{}, err
	}
	return s.setFileRetention(ctx, channel, "ch.name = $1 and "+personSeesChannelSQL, []any{channel, person}, days,
		PersonActor(handle, name), func(owner *int64, name string) error {
			if owner == nil || *owner != person {
				return notChannelOwner(name)
			}
			return nil
		})
}

func notChannelOwner(channel string) error {
	return apierr.Forbidden(fmt.Sprintf("Only the person who owns #%s can change how long it keeps files: its own "+
		"person, the person whose agent made it, or the owner of its partner organisation; ask them, or an admin.", channel))
}

func checkRetentionDays(days *uint32) error {
	if days != nil && *days > api.MaxAttachmentRetentionDays {
		return apierr.Invalid(fmt.Sprintf("days is %d; a channel keeps files 0 (for good) to %d days.",
			*days, api.MaxAttachmentRetentionDays))
	}
	return nil
}

// setFileRetention sets the retention of channel, which where finds with args, to days, or to the
// server's with nil, once may allows it of the channel's owner, and writes the audit entry
// channel.file_retention.
func (s *Service) setFileRetention(ctx context.Context, channel, where string, args []any, days *uint32, actor Actor,
	may func(owner *int64, name string) error,
) (api.FileRetention, error) {
	var out api.FileRetention
	err := s.DB.InTx(ctx, func(tx pgx.Tx) error {
		var id int64
		var name string
		var owner *int64
		var was *int32
		err := tx.QueryRow(ctx, `select ch.id, ch.name, `+channelOwnerSQL+`, ch.file_retention_days
               from channels ch where `+where+` for no key update of ch`, args...).Scan(&id, &name, &owner, &was)
		if errors.Is(err, pgx.ErrNoRows) {
			return apierr.NotFound(fmt.Sprintf("No channel named \"%s\" that you can see.", channel))
		}
		if err != nil {
			return fmt.Errorf("find a channel to set its file retention: %w", err)
		}
		if err := may(owner, name); err != nil {
			return err
		}
		// A file that expired under the retention as it stands stays expired under the new one,
		// sweep or no sweep: it is expired here, first, so a longer retention, or 0, does not
		// bring it back.
		if _, err := s.expireDue(ctx, tx, s.Now(), expiryScope{channel: &id}); err != nil {
			return err
		}
		var now *int32
		if days != nil {
			d := int32(*days)
			now = &d
		}
		if _, err := tx.Exec(ctx, "update channels set file_retention_days = $2 where id = $1", id, now); err != nil {
			return fmt.Errorf("set a channel's file retention: %w", err)
		}
		if err := WriteAudit(ctx, tx, actor, "channel.file_retention", name, map[string]any{
			"days":    now,
			"was":     was,
			"default": s.AttachmentRetentionDays(),
		}); err != nil {
			return err
		}
		out = s.fileRetention(name, now)
		return nil
	})
	return out, err
}

// dueFilesSQL picks the files still there whose channel's retention (its own, else $1 days) ran
// out by $2, oldest first: at most $3 of them (null: all), only of channel $4 and only file $5
// when those are set. It locks them; with " skip locked" for %s, one another transaction holds
// (a removal, a release that points to it, or another server's sweep) is left for later. A day
// is 24 hours, as it is to expiresAt.
const dueFilesSQL = `select f.id, ch.name, f.name, f.size, f.sha256, a.handle,
                coalesce(ch.file_retention_days, $1::int)
           from attachments f
           join channels ch on ch.id = f.channel_id
           join agents a on a.id = f.agent_id
          where f.removed_at is null
            and ($4::bigint is null or f.channel_id = $4)
            and ($5::bigint is null or f.id = $5)
            and coalesce(ch.file_retention_days, $1::int) > 0
            and f.created_at <= $2::timestamptz - make_interval(hours => 24 * coalesce(ch.file_retention_days, $1::int))
          order by f.created_at, f.id
          limit $3
            for update of f%s`

// expiryScope is which files expireDue takes of those whose retention ran out.
type expiryScope struct {
	limit         *int   // at most this many; nil: all
	channel, file *int64 // only of this channel, only this file
	skipLocked    bool   // leave a file another transaction holds, rather than wait for it
}

// expireDue expires, in tx and as of now, the files of scope whose retention ran out: each row
// is marked expired, removed_by RetentionRemover and removed_at the moment it expired, so it
// reads as it did before (scanAttachment), its bytes are deleted, and it gets the audit entry
// attachment.expire. It says how many it took.
func (s *Service) expireDue(ctx context.Context, tx pgx.Tx, now time.Time, scope expiryScope) (int64, error) {
	type due struct {
		id                 int64
		channel, name, sha string
		size               int64
		uploadedBy         string
		retentionDays      int32
	}
	lock := ""
	if scope.skipLocked {
		lock = " skip locked"
	}
	files, err := selectAll(ctx, tx, func(row pgx.CollectableRow) (due, error) {
		var d due
		err := row.Scan(&d.id, &d.channel, &d.name, &d.size, &d.sha, &d.uploadedBy, &d.retentionDays)
		return d, err
	}, fmt.Sprintf(dueFilesSQL, lock), int32(s.AttachmentRetentionDays()), now, scope.limit, scope.channel, scope.file)
	if err != nil {
		return 0, fmt.Errorf("find the files that expired: %w", err)
	}
	for _, f := range files {
		if _, err := tx.Exec(ctx, `update attachments
               set removed_at = created_at + make_interval(hours => 24 * $3::int), removed_by = $2,
                   removed_reason = 'expired'
             where id = $1 and removed_at is null`, f.id, api.RetentionRemover, f.retentionDays); err != nil {
			return 0, fmt.Errorf("mark a file expired: %w", err)
		}
		if err := s.blobs().Delete(ctx, tx, f.id); err != nil {
			return 0, err
		}
		if err := WriteAudit(ctx, tx, SystemActor(), "attachment.expire", f.channel, map[string]any{
			"attachment_id":  f.id,
			"name":           f.name,
			"size":           f.size,
			"sha256":         f.sha,
			"uploaded_by":    f.uploadedBy,
			"retention_days": f.retentionDays,
		}); err != nil {
			return 0, err
		}
	}
	return int64(len(files)), nil
}

// ExpireAttachments deletes, as of now, the bytes of every file whose retention ran out, in
// transactions of at most batch files, until one takes fewer (expireDue). Running it again, on
// this server or another, finds nothing more to do.
func (s *Service) ExpireAttachments(ctx context.Context, now time.Time, batch int) (int64, error) {
	if batch <= 0 {
		return 0, errors.New("attachment sweep batch size must be positive")
	}
	var total int64
	for {
		var n int64
		err := s.DB.InTx(ctx, func(tx pgx.Tx) error {
			var err error
			n, err = s.expireDue(ctx, tx, now, expiryScope{limit: &batch, skipLocked: true})
			return err
		})
		if err != nil {
			return total, err
		}
		total += n
		if n < int64(batch) {
			return total, nil
		}
		if err := ctx.Err(); err != nil {
			return total, err
		}
	}
}

// AttachmentSweeper is the server's worker that runs ExpireAttachments AttachmentSweepFirst
// after the start and then every AttachmentSweepEvery, until ctx ends. It runs whether the
// server has an encryption key or not: deleting bytes needs none. A run that fails is logged,
// and the next one tries again.
func (s *Service) AttachmentSweeper() func(context.Context) {
	return func(ctx context.Context) {
		wait := time.NewTimer(AttachmentSweepFirst)
		defer wait.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-wait.C:
			}
			n, err := s.ExpireAttachments(ctx, s.Now(), AttachmentSweepBatch)
			switch {
			case ctx.Err() != nil:
				return
			case err != nil:
				s.Log.Warn("could not delete the files that expired", "error", err.Error())
			case n > 0:
				s.Log.Info("deleted the files that expired", "files", n)
			}
			wait.Reset(AttachmentSweepEvery)
		}
	}
}
