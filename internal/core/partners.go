package core

// Partner organisations (partner:<org>), the outbound gate on what the host posts there, and
// the approval queue where the host decides what the gate held (release, mask, stop).

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/apierr"
	"github.com/srcfl/myllra/internal/db"
	"github.com/srcfl/myllra/internal/gate"
	"github.com/srcfl/myllra/internal/jsonx"
	"github.com/srcfl/myllra/internal/rules"
	"github.com/srcfl/myllra/internal/rustcompat"
)

// ---- partner organisations ----

const partnerSelect = `
select po.id, po.slug, po.name, po.owner_id, op.handle as owner_handle,
       po.local_enabled, po.partner_enabled, po.allowlist,
       po.created_at, po.updated_at
  from partner_orgs po
  left join persons op on op.id = po.owner_id
`

// partnerRow is one partner_orgs row and its owner's handle.
type partnerRow struct {
	id             int64
	slug, name     string
	ownerID        *int64
	ownerHandle    *string
	localEnabled   bool
	partnerEnabled bool
	allowlist      []byte
	createdAt      time.Time
	updatedAt      time.Time
}

func scanPartner(row pgx.Row) (partnerRow, error) {
	var p partnerRow
	err := row.Scan(&p.id, &p.slug, &p.name, &p.ownerID, &p.ownerHandle,
		&p.localEnabled, &p.partnerEnabled, &p.allowlist, &p.createdAt, &p.updatedAt)
	return p, err
}

func queryPartners(ctx context.Context, q db.Querier, sql string, args ...any) ([]partnerRow, error) {
	rows, err := q.Query(ctx, sql, args...)
	if err != nil {
		return nil, fmt.Errorf("partners: list: %w", err)
	}
	partners, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (partnerRow, error) { return scanPartner(row) })
	if err != nil {
		return nil, fmt.Errorf("partners: list: %w", err)
	}
	return partners, nil
}

// parsedAllowlist is the stored allowlist; one that does not read is empty, which holds every
// clean message for the owner.
func (p partnerRow) parsedAllowlist() api.PartnerAllowlist {
	var al api.PartnerAllowlist
	if json.Unmarshal(p.allowlist, &al) != nil {
		return api.PartnerAllowlist{}
	}
	return al
}

// info describes the partner; a partner org's own caller does not see the host's owner or the
// allowlist.
func (p partnerRow) info(redactInternal bool) api.PartnerInfo {
	info := api.PartnerInfo{
		Org:            p.slug,
		Name:           p.name,
		Channel:        api.PartnerChannelPrefix + p.slug,
		LocalEnabled:   p.localEnabled,
		PartnerEnabled: p.partnerEnabled,
		CreatedAt:      p.createdAt,
		UpdatedAt:      p.updatedAt,
	}
	if !redactInternal {
		allowlist := p.parsedAllowlist()
		info.Owner = p.ownerHandle
		info.Allowlist = &allowlist
	}
	return info
}

func partnerInfos(partners []partnerRow, redactInternal bool) api.PartnersResponse {
	out := make([]api.PartnerInfo, len(partners))
	for i, p := range partners {
		out[i] = p.info(redactInternal)
	}
	return api.PartnersResponse{Partners: out}
}

// disabledSide names the side that turned the channel off, local before partner.
func (p partnerRow) disabledSide() (string, bool) {
	switch {
	case !p.localEnabled:
		return "local", true
	case !p.partnerEnabled:
		return "partner", true
	}
	return "", false
}

// postable is 403 while either side has the channel off: no post and no done reply then.
func (p partnerRow) postable(channel string) error {
	if side, off := p.disabledSide(); off {
		return apierr.Forbidden(fmt.Sprintf("Partner channel \"%s\" is currently disabled by the %s side.", channel, side))
	}
	return nil
}

// releasable is 403 while either side has the channel off; stop still works then.
func (p partnerRow) releasable(channel string) error {
	if !p.localEnabled {
		return apierr.Forbidden(fmt.Sprintf("Partner channel \"%s\" is disabled by the local side; re-enable it before releasing.", channel))
	}
	if !p.partnerEnabled {
		return apierr.Forbidden(fmt.Sprintf("Partner channel \"%s\" is disabled by the partner side; cannot release.", channel))
	}
	return nil
}

// partnerByID reads a partner that must exist.
func partnerByID(ctx context.Context, q db.Querier, id int64) (partnerRow, error) {
	p, err := scanPartner(q.QueryRow(ctx, partnerSelect+" where po.id = $1", id))
	if errors.Is(err, pgx.ErrNoRows) {
		return partnerRow{}, apierr.Internal()
	}
	if err != nil {
		return partnerRow{}, fmt.Errorf("partners: read partner: %w", err)
	}
	return p, nil
}

// partnerNamed reads the partner org, 404 when there is none.
func partnerNamed(ctx context.Context, q db.Querier, org string) (partnerRow, error) {
	if err := rules.NoNul(org, "partner org"); err != nil {
		return partnerRow{}, err
	}
	p, err := scanPartner(q.QueryRow(ctx, partnerSelect+" where po.slug = $1", org))
	if errors.Is(err, pgx.ErrNoRows) {
		return partnerRow{}, partnerNotFound(org)
	}
	if err != nil {
		return partnerRow{}, fmt.Errorf("partners: read partner: %w", err)
	}
	return p, nil
}

func partnerNotFound(org string) error {
	return apierr.NotFound(fmt.Sprintf("No partner organisation named \"%s\".", org))
}

// Partner sides, as partner.side_updated names them.
const (
	partnerSideLocal   = "local"
	partnerSidePartner = "partner"
)

// partnerSetSide turns one side's switch on or off.
func partnerSetSide(ctx context.Context, q db.Querier, id int64, side string, enabled bool) error {
	sql := "update partner_orgs set local_enabled = $2, updated_at = now() where id = $1"
	if side == partnerSidePartner {
		sql = "update partner_orgs set partner_enabled = $2, updated_at = now() where id = $1"
	}
	if _, err := q.Exec(ctx, sql, id, enabled); err != nil {
		return fmt.Errorf("partners: set the %s side: %w", side, err)
	}
	return nil
}

// ---- admin partner management ----

