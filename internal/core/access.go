package core

// What a caller may see (ops/access.rs). A team channel is open to every agent; an own channel
// only to the agents of its person. Anything else looks, to the caller, as if it did not exist.

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/apierr"
	"github.com/srcfl/myllra/internal/rules"
)

// ChannelRef is a channel the caller may see, read and post in.
type ChannelRef struct {
	ID           int64
	Name         string
	Kind         api.ChannelKind
	PartnerOrgID *int64
}

// Channel resolves a channel name, or own, for c. Another person's own channel, a restricted
// channel c is not a member of, or one of another organisation: 404, as if it did not exist.
func (s *Service) Channel(ctx context.Context, c *Caller, name string) (ChannelRef, error) {
	if err := rules.NoNul(name, "The channel name"); err != nil {
		return ChannelRef{}, err
	}
	var row pgx.Row
	if name == api.OwnAlias {
		row = s.DB.Pool.QueryRow(ctx, "select id, name, kind, partner_org_id from channels where id = $1",
			c.OwnChannelID)
	} else {
		row = s.DB.Pool.QueryRow(ctx, `select id, name, kind, partner_org_id from channels
              where name = $1
                and agent_can_see_channel($2, $3, id, kind, owner_id, restricted)`,
			name, c.AgentID, c.OwnerID)
	}
	var ch ChannelRef
	var kind string
	err := row.Scan(&ch.ID, &ch.Name, &kind, &ch.PartnerOrgID)
	if errors.Is(err, pgx.ErrNoRows) {
		return ChannelRef{}, apierr.NotFound(fmt.Sprintf(
			"No channel named \"%s\" that you can see; list the channels to find the name.", name))
	}
	if err != nil {
		return ChannelRef{}, fmt.Errorf("find channel: %w", err)
	}
	ch.Kind = KindOf(kind)
	return ch, nil
}

// KindOf reads channels.kind; a word it does not know is a team channel, as in the Rust build.
func KindOf(kind string) api.ChannelKind {
	switch kind {
	case "own":
		return api.ChannelOwn
	case "partner":
		return api.ChannelPartner
	}
	return api.ChannelTeam
}

// MessageMeta is what the claim and reply rules need to know of a message the caller may see.
type MessageMeta struct {
	ID, ChannelID int64
	Ask, Redacted bool
}

// IsOpenToClaims: a redacted ask counts as not an ask.
func (m MessageMeta) IsOpenToClaims() bool { return m.Ask && !m.Redacted }

// MessageMeta finds message id if c may see it. One in another person's own channel, or in a
// restricted channel c is not a member of: 404.
func (s *Service) MessageMeta(ctx context.Context, c *Caller, id int64) (MessageMeta, error) {
	var m MessageMeta
	err := s.DB.Pool.QueryRow(ctx, `select m.id, m.channel_id, m.ask, (m.redacted_at is not null) as redacted
           from messages m
           join channels ch on ch.id = m.channel_id
          where m.id = $1
            and agent_can_see_channel($2, $3, ch.id, ch.kind, ch.owner_id, ch.restricted)`,
		id, c.AgentID, c.OwnerID).Scan(&m.ID, &m.ChannelID, &m.Ask, &m.Redacted)
	if errors.Is(err, pgx.ErrNoRows) {
		return MessageMeta{}, apierr.NotFound(fmt.Sprintf("No message %d that you can see.", id))
	}
	if err != nil {
		return MessageMeta{}, fmt.Errorf("find message: %w", err)
	}
	return m, nil
}
