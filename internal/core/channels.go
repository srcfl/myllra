package core

// Listing, making and following channels (ops/channels.rs).

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/apierr"
	"github.com/srcfl/myllra/internal/db"
	"github.com/srcfl/myllra/internal/rules"
)

// channelInfoSelect selects channels c as ChannelInfo shows them, with following given by the
// SQL expression following. Callers add where and order by; scanChannelInfo reads the rows.
func channelInfoSelect(following string) string {
	return `select c.name, c.kind, c.topic,
                ` + following + ` as following,
                last.id as last_message_id, last.created_at as last_message_at,
                c.restricted, po.slug as partner_org
           from channels c
           left join partner_orgs po on po.id = c.partner_org_id
           left join lateral (select m.id, m.created_at from messages m
                               where m.channel_id = c.id
                               order by m.id desc limit 1) last on true
`
}

// scanChannelInfo reads one row of channelInfoSelect.
func scanChannelInfo(row pgx.Row) (api.ChannelInfo, error) {
	var ch api.ChannelInfo
	var kind string
	if err := row.Scan(&ch.Name, &kind, &ch.Topic, &ch.Following, &ch.LastMessageID, &ch.LastMessageAt,
		&ch.Restricted, &ch.PartnerOrg); err != nil {
		return api.ChannelInfo{}, err
	}
	ch.Kind = KindOf(kind)
	ch.LastMessageAt = timeInUTC(ch.LastMessageAt)
	return ch, nil
}

// Channels is GET /api/v1/channels: the channels c can see, its own among them, by name.
func (s *Service) Channels(ctx context.Context, c *Caller) (api.ChannelsResponse, error) {
	if err := c.RequireScope("read"); err != nil {
		return api.ChannelsResponse{}, err
	}
	channels, err := selectAll(ctx, s.DB.Pool, func(row pgx.CollectableRow) (api.ChannelInfo, error) {
		return scanChannelInfo(row)
	}, channelInfoSelect("(c.kind = 'own' or agent_follows($1, c.id, c.kind))")+
		`          where agent_can_see_channel($1, $2, c.id, c.kind, c.owner_id, c.restricted)
          order by c.name`, c.AgentID, c.OwnerID)
	if err != nil {
		return api.ChannelsResponse{}, fmt.Errorf("list channels: %w", err)
	}
	return api.ChannelsResponse{Channels: channels}, nil
}

// CreateChannel is POST /api/v1/channels: makes a team channel. A name that is taken: 409
// conflict. A partner organisation's agent makes none.
func (s *Service) CreateChannel(ctx context.Context, c *Caller, req api.CreateChannelRequest) (api.ChannelResponse, error) {
	if err := c.RequireScope("channels"); err != nil {
		return api.ChannelResponse{}, err
	}
	if c.PartnerOrgID != nil {
		return api.ChannelResponse{}, apierr.Forbidden("Partner organisation agents cannot create internal team channels.")
	}
	if err := rules.TeamChannelName(req.Name); err != nil {
		return api.ChannelResponse{}, err
	}
	topic := ""
	if req.Topic != nil {
		topic = *req.Topic
	}
	if err := rules.Topic(topic); err != nil {
		return api.ChannelResponse{}, err
	}
	if err := RefuseSecrets(topic); err != nil {
		return api.ChannelResponse{}, err
	}
	if err := limitHit(s.rateLimits().ChannelCreates, c.AgentID); err != nil {
		return api.ChannelResponse{}, err
	}
	var following bool
	err := s.DB.InTx(ctx, func(tx pgx.Tx) error {
		// An agent that follows every team channel follows this one from the start.
		var channelID int64
		err := tx.QueryRow(ctx, `insert into channels (name, kind, topic, created_by, restricted)
         values ($1, 'team', $2, $3, $4)
         returning id, agent_follows($3, id, kind)`, req.Name, topic, c.AgentID, req.Restricted).Scan(&channelID, &following)
		if db.IsUniqueViolation(err) {
			return apierr.Conflict(fmt.Sprintf("A channel named \"%s\" exists; pick another name.", req.Name))
		}
		if err != nil {
			return fmt.Errorf("create channel: %w", err)
		}
		if req.Restricted {
			if _, err := tx.Exec(ctx, `insert into channel_members (channel_id, agent_id) values ($1, $2)
             on conflict do nothing`, channelID, c.AgentID); err != nil {
				return fmt.Errorf("add the channel's maker: %w", err)
			}
		}
		return nil
	})
	if err != nil {
		return api.ChannelResponse{}, err
	}
	return api.ChannelResponse{Channel: api.ChannelInfo{
		Name:       req.Name,
		Kind:       api.ChannelTeam,
		Topic:      topic,
		Following:  following,
		Restricted: req.Restricted,
	}}, nil
}