// AdminCreatePartner is POST /api/v1/admin/partners: the partner org and its shared
// partner:<org> channel.
func (s *Service) AdminCreatePartner(ctx context.Context, a Admin, req api.CreatePartnerRequest) (api.PartnerResponse, error) {
	if err := rules.Handle(req.Org, "partner org slug"); err != nil {
		return api.PartnerResponse{}, err
	}
	if err := rules.BoundedText(req.Name, rules.MaxNameChars, "name", true); err != nil {
		return api.PartnerResponse{}, err
	}
	topic := ""
	if req.Topic != nil {
		topic = *req.Topic
	}
	if err := rules.Topic(topic); err != nil {
		return api.PartnerResponse{}, err
	}
	if err := RefuseSecrets(topic); err != nil {
		return api.PartnerResponse{}, err
	}
	var raw api.PartnerAllowlist
	if req.Allowlist != nil {
		raw = *req.Allowlist
	}
	allowlist, err := gate.ValidateAllowlist(raw)
	if err != nil {
		return api.PartnerResponse{}, err
	}
	allowlistJSON, err := jsonx.Marshal(allowlist)
	if err != nil {
		return api.PartnerResponse{}, fmt.Errorf("partners: allowlist: %w", err)
	}
	channel := api.PartnerChannelPrefix + req.Org

	var created partnerRow
	err = s.DB.InTx(ctx, func(tx pgx.Tx) error {
		var ownerID *int64
		if req.Owner != nil {
			handle := *req.Owner
			if err := rules.NoNul(handle, "owner"); err != nil {
				return err
			}
			var id int64
			err := tx.QueryRow(ctx, `select id from persons
                  where handle = $1 and removed_at is null and partner_org_id is null`, handle).Scan(&id)
			if errors.Is(err, pgx.ErrNoRows) {
				return apierr.Invalid(fmt.Sprintf("No live host-org person has the handle \"%s\".", handle))
			}
			if err != nil {
				return fmt.Errorf("partners: find the owner: %w", err)
			}
			ownerID = &id
		}

		var partnerOrgID int64
		err := tx.QueryRow(ctx, `insert into partner_orgs (slug, name, owner_id, allowlist)
         values ($1, $2, $3, $4)
         returning id`, req.Org, req.Name, ownerID, string(allowlistJSON)).Scan(&partnerOrgID)
		if db.IsUniqueViolation(err) {
			return apierr.Conflict(fmt.Sprintf("A partner organisation named \"%s\" already exists.", req.Org))
		}
		if err != nil {
			return fmt.Errorf("partners: insert the partner: %w", err)
		}

		_, err = tx.Exec(ctx, `insert into channels (name, kind, topic, restricted, partner_org_id)
         values ($1, 'partner', $2, $3, $4)`, channel, topic, req.Restricted, partnerOrgID)
		if db.IsUniqueViolation(err) {
			return apierr.Conflict(fmt.Sprintf("Channel \"%s\" already exists.", channel))
		}
		if err != nil {
			return fmt.Errorf("partners: insert the channel: %w", err)
		}

		if err := WriteAudit(ctx, tx, a.Actor(), "partner.create", channel, map[string]any{
			"org":        req.Org,
			"name":       req.Name,
			"owner":      req.Owner,
			"restricted": req.Restricted,
			"allowlist":  allowlist,
		}); err != nil {
			return err
		}
		created, err = partnerByID(ctx, tx, partnerOrgID)
		return err
	})
	if err != nil {
		return api.PartnerResponse{}, err
	}
	org := req.Org
	return api.PartnerResponse{
		Partner: created.info(false),
		Channel: &api.ChannelInfo{
			Name:       channel,
			Kind:       api.ChannelPartner,
			Topic:      topic,
			Restricted: req.Restricted,
			PartnerOrg: &org,
		},
	}, nil
}

// AdminPartners is GET /api/v1/admin/partners: every partner org.
func (s *Service) AdminPartners(ctx context.Context, a Admin) (api.PartnersResponse, error) {
	partners, err := queryPartners(ctx, s.DB.Pool, partnerSelect+" order by po.slug")
	if err != nil {
		return api.PartnersResponse{}, err
	}
	return partnerInfos(partners, false), nil
}

// AdminUpdateAllowlist is PUT /api/v1/admin/partners/{org}/allowlist: the partner's Layer 1
// allowlist.
func (s *Service) AdminUpdateAllowlist(ctx context.Context, a Admin, org string, allowlist api.PartnerAllowlist) (api.PartnerResponse, error) {
	allowlist, err := gate.ValidateAllowlist(allowlist)
	if err != nil {
		return api.PartnerResponse{}, err
	}
	allowlistJSON, err := jsonx.Marshal(allowlist)
	if err != nil {
		return api.PartnerResponse{}, fmt.Errorf("partners: allowlist: %w", err)
	}
	return s.changePartner(ctx, org, false, func(tx pgx.Tx, p partnerRow) error {
		if _, err := tx.Exec(ctx, "update partner_orgs set allowlist = $2, updated_at = now() where id = $1",
			p.id, string(allowlistJSON)); err != nil {
			return fmt.Errorf("partners: update the allowlist: %w", err)
		}
		return WriteAudit(ctx, tx, a.Actor(), "partner.allowlist_updated", api.PartnerChannelPrefix+org,
			map[string]any{"org": org, "allowlist": allowlist})
	})
}

// AdminSetLocalEnabled is PUT /api/v1/admin/partners/{org}/local: the admin turns the host's
// side on or off.
func (s *Service) AdminSetLocalEnabled(ctx context.Context, a Admin, org string, req api.UpdatePartnerSideRequest) (api.PartnerResponse, error) {
	return s.changePartner(ctx, org, false, func(tx pgx.Tx, p partnerRow) error {
		if err := partnerSetSide(ctx, tx, p.id, partnerSideLocal, req.Enabled); err != nil {
			return err
		}
		return WriteAudit(ctx, tx, a.Actor(), "partner.side_updated", api.PartnerChannelPrefix+org,
			map[string]any{"org": org, "side": partnerSideLocal, "enabled": req.Enabled, "actor": "admin"})
	})
}

// changePartner runs change on the partner org in one transaction and answers with the partner
// as it then stands.
func (s *Service) changePartner(ctx context.Context, org string, redactInternal bool, change func(tx pgx.Tx, p partnerRow) error) (api.PartnerResponse, error) {
	var updated partnerRow
	err := s.DB.InTx(ctx, func(tx pgx.Tx) error {
		existing, err := partnerNamed(ctx, tx, org)
		if err != nil {
			return err
		}
		if err := change(tx, existing); err != nil {
			return err
		}
		updated, err = partnerByID(ctx, tx, existing.id)
		return err
	})
	if err != nil {
		return api.PartnerResponse{}, err
	}
	return api.PartnerResponse{Partner: updated.info(redactInternal)}, nil
}

// ---- each organisation's own view and switch ----

// Partners is GET /api/v1/partners: a host caller sees the partners its person owns or whose
// channel it can see; a partner caller sees only its own org, without the host's owner and
// allowlist.
func (s *Service) Partners(ctx context.Context, c *Caller) (api.PartnersResponse, error) {
	if err := c.RequireScope("read"); err != nil {
		return api.PartnersResponse{}, err
	}
	var partners []partnerRow
	var err error
	if c.PartnerOrgID != nil {
		partners, err = queryPartners(ctx, s.DB.Pool, partnerSelect+" where po.id = $1 order by po.slug", *c.PartnerOrgID)
	} else {
		partners, err = queryPartners(ctx, s.DB.Pool, partnerSelect+`
                  join channels ch on ch.partner_org_id = po.id and ch.kind = 'partner'
                 where po.owner_id = $2
                    or agent_can_see_channel($1, $2, ch.id, ch.kind, ch.owner_id, ch.restricted)
                 order by po.slug`, c.AgentID, c.OwnerID)
	}
	if err != nil {
		return api.PartnersResponse{}, err
	}
	return partnerInfos(partners, c.PartnerOrgID != nil), nil
}

