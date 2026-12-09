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
const oauthPersonSQL = `select p.id, p.handle, p.partner_org_id
           from persons p
           join channels c on c.owner_id = p.id and c.kind = 'own'
          where lower(p.email) = lower($1) and p.removed_at is null`

// oauthLiveAgentSQL finds a person's live agent by its handle, or by an alias it has from a
// rename (agent_handle): not removed and not run out, and for a person of a partner organisation
// one that has an end at all, as keyCallerSQL has it.
const oauthLiveAgentSQL = `select a.id from agents a
           join persons p on p.id = a.owner_id
          where a.handle = agent_handle($1) and a.owner_id = $2 and a.removed_at is null
            and (a.expires_at is null or a.expires_at > now())
            and (p.partner_org_id is null or a.expires_at is not null)`

// oauthOwnAgentSQL finds the person's live <handle>-oauth agent, live as oauthLiveAgentSQL has
// it, by that handle or, after a rename, by the handle it had then, which stays its own for good.
const oauthOwnAgentSQL = `select a.id from agents a
           join persons p on p.id = a.owner_id
          where (a.handle = $1 or a.id = (select agent_id from agent_handle_history where handle = $1))
            and a.owner_id = $2 and a.removed_at is null
            and (a.expires_at is null or a.expires_at > now())
            and (p.partner_org_id is null or a.expires_at is not null)`

// oauthFirstAgentSQL finds a person's oldest live agent, live as oauthLiveAgentSQL has it.
const oauthFirstAgentSQL = `select a.id from agents a
           join persons p on p.id = a.owner_id
          where a.owner_id = $1 and a.removed_at is null
            and (a.expires_at is null or a.expires_at > now())
            and (p.partner_org_id is null or a.expires_at is not null)
          order by a.id limit 1`

// OAuthAgentKind is the kind of the agent external OAuth makes for a person.
const OAuthAgentKind = "oauth"

type oauthPerson struct {
	id           int64
	handle       string
	partnerOrgID *int64
}

// CallerForExternalOAuth is the caller behind an external OAuth 2.1 token that was checked: the
// live person with the token's e-mail address, and the live agent of theirs the request names
// (agent: the Myllra-Agent header, else the token's myllra_agent claim) or else their
// <handle>-oauth agent, made on first use unless they belong to a partner organisation (see
// oauthAgentOf). An agent that was removed or ran out is never taken: with none left, the
// answer is 403. scopes are the token's myllra scopes as Myllra's own, nil
// when it named none; the caller holds those of the agent's scopes the token also names, or all
// of them when it named none, and only partner scopes for a partner organisation's person.
//
// The caller is built by CallerForAgent, which checks once more that the agent is live.
func (s *Service) CallerForExternalOAuth(ctx context.Context, email string, scopes []string, agent *string, session string) (*Caller, error) {
	if err := rules.NoNul(email, "email"); err != nil {
		return nil, err
	}
	var p oauthPerson
	err := s.DB.Pool.QueryRow(ctx, oauthPersonSQL, strings.TrimSpace(email)).Scan(&p.id, &p.handle, &p.partnerOrgID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, apierr.Forbidden("No live Myllra person has this e-mail address; ask an admin to add you.")
	}
	if err != nil {
		return nil, fmt.Errorf("find the person of an OAuth token: %w", err)
	}

	var agentID int64
	if agent != nil {
		if err := rules.NoNul(*agent, "agent"); err != nil {
			return nil, err
		}
		if agentID, err = oauthAgentID(ctx, s.DB.Pool, oauthLiveAgentSQL, *agent, p.id); err != nil {
			return nil, err
		}
		if agentID == 0 {
			return nil, apierr.Forbidden(fmt.Sprintf("No live agent named \"%s\" belongs to %s.", *agent, p.handle))
		}
	} else if agentID, err = s.oauthAgentOf(ctx, &p); err != nil {
		return nil, err
	}
	return s.CallerForAgent(ctx, agentID, session, scopes)
}

// oauthAgentOf is the live agent of a person who named none: their <handle>-oauth agent, made
// with the default scopes when the handle is free, else their oldest live agent. A
// <handle>-oauth that was renamed is found by the handle it had (oauthOwnAgentSQL). A
// <handle>-oauth of their own that was removed or ran out keeps its handle, so it is not made
// again, and the oldest live agent is taken instead; so does one renamed, since a handle given
// up is never free again. Nothing is made for a person of a partner
// organisation: their agents must have an end, which only an admin gives one. With no live
// agent the answer is 403.
func (s *Service) oauthAgentOf(ctx context.Context, p *oauthPerson) (int64, error) {
	handle := p.handle + "-oauth"
	if len(handle) <= mentions.MaxHandleChars {
		id, err := oauthAgentID(ctx, s.DB.Pool, oauthOwnAgentSQL, handle, p.id)
		if err != nil || id != 0 {
			return id, err
		}
		if p.partnerOrgID == nil {
			if id, err = s.makeOAuthAgent(ctx, p.id, handle); err != nil || id != 0 {
				return id, err
			}
		}
	}
	first, err := oauthAgentID(ctx, s.DB.Pool, oauthFirstAgentSQL, p.id)
	if err != nil {
		return 0, err
	}
	if first == 0 {
		return 0, apierr.Forbidden(fmt.Sprintf("No live agent exists for %s; ask an admin to make one.", p.handle))
	}
	return first, nil
}

// errOAuthHandleTaken ends the transaction that would have made <handle>-oauth: someone has the
// handle.
var errOAuthHandleTaken = errors.New("the oauth handle is taken")

// makeOAuthAgent makes the person's <handle>-oauth agent with the default scopes, under the
// handles lock, unless another request made it first: its id either way, 0 when the handle is
// someone else's or an agent's that is not live.
func (s *Service) makeOAuthAgent(ctx context.Context, owner int64, handle string) (int64, error) {
	var id int64
	err := s.DB.InTx(ctx, func(tx pgx.Tx) error {
		if err := db.XactLock(ctx, tx, db.HandlesLock); err != nil {
			return fmt.Errorf("take the handles lock: %w", err)
		}
		// Another request may have made it since the first look.
		found, err := oauthAgentID(ctx, tx, oauthOwnAgentSQL, handle, owner)
		if err != nil || found != 0 {
			id = found
			return err
		}
		made, err := CreateAgent(ctx, tx, NewAgent{
			Handle:  handle,
			Name:    handle,
			Kind:    OAuthAgentKind,
			OwnerID: owner,
			Scopes:  slices.Clone(DefaultScopes),
		}, "The handle "+handle+" is taken.")
		var refused *apierr.Error
		if errors.As(err, &refused) && refused.Code == api.CodeConflict {
			return errOAuthHandleTaken
		}
		id = made
		return err
	})
	if errors.Is(err, errOAuthHandleTaken) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	return id, nil
}

// oauthAgentID runs one of the agent queries above: the id of the agent it finds, 0 for none.
func oauthAgentID(ctx context.Context, q db.Querier, sql string, args ...any) (int64, error) {
	var id int64
	err := q.QueryRow(ctx, sql, args...).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("find the agent of an OAuth token: %w", err)
	}
	return id, nil
}
