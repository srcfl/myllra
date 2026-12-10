package core

// Attachments (srcfl/myllra#30, phase 1): files uploaded into one channel, which messages in that
// channel point to. SPEC.md, "Attachments", gives the rules:
//   - a file belongs to one channel, and whoever may read the channel's messages may read it, by
//     the same check (agent_can_see_channel); one the caller may not see answers as one that does
//     not exist;
//   - in a partner channel, an agent of the partner organisation sees the files its own side
//     uploaded, and the host's only once a message the gate let out points to them;
//   - a file never changes; it may be removed, once, by its uploader's person (an agent of
//     theirs, or they in the portal) or an admin, or expire under its channel's retention, and
//     then its bytes are gone while what it was stays;
//   - its bytes are sealed with AES-256-GCM, bound to its id and SHA-256, before they are stored;
//     without MYLLRA_ENCRYPTION_KEY the server takes and gives out no file.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/apierr"
	"github.com/srcfl/myllra/internal/db"
	"github.com/srcfl/myllra/internal/rules"
)

// AttachmentsOff is what a caller hears when the server has no MYLLRA_ENCRYPTION_KEY: files are
// kept only sealed, so without the key none is taken or given out.
const AttachmentsOff = "Attachments are switched off on this server: it keeps files only encrypted, and it has no " +
	"MYLLRA_ENCRYPTION_KEY. Ask its operator to set one."

// attachmentSelect is the select every read of an attachment starts with; f is the attachment
// and ch its channel. Read its rows with scanAttachment.
const attachmentSelect = `
select f.id, ch.name as channel, f.name, f.content_type, f.size, f.sha256,
       a.handle as agent, p.handle as owner, f.session, f.created_at, f.untrusted_external,
       f.removed_at, f.removed_by, f.owner_id, f.removed_reason, ch.file_retention_days
  from attachments f
  join channels ch on ch.id = f.channel_id
  join agents a on a.id = f.agent_id
  join persons p on p.id = f.owner_id
`

// attachmentVisibleSQL is whether agent $2 of person $3, of the partner organisation $4 (null on
// the host's side), may see attachment f in channel ch: it may read the channel's messages, by
// the same rule as they, and in a partner channel an agent of the partner organisation sees only
// the files its own side uploaded and those a published message points to. A host file reaches
// the partner only in a message, and a host post that carries files always waits for a person
// at the gate.
const attachmentVisibleSQL = `agent_can_see_channel($2, $3, ch.id, ch.kind, ch.owner_id, ch.restricted)
   and ($4::bigint is null or ch.kind <> 'partner' or f.untrusted_external
        or exists (select 1 from message_attachments ma where ma.attachment_id = f.id))`

// attachmentRow is a row of attachmentSelect.
type attachmentRow struct {
	api.Attachment
	ownerID int64
	// due is whether the file expired while its row still says it is there: the sweep, or
	// expireDue, has yet to take it.
	due bool
}

// scanAttachment reads a row of attachmentSelect, with the file's state (fileState), and when
// it is available when it expires under its channel's retention as it stands now. A file whose
// expiry passed reads as the sweep leaves it: expired, by retention, at its expiry.
func (s *Service) scanAttachment(row pgx.Row) (attachmentRow, error) {
	var r attachmentRow
	var reason *string
	var channelDays *int32
	err := row.Scan(&r.ID, &r.Channel, &r.Name, &r.ContentType, &r.Size, &r.SHA256,
		&r.Agent, &r.Owner, &r.Session, &r.CreatedAt, &r.UntrustedExternal,
		&r.RemovedAt, &r.RemovedBy, &r.ownerID, &reason, &channelDays)
	if err != nil {
		return r, err
	}
	r.CreatedAt = r.CreatedAt.UTC()
	r.RemovedAt = timeInUTC(r.RemovedAt)
	var at *time.Time
	r.State, at = s.fileState(reason, r.CreatedAt, channelDays)
	switch {
	case r.State == api.AttachmentAvailable:
		r.ExpiresAt = at
	case reason == nil:
		by := api.RetentionRemover
		r.RemovedAt, r.RemovedBy, r.due = at, &by, true
	}
	return r, nil
}

// fileState is the state of a file made at created whose removed_reason is reason, in a channel
// whose own retention is channelDays, and its expiry under that retention (nil for good, and for
// a file removed or swept). A file still there whose expiry has passed is expired already: its
// bytes are not handed out, and nothing new points to it, though the sweep has not yet come.
func (s *Service) fileState(reason *string, created time.Time, channelDays *int32) (string, *time.Time) {
	if state := attachmentState(reason); state != api.AttachmentAvailable {
		return state, nil
	}
	at := expiresAt(created, s.retentionDays(channelDays))
	if at != nil && !s.Now().Before(*at) {
		return api.AttachmentExpired, at
	}
	return api.AttachmentAvailable, at
}

// attachmentState is the state of a file whose removed_reason is reason.
func attachmentState(reason *string) string {
	switch {
	case reason == nil:
		return api.AttachmentAvailable
	case *reason == "expired":
		return api.AttachmentExpired
	}
	return api.AttachmentRemoved
}

// expiresAt is when a file made at created expires under a retention of days; nil for 0, which
// keeps it for good.
func expiresAt(created time.Time, days uint32) *time.Time {
	if days == 0 {
		return nil
	}
	at := created.Add(time.Duration(days) * 24 * time.Hour)
	return &at
}

// AttachmentRetentionDays is the server's retention: how many days a channel keeps a file
// unless it says otherwise; 0 for good.
func (s *Service) AttachmentRetentionDays() uint32 {
	if s.Deps.AttachmentRetentionDays != nil {
		return *s.Deps.AttachmentRetentionDays
	}
	return api.DefaultAttachmentRetentionDays
}

// retentionDays is the retention of a channel whose own is channelDays (nil: the server's).
func (s *Service) retentionDays(channelDays *int32) uint32 {
	if channelDays != nil && *channelDays >= 0 {
		return uint32(*channelDays)
	}
	return s.AttachmentRetentionDays()
}

// noAttachment is what a caller hears of a file that does not exist or that it may not see:
// the same, so that an id says nothing of a file in a channel the caller cannot read.
func noAttachment(id int64) error {
	return apierr.NotFound(fmt.Sprintf("No file %d that you can see; list a channel's files to find one.", id))
}