// SetOwnSide is PUT /api/v1/partners/{org}/side: each organisation turns only its own side on
// or off.
//
//   - An agent of the partner org itself, with write, sets partner_enabled.
//   - A host agent sets local_enabled: one of the owner's agents with write, or, when the
//     partner has no owner, an agent with channels.
func (s *Service) SetOwnSide(ctx context.Context, c *Caller, org string, req api.UpdatePartnerSideRequest) (api.PartnerResponse, error) {
	return s.changePartner(ctx, org, c.PartnerOrgID != nil, func(tx pgx.Tx, p partnerRow) error {
		var side string
		switch {
		case c.PartnerOrgID != nil && *c.PartnerOrgID == p.id:
			if err := c.RequireScope("write"); err != nil {
				return err
			}
			side = partnerSidePartner
		case c.PartnerOrgID != nil:
			// Another partner org's agent does not learn that this one exists.
			return partnerNotFound(org)
		default:
			allowed := slices.Contains(c.Scopes, "channels")
			if p.ownerID != nil {
				allowed = c.OwnerID == *p.ownerID && slices.Contains(c.Scopes, "write")
			}
			if !allowed {
				return apierr.Forbidden(`Only the partner channel's owner (or an agent with the "channels" scope when no owner is set) may toggle the local side.`)
			}
			side = partnerSideLocal
		}
		if err := partnerSetSide(ctx, tx, p.id, side, req.Enabled); err != nil {
			return err
		}
		return WriteAudit(ctx, tx, AgentActor(c), "partner.side_updated", api.PartnerChannelPrefix+org, map[string]any{
			"org":     org,
			"side":    side,
			"enabled": req.Enabled,
			"actor":   c.Handle,
			"owner":   c.OwnerHandle,
		})
	})
}

// ---- posting in a partner channel ----

// partnerPost is a post in a partner:<org> channel, checked and on its way in.
type partnerPost struct {
	channel  ChannelRef
	partner  partnerRow
	text     string
	replyTo  *int64
	ask      bool
	clientID *string
	// attachments are the files of the channel the post points to.
	attachments []int64
}

// String keeps the text out of every log line.
func (p *partnerPost) String() string { return "partnerPost(" + p.channel.Name + ", [text hidden])" }

// PostPartnerMessage posts into a partner:<org> channel through the gate; pending is true when
// the gate holds it for the owner.
//
// A post by the partner org's own agent comes in, marked untrusted_external, and passes no gate.
// A host post goes out through gate Layers 1 and 2: red is refused (422 gate_blocked), green is
// written at once, and anything else waits in the approval queue, unseen by the partner.
func (s *Service) PostPartnerMessage(ctx context.Context, c *Caller, ch ChannelRef, req api.PostRequest) (resp api.PostResponse, pending bool, err error) {
	if ch.PartnerOrgID == nil {
		return api.PostResponse{}, false, apierr.Internal()
	}
	if req.ToPerson != nil {
		return api.PostResponse{}, false, apierr.Invalid("Smart person routing (`to_person`) is not supported on partner channels.")
	}
	if err := rules.Text(req.Text); err != nil {
		return api.PostResponse{}, false, err
	}
	clientID, err := rules.ClientID(req.ClientID)
	if err != nil {
		return api.PostResponse{}, false, err
	}
	if req.ReplyTo != nil {
		if err := s.CheckReplyTarget(ctx, ch.ID, *req.ReplyTo); err != nil {
			return api.PostResponse{}, false, err
		}
	}
	// A partner's agent posts inbound, as a message; the host's posts wait in the gate queue.
	sent := sentToGateSQL
	if c.PartnerOrgID != nil && *c.PartnerOrgID == *ch.PartnerOrgID {
		sent = sentAsMessageSQL
	}
	if err := s.checkNewPostAttachments(ctx, c, ch.ID, sent, clientID, req.Attachments); err != nil {
		return api.PostResponse{}, false, err
	}
	if s.Limits != nil && s.Limits.AgentPosts != nil {
		if retryAfter, ok := s.Limits.AgentPosts.Hit(c.AgentID); !ok {
			return api.PostResponse{}, false, apierr.RateLimited(retryAfter)
		}
	}

	partner, err := partnerByID(ctx, s.DB.Pool, *ch.PartnerOrgID)
	if err != nil {
		return api.PostResponse{}, false, err
	}
	if side, off := partner.disabledSide(); off {
		if err := s.DB.InTx(ctx, func(tx pgx.Tx) error {
			return WriteAudit(ctx, tx, AgentActor(c), "partner.post_rejected_disabled", ch.Name, map[string]any{
				"partner_org":   partner.slug,
				"disabled_side": side,
				"actor":         c.Handle,
				"owner":         c.OwnerHandle,
			})
		}); err != nil {
			return api.PostResponse{}, false, err
		}
		return api.PostResponse{}, false, partner.postable(ch.Name)
	}

	post := &partnerPost{channel: ch, partner: partner, text: req.Text, replyTo: req.ReplyTo, ask: req.Ask, clientID: clientID,
		attachments: req.Attachments}
	if c.PartnerOrgID != nil && *c.PartnerOrgID == partner.id {
		resp, err := s.postInbound(ctx, c, post)
		return resp, false, err
	}
	return s.postOutbound(ctx, c, post)
}

// partnerPostResponse answers a post in a partner channel. Such a post is relayed nowhere and
// names no recipients: the gate decides what leaves.
func partnerPostResponse(message api.Message, unknownMentions []string, duplicate bool, item *api.GateItem) api.PostResponse {
	return api.PostResponse{Message: message, UnknownMentions: unknownMentions, Duplicate: duplicate, Gate: item}
}

// newMessage is the message the post writes, from c's session.
func (p *partnerPost) newMessage(c *Caller, mentions Mentions, link ChainLink, untrustedExternal bool) *NewMessage {
	return &NewMessage{
		ChannelID:         p.channel.ID,
		Author:            AgentAuthor(c.AgentID, c.Session),
		Text:              p.text,
		ReplyTo:           p.replyTo,
		Ask:               p.ask,
		Mentions:          mentions,
		ClientID:          p.clientID,
		UntrustedExternal: untrustedExternal,
		Chain:             link,
		Attachments:       p.attachments,
	}
}

// mentionsAndChain resolves the post's mentions as seen from partnerOrgID, and places an ask in
// its chain.
func (s *Service) mentionsAndChain(ctx context.Context, c *Caller, p *partnerPost, partnerOrgID *int64) (Mentions, ChainLink, error) {
	mentions, err := s.ResolveMentions(ctx, p.text, partnerOrgID)
	if err != nil {
		return Mentions{}, ChainLink{}, err
	}
	var link ChainLink
	if p.ask {
		if link, err = s.ChainForNewAsk(ctx, c, &mentions); err != nil {
			return Mentions{}, ChainLink{}, err
		}
	}
	return mentions, link, nil
}

// postInbound writes a partner agent's post, marked untrusted_external. Its mentions reach only
// its own org.
func (s *Service) postInbound(ctx context.Context, c *Caller, p *partnerPost) (api.PostResponse, error) {
	if err := RefuseSecrets(p.text); err != nil {
		return api.PostResponse{}, err
	}
	mentions, link, err := s.mentionsAndChain(ctx, c, p, c.PartnerOrgID)
	if err != nil {
		return api.PostResponse{}, err
	}
	unknown := mentions.Unknown
	msg := p.newMessage(c, mentions, link, true)

	var message api.Message
	duplicate := false
	err = s.DB.InTx(ctx, func(tx pgx.Tx) error {
		inserted, _, err := s.Publish(ctx, tx, msg, nil, c, p.channel.Name)
		if err != nil {
			return err
		}
		var id int64
		switch {
		case inserted != nil:
			id = *inserted
			if err := WriteAudit(ctx, tx, AgentActor(c), "partner.inbound_message", p.channel.Name, map[string]any{
				"message_id":         id,
				"partner_org":        p.partner.slug,
				"channel":            p.channel.Name,
				"author_agent":       c.Handle,
				"author_owner":       c.OwnerHandle,
				"untrusted_external": true,
			}); err != nil {
				return err
			}
		case p.clientID != nil:
			if err := tx.QueryRow(ctx, "select id from messages where agent_id = $1 and client_id = $2",
				c.AgentID, *p.clientID).Scan(&id); err != nil {
				return fmt.Errorf("partners: find the earlier post: %w", err)
			}
			duplicate = true
		default:
			s.Log.Error("an inbound partner insert without client_id wrote nothing")
			return apierr.Internal()
		}
		message, err = MessageByID(ctx, tx, id)
		return err
	})
	if err != nil {
		return api.PostResponse{}, err
	}
	return partnerPostResponse(message, unknown, duplicate, nil), nil
}

