package core

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/apierr"
	"github.com/srcfl/myllra/internal/db"
	"github.com/srcfl/myllra/internal/mentions"
	"github.com/srcfl/myllra/internal/rules"
)

// ---- oauth.rs, the SQL half: the person and the agent an external OAuth token stands for ----

// oauthPersonSQL finds the live person with an e-mail address, without regard to case.
const oauthPersonSQL = `select p.id, p.handle, p.name, c.id as own_channel_id, c.name as own_channel,
                p.partner_org_id, po.slug as partner_org
           from persons p
           left join partner_orgs po on po.id = p.partner_org_id
           join channels c on c.owner_id = p.id and c.kind = 'own'
          where lower(p.email) = lower($1) and p.removed_at is null`

// oauthLiveAgentSQL finds a person's live agent, one that has not run out, by its handle.
const oauthLiveAgentSQL = `select id, handle, name, kind, scopes from agents
                  where handle = $1 and owner_id = $2 and removed_at is null
                    and (expires_at is null or expires_at > now())`

// oauthAgentSQL is oauthLiveAgentSQL that also finds an agent that ran out.
const oauthAgentSQL = `select id, handle, name, kind, scopes from agents
              where handle = $1 and owner_id = $2 and removed_at is null`

// oauthFirstAgentSQL finds a person's oldest agent that was not removed.
const oauthFirstAgentSQL = `select id, handle, name, kind, scopes from agents
          where owner_id = $1 and removed_at is null
          order by id limit 1`

// OAuthAgentKind is the kind of the agent external OAuth makes for a person.
const OAuthAgentKind = "oauth"

type oauthPerson struct {
	id           int64
	handle       string
	name         string
	ownChannelID int64
	ownChannel   string
	partnerOrgID *int64
	partnerOrg   *string
}

type oauthAgent struct {
	id     int64
	handle string
	name   string
	kind   string
	scopes []string
}

// CallerForExternalOAuth is the caller behind an external OAuth 2.1 token that was checked: the
// live person with the token's e-mail address, and the agent the request names (agent: the
// Myllra-Agent header, else the token's myllra_agent claim) or else the person's
// <handle>-oauth agent, made on first use. scopes are the token's myllra scopes as Myllra's own,
// nil when it named none; the caller holds those of the agent's scopes the token also names, or
// all of them when it named none, and only partner scopes for a partner organisation's person.
func (s *Service) CallerForExternalOAuth(ctx context.Context, email string, scopes []string, agent *string, session string) (*Caller, error) {
	if err := rules.NoNul(email, "email"); err != nil {
		return nil, err
	}
	var p oauthPerson
	err := s.DB.Pool.QueryRow(ctx, oauthPersonSQL, strings.TrimSpace(email)).Scan(
		&p.id, &p.handle, &p.name, &p.ownChannelID, &p.ownChannel, &p.partnerOrgID, &p.partnerOrg)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, apierr.Forbidden("No live Myllra person has this e-mail address; ask an admin to add you.")
	}
	if err != nil {
		return nil, fmt.Errorf("find the person of an OAuth token: %w", err)
	}

	var a *oauthAgent
	if agent != nil {
		if err := rules.NoNul(*agent, "agent"); err != nil {
			return nil, err
		}
		if a, err = oauthAgentBy(ctx, s.DB.Pool, oauthLiveAgentSQL, *agent, p.id); err != nil {
			return nil, err
		}
		if a == nil {
			return nil, apierr.Forbidden(fmt.Sprintf("No live agent named \"%s\" belongs to %s.", *agent, p.handle))
		}
	} else if a, err = s.oauthAgentOf(ctx, &p); err != nil {
		return nil, err
	}

	held := a.scopes
	if scopes != nil {
		held = slices.DeleteFunc(slices.Clone(held), func(scope string) bool { return !slices.Contains(scopes, scope) })
	}
	if p.partnerOrgID != nil {
		held = slices.DeleteFunc(slices.Clone(held), func(scope string) bool { return !slices.Contains(PartnerScopes, scope) })
	}
	if held == nil {
		held = []string{}
	}
	return &Caller{
		AgentID:      a.id,
		Handle:       a.handle,
		Name:         a.name,
		Kind:         a.kind,
		OwnerID:      p.id,
		OwnerHandle:  p.handle,
		OwnerName:    p.name,
		OwnChannelID: p.ownChannelID,
		OwnChannel:   p.ownChannel,
		KeyID:        0,
		Session:      session,
		Scopes:       held,
		PartnerOrgID: p.partnerOrgID,
		PartnerOrg:   p.partnerOrg,
	}, nil
}

// errOAuthHandleTaken ends the transaction that would have made <handle>-oauth: someone has the
// handle.
var errOAuthHandleTaken = errors.New("the oauth handle is taken")

// oauthAgentOf is the agent of a person who named none: their live <handle>-oauth agent, made
// with the default scopes when the handle is free, else their oldest agent that was not
// removed. As in the Rust build, an <handle>-oauth agent that ran out is still taken once the
// handles lock is held, and so is the oldest agent whether it ran out or not.
func (s *Service) oauthAgentOf(ctx context.Context, p *oauthPerson) (*oauthAgent, error) {
	handle := p.handle + "-oauth"
	if len(handle) <= mentions.MaxHandleChars {
		existing, err := oauthAgentBy(ctx, s.DB.Pool, oauthLiveAgentSQL, handle, p.id)
		if err != nil || existing != nil {
			return existing, err
		}
		var found *oauthAgent
		err = s.DB.InTx(ctx, func(tx pgx.Tx) error {
			if err := db.XactLock(ctx, tx, db.HandlesLock); err != nil {
				return fmt.Errorf("take the handles lock: %w", err)
			}
			existing, err := oauthAgentBy(ctx, tx, oauthAgentSQL, handle, p.id)
			if err != nil || existing != nil {
				found = existing
				return err
			}
			made := &oauthAgent{handle: handle, name: handle, kind: OAuthAgentKind, scopes: slices.Clone(DefaultScopes)}
			made.id, err = CreateAgent(ctx, tx, NewAgent{
				Handle:  handle,
				Name:    handle,
				Kind:    OAuthAgentKind,
				OwnerID: p.id,
				Scopes:  made.scopes,
			}, "The handle "+handle+" is taken.")
			var refused *apierr.Error
			if errors.As(err, &refused) && refused.Code == api.CodeConflict {
				return errOAuthHandleTaken
			}
			if err != nil {
				return err
			}
			found = made
			return nil
		})
		if err != nil && !errors.Is(err, errOAuthHandleTaken) {
			return nil, err
		}
		if found != nil {
			return found, nil
		}
	}
	first, err := oauthAgentBy(ctx, s.DB.Pool, oauthFirstAgentSQL, p.id)
	if err != nil {
		return nil, err
	}
	if first == nil {
		return nil, apierr.Forbidden(fmt.Sprintf("No live agent exists for %s; ask an admin to make one.", p.handle))
	}
	return first, nil
}

// oauthAgentBy runs one of the agent queries above; nil when it finds none.
func oauthAgentBy(ctx context.Context, q db.Querier, sql string, args ...any) (*oauthAgent, error) {
	var a oauthAgent
	err := q.QueryRow(ctx, sql, args...).Scan(&a.id, &a.handle, &a.name, &a.kind, &a.scopes)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("find the agent of an OAuth token: %w", err)
	}
	if a.scopes == nil {
		a.scopes = []string{}
	}
	return &a, nil
}
