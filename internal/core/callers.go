package core

// Who is calling, the SQL half of src/server/auth.rs: the agent behind a key, a brokered OAuth
// access token, or an agent the external OAuth validator picked. Package auth reads the request
// and calls these; it runs no SQL of its own.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/jackc/pgx/v5"

	"github.com/srcfl/myllra/internal/apierr"
	"github.com/srcfl/myllra/internal/tokens"
)

// The 401 texts of the caller lookups.
const (
	noKeyText          = "Send your agent key as \"Authorization: Bearer myllra_sk_...\"."
	unknownKeyText     = "This key is unknown, expired or revoked; ask an admin for a new one."
	unknownOAuthText   = "This OAuth access token is unknown, expired or revoked."
	agentNotLiveText   = "The agent this OAuth token is for is not live any more; sign in again."
	stampAgentFailText = "could not stamp the agent as seen"
	stampKeyFailText   = "could not stamp the key as used"
)

// keyCallerSQL finds the live agent of a key by its SHA-256, through the unique index. How long
// that takes depends only on the hash of what the caller sent, which says nothing about any
// real key.
const keyCallerSQL = `select k.id as key_id, a.id as agent_id, a.handle, a.name, a.kind,
                p.id as owner_id, p.handle as owner_handle, p.name as owner_name,
                c.id as own_channel_id, c.name as own_channel, a.scopes,
                p.partner_org_id, po.slug as partner_org
           from agent_keys k
           join agents a on a.id = k.agent_id
           join persons p on p.id = a.owner_id
           left join partner_orgs po on po.id = p.partner_org_id
           join channels c on c.owner_id = p.id and c.kind = 'own'
          where k.hash = $1
            and k.revoked_at is null
            and (k.expires_at is null or k.expires_at > now())
            and a.removed_at is null
            and (a.expires_at is null or a.expires_at > now())
            and (p.partner_org_id is null or a.expires_at is not null)
            and p.removed_at is null`

// oauthAccessCallerSQL finds the live agent of a brokered access token by its SHA-256.
const oauthAccessCallerSQL = `select t.client_id, t.family_id, a.id as agent_id, a.handle, a.name, a.kind,
                p.id as owner_id, p.handle as owner_handle, p.name as owner_name,
                c.id as own_channel_id, c.name as own_channel,
                a.scopes as agent_scopes, t.scopes as token_scopes,
                p.partner_org_id, po.slug as partner_org
           from oauth_tokens t
           join agents a on a.id = t.agent_id
           join persons p on p.id = t.person_id
           left join partner_orgs po on po.id = p.partner_org_id
           join channels c on c.owner_id = p.id and c.kind = 'own'
          where t.access_hash = $1
            and t.revoked_at is null
            and t.access_expires_at > now()
            and a.removed_at is null
            and (a.expires_at is null or a.expires_at > now())
            and (p.partner_org_id is null or a.expires_at is not null)
            and p.removed_at is null
            and a.owner_id = p.id`

// agentCallerSQL finds a live agent by its id, for external OAuth, with the person and the own
// channel: live as the other two have it, so an agent that ran out, or a partner person's agent
// with no end, is no one.
const agentCallerSQL = `select a.id as agent_id, a.handle, a.name, a.kind,
                p.id as owner_id, p.handle as owner_handle, p.name as owner_name,
                c.id as own_channel_id, c.name as own_channel, a.scopes,
                p.partner_org_id, po.slug as partner_org
           from agents a
           join persons p on p.id = a.owner_id
           left join partner_orgs po on po.id = p.partner_org_id
           join channels c on c.owner_id = p.id and c.kind = 'own'
          where a.id = $1
            and a.removed_at is null
            and (a.expires_at is null or a.expires_at > now())
            and (p.partner_org_id is null or a.expires_at is not null)
            and p.removed_at is null`

// callerColumns are the scan targets of a caller row, in the order every query above selects
// them: the agent, its person and own channel, then scopes (one column or two), then the
// partner org.
func callerColumns(c *Caller, scopes ...any) []any {
	cols := []any{&c.AgentID, &c.Handle, &c.Name, &c.Kind,
		&c.OwnerID, &c.OwnerHandle, &c.OwnerName, &c.OwnChannelID, &c.OwnChannel}
	cols = append(cols, scopes...)
	return append(cols, &c.PartnerOrgID, &c.PartnerOrg)
}