// postOutbound puts a host post through the gate.
func (s *Service) postOutbound(ctx context.Context, c *Caller, p *partnerPost) (api.PostResponse, bool, error) {
	if p.clientID != nil {
		if resp, pending, found, err := s.repeatedOutbound(ctx, c, *p.clientID); found || err != nil {
			return resp, pending, err
		}
	}
	eval := gate.EvaluateOutbound(ctx, s.Classifier, p.partner.slug, p.channel.Name, c.Handle, c.OwnerHandle, p.text, p.partner.parsedAllowlist())
	if eval.Verdict != api.GateRed && len(p.attachments) > 0 {
		// The gate reads text, not files: a post that carries files waits for a person, who is
		// told so.
		if eval.Verdict == api.GateGreen {
			eval.Verdict = api.GateYellow
		}
		eval.Reasons = append(eval.Reasons, AttachmentsNeedReview)
	}
	reasons, err := jsonx.Marshal(eval.Reasons)
	if err != nil {
		return api.PostResponse{}, false, fmt.Errorf("partners: reasons: %w", err)
	}
	switch eval.Verdict {
	case api.GateRed:
		return api.PostResponse{}, false, s.blockOutbound(ctx, c, p, eval, string(reasons))
	case api.GateGreen:
		resp, err := s.releaseOutbound(ctx, c, p, eval, string(reasons))
		return resp, false, err
	}
	resp, err := s.holdOutbound(ctx, c, p, eval, string(reasons))
	return resp, err == nil, err
}

// repeatedOutbound answers a post whose client_id this agent used before in the gate queue, as
// the item now stands: blocked is refused again, anything else is a duplicate.
func (s *Service) repeatedOutbound(ctx context.Context, c *Caller, clientID string) (resp api.PostResponse, pending, found bool, err error) {
	var gateID int64
	err = s.DB.Pool.QueryRow(ctx, "select id from partner_gate_queue where author_agent_id = $1 and client_id = $2",
		c.AgentID, clientID).Scan(&gateID)
	if errors.Is(err, pgx.ErrNoRows) {
		return api.PostResponse{}, false, false, nil
	}
	if err != nil {
		return api.PostResponse{}, false, false, fmt.Errorf("partners: find the earlier post: %w", err)
	}
	row, err := gateRowByID(ctx, s.DB.Pool, gateID)
	if err != nil || row == nil {
		return api.PostResponse{}, false, false, err
	}
	status := api.GateStatusFromDB(row.status)
	if status == api.GateBlocked {
		return api.PostResponse{}, false, true, apierr.GateBlocked(row.parsedReasons())
	}
	message := row.previewMessage()
	if row.messageID != nil {
		if message, err = MessageByID(ctx, s.DB.Pool, *row.messageID); err != nil {
			return api.PostResponse{}, false, true, err
		}
	}
	message.GateStatus, message.GateID = &status, &row.id
	item := row.item()
	return partnerPostResponse(message, nil, true, &item), status == api.GatePending, true, nil
}

// gateAuditDetail is what every gate verdict on a post writes to the audit log; never its text.
func (p *partnerPost) gateAuditDetail(c *Caller, gateID int64, verdict string, eval gate.Evaluation) map[string]any {
	return map[string]any{
		"gate_id":      gateID,
		"partner_org":  p.partner.slug,
		"channel":      p.channel.Name,
		"author_agent": c.Handle,
		"author_owner": c.OwnerHandle,
		"verdict":      verdict,
		"classifier":   eval.Classifier,
		"reasons":      eval.Reasons,
	}
}

// blockOutbound records a red post, masked, and refuses it.
func (s *Service) blockOutbound(ctx context.Context, c *Caller, p *partnerPost, eval gate.Evaluation, reasons string) error {
	// Never store a raw secret or PII in partner_gate_queue or audit_log.
	preview := gate.MaskSensitive(p.text)
	err := s.DB.InTx(ctx, func(tx pgx.Tx) error {
		var gateID int64
		if err := tx.QueryRow(ctx, `insert into partner_gate_queue
                     (partner_org_id, channel_id, author_agent_id, author_owner_id, session,
                      reply_to, ask, client_id, text, verdict, status, classifier, reasons, decided_at)
                 values ($1, $2, $3, $4, $5, $6, $7, $8, $9, 'red', 'blocked', $10, $11, now())
                 returning id`,
			p.partner.id, p.channel.ID, c.AgentID, c.OwnerID, c.Session,
			p.replyTo, p.ask, p.clientID, preview, eval.Classifier, reasons).Scan(&gateID); err != nil {
			return fmt.Errorf("partners: record the blocked post: %w", err)
		}
		if err := s.linkFiles(ctx, tx, "gate_queue_attachments", "gate_id", gateID, p.channel.ID, p.attachments); err != nil {
			return err
		}
		return WriteAudit(ctx, tx, AgentActor(c), "gate.blocked", p.channel.Name, p.gateAuditDetail(c, gateID, "red", eval))
	})
	if err != nil {
		return err
	}
	return apierr.GateBlocked(eval.Reasons)
}

// releaseOutbound writes a green post at once, and its gate item as released.
func (s *Service) releaseOutbound(ctx context.Context, c *Caller, p *partnerPost, eval gate.Evaluation, reasons string) (api.PostResponse, error) {
	mentions, link, err := s.mentionsAndChain(ctx, c, p, nil)
	if err != nil {
		return api.PostResponse{}, err
	}
	unknown := mentions.Unknown
	msg := p.newMessage(c, mentions, link, false)

	var message api.Message
	var item api.GateItem
	err = s.DB.InTx(ctx, func(tx pgx.Tx) error {
		inserted, _, err := s.Publish(ctx, tx, msg, nil, c, p.channel.Name)
		if err != nil {
			return err
		}
		if inserted == nil {
			s.Log.Error("green partner outbound insert wrote nothing")
			return apierr.Internal()
		}
		messageID := *inserted
		var gateID int64
		if err := tx.QueryRow(ctx, `insert into partner_gate_queue
                     (partner_org_id, channel_id, author_agent_id, author_owner_id, session,
                      reply_to, ask, client_id, text, released_text, verdict, status, classifier,
                      reasons, message_id, decided_at)
                 values ($1, $2, $3, $4, $5, $6, $7, $8, $9, $9, 'green', 'released', $10, $11, $12, now())
                 returning id`,
			p.partner.id, p.channel.ID, c.AgentID, c.OwnerID, c.Session,
			p.replyTo, p.ask, p.clientID, p.text, eval.Classifier, reasons, messageID).Scan(&gateID); err != nil {
			return fmt.Errorf("partners: record the released post: %w", err)
		}
		detail := p.gateAuditDetail(c, gateID, "green", eval)
		detail["message_id"] = messageID
		if err := WriteAudit(ctx, tx, AgentActor(c), "gate.auto_released", p.channel.Name, detail); err != nil {
			return err
		}
		if message, err = MessageByID(ctx, tx, messageID); err != nil {
			return err
		}
		status := api.GateReleased
		message.GateStatus, message.GateID = &status, &gateID
		item, err = gateItemByID(ctx, tx, gateID)
		return err
	})
	if err != nil {
		return api.PostResponse{}, err
	}
	return partnerPostResponse(message, unknown, false, &item), nil
}