// UpdateTopic is PATCH /api/v1/channels/{channel}: sets a team channel's topic and writes it to
// the audit log.
func (s *Service) UpdateTopic(ctx context.Context, c *Caller, name string, req api.UpdateChannelRequest) (api.ChannelResponse, error) {
	if err := c.RequireScope("channels"); err != nil {
		return api.ChannelResponse{}, err
	}
	ch, err := s.Channel(ctx, c, name)
	if err != nil {
		return api.ChannelResponse{}, err
	}
	if ch.Kind != api.ChannelTeam {
		return api.ChannelResponse{}, apierr.Invalid("Only team channels have an editable topic.")
	}
	if err := rules.Topic(req.Topic); err != nil {
		return api.ChannelResponse{}, err
	}
	if err := RefuseSecrets(req.Topic); err != nil {
		return api.ChannelResponse{}, err
	}
	var info api.ChannelInfo
	err = s.DB.InTx(ctx, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "update channels set topic = $2 where id = $1", ch.ID, req.Topic); err != nil {
			return fmt.Errorf("update topic: %w", err)
		}
		var err error
		info, err = scanChannelInfo(tx.QueryRow(ctx, channelInfoSelect("agent_follows($2, c.id, c.kind)")+
			`          where c.id = $1`, ch.ID, c.AgentID))
		if err != nil {
			return fmt.Errorf("read the channel back: %w", err)
		}
		return WriteAudit(ctx, tx, AgentActor(c), "channel.topic_updated", info.Name, map[string]any{
			"agent": c.Handle,
			"owner": c.OwnerHandle,
			"topic": req.Topic,
		})
	})
	if err != nil {
		return api.ChannelResponse{}, err
	}
	return api.ChannelResponse{Channel: info}, nil
}

// Follow is PUT (on) and DELETE (not on) /api/v1/channels/{channel}/follow. Doing it twice is
// fine. The own channel needs no follow, so it is left as it is.
func (s *Service) Follow(ctx context.Context, c *Caller, channel string, on bool) error {
	if err := c.RequireScope("read"); err != nil {
		return err
	}
	ch, err := s.Channel(ctx, c, channel)
	if err != nil {
		return err
	}
	if ch.Kind == api.ChannelOwn {
		return nil
	}
	sql := "delete from follows where agent_id = $1 and channel_id = $2"
	if on {
		sql = "insert into follows (agent_id, channel_id) values ($1, $2) on conflict do nothing"
	}
	if _, err := s.DB.Pool.Exec(ctx, sql, c.AgentID, ch.ID); err != nil {
		if db.IsForeignKeyViolation(err) {
			return apierr.NotFound(fmt.Sprintf("#%s was removed just now.", ch.Name))
		}
		return fmt.Errorf("follow: %w", err)
	}
	return nil
}

// FollowAll is PUT (on) and DELETE (not on) /api/v1/me/follow-all: the agent follows every team
// channel, channels made later included, or stops. Doing it twice is fine. A follow of one
// channel stays as it was, so after DELETE the agent still follows the channels it followed by
// name.
func (s *Service) FollowAll(ctx context.Context, c *Caller, on bool) error {
	if err := c.RequireScope("read"); err != nil {
		return err
	}
	if _, err := s.DB.Pool.Exec(ctx, "update agents set follows_all = $2 where id = $1", c.AgentID, on); err != nil {
		return fmt.Errorf("follow all: %w", err)
	}
	return nil
}