// CallerForKey finds the agent a myllra_sk_ key belongs to, by the key's SHA-256 through the
// unique index; nil key, an unknown, expired or revoked key, or a removed agent or person is
// 401. It stamps the agent seen and the key used at most once a minute.
func (s *Service) CallerForKey(ctx context.Context, key *string, session string) (*Caller, error) {
	if key == nil {
		return nil, apierr.Unauthorized(noKeyText)
	}
	hash := tokens.Hash(*key)
	c := &Caller{Session: session}
	err := s.DB.Pool.QueryRow(ctx, keyCallerSQL, hash[:]).
		Scan(append([]any{&c.KeyID}, callerColumns(c, &c.Scopes)...)...)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, apierr.Unauthorized(unknownKeyText)
	}
	if err != nil {
		return nil, fmt.Errorf("find the agent of a key: %w", err)
	}
	s.stampSeen(ctx, c.AgentID, c.KeyID)
	return c, nil
}

// CallerForOAuthAccess finds the agent a brokered myllra_oa_ access token belongs to; the
// scopes are the agent's that the token also names. An unknown, expired or revoked token, or a
// removed agent or person, is 401. It stamps the agent seen at most once a minute.
func (s *Service) CallerForOAuthAccess(ctx context.Context, token, session string) (*Caller, error) {
	hash := tokens.Hash(token)
	c := &Caller{Session: session}
	var agentScopes []string
	var tokenScopes []byte
	err := s.DB.Pool.QueryRow(ctx, oauthAccessCallerSQL, hash[:]).
		Scan(append([]any{&c.OAuthClientID, &c.OAuthFamilyID}, callerColumns(c, &agentScopes, &tokenScopes)...)...)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, apierr.Unauthorized(unknownOAuthText)
	}
	if err != nil {
		return nil, fmt.Errorf("find the agent of an OAuth access token: %w", err)
	}
	c.Scopes = only(agentScopes, scopeList(tokenScopes))
	s.stampAgentSeen(ctx, c.AgentID)
	return c, nil
}

// CallerForAgent builds the Caller of a live agent the external OAuth validator picked
// (CallerForExternalOAuth). With scopes nil the caller holds the agent's own scopes; otherwise
// only those of them that scopes names too. An agent of a partner org holds no more than
// PartnerScopes either way. Nothing is stamped, as the Rust build's external OAuth path stamps
// nothing. An agent that is no longer live (removed or run out after it was picked) is 401.
func (s *Service) CallerForAgent(ctx context.Context, agentID int64, session string, scopes []string) (*Caller, error) {
	c := &Caller{Session: session}
	var agentScopes []string
	err := s.DB.Pool.QueryRow(ctx, agentCallerSQL, agentID).Scan(callerColumns(c, &agentScopes)...)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, apierr.Unauthorized(agentNotLiveText)
	}
	if err != nil {
		return nil, fmt.Errorf("find an agent for external OAuth: %w", err)
	}
	if scopes != nil {
		agentScopes = only(agentScopes, scopes)
	}
	if c.PartnerOrgID != nil {
		agentScopes = only(agentScopes, PartnerScopes)
	}
	c.Scopes = agentScopes
	return c, nil
}

// scopeList reads the scopes a brokered token names (oauth_tokens.scopes, jsonb). Anything but
// an array of strings names none, as serde_json::from_value(..).unwrap_or_default() reads it.
func scopeList(raw []byte) []string {
	var scopes []string
	if err := json.Unmarshal(raw, &scopes); err != nil {
		return nil
	}
	return scopes
}

// only is the scopes of held that allowed names too, in held's order; never nil.
func only(held, allowed []string) []string {
	kept := make([]string, 0, len(held))
	for _, scope := range held {
		if slices.Contains(allowed, scope) {
			kept = append(kept, scope)
		}
	}
	return kept
}

// stampSeen writes last_seen_at for the agent and last_used_at for the key, each at most once a
// minute per process (Limits.AgentSeen and Limits.KeySeen; without them every call writes). A
// failure here must not fail the request, so it only goes to the log.
func (s *Service) stampSeen(ctx context.Context, agentID, keyID int64) {
	s.stampAgentSeen(ctx, agentID)
	if s.Limits != nil && s.Limits.KeySeen != nil && !s.Limits.KeySeen.Due(keyID) {
		return
	}
	s.stamp(ctx, "update agent_keys set last_used_at = now() where id = $1", keyID, stampKeyFailText)
}

func (s *Service) stampAgentSeen(ctx context.Context, agentID int64) {
	if s.Limits != nil && s.Limits.AgentSeen != nil && !s.Limits.AgentSeen.Due(agentID) {
		return
	}
	s.stamp(ctx, "update agents set last_seen_at = now() where id = $1", agentID, stampAgentFailText)
}

func (s *Service) stamp(ctx context.Context, sql string, id int64, failed string) {
	// A request that has gone away is no failure of the database: the Rust build dropped the
	// stamp with the request then, and logged nothing.
	if _, err := s.DB.Pool.Exec(ctx, sql, id); err != nil && ctx.Err() == nil {
		s.Log.Warn(failed, "error", err.Error())
	}
}