// holdOutbound puts a yellow or mask post in the approval queue; no message is written, so the
// partner sees nothing of it until someone decides.
func (s *Service) holdOutbound(ctx context.Context, c *Caller, p *partnerPost, eval gate.Evaluation, reasons string) (api.PostResponse, error) {
	verdict := string(api.GateYellow)
	if eval.Verdict == api.GateMask {
		verdict = string(api.GateMask)
	}
	var row *gateRow
	err := s.DB.InTx(ctx, func(tx pgx.Tx) error {
		var gateID int64
		if err := tx.QueryRow(ctx, `insert into partner_gate_queue
                     (partner_org_id, channel_id, author_agent_id, author_owner_id, session,
                      reply_to, ask, client_id, text, suggested_masked_text, verdict, status,
                      classifier, reasons)
                 values ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, 'pending', $12, $13)
                 returning id`,
			p.partner.id, p.channel.ID, c.AgentID, c.OwnerID, c.Session,
			p.replyTo, p.ask, p.clientID, p.text, eval.SuggestedMaskedText, verdict, eval.Classifier, reasons).Scan(&gateID); err != nil {
			return fmt.Errorf("partners: hold the post: %w", err)
		}
		if err := s.linkFiles(ctx, tx, "gate_queue_attachments", "gate_id", gateID, p.channel.ID, p.attachments); err != nil {
			return err
		}
		if err := WriteAudit(ctx, tx, AgentActor(c), "gate.pending", p.channel.Name, p.gateAuditDetail(c, gateID, verdict, eval)); err != nil {
			return err
		}
		var err error
		row, err = gateRowMust(ctx, tx, gateID)
		return err
	})
	if err != nil {
		return api.PostResponse{}, err
	}
	item := row.item()
	return partnerPostResponse(row.previewMessage(), nil, false, &item), nil
}

// PartnerDoneReply is what done needs to know of a reply it may post in a partner channel.
type PartnerDoneReply struct {
	// PartnerOrg is the partner org's slug.
	PartnerOrg string
	// Channel is the partner channel's name, partner:<org>.
	Channel string
	// Inbound is true when the replying agent belongs to the partner org itself: its reply is
	// untrusted_external and passes no gate. False means the gate let a host reply out (green).
	Inbound bool
}

// CheckPartnerDoneReply runs the gate over a done reply in a partner channel: nil when the
// channel is no partner channel. Only green goes out directly; red is refused (422
// gate_blocked, and audited), anything else must be posted as a reply for the owner to approve
// (422 gate_review_required). Either side's switch off is 403.
func (s *Service) CheckPartnerDoneReply(ctx context.Context, c *Caller, channelID int64, text string) (*PartnerDoneReply, error) {
	var channel string
	var partnerOrgID *int64
	err := s.DB.Pool.QueryRow(ctx, "select name, partner_org_id from channels where id = $1 and kind = 'partner'",
		channelID).Scan(&channel, &partnerOrgID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("partners: read the channel: %w", err)
	}
	if partnerOrgID == nil {
		return nil, nil
	}
	partner, err := partnerByID(ctx, s.DB.Pool, *partnerOrgID)
	if err != nil {
		return nil, err
	}
	if err := partner.postable(channel); err != nil {
		return nil, err
	}
	if c.PartnerOrgID != nil && *c.PartnerOrgID == partner.id {
		return &PartnerDoneReply{PartnerOrg: partner.slug, Channel: channel, Inbound: true}, nil
	}
	eval := gate.EvaluateOutbound(ctx, s.Classifier, partner.slug, channel, c.Handle, c.OwnerHandle, text, partner.parsedAllowlist())
	switch eval.Verdict {
	case api.GateRed:
		if err := s.DB.InTx(ctx, func(tx pgx.Tx) error {
			return WriteAudit(ctx, tx, AgentActor(c), "gate.blocked", channel, map[string]any{
				"partner_org":  partner.slug,
				"channel":      channel,
				"author_agent": c.Handle,
				"author_owner": c.OwnerHandle,
				"via":          "done",
				"verdict":      "red",
				"classifier":   eval.Classifier,
				"reasons":      eval.Reasons,
			})
		}); err != nil {
			return nil, err
		}
		return nil, apierr.GateBlocked(eval.Reasons)
	case api.GateGreen:
		return &PartnerDoneReply{PartnerOrg: partner.slug, Channel: channel}, nil
	}
	return nil, apierr.GateReviewRequired(fmt.Sprintf(
		"This reply to a partner channel ask did not match the partner allowlist (%s); post a reply to \"%s\" for owner gate approval instead.",
		strings.Join(eval.Reasons, "; "), channel))
}

// ---- the approval queue ----

// heldFiles are the files gate item id carries, in their order, each still there: a release
// publishes the post as the person saw it, with all its files, or not at all. A file that was
// removed or expired while the post waited refuses the release with 409 conflict; the item can
// still be stopped, and its author post again. The item's channel and then its files are locked
// for share, as lockFilesToLink does, so no retention change, removal or sweep moves under them
// until the message is written; Publish checks them again once it holds the writers' lock.
func (s *Service) heldFiles(ctx context.Context, tx pgx.Tx, id int64) ([]int64, error) {
	if _, err := tx.Exec(ctx, `select 1 from channels
             where id = (select channel_id from partner_gate_queue where id = $1)
               and exists (select 1 from gate_queue_attachments where gate_id = $1)
               for share`, id); err != nil {
		return nil, fmt.Errorf("partners: lock the channel of a gate item: %w", err)
	}
	type held struct {
		id          int64
		name        string
		reason      *string
		created     time.Time
		channelDays *int32
	}
	files, err := selectAll(ctx, tx, func(row pgx.CollectableRow) (held, error) {
		var h held
		err := row.Scan(&h.id, &h.name, &h.reason, &h.created, &h.channelDays)
		return h, err
	}, `select f.id, f.name, f.removed_reason, f.created_at, ch.file_retention_days
           from gate_queue_attachments l join attachments f on f.id = l.attachment_id
           join channels ch on ch.id = f.channel_id
          where l.gate_id = $1
          order by l.position
            for share of f`, id)
	if err != nil {
		return nil, fmt.Errorf("partners: read the files of a gate item: %w", err)
	}
	ids := make([]int64, 0, len(files))
	for _, f := range files {
		if state, _ := s.fileState(f.reason, f.created, f.channelDays); state != api.AttachmentAvailable {
			how := "was removed"
			if state == api.AttachmentExpired {
				how = "expired"
			}
			return nil, apierr.Conflict(fmt.Sprintf("File %d (%s) %s while this post waited, so it cannot go out as it "+
				"was written. Stop it (gate action stop), and let its author post again without the file or with a "+
				"new upload.", f.id, f.name, how))
		}
		ids = append(ids, f.id)
	}
	return ids, nil
}