func (s *Service) blobs() BlobStore {
	if s.Blobs != nil {
		return s.Blobs
	}
	return PostgresBlobs{}
}

// AttachmentMaxBytes is the largest file this server takes.
func (s *Service) AttachmentMaxBytes() int64 {
	if s.Deps.AttachmentMaxBytes > 0 {
		return s.Deps.AttachmentMaxBytes
	}
	return api.DefaultAttachmentMaxBytes
}

// channelAttachmentBytes is what one channel's files may take together.
func (s *Service) channelAttachmentBytes() int64 {
	if s.ChannelAttachmentBytes > 0 {
		return s.ChannelAttachmentBytes
	}
	return api.DefaultChannelAttachmentBytes
}

// attachmentsOn is 503 unavailable when the server has no key to seal files with.
func (s *Service) attachmentsOn() error {
	if s.Cipher == nil {
		return apierr.Unavailable(AttachmentsOff)
	}
	return nil
}

// partnerGuestOpen is 403 for an agent of a partner organisation while either side has switched
// the partner channel off: then it reads no file, as it posts no message. It is decided before
// any file is looked up, so it says nothing of whether one exists.
func (s *Service) partnerGuestOpen(ctx context.Context, c *Caller) error {
	if c.PartnerOrgID == nil {
		return nil
	}
	partner, err := partnerByID(ctx, s.DB.Pool, *c.PartnerOrgID)
	if err != nil {
		return err
	}
	return partner.postable(api.PartnerChannelPrefix + partner.slug)
}

// hideFilesFromCutOffGuest takes the files off the messages c is about to read when c is an agent
// of a partner organisation and either side has switched the partner channel off. Such a guest
// reads no file; it also sees no file's name, type, size or hash, which say what was shared. The
// message itself stays, as it is not a file. It is decided at each read, so switching the channel
// on again brings the files back to the messages. Callers of the host's side and team channels
// are left as they are. A look above a cursor (wait, stream, webhooks, the MCP inbox) does the
// same through hideFilesFromCutOffAgent.
func (s *Service) hideFilesFromCutOffGuest(ctx context.Context, c *Caller, lists ...[]api.Message) error {
	if c.PartnerOrgID == nil {
		return nil
	}
	return hideFilesFromCutOffAgent(ctx, s.DB.Pool, c.AgentID, lists...)
}

// hideFilesFromCutOffAgent is hideFilesFromCutOffGuest for the agent with this id, whose person
// may belong to a partner organisation: no query is made when no message carries a file.
func hideFilesFromCutOffAgent(ctx context.Context, q db.Querier, agent int64, lists ...[]api.Message) error {
	found := false
	for _, list := range lists {
		for i := range list {
			if len(list[i].Attachments) > 0 {
				found = true
			}
		}
	}
	if !found {
		return nil
	}
	var cut bool
	if err := q.QueryRow(ctx, `select exists (select 1 from agents a
             join persons p on p.id = a.owner_id
             join partner_orgs po on po.id = p.partner_org_id
            where a.id = $1 and not (po.local_enabled and po.partner_enabled))`, agent).Scan(&cut); err != nil {
		return fmt.Errorf("check whether a guest was cut off: %w", err)
	}
	if !cut {
		return nil
	}
	for _, list := range lists {
		for i := range list {
			list[i].Attachments = nil
		}
	}
	return nil
}

// attachmentAAD binds a sealed file to its attachment: its bytes open only as the bytes of the
// attachment with that id and that SHA-256.
func attachmentAAD(id int64, sum string) []byte {
	return fmt.Appendf(nil, "attachment:%d:%s", id, sum)
}

// visibleAttachment reads attachment id if c may see it: 404, the same for one that does not
// exist, when it may not.
func (s *Service) visibleAttachment(ctx context.Context, q db.Querier, c *Caller, id int64) (attachmentRow, error) {
	r, err := s.scanAttachment(q.QueryRow(ctx, attachmentSelect+" where f.id = $1 and "+attachmentVisibleSQL,
		id, c.AgentID, c.OwnerID, c.PartnerOrgID))
	if errors.Is(err, pgx.ErrNoRows) {
		return attachmentRow{}, noAttachment(id)
	}
	if err != nil {
		return attachmentRow{}, fmt.Errorf("find an attachment: %w", err)
	}
	return r, nil
}

// UploadAttachment is POST /api/v1/channels/{channel}/files: body is the file's bytes as they
// are, q its name and, when the caller gives one, the SHA-256 it expects. It answers what was
// stored.
func (s *Service) UploadAttachment(ctx context.Context, c *Caller, channel string, q api.UploadQuery, body []byte) (api.Attachment, error) {
	return s.uploadAttachment(ctx, c, AgentActor(c), channel, q, body)
}