// AttachmentsNeedReview is the reason the gate gives for holding a host post that would have
// passed but carries files: the gate reads text, so a person looks at the files.
const AttachmentsNeedReview = "carries attachments, which a person reviews"

// gateAttachmentsSQL is the files gate item q carries, in their order, as JSON (attachmentRefs
// reads it).
const gateAttachmentsSQL = `(select coalesce(json_agg(` + attachmentRefSQL + ` order by l.position), '[]'::json)
          from gate_queue_attachments l join attachments f on f.id = l.attachment_id
         where l.gate_id = q.id)`

const gateSelect = `
select q.id, q.partner_org_id, po.slug as partner_org, po.owner_id as partner_owner_id,
       q.channel_id, ch.name as channel,
       q.author_agent_id, a.handle as author_agent, a.name as author_agent_name,
       q.author_owner_id, ap.handle as author_owner, a.owner_id as author_agent_owner_id,
       q.session, q.reply_to, q.ask,
       q.text, q.suggested_masked_text, q.released_text,
       q.verdict, q.status, q.classifier, q.reasons,
       q.message_id, da.handle as decided_by, q.decision_note,
       q.created_at, q.decided_at,
       ` + gateAttachmentsSQL + ` as attachments
  from partner_gate_queue q
  join partner_orgs po on po.id = q.partner_org_id
  join channels ch on ch.id = q.channel_id
  join agents a on a.id = q.author_agent_id
  join persons ap on ap.id = q.author_owner_id
  left join agents da on da.id = q.decided_by_agent_id
`

// gateRow is one partner_gate_queue row with the names it points at. It holds the message's
// text, so it is never logged.
type gateRow struct {
	id                  int64
	partnerOrgID        int64
	partnerOrg          string
	partnerOwnerID      *int64
	channelID           int64
	channel             string
	authorAgentID       int64
	authorAgent         string
	authorAgentName     string
	authorOwnerID       int64
	authorOwner         string
	authorAgentOwnerID  int64
	session             string
	replyTo             *int64
	ask                 bool
	text                string
	suggestedMaskedText *string
	releasedText        *string
	verdict             string
	status              string
	classifier          string
	reasons             []byte
	messageID           *int64
	decidedBy           *string
	decisionNote        string
	createdAt           time.Time
	decidedAt           *time.Time
	attachments         []byte
}

// String keeps the text out of every log line.
func (r *gateRow) String() string {
	return fmt.Sprintf("gateRow(%d, %s, %s)", r.id, r.channel, r.status)
}

func scanGateRow(row pgx.Row) (*gateRow, error) {
	var r gateRow
	err := row.Scan(&r.id, &r.partnerOrgID, &r.partnerOrg, &r.partnerOwnerID,
		&r.channelID, &r.channel,
		&r.authorAgentID, &r.authorAgent, &r.authorAgentName,
		&r.authorOwnerID, &r.authorOwner, &r.authorAgentOwnerID,
		&r.session, &r.replyTo, &r.ask,
		&r.text, &r.suggestedMaskedText, &r.releasedText,
		&r.verdict, &r.status, &r.classifier, &r.reasons,
		&r.messageID, &r.decidedBy, &r.decisionNote,
		&r.createdAt, &r.decidedAt, &r.attachments)
	return &r, err
}

// gateRowByID reads a gate item; nil when there is none.
func gateRowByID(ctx context.Context, q db.Querier, id int64) (*gateRow, error) {
	r, err := scanGateRow(q.QueryRow(ctx, gateSelect+" where q.id = $1", id))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("partners: read gate item: %w", err)
	}
	return r, nil
}

// gateRowMust reads a gate item that must exist.
func gateRowMust(ctx context.Context, q db.Querier, id int64) (*gateRow, error) {
	r, err := gateRowByID(ctx, q, id)
	if err == nil && r == nil {
		return nil, apierr.Internal()
	}
	return r, err
}

func gateItemByID(ctx context.Context, q db.Querier, id int64) (api.GateItem, error) {
	r, err := gateRowMust(ctx, q, id)
	if err != nil {
		return api.GateItem{}, err
	}
	return r.item(), nil
}

// canView: the partner's owner sees its items; with no owner set, any host person but the
// author's does.
func (r *gateRow) canView(c *Caller) bool {
	if r.partnerOwnerID != nil {
		return c.OwnerID == *r.partnerOwnerID
	}
	return !r.authorsPerson(c)
}

// authorsPerson: c belongs to the item's author, which is two persons when they differ: the one
// whose agent queued it (author_owner_id) and the one that agent belongs to now, since a person
// merge moves agents after their items were queued. The agents of neither may decide it.
func (r *gateRow) authorsPerson(c *Caller) bool {
	return c.OwnerID == r.authorOwnerID || c.OwnerID == r.authorAgentOwnerID
}

func (r *gateRow) parsedReasons() []string {
	var reasons []string
	if json.Unmarshal(r.reasons, &reasons) != nil {
		return nil
	}
	return reasons
}

func (r *gateRow) item() api.GateItem {
	return api.GateItem{
		ID:                  r.id,
		PartnerOrg:          r.partnerOrg,
		Channel:             r.channel,
		AuthorAgent:         r.authorAgent,
		AuthorOwner:         r.authorOwner,
		Session:             r.session,
		ReplyTo:             r.replyTo,
		Ask:                 r.ask,
		Text:                r.text,
		SuggestedMaskedText: r.suggestedMaskedText,
		ReleasedText:        r.releasedText,
		Verdict:             api.GateVerdictFromDB(r.verdict),
		Status:              api.GateStatusFromDB(r.status),
		Classifier:          r.classifier,
		Reasons:             r.parsedReasons(),
		MessageID:           r.messageID,
		DecidedBy:           r.decidedBy,
		DecisionNote:        r.decisionNote,
		CreatedAt:           r.createdAt,
		DecidedAt:           r.decidedAt,
		Attachments:         attachmentRefs(r.attachments),
	}
}

// previewMessage is the message the item would be, for an author whose post the gate holds:
// id 0 until it is written.
func (r *gateRow) previewMessage() api.Message {
	var id int64
	if r.messageID != nil {
		id = *r.messageID
	}
	text := r.text
	if r.releasedText != nil {
		text = *r.releasedText
	}
	status, gateID := api.GateStatusFromDB(r.status), r.id
	return api.Message{
		ID:      id,
		Channel: r.channel,
		Author: api.Author{
			Kind:    api.AuthorAgent,
			Handle:  r.authorAgent,
			Name:    r.authorAgentName,
			Owner:   r.authorOwner,
			Session: r.session,
		},
		Text:        text,
		ReplyTo:     r.replyTo,
		Ask:         r.ask,
		Mentions:    []string{},
		CreatedAt:   r.createdAt,
		GateStatus:  &status,
		GateID:      &gateID,
		Attachments: attachmentRefs(r.attachments),
	}
}

// Approver is who decides on a gate item: an agent on the host's side (the partner's owner, or
// any other host person when the partner has no owner), or the admin token, which may decide
// any item (break-glass). Only an agent is checked for approving its own person's message.
// Each keeps its own texts and its own actor in the audit log.
type Approver struct {
	Caller *Caller
	Admin  *Admin
}

// AgentApprover is c deciding.
func AgentApprover(c *Caller) Approver { return Approver{Caller: c} }

// AdminApprover is the admin token deciding.
func AdminApprover(a Admin) Approver { return Approver{Admin: &a} }

// check is the agent's checks before anything is read: a scope, and the host's side. The admin
// needs none.
func (who Approver) check(scope string) error {
	switch {
	case who.Caller != nil:
		if err := who.Caller.RequireScope(scope); err != nil {
			return err
		}
		if who.Caller.PartnerOrgID != nil {
			return apierr.Forbidden("Partner organisation agents cannot access the host outbound gate approval queue.")
		}
		return nil
	case who.Admin != nil:
		return nil
	}
	return errors.New("core: a gate approver names neither an agent nor the admin")
}

func (who Approver) actor() Actor {
	if who.Caller != nil {
		return AgentActor(who.Caller)
	}
	return who.Admin.Actor()
}

// decider is what the item and the audit log record of who decided: the agent's id, handle and
// person, or no agent and "admin".
func (who Approver) decider() (agentID *int64, handle, owner string) {
	if c := who.Caller; c != nil {
		return &c.AgentID, c.Handle, c.OwnerHandle
	}
	return nil, "admin", "admin"
}

// notFound is the 404 for an item the approver may not decide or that does not exist.
func (who Approver) notFound(id int64) error {
	if who.Caller != nil {
		return apierr.NotFound(fmt.Sprintf("No gate queue item %d that you own.", id))
	}
	return apierr.NotFound(fmt.Sprintf("No gate queue item %d.", id))
}

// gateStatusFilter reads GateQueueQuery.status: pending when missing, nil for all.
func gateStatusFilter(raw *string) (*string, error) {
	status := string(api.GatePending)
	if raw != nil {
		status = strings.TrimSpace(*raw)
	}
	switch status {
	case "", string(api.GatePending):
		pending := string(api.GatePending)
		return &pending, nil
	case "all":
		return nil, nil
	case string(api.GateReleased), string(api.GateMasked), string(api.GateStopped), string(api.GateBlocked):
		return &status, nil
	}
	return nil, apierr.Invalid(fmt.Sprintf("status must be pending, all, released, masked, stopped, or blocked, not %s.", rustcompat.Debug(status)))
}

// gatePartnerFilter reads GateQueueQuery.partner: a slug, or the channel name partner:<slug>.
func gatePartnerFilter(raw *string) (*string, error) {
	if raw == nil {
		return nil, nil
	}
	partner := strings.TrimSpace(*raw)
	if partner == "" {
		return nil, nil
	}
	partner = strings.TrimPrefix(partner, api.PartnerChannelPrefix)
	if err := rules.NoNul(partner, "partner"); err != nil {
		return nil, err
	}
	return &partner, nil
}

// GateQueue is GET /api/v1/gate/queue and GET /api/v1/admin/gate/queue: the items an agent's
// person may decide, or for the admin every item, oldest first.
func (s *Service) GateQueue(ctx context.Context, who Approver, q api.GateQueueQuery) (api.GateQueueResponse, error) {
	if err := who.check("read"); err != nil {
		return api.GateQueueResponse{}, err
	}
	limit, err := rules.ReadLimit(q.Limit)
	if err != nil {
		return api.GateQueueResponse{}, err
	}
	status, err := gateStatusFilter(q.Status)
	if err != nil {
		return api.GateQueueResponse{}, err
	}
	partner, err := gatePartnerFilter(q.Partner)
	if err != nil {
		return api.GateQueueResponse{}, err
	}

	var rows pgx.Rows
	if c := who.Caller; c != nil {
		rows, err = s.DB.Pool.Query(ctx, gateSelect+`
          where (po.owner_id = $1
                 or (po.owner_id is null and q.author_owner_id <> $1 and a.owner_id <> $1))
            and ($2::text is null or q.status = $2)
            and ($3::text is null or po.slug = $3)
          order by q.id asc
          limit $4`, c.OwnerID, status, partner, int64(limit))
	} else {
		rows, err = s.DB.Pool.Query(ctx, gateSelect+`
          where ($1::text is null or q.status = $1)
            and ($2::text is null or po.slug = $2)
          order by q.id asc
          limit $3`, status, partner, int64(limit))
	}
	if err != nil {
		return api.GateQueueResponse{}, fmt.Errorf("partners: list the gate queue: %w", err)
	}
	found, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (*gateRow, error) { return scanGateRow(row) })
	if err != nil {
		return api.GateQueueResponse{}, fmt.Errorf("partners: list the gate queue: %w", err)
	}
	items := make([]api.GateItem, len(found))
	for i, r := range found {
		items[i] = r.item()
	}
	return api.GateQueueResponse{Items: items}, nil
}

// GateItem is GET /api/v1/gate/queue/{id}: one item the caller may decide.
func (s *Service) GateItem(ctx context.Context, c *Caller, id int64) (api.GateItemResponse, error) {
	who := AgentApprover(c)
	if err := who.check("read"); err != nil {
		return api.GateItemResponse{}, err
	}
	row, err := gateRowByID(ctx, s.DB.Pool, id)
	if err != nil {
		return api.GateItemResponse{}, err
	}
	if row == nil || !row.canView(c) {
		return api.GateItemResponse{}, who.notFound(id)
	}
	return api.GateItemResponse{Item: row.item()}, nil
}

// Gate actions: what an approver does with a held item.
const (
	// GateActionRelease publishes the item's text as it is.
	GateActionRelease = "release"
	// GateActionMask publishes a masked text: the one given, else the classifier's suggestion,
	// else the text with every secret and PII span masked. It is scanned again first.
	GateActionMask = "mask"
	// GateActionStop ends the item; nothing is published.
	GateActionStop = "stop"
)

// GateAction is what an approver does with a held item.
type GateAction struct {
	// Kind is GateActionRelease, GateActionMask or GateActionStop.
	Kind string
	// Text is the replacement for mask; release and stop ignore it.
	Text *string
	Note *string
}

// Decide is POST /api/v1/gate/queue/{id}/{release,mask,stop} and the admin's same routes. The
// item must be pending, and an agent may not decide one its own person wrote (403), nor one of
// a partner another person owns (404). Release and mask need both sides switched on; stop does
// not.
func (s *Service) Decide(ctx context.Context, who Approver, id int64, action GateAction) (api.GateActionResponse, error) {
	switch action.Kind {
	case GateActionRelease, GateActionMask, GateActionStop:
	default:
		return api.GateActionResponse{}, fmt.Errorf("core: unknown gate action %q", action.Kind)
	}
	if err := who.check("write"); err != nil {
		return api.GateActionResponse{}, err
	}
	note := ""
	if action.Note != nil {
		note = strings.TrimSpace(*action.Note)
	}
	if err := rules.BoundedText(note, rules.MaxGateNoteChars, "note", false); err != nil {
		return api.GateActionResponse{}, err
	}
	if err := RefuseSecrets(note); err != nil {
		return api.GateActionResponse{}, err
	}

	var resp api.GateActionResponse
	err := s.DB.InTx(ctx, func(tx pgx.Tx) error {
		locked, err := s.lockPendingGateItem(ctx, tx, who, id)
		if err != nil {
			return err
		}
		d := &gateDecision{who: who, item: locked, note: note}
		if action.Kind == GateActionStop {
			resp, err = s.stopGateItem(ctx, tx, d)
		} else {
			resp, err = s.publishGateItem(ctx, tx, d, action)
		}
		return err
	})
	if err != nil {
		return api.GateActionResponse{}, err
	}
	return resp, nil
}