// uploadAttachment is UploadAttachment for c, with actor in the audit entry: c itself, or the
// person who uploaded through the portal by way of c.
func (s *Service) uploadAttachment(ctx context.Context, c *Caller, actor Actor, channel string, q api.UploadQuery, body []byte) (api.Attachment, error) {
	if err := c.RequireScope("write"); err != nil {
		return api.Attachment{}, err
	}
	if err := s.attachmentsOn(); err != nil {
		return api.Attachment{}, err
	}
	ch, err := s.Channel(ctx, c, channel)
	if err != nil {
		return api.Attachment{}, err
	}
	name, err := AttachmentName(q.Name)
	if err != nil {
		return api.Attachment{}, err
	}
	var expected string
	if q.SHA256 != nil {
		if expected, err = sha256Hex(*q.SHA256); err != nil {
			return api.Attachment{}, err
		}
	}
	if err := s.fitsOneFile(int64(len(body))); err != nil {
		return api.Attachment{}, err
	}
	if ch.Kind == api.ChannelPartner {
		if ch.PartnerOrgID == nil {
			return api.Attachment{}, apierr.Internal()
		}
		partner, err := partnerByID(ctx, s.DB.Pool, *ch.PartnerOrgID)
		if err != nil {
			return api.Attachment{}, err
		}
		if err := partner.postable(ch.Name); err != nil {
			return api.Attachment{}, err
		}
	}
	if program := executableKind(body); program != "" {
		return api.Attachment{}, apierr.Invalid(fmt.Sprintf("The file is %s, and this server takes no programs; "+
			"pack it in an archive if it must be shared.", program))
	}
	digest := sha256.Sum256(body)
	sum := hex.EncodeToString(digest[:])
	if expected != "" && expected != sum {
		return api.Attachment{}, apierr.Invalid(fmt.Sprintf("The SHA-256 of the bytes that came is %s, not the %s "+
			"you gave: the file was cut or changed on the way. Nothing was stored; send it again.", sum, expected))
	}
	if l := s.rateLimits().AttachmentUploads; l != nil {
		if retryAfter, ok := l.Hit(c.AgentID); !ok {
			return api.Attachment{}, apierr.TooMany(fmt.Sprintf(
				"Too many uploads in the last minute; try again in %d seconds.", retryAfter), retryAfter)
		}
	}
	contentType := AttachmentType(body)
	untrusted := ch.Kind == api.ChannelPartner && c.PartnerOrgID != nil && ch.PartnerOrgID != nil &&
		*c.PartnerOrgID == *ch.PartnerOrgID

	var stored attachmentRow
	err = s.DB.InTx(ctx, func(tx pgx.Tx) error {
		// One upload into a channel at a time, so that two cannot both fit in the room left. A
		// post into the channel does not wait on this lock; removing the channel does.
		var locked int64
		err := tx.QueryRow(ctx, "select id from channels where id = $1 for no key update", ch.ID).Scan(&locked)
		if errors.Is(err, pgx.ErrNoRows) {
			return apierr.NotFound("The channel was removed while this was being written; nothing was stored.")
		}
		if err != nil {
			return fmt.Errorf("lock a channel for an upload: %w", err)
		}
		var used int64
		if err := tx.QueryRow(ctx, "select coalesce(sum(size), 0)::bigint from attachments where channel_id = $1 and removed_at is null",
			ch.ID).Scan(&used); err != nil {
			return fmt.Errorf("sum a channel's files: %w", err)
		}
		if room := s.channelAttachmentBytes(); used+int64(len(body)) > room {
			return apierr.TooLargeBecause(fmt.Sprintf("#%s holds %s of files, and this one (%s) would take it past the "+
				"%s a channel holds on this server. Nothing was stored; remove files it no longer needs (myllra file rm ID).",
				ch.Name, HumanBytes(used), HumanBytes(int64(len(body))), HumanBytes(room)))
		}
		var id int64
		if err := tx.QueryRow(ctx, `insert into attachments
                     (channel_id, agent_id, owner_id, session, name, content_type, size, sha256, untrusted_external)
                 values ($1, $2, $3, $4, $5, $6, $7, $8, $9)
                 returning id`,
			ch.ID, c.AgentID, c.OwnerID, c.Session, name, contentType, len(body), sum, untrusted).Scan(&id); err != nil {
			return fmt.Errorf("record an attachment: %w", err)
		}
		if err := s.blobs().Put(ctx, tx, id, s.Cipher.SealBlob(body, attachmentAAD(id, sum))); err != nil {
			return err
		}
		if err := WriteAudit(ctx, tx, actor, "attachment.upload", ch.Name, map[string]any{
			"attachment_id":      id,
			"name":               name,
			"content_type":       contentType,
			"size":               len(body),
			"sha256":             sum,
			"untrusted_external": untrusted,
		}); err != nil {
			return err
		}
		stored, err = s.visibleAttachment(ctx, tx, c, id)
		return err
	})
	if err != nil {
		return api.Attachment{}, err
	}
	return stored.Attachment, nil
}

// fitsOneFile refuses an empty file and one larger than the server takes.
func (s *Service) fitsOneFile(size int64) error {
	if size == 0 {
		return apierr.Invalid("The file is empty; send its bytes as the body.")
	}
	if most := s.AttachmentMaxBytes(); size > most {
		return apierr.TooLargeBecause(fmt.Sprintf("The file is larger than the %s this server takes; nothing was stored.",
			HumanBytes(most)))
	}
	return nil
}

// Attachments is GET /api/v1/channels/{channel}/files: the files of a channel c may see, newest
// first, with what they take together.
func (s *Service) Attachments(ctx context.Context, c *Caller, channel string, q api.AttachmentsQuery) (api.AttachmentsResponse, error) {
	if err := c.RequireScope("read"); err != nil {
		return api.AttachmentsResponse{}, err
	}
	if err := s.partnerGuestOpen(ctx, c); err != nil {
		return api.AttachmentsResponse{}, err
	}
	ch, err := s.Channel(ctx, c, channel)
	if err != nil {
		return api.AttachmentsResponse{}, err
	}
	limit := uint32(50)
	if q.Limit != nil {
		if *q.Limit < 1 || *q.Limit > 200 {
			return api.AttachmentsResponse{}, apierr.Invalid("limit is 1 to 200.")
		}
		limit = *q.Limit
	}
	rows, err := s.DB.Pool.Query(ctx, attachmentSelect+" where f.channel_id = $1 and "+attachmentVisibleSQL+`
           and ($5::bigint is null or f.id < $5)
         order by f.id desc limit $6`, ch.ID, c.AgentID, c.OwnerID, c.PartnerOrgID, q.Before, limit)
	if err != nil {
		return api.AttachmentsResponse{}, fmt.Errorf("list a channel's files: %w", err)
	}
	list, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (api.Attachment, error) {
		r, err := s.scanAttachment(row)
		return r.Attachment, err
	})
	if err != nil {
		return api.AttachmentsResponse{}, fmt.Errorf("list a channel's files: %w", err)
	}
	var used int64
	if err := s.DB.Pool.QueryRow(ctx, `select coalesce(sum(f.size), 0)::bigint
           from attachments f join channels ch on ch.id = f.channel_id
          where f.channel_id = $1 and f.removed_at is null and `+attachmentVisibleSQL,
		ch.ID, c.AgentID, c.OwnerID, c.PartnerOrgID).Scan(&used); err != nil {
		return api.AttachmentsResponse{}, fmt.Errorf("sum a channel's files: %w", err)
	}
	if list == nil {
		list = []api.Attachment{}
	}
	var channelDays *int32
	if err := s.DB.Pool.QueryRow(ctx, "select file_retention_days from channels where id = $1", ch.ID).Scan(&channelDays); err != nil {
		return api.AttachmentsResponse{}, fmt.Errorf("read a channel's file retention: %w", err)
	}
	return api.AttachmentsResponse{Attachments: list, UsedBytes: used, MaxBytes: s.channelAttachmentBytes(),
		RetentionDays: s.retentionDays(channelDays)}, nil
}

// Attachment is GET /api/v1/files/{id}: what a file c may see is.
func (s *Service) Attachment(ctx context.Context, c *Caller, id int64) (api.Attachment, error) {
	if err := c.RequireScope("read"); err != nil {
		return api.Attachment{}, err
	}
	if err := s.partnerGuestOpen(ctx, c); err != nil {
		return api.Attachment{}, err
	}
	r, err := s.visibleAttachment(ctx, s.DB.Pool, c, id)
	return r.Attachment, err
}

// AttachmentContent is GET /api/v1/files/{id}/content: a file c may see, with its bytes. A
// removed file has none: 404.
func (s *Service) AttachmentContent(ctx context.Context, c *Caller, id int64) (api.Attachment, []byte, error) {
	if err := c.RequireScope("read"); err != nil {
		return api.Attachment{}, nil, err
	}
	if err := s.attachmentsOn(); err != nil {
		return api.Attachment{}, nil, err
	}
	if err := s.partnerGuestOpen(ctx, c); err != nil {
		return api.Attachment{}, nil, err
	}
	r, err := s.visibleAttachment(ctx, s.DB.Pool, c, id)
	if err != nil {
		return api.Attachment{}, nil, err
	}
	body, err := s.attachmentBytes(ctx, r.Attachment)
	return r.Attachment, body, err
}

// attachmentBytes opens the stored bytes of f, which the caller may see.
func (s *Service) attachmentBytes(ctx context.Context, f api.Attachment) ([]byte, error) {
	if f.State != api.AttachmentAvailable {
		return nil, apierr.NotFound(goneText(f) + "; its bytes are gone.")
	}
	sealed, err := s.blobs().Get(ctx, s.DB.Pool, f.ID)
	if err != nil {
		return nil, err
	}
	body, err := s.Cipher.OpenBlob(sealed, attachmentAAD(f.ID, f.SHA256))
	if err != nil {
		return nil, fmt.Errorf("open attachment %d: %w", f.ID, err)
	}
	if digest := sha256.Sum256(body); hex.EncodeToString(digest[:]) != f.SHA256 {
		return nil, fmt.Errorf("attachment %d opened to bytes of another SHA-256", f.ID)
	}
	return body, nil
}

// goneText says how file f, which is not available, went: "File 12 (terms.pdf) was removed by
// alice-claude at ..." or "... expired at ... under #legal's retention".
func goneText(f api.Attachment) string {
	at := "an unknown time"
	if f.RemovedAt != nil {
		at = f.RemovedAt.Format(time.RFC3339)
	}
	if f.State == api.AttachmentExpired {
		return fmt.Sprintf("File %d (%s) expired at %s under #%s's file retention", f.ID, f.Name, at, f.Channel)
	}
	by := "an admin"
	if f.RemovedBy != nil && *f.RemovedBy != AdminTokenLabel {
		by = *f.RemovedBy
	}
	return fmt.Sprintf("File %d (%s) was removed by %s at %s", f.ID, f.Name, by, at)
}

// RemoveAttachment is DELETE /api/v1/files/{id}: an agent of the person whose agent uploaded a
// file takes its bytes away. What it was stays, and a message that points to it shows it as
// removed. Removing it again changes nothing.
func (s *Service) RemoveAttachment(ctx context.Context, c *Caller, id int64) (api.Attachment, error) {
	if err := c.RequireScope("write"); err != nil {
		return api.Attachment{}, err
	}
	if err := s.partnerGuestOpen(ctx, c); err != nil {
		return api.Attachment{}, err
	}
	r, err := s.visibleAttachment(ctx, s.DB.Pool, c, id)
	if err != nil {
		return api.Attachment{}, err
	}
	if r.ownerID != c.OwnerID {
		return api.Attachment{}, apierr.Forbidden(fmt.Sprintf("Only an agent of the person whose agent uploaded file %d "+
			"can remove it, and %s's %s did; ask them, or an admin.", id, r.Owner, r.Agent))
	}
	return s.removeAttachment(ctx, id, c.Handle, AgentActor(c), true)
}

// AdminRemoveAttachment is DELETE /api/v1/admin/files/{id}: takes any file's bytes away.
func (s *Service) AdminRemoveAttachment(ctx context.Context, a Admin, id int64) (api.Attachment, error) {
	return s.removeAttachment(ctx, id, AdminTokenLabel, a.Actor(), false)
}

// removeAttachment marks attachment id removed by by, deletes its bytes and writes the audit
// entry attachment.remove, all in one transaction. A file that is gone already stays as it is.
// hidden says an id that names nothing as one the caller may not see.
func (s *Service) removeAttachment(ctx context.Context, id int64, by string, actor Actor, hidden bool) (api.Attachment, error) {
	var gone api.Attachment
	err := s.DB.InTx(ctx, func(tx pgx.Tx) error {
		r, err := s.scanAttachment(tx.QueryRow(ctx, attachmentSelect+" where f.id = $1 for update of f", id))
		if errors.Is(err, pgx.ErrNoRows) {
			if hidden {
				return noAttachment(id)
			}
			return apierr.NotFound(fmt.Sprintf("No file has the id %d.", id))
		}
		if err != nil {
			return fmt.Errorf("lock an attachment to remove: %w", err)
		}
		if r.due {
			// It expired, though no sweep took it yet: it is expired now, as it answered, so that
			// a longer retention later does not bring it back.
			if _, err := s.expireDue(ctx, tx, s.Now(), expiryScope{file: &id}); err != nil {
				return err
			}
			r, err = s.scanAttachment(tx.QueryRow(ctx, attachmentSelect+" where f.id = $1", id))
		}
		if err != nil || r.State != api.AttachmentAvailable {
			gone = r.Attachment
			return err
		}
		if _, err := tx.Exec(ctx, `update attachments set removed_at = now(), removed_by = $2, removed_reason = 'removed'
                  where id = $1`, id, by); err != nil {
			return fmt.Errorf("remove an attachment: %w", err)
		}
		if err := s.blobs().Delete(ctx, tx, id); err != nil {
			return err
		}
		if err := WriteAudit(ctx, tx, actor, "attachment.remove", r.Channel, map[string]any{
			"attachment_id": id,
			"name":          r.Name,
			"size":          r.Size,
			"sha256":        r.SHA256,
			"uploaded_by":   r.Agent,
		}); err != nil {
			return err
		}
		r, err = s.scanAttachment(tx.QueryRow(ctx, attachmentSelect+" where f.id = $1", id))
		gone = r.Attachment
		return err
	})
	return gone, err
}