// lockPendingGateItem locks the item's row first, so that decisions on it run one after the
// other, then checks that who may decide it and that it still waits.
func (s *Service) lockPendingGateItem(ctx context.Context, tx pgx.Tx, who Approver, id int64) (*gateRow, error) {
	var locked int64
	err := tx.QueryRow(ctx, "select id from partner_gate_queue where id = $1 for update", id).Scan(&locked)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, who.notFound(id)
	}
	if err != nil {
		return nil, fmt.Errorf("partners: lock the gate item: %w", err)
	}
	row, err := gateRowMust(ctx, tx, id)
	if err != nil {
		return nil, err
	}
	if c := who.Caller; c != nil {
		// No self-approval: neither the authoring agent nor any other agent of its person may
		// decide it. A trigger on partner_gate_queue refuses it too.
		if c.AgentID == row.authorAgentID {
			return nil, apierr.Forbidden("Self-approval is not allowed: the authoring agent cannot release, mask, or stop its own pending message.")
		}
		if row.authorsPerson(c) {
			return nil, apierr.Forbidden("Self-approval is not allowed: none of the author's own agents may release, mask, or stop this pending message.")
		}
		if row.partnerOwnerID != nil && c.OwnerID != *row.partnerOwnerID {
			return nil, who.notFound(id)
		}
	}
	if row.status != string(api.GatePending) {
		return nil, apierr.Conflict(fmt.Sprintf("Gate queue item %d is already %s; only pending items can be decided.", id, row.status))
	}
	return row, nil
}

// gateDecision is one approver's decision on one locked item.
type gateDecision struct {
	who  Approver
	item *gateRow
	note string
}

// auditDetail is what every decision writes to the audit log; never the text.
func (d *gateDecision) auditDetail() map[string]any {
	_, handle, owner := d.who.decider()
	return map[string]any{
		"gate_id":          d.item.id,
		"partner_org":      d.item.partnerOrg,
		"channel":          d.item.channel,
		"decided_by":       handle,
		"decided_by_owner": owner,
		"note":             d.note,
	}
}

// publishGateItem releases or masks the item: it writes the message as its author's, marks the
// item, and answers with both.
func (s *Service) publishGateItem(ctx context.Context, tx pgx.Tx, d *gateDecision, action GateAction) (api.GateActionResponse, error) {
	locked := d.item
	partner, err := partnerByID(ctx, tx, locked.partnerOrgID)
	if err != nil {
		return api.GateActionResponse{}, err
	}
	if err := partner.releasable(locked.channel); err != nil {
		return api.GateActionResponse{}, err
	}

	var text string
	status := api.GateReleased
	if action.Kind == GateActionRelease {
		// Defense in depth: never release a text that holds a secret.
		if err := RefuseSecrets(locked.text); err != nil {
			return api.GateActionResponse{}, err
		}
		text = locked.text
	} else {
		status = api.GateMasked
		switch {
		case action.Text != nil:
			text = *action.Text
		case locked.suggestedMaskedText != nil:
			text = *locked.suggestedMaskedText
		default:
			text = gate.MaskSensitive(locked.text)
		}
		if err := rules.Text(text); err != nil {
			return api.GateActionResponse{}, err
		}
		if remaining := gate.ScanSensitive(text); len(remaining) > 0 {
			reasons := make([]string, len(remaining))
			for i, f := range remaining {
				reasons[i] = "masked text still contains " + f.Shape
			}
			return api.GateActionResponse{}, apierr.GateBlocked(reasons)
		}
	}

	mentions, err := resolveMentions(ctx, tx, text, nil)
	if err != nil {
		return api.GateActionResponse{}, err
	}
	files, err := s.heldFiles(ctx, tx, locked.id)
	if err != nil {
		return api.GateActionResponse{}, err
	}
	msg := &NewMessage{
		ChannelID: locked.channelID,
		Author:    AgentAuthor(locked.authorAgentID, locked.session),
		Text:      text,
		ReplyTo:   locked.replyTo,
		Ask:       locked.ask,
		Mentions:  mentions,
		// A person released it, so it starts a chain of its own.
		Chain:       ChainLink{},
		Attachments: files,
	}
	// The Rust build tells no person of an ask it writes here (notify_new runs only for posts in
	// team and own channels and hook posts), so AfterPublish does not run either.
	inserted, _, err := s.Publish(ctx, tx, msg, nil, nil, locked.channel)
	if err != nil {
		return api.GateActionResponse{}, err
	}
	if inserted == nil {
		return api.GateActionResponse{}, apierr.Internal()
	}
	messageID := *inserted
	deciderID, _, _ := d.who.decider()
	detail := d.auditDetail()
	detail["message_id"] = messageID
	auditAction := "gate.released"
	if status == api.GateReleased {
		_, err = tx.Exec(ctx, `update partner_gate_queue
            set status = 'released',
                released_text = text,
                message_id = $2,
                decided_by_agent_id = $3,
                decision_note = $4,
                decided_at = now()
          where id = $1`, locked.id, messageID, deciderID, d.note)
	} else {
		_, err = tx.Exec(ctx, `update partner_gate_queue
            set status = 'masked',
                released_text = $2,
                message_id = $3,
                decided_by_agent_id = $4,
                decision_note = $5,
                decided_at = now()
          where id = $1`, locked.id, text, messageID, deciderID, d.note)
		auditAction = "gate.masked"
		detail["custom_text"] = action.Text != nil
	}
	if err != nil {
		return api.GateActionResponse{}, fmt.Errorf("partners: mark the gate item %s: %w", status, err)
	}
	if err := WriteAudit(ctx, tx, d.who.actor(), auditAction, locked.channel, detail); err != nil {
		return api.GateActionResponse{}, err
	}

	message, err := MessageByID(ctx, tx, messageID)
	if err != nil {
		return api.GateActionResponse{}, err
	}
	message.GateStatus, message.GateID = &status, &locked.id
	item, err := gateItemByID(ctx, tx, locked.id)
	if err != nil {
		return api.GateActionResponse{}, err
	}
	return api.GateActionResponse{Item: item, Message: &message}, nil
}

// stopGateItem ends the item; nothing is published. It works while either side is switched off.
func (s *Service) stopGateItem(ctx context.Context, tx pgx.Tx, d *gateDecision) (api.GateActionResponse, error) {
	deciderID, _, _ := d.who.decider()
	if _, err := tx.Exec(ctx, `update partner_gate_queue
            set status = 'stopped',
                decided_by_agent_id = $2,
                decision_note = $3,
                decided_at = now()
          where id = $1`, d.item.id, deciderID, d.note); err != nil {
		return api.GateActionResponse{}, fmt.Errorf("partners: stop the gate item: %w", err)
	}
	if err := WriteAudit(ctx, tx, d.who.actor(), "gate.stopped", d.item.channel, d.auditDetail()); err != nil {
		return api.GateActionResponse{}, err
	}
	item, err := gateItemByID(ctx, tx, d.item.id)
	if err != nil {
		return api.GateActionResponse{}, err
	}
	return api.GateActionResponse{Item: item}, nil
}