// CheckPostAttachments refuses a post that points to files it may not: more than
// MaxAttachmentsPerMessage, one twice, or one that is not a file c may see in channel
// channelID, which is the same answer for one that does not exist, or one whose bytes are gone.
func (s *Service) CheckPostAttachments(ctx context.Context, c *Caller, channelID int64, ids []int64) error {
	if len(ids) == 0 {
		return nil
	}
	if len(ids) > api.MaxAttachmentsPerMessage {
		return apierr.Invalid(fmt.Sprintf("A message points to at most %d files, and this one names %d.",
			api.MaxAttachmentsPerMessage, len(ids)))
	}
	for i, id := range ids {
		if slices.Contains(ids[:i], id) {
			return apierr.Invalid(fmt.Sprintf("attachments names file %d twice; name each file once.", id))
		}
	}
	if err := s.attachmentsOn(); err != nil {
		return err
	}
	rows, err := s.DB.Pool.Query(ctx, `select f.id, f.removed_reason, f.created_at, ch.file_retention_days
           from attachments f join channels ch on ch.id = f.channel_id
          where f.id = any($1) and f.channel_id = $5 and `+attachmentVisibleSQL,
		ids, c.AgentID, c.OwnerID, c.PartnerOrgID, channelID)
	if err != nil {
		return fmt.Errorf("check a post's attachments: %w", err)
	}
	found := map[int64]string{}
	type file struct {
		id          int64
		reason      *string
		created     time.Time
		channelDays *int32
	}
	list, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (file, error) {
		var f file
		err := row.Scan(&f.id, &f.reason, &f.created, &f.channelDays)
		return f, err
	})
	if err != nil {
		return fmt.Errorf("check a post's attachments: %w", err)
	}
	for _, f := range list {
		found[f.id], _ = s.fileState(f.reason, f.created, f.channelDays)
	}
	for _, id := range ids {
		state, ok := found[id]
		switch {
		case !ok:
			return apierr.Invalid(fmt.Sprintf("attachment %d is not a file in this channel that you can see; upload it "+
				"here, or list the channel's files to find its id. Nothing was posted.", id))
		case state == api.AttachmentExpired:
			return apierr.Invalid(fmt.Sprintf("File %d expired, so a new message cannot point to it; upload it again. "+
				"Nothing was posted.", id))
		case state != api.AttachmentAvailable:
			return apierr.Invalid(fmt.Sprintf("File %d was removed, so a new message cannot point to it. Nothing was posted.", id))
		}
	}
	return nil
}

// sentAsMessageSQL is whether agent $1 posted a message with client_id $2: a post sent again
// with it writes nothing and answers with that one. sentToGateSQL is the same for a post the
// partner gate took (repeatedOutbound).
const (
	sentAsMessageSQL = "select exists (select 1 from messages where agent_id = $1 and client_id = $2)"
	sentToGateSQL    = "select exists (select 1 from partner_gate_queue where author_agent_id = $1 and client_id = $2)"
)

// checkNewPostAttachments is CheckPostAttachments for a post that is not a retry: one whose
// client_id sent finds (sentAsMessageSQL, sentToGateSQL) answers with the post sent first, as
// it was, and points to nothing new, so its files are not checked again. One may have been
// removed or expired since, and the retry must still hear that its post is there.
func (s *Service) checkNewPostAttachments(ctx context.Context, c *Caller, channelID int64, sent string, clientID *string,
	ids []int64,
) error {
	if len(ids) > 0 && clientID != nil {
		var again bool
		if err := s.DB.Pool.QueryRow(ctx, sent, c.AgentID, *clientID).Scan(&again); err != nil {
			return fmt.Errorf("find a post sent before: %w", err)
		}
		if again {
			return nil
		}
	}
	return s.CheckPostAttachments(ctx, c, channelID, ids)
}

// insertAttachmentLinksSQL writes, for $1, one row per id of $2, in its order. %s is the table
// and %s its id column.
const insertAttachmentLinksSQL = `insert into %s (%s, attachment_id, position)
select $1, x.id, x.ord - 1 from unnest($2::bigint[]) with ordinality as x(id, ord)`

// fileToLink is what decides whether a file a new message or gate item points to is still there.
type fileToLink struct {
	id          int64
	name        string
	reason      *string
	created     time.Time
	channelDays *int32
}

// lockFilesToLink locks, in q's transaction, the row of channel channelID for share and then the
// files ids for share, and reads what decides whether each is still there. Until the transaction
// ends, no change of the channel's retention, no removal and no sweep moves under them, so
// checkFilesToLink needs only the time. A message takes the locks before the writers' lock
// (messages_in_order), so that it never waits for a row while it holds that one; the channel
// comes before its files, as in every transaction that locks both.
func lockFilesToLink(ctx context.Context, q db.Querier, channelID int64, ids []int64) ([]fileToLink, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	if _, err := q.Exec(ctx, "select 1 from channels where id = $1 for share", channelID); err != nil {
		return nil, fmt.Errorf("lock the channel of the files to point to: %w", err)
	}
	files, err := selectAll(ctx, q, func(row pgx.CollectableRow) (fileToLink, error) {
		var f fileToLink
		err := row.Scan(&f.id, &f.name, &f.reason, &f.created, &f.channelDays)
		return f, err
	}, `select f.id, f.name, f.removed_reason, f.created_at, ch.file_retention_days
           from attachments f join channels ch on ch.id = f.channel_id
          where f.id = any($1)
          order by f.id
            for share of f`, ids)
	if err != nil {
		return nil, fmt.Errorf("lock the files to point to: %w", err)
	}
	return files, nil
}

// checkFilesToLink refuses, as of now, to point to a file of files that is no longer there: one
// removed, or expired, since the post was checked, as when it expired while the post waited
// for the writers' lock, or its channel's retention was shortened meanwhile. 409, and nothing
// is written.
func (s *Service) checkFilesToLink(files []fileToLink) error {
	for _, f := range files {
		state, _ := s.fileState(f.reason, f.created, f.channelDays)
		if state == api.AttachmentAvailable {
			continue
		}
		how := "was removed"
		if state == api.AttachmentExpired {
			how = "expired"
		}
		return apierr.Conflict(fmt.Sprintf("File %d (%s) %s while this was being written, so nothing new may point to "+
			"it. Nothing was posted.", f.id, f.name, how))
	}
	return nil
}

// linkFiles points gate item id, of channel channelID, to the files ids, once they are locked
// and found still there (lockFilesToLink, checkFilesToLink).
func (s *Service) linkFiles(ctx context.Context, tx db.Querier, table, column string, id, channelID int64, ids []int64) error {
	files, err := lockFilesToLink(ctx, tx, channelID, ids)
	if err != nil {
		return err
	}
	if err := s.checkFilesToLink(files); err != nil {
		return err
	}
	return linkAttachments(ctx, tx, table, column, id, ids)
}

// linkAttachments points message (or gate item) id to the files ids, in their order. Lock and
// check them first (lockFilesToLink, checkFilesToLink).
func linkAttachments(ctx context.Context, q db.Querier, table, column string, id int64, ids []int64) error {
	if len(ids) == 0 {
		return nil
	}
	if _, err := q.Exec(ctx, fmt.Sprintf(insertAttachmentLinksSQL, table, column), id, ids); err != nil {
		return fmt.Errorf("point %s %d to its files: %w", column, id, err)
	}
	return nil
}

// attachmentRefs reads the JSON of messageAttachmentsSQL or gateAttachmentsSQL; nil when there
// are none.
func attachmentRefs(raw []byte) []api.AttachmentRef {
	if len(raw) == 0 {
		return nil
	}
	var refs []api.AttachmentRef
	if err := json.Unmarshal(raw, &refs); err != nil || len(refs) == 0 {
		return nil
	}
	return refs
}

// AttachmentName is the name a file is kept under: the last segment of raw as a path, without
// control or format characters (such as those that turn text around), trimmed, and cut to
// MaxAttachmentNameChars characters with its extension kept.
func AttachmentName(raw string) (string, error) {
	if !utf8.ValidString(raw) {
		return "", apierr.Invalid("The file name is not UTF-8.")
	}
	name := raw
	if i := strings.LastIndexAny(name, `/\`); i >= 0 {
		name = name[i+1:]
	}
	name = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || r == utf8.RuneError {
			return -1
		}
		return r
	}, name)
	name = strings.TrimSpace(name)
	if name == "" || name == "." || name == ".." {
		return "", apierr.Invalid("The file needs a name (name), such as report.pdf.")
	}
	runes := []rune(name)
	if len(runes) <= api.MaxAttachmentNameChars {
		return name, nil
	}
	ext := []rune{}
	if dot := strings.LastIndexByte(name, '.'); dot > 0 && utf8.RuneCountInString(name[dot:]) <= 16 {
		ext = []rune(name[dot:])
	}
	stem := runes[:api.MaxAttachmentNameChars-len(ext)]
	return strings.TrimSpace(string(stem)) + string(ext), nil
}

// sha256Hex reads a SHA-256 the caller expects: 64 hex digits, in either case.
func sha256Hex(raw string) (string, error) {
	sum := strings.ToLower(strings.TrimSpace(raw))
	if len(sum) != 64 {
		return "", apierr.Invalid("sha256 is the SHA-256 of the file as 64 hex digits.")
	}
	if _, err := hex.DecodeString(sum); err != nil {
		return "", apierr.Invalid("sha256 is the SHA-256 of the file as 64 hex digits.")
	}
	return sum, nil
}

// servedAs are the types the server sniffs (net/http.DetectContentType) that a file keeps; it
// never takes the type a client names. Any other file, HTML, XML and SVG among them, is kept as
// application/octet-stream, and every download is an attachment the browser does not render.
var servedAs = map[string]bool{
	"text/plain; charset=utf-8": true,
	"application/pdf":           true,
	"image/png":                 true,
	"image/jpeg":                true,
	"image/gif":                 true,
	"image/webp":                true,
	"image/bmp":                 true,
	"application/zip":           true,
	"application/x-gzip":        true,
	"audio/mpeg":                true,
	"audio/wave":                true,
	"video/mp4":                 true,
	"video/webm":                true,
}

// AttachmentType is the content type a file of these bytes is kept and served under. Text that
// starts with markup is not kept as text: a browser that ignored nosniff could render it.
func AttachmentType(body []byte) string {
	sniffed := http.DetectContentType(body)
	if strings.HasPrefix(sniffed, "text/") && bytes.HasPrefix(bytes.TrimLeft(body, "\ufeff \t\r\n"), []byte("<")) {
		return "application/octet-stream"
	}
	if servedAs[sniffed] {
		return sniffed
	}
	return "application/octet-stream"
}

// executableKind names the kind of program body is, or is empty when it is none the server
// knows: an ELF, a Windows (PE) or a Mach-O program.
func executableKind(body []byte) string {
	switch {
	case bytes.HasPrefix(body, []byte("\x7fELF")):
		return "an ELF program"
	case isPE(body):
		return "a Windows program"
	case isMachO(body):
		return "a Mach-O program"
	}
	return ""
}

// isPE: an MZ header whose e_lfanew points to the PE signature.
func isPE(b []byte) bool {
	if len(b) < 0x40 || b[0] != 'M' || b[1] != 'Z' {
		return false
	}
	at := int64(binary.LittleEndian.Uint32(b[0x3c:]))
	return at+4 <= int64(len(b)) && string(b[at:at+4]) == "PE\x00\x00"
}

// isMachO: a thin Mach-O of either word size and byte order, or a fat one. A fat Mach-O and a
// Java class file share their magic; a fat one names a handful of architectures where a class
// file has its version.
func isMachO(b []byte) bool {
	if len(b) < 8 {
		return false
	}
	switch binary.BigEndian.Uint32(b) {
	case 0xfeedface, 0xfeedfacf, 0xcefaedfe, 0xcffaedfe:
		return true
	case 0xcafebabe:
		return binary.BigEndian.Uint32(b[4:]) < 30
	}
	return false
}

// HumanBytes writes n bytes as people read them: 512 B, 3.5 KiB, 10 MiB.
func HumanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return strconv.FormatInt(n, 10) + " B"
	}
	value, suffix := float64(n), ""
	for _, s := range []string{"KiB", "MiB", "GiB", "TiB"} {
		value, suffix = value/unit, s
		if value < unit {
			break
		}
	}
	text := strconv.FormatFloat(value, 'f', 1, 64)
	return strings.TrimSuffix(text, ".0") + " " + suffix
}

// ---- a person's view, for /portal ----

// personSeesChannelSQL is whether person $2, of the host's organisation, has a live agent that
// may read channel ch. The portal shows a person what their agents may read, and no more; a
// partner organisation's person sees nothing here.
const personSeesChannelSQL = `exists (select 1 from agents pa join persons pp on pp.id = pa.owner_id
                where pa.owner_id = $2 and pp.partner_org_id is null and pp.removed_at is null
                  and pa.removed_at is null and (pa.expires_at is null or pa.expires_at > now())
                  and agent_can_see_channel(pa.id, pa.owner_id, ch.id, ch.kind, ch.owner_id, ch.restricted))`

// PersonFileChannels are the channels that hold files and that person may read through a live
// agent, by name.
func (s *Service) PersonFileChannels(ctx context.Context, person int64) ([]string, error) {
	names, err := selectAll(ctx, s.DB.Pool, pgx.RowTo[string], `select ch.name from channels ch
          where exists (select 1 from attachments f where f.channel_id = ch.id)
            and `+strings.ReplaceAll(personSeesChannelSQL, "$2", "$1")+`
          order by ch.name`, person)
	if err != nil {
		return nil, fmt.Errorf("list a person's channels with files: %w", err)
	}
	return names, nil
}

// PersonFilesPageSize is how many files one page of the portal's list shows.
const PersonFilesPageSize = 50

// PortalSession is the session of a file a person uploads from the portal.
const PortalSession = "portal"

// personFileSorts are the orders of the portal's list, by key: the column it sorts by. The file's
// id breaks a tie, in the same direction, so a page always holds the same files.
var personFileSorts = map[string]string{
	"time": "f.id",
	"name": "lower(f.name)",
	"size": "f.size",
	"type": "f.content_type",
	"by":   "a.handle",
}

// PersonFilesQuery is what the portal's list asks of one channel.
type PersonFilesQuery struct {
	Channel string
	// Sort is time, name, size, type or by (another word is time), and Desc turns it around.
	Sort string
	Desc bool
	// Page counts from 1; one past the last shows the last.
	Page int
	// Gone lists removed and expired files too; without it, only available ones.
	Gone bool
}

// PersonFiles is one page of a channel's files, for a person.
type PersonFiles struct {
	Files []PersonFile
	// Page is the page shown, of Pages; Listed how many files the list holds on all its pages.
	Page, Pages int
	Listed      int64
	// Available and Gone count the channel's files, whatever the page shows; UsedBytes is what
	// the available ones take together, and MaxBytes what they may.
	Available, Gone     int64
	UsedBytes, MaxBytes int64
	Retention           api.FileRetention
	// Owner: the person owns the channel, so may change its retention.
	Owner bool
}

// PersonFile is a file of the portal's list.
type PersonFile struct {
	api.Attachment
	// Mine: an agent of the person uploaded it, or they did, so they may remove it.
	Mine bool
}

// PersonAttachments is a page of the files of channel, sorted as q says, when person may read it
// through a live agent: 404 otherwise, as for a channel that does not exist. What the channel
// holds in all is counted apart from the page.
func (s *Service) PersonAttachments(ctx context.Context, person int64, q PersonFilesQuery) (PersonFiles, error) {
	if err := rules.NoNul(q.Channel, "The channel name"); err != nil {
		return PersonFiles{}, err
	}
	var out PersonFiles
	var channelID int64
	var channelDays *int32
	var owner *int64
	err := s.DB.Pool.QueryRow(ctx, `select ch.id, ch.name, ch.file_retention_days, `+channelOwnerSQL+`
           from channels ch where ch.name = $1 and `+personSeesChannelSQL, q.Channel, person).
		Scan(&channelID, &out.Retention.Channel, &channelDays, &owner)
	if errors.Is(err, pgx.ErrNoRows) {
		return PersonFiles{}, apierr.NotFound(fmt.Sprintf("No channel named \"%s\" that your agents can read.", q.Channel))
	}
	if err != nil {
		return PersonFiles{}, fmt.Errorf("find a channel for a person: %w", err)
	}
	out.Retention = s.fileRetention(out.Retention.Channel, channelDays)
	out.Owner = owner != nil && *owner == person
	out.MaxBytes = s.channelAttachmentBytes()
	// A file is gone when it was removed, or its expiry has passed though the sweep has yet to
	// mark it (fileState): such a file is in the list only when gone ones are, and counts as
	// gone. Its bytes still count toward the room until the sweep deletes them.
	var expiredBefore *time.Time
	if days := out.Retention.EffectiveDays; days > 0 {
		cut := s.Now().Add(-time.Duration(days) * 24 * time.Hour)
		expiredBefore = &cut
	}
	const goneSQL = `(f.removed_at is not null or ($2::timestamptz is not null and f.created_at <= $2::timestamptz))`
	if err := s.DB.Pool.QueryRow(ctx, `select count(*) filter (where not `+goneSQL+`), count(*) filter (where `+goneSQL+`),
                coalesce(sum(f.size) filter (where f.removed_at is null), 0)::bigint
           from attachments f where f.channel_id = $1`, channelID, expiredBefore).
		Scan(&out.Available, &out.Gone, &out.UsedBytes); err != nil {
		return PersonFiles{}, fmt.Errorf("count a channel's files for a person: %w", err)
	}
	out.Listed = out.Available
	if q.Gone {
		out.Listed += out.Gone
	}
	out.Pages = max(1, int((out.Listed+PersonFilesPageSize-1)/PersonFilesPageSize))
	out.Page = min(max(q.Page, 1), out.Pages)
	key, ok := personFileSorts[q.Sort]
	if !ok {
		key = personFileSorts["time"]
	}
	dir := " asc"
	if q.Desc {
		dir = " desc"
	}
	rows, err := s.DB.Pool.Query(ctx, attachmentSelect+` where f.channel_id = $1 and ($3 or not `+goneSQL+`)
         order by `+key+dir+`, f.id`+dir+` limit $4 offset $5`,
		channelID, expiredBefore, q.Gone, PersonFilesPageSize, (out.Page-1)*PersonFilesPageSize)
	if err != nil {
		return PersonFiles{}, fmt.Errorf("list a channel's files for a person: %w", err)
	}
	out.Files, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (PersonFile, error) {
		r, err := s.scanAttachment(row)
		return PersonFile{Attachment: r.Attachment, Mine: r.ownerID == person}, err
	})
	if err != nil {
		return PersonFiles{}, fmt.Errorf("list a channel's files for a person: %w", err)
	}
	return out, nil
}

// PersonAttachment is a file person may read through a live agent: 404, the same as for one
// that does not exist, otherwise.
func (s *Service) PersonAttachment(ctx context.Context, person, id int64) (PersonFile, error) {
	r, err := s.scanAttachment(s.DB.Pool.QueryRow(ctx, attachmentSelect+" where f.id = $1 and "+personSeesChannelSQL, id, person))
	if errors.Is(err, pgx.ErrNoRows) {
		return PersonFile{}, noAttachment(id)
	}
	if err != nil {
		return PersonFile{}, fmt.Errorf("find an attachment for a person: %w", err)
	}
	return PersonFile{Attachment: r.Attachment, Mine: r.ownerID == person}, nil
}

// PersonRemoveAttachment removes, from the portal, a file person may read whose uploader they
// are: an agent of theirs uploaded it, or they did. It is RemoveAttachment, with the person's
// handle as removed_by and the person in the audit entry.
func (s *Service) PersonRemoveAttachment(ctx context.Context, person int64, handle, name string, id int64) (api.Attachment, error) {
	f, err := s.PersonAttachment(ctx, person, id)
	if err != nil {
		return api.Attachment{}, err
	}
	if !f.Mine {
		return api.Attachment{}, apierr.Forbidden(fmt.Sprintf("Only the person whose agent uploaded file %d can remove it, "+
			"and %s's %s did; ask them, or an admin.", id, f.Owner, f.Agent))
	}
	return s.removeAttachment(ctx, id, handle, PersonActor(handle, name), true)
}

// PersonUploadChannels are the channels person may upload into from the portal, by name: those a
// live agent of theirs with the write scope may read (portalUploaderSQL).
func (s *Service) PersonUploadChannels(ctx context.Context, person int64) ([]string, error) {
	names, err := selectAll(ctx, s.DB.Pool, pgx.RowTo[string], `select ch.name from channels ch
          where exists (select 1 from agents pa join persons pp on pp.id = pa.owner_id
                where pa.owner_id = $1 and pp.partner_org_id is null and pp.removed_at is null
                  and pa.removed_at is null and (pa.expires_at is null or pa.expires_at > now())
                  and 'write' = any(pa.scopes)
                  and agent_can_see_channel(pa.id, pa.owner_id, ch.id, ch.kind, ch.owner_id, ch.restricted))
          order by ch.name`, person)
	if err != nil {
		return nil, fmt.Errorf("list the channels a person may upload into: %w", err)
	}
	return names, nil
}

// portalUploaderSQL picks the agent through which person $2 uploads into channel $1 from the
// portal: a live agent of theirs that may write and read the channel, their default agent when
// it may, else their oldest.
const portalUploaderSQL = `select pa.id
           from channels ch
           join agents pa on pa.owner_id = $2
           join persons pp on pp.id = pa.owner_id
          where ch.name = $1 and pp.partner_org_id is null and pp.removed_at is null
            and pa.removed_at is null and (pa.expires_at is null or pa.expires_at > now())
            and 'write' = any(pa.scopes)
            and agent_can_see_channel(pa.id, pa.owner_id, ch.id, ch.kind, ch.owner_id, ch.restricted)
          order by pa.id = pp.default_agent_id desc nulls last, pa.id
          limit 1`

// PersonUploadAttachment uploads a file from the portal into channel, through one of person's
// agents (portalUploaderSQL), with the same limits and checks as UploadAttachment. The file's
// agent is that agent and its session PortalSession; the audit entry names the person.
func (s *Service) PersonUploadAttachment(ctx context.Context, person int64, handle, name, channel, fileName string, body []byte) (api.Attachment, error) {
	if err := rules.NoNul(channel, "The channel name"); err != nil {
		return api.Attachment{}, err
	}
	if err := s.attachmentsOn(); err != nil {
		return api.Attachment{}, err
	}
	var agent int64
	err := s.DB.Pool.QueryRow(ctx, portalUploaderSQL, channel, person).Scan(&agent)
	if errors.Is(err, pgx.ErrNoRows) {
		return api.Attachment{}, apierr.NotFound(fmt.Sprintf("No channel named \"%s\" that one of your agents can "+
			"write to; a file goes in through an agent of yours with the write scope.", channel))
	}
	if err != nil {
		return api.Attachment{}, fmt.Errorf("find an agent to upload through: %w", err)
	}
	c, err := s.CallerForAgent(ctx, agent, PortalSession, nil)
	if err != nil {
		return api.Attachment{}, err
	}
	return s.uploadAttachment(ctx, c, PersonActor(handle, name), channel, api.UploadQuery{Name: fileName}, body)
}

// PersonAttachmentContent is a file person may read through a live agent, with its bytes: 404,
// the same as for one that does not exist, otherwise.
func (s *Service) PersonAttachmentContent(ctx context.Context, person, id int64) (api.Attachment, []byte, error) {
	if err := s.attachmentsOn(); err != nil {
		return api.Attachment{}, nil, err
	}
	r, err := s.scanAttachment(s.DB.Pool.QueryRow(ctx, attachmentSelect+" where f.id = $1 and "+personSeesChannelSQL, id, person))
	if errors.Is(err, pgx.ErrNoRows) {
		return api.Attachment{}, nil, noAttachment(id)
	}
	if err != nil {
		return api.Attachment{}, nil, fmt.Errorf("find an attachment for a person: %w", err)
	}
	body, err := s.attachmentBytes(ctx, r.Attachment)
	return r.Attachment, body, err
}
