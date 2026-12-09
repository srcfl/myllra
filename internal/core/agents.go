package core

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/apierr"
	"github.com/srcfl/myllra/internal/db"
	"github.com/srcfl/myllra/internal/limits"
	"github.com/srcfl/myllra/internal/mentions"
	"github.com/srcfl/myllra/internal/rules"
)

// The owner API (ops/agents.rs): a person's default agent, or an agent that holds the agents
// scope, managing that person's own agents: create, list, describe or update (name, kind,
// description), rename, remove, make the default, mint a key, revoke a key.
// The admin API stays the way to reach another person. REST (/api/v1/agents) and the MCP agent
// tool call the same methods.
//
// Every change runs in one order: the right to make it (403), what is wrong with the request
// (400, 422, or 403 for a scope the caller lacks), the person's budget for the minute (429), and
// only then the write. So a refused change changes nothing and spends nothing; a 403 or 429 is
// counted and written down (refused).

// The texts the owner API refuses with.
const (
	partnerManagerText = "Partner organisation agents cannot manage agents or keys; contact an administrator."
	notManagerText     = "Only this person's default agent, or an agent with the \"agents\" scope, " +
		"may manage that person's agents."
	// handleTakenText is the 409 for a taken handle, in the admin API too.
	handleTakenText = "The handle \"%s\" is taken by a person or an agent; pick another."
	// notInFutureText refuses an expires_at that has passed, in the admin API too.
	notInFutureText = "expires_at must be in the future."
)

// requireManager lets c manage its person's agents when it is that person's default, or when
// its scopes include agents. agents is not a default scope; a partner agent never may.
func (s *Service) requireManager(ctx context.Context, c *Caller) error {
	if c.PartnerOrgID != nil {
		return apierr.Forbidden(partnerManagerText)
	}
	if slices.Contains(c.Scopes, AgentsScope) {
		return nil
	}
	var isDefault bool
	err := s.DB.Pool.QueryRow(ctx,
		`select coalesce(default_agent_id = $1, false)
           from persons
          where id = $2 and removed_at is null`, c.AgentID, c.OwnerID).Scan(&isDefault)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("check whether an agent is its person's default: %w", err)
	}
	if !isDefault {
		return apierr.Forbidden(notManagerText)
	}
	return nil
}

// requireManagerFor is requireManager for a change; a 403 is written down (refused).
func (s *Service) requireManagerFor(ctx context.Context, c *Caller, change limits.AgentChange, target string) error {
	err := s.requireManager(ctx, c)
	var e *apierr.Error
	if !errors.As(err, &e) || e.Status != http.StatusForbidden {
		return err
	}
	reason := "not_manager"
	if c.PartnerOrgID != nil {
		reason = "partner_org"
	}
	return s.refused(ctx, c, change, target, reason, e)
}

// charge spends one of the person's changes for the minute; a 429 is written down (refused).
func (s *Service) charge(ctx context.Context, c *Caller, change limits.AgentChange, target string) error {
	retryAfter, ok := s.Limits.AgentManagement.Hit(c.OwnerID)
	if ok {
		return nil
	}
	return s.refused(ctx, c, change, target, "rate_limited", apierr.RateLimited(retryAfter))
}

// refused makes a refused change seen, and hands back the error the caller gets either way.
//
// The metrics count every refused try (myllra_agent_mgmt_denied_total). The audit log gets at
// most one entry a minute for each person and change refused with 403 (which caps each of the
// person's agents too), and for each person whose budget ran out (429, whatever the change,
// since the budget is the person's). The try that opens the minute writes the entry, as its
// actor and with its target; held_back says how many tries under the same key since the last
// entry were not written, whichever of the person's agents made them. So agents stuck in a loop,
// one or many, cost the hash chain at most five entries a minute for their person however fast
// they loop, and the metrics still show how fast that is.
//
// Nothing was changed when this runs: every caller refuses before it writes. The entry names the
// agent that tried (the actor), what it tried on (target, a handle, else -), why, and the person;
// no more than the answer told the caller, apart from its person's handle. It is written on a
// connection of its own; when that fails the caller still gets its error, the server logs a
// warning, and the tries the entry stood for are handed back so the next entry counts them.
func (s *Service) refused(ctx context.Context, c *Caller, change limits.AgentChange, target, reason string, e *apierr.Error) *apierr.Error {
	denial := limits.DenialForbidden
	if e.Status == http.StatusTooManyRequests {
		denial = limits.DenialRateLimited
	}
	s.Metrics.CountDenied(change, denial)
	var heldBack uint64
	var admitted bool
	switch denial {
	case limits.DenialForbidden:
		heldBack, admitted = s.Limits.ForbiddenAudit.Admit(PersonChange{PersonID: c.OwnerID, Change: change})
	default:
		heldBack, admitted = s.Limits.RateLimitedAudit.Admit(c.OwnerID)
	}
	if !admitted {
		return e
	}
	// A handle cannot hold a secret or anything long; whatever else the caller sent stays out.
	if !mentions.IsHandle(target) {
		target = "-"
	}
	detail := map[string]any{
		"reason":    reason,
		"owner":     c.OwnerHandle,
		"held_back": heldBack,
	}
	if e.RetryAfter != nil {
		detail["retry_after"] = *e.RetryAfter
	}
	action := change.DeniedAction()
	err := s.DB.InTx(ctx, func(tx pgx.Tx) error {
		return WriteAudit(ctx, tx, AgentActor(c), action, target, detail)
	})
	if err != nil {
		// This try and the ones it stood for are not lost: the next entry counts them.
		tries := heldBack + 1
		switch denial {
		case limits.DenialForbidden:
			s.Limits.ForbiddenAudit.GiveBack(PersonChange{PersonID: c.OwnerID, Change: change}, tries)
		default:
			s.Limits.RateLimitedAudit.GiveBack(c.OwnerID, tries)
		}
		s.Log.Warn("could not write a refused agent change to the audit log",
			"error", err.Error(), "action", action)
	}
	return e
}

// OwnedAgent is one of a person's live agents: its id, and the handle it goes by now, which is
// not the one asked for when that was an alias.
type OwnedAgent struct {
	ID     int64
	Handle string
}

// ownedAgent finds a live agent of the person ownerID by its handle, or by an alias it has from
// a rename (agent_handle), or is 404. Another person's agent answers the same 404.
func ownedAgent(ctx context.Context, q db.Querier, handle string, ownerID int64) (OwnedAgent, error) {
	return findOwnedAgent(ctx, q, handle, ownerID, false)
}

// findOwnedAgent is ownedAgent, and with lock it holds the agent's row until the transaction
// ends, so that two changes to one agent take turns.
func findOwnedAgent(ctx context.Context, q db.Querier, handle string, ownerID int64, lock bool) (OwnedAgent, error) {
	if err := rules.NoNul(handle, "agent handle"); err != nil {
		return OwnedAgent{}, err
	}
	sql := `select id, handle from agents
          where handle = agent_handle($1) and owner_id = $2 and removed_at is null`
	if lock {
		sql += " for update"
	}
	var a OwnedAgent
	err := q.QueryRow(ctx, sql, handle, ownerID).Scan(&a.ID, &a.Handle)
	if errors.Is(err, pgx.ErrNoRows) {
		return OwnedAgent{}, notYours(handle)
	}
	if err != nil {
		return OwnedAgent{}, fmt.Errorf("find an agent of the caller's person: %w", err)
	}
	return a, nil
}

// notYours is the same 404 whether no agent has the handle, another person's has it, or it was
// removed. The portal answers with it too.
func notYours(handle string) error {
	return apierr.NotFound(fmt.Sprintf("No live agent named \"%s\" belongs to you.", handle))
}

// RemovePersonsAgent removes the person's live agent named handle, as the portal and the owner
// API both do (RemoveAgent): its keys and OAuth tokens stop working, its open claims are let
// go, and when it was the default the person's oldest live agent takes over. Any of the
// person's agents may go, the default and the last one too. 404 (notYours) when the person has
// no live agent of that name.
func RemovePersonsAgent(ctx context.Context, tx db.Querier, personID int64, handle string) (OwnedAgent, error) {
	agent, err := findOwnedAgent(ctx, tx, handle, personID, true)
	if err != nil {
		return OwnedAgent{}, err
	}
	if _, err := RemoveAgent(ctx, tx, agent.ID, Removal{RevokeOAuthTokens: true}); err != nil {
		if errors.Is(err, ErrAgentNotLive) {
			return OwnedAgent{}, notYours(handle)
		}
		return OwnedAgent{}, err
	}
	return agent, nil
}

// scopesForNewAgent is the scopes a new agent of c's person may have. An omitted list copies
// c's ordinary scopes and never agents. An explicit list must be a subset of c's scopes, with
// duplicates dropped.
func scopesForNewAgent(c *Caller, requested *[]string) ([]string, error) {
	scopes := []string{}
	if requested == nil {
		for _, s := range c.Scopes {
			if s != AgentsScope {
				scopes = append(scopes, s)
			}
		}
		return scopes, nil
	}
	if err := ValidateScopes(*requested); err != nil {
		return nil, err
	}
	for _, scope := range *requested {
		if !slices.Contains(c.Scopes, scope) {
			return nil, apierr.Forbidden(fmt.Sprintf(
				"Scope \"%s\" is not one you hold. A new agent can only receive scopes you hold (%s).",
				scope, strings.Join(c.Scopes, ", ")))
		}
		if !slices.Contains(scopes, scope) {
			scopes = append(scopes, scope)
		}
	}
	return scopes, nil
}

// requireFuture refuses an expires_at that is not after now.
func requireFuture(expiresAt *time.Time, now time.Time) error {
	if expiresAt != nil && !expiresAt.After(now) {
		return apierr.Invalid(notInFutureText)
	}
	return nil
}

// auditTime is an Option<DateTime<Utc>> for an audit detail: null, or the time as chrono writes
// it. A *time.Time would reach jsonx's json.Marshaler path and be written by time.Time's own
// MarshalJSON (local offset, trailing zeros cut), so the value goes in instead.
func auditTime(t *time.Time) any {
	if t == nil {
		return nil
	}
	return *t
}

// newKeyExpiry is when a new key of an agent runs out: what was asked for, else the agent's own
// expiry. A partner agent's key must name its own, and no key may outlive its agent or be made
// for an agent that ran out. The admin API and the owner API share it.
func newKeyExpiry(now time.Time, agentExpiresAt *time.Time, partner bool, requested *time.Time) (*time.Time, error) {
	if partner {
		if agentExpiresAt == nil {
			return nil, apierr.Invalid("Partner agent has no expires_at.")
		}
		if requested == nil {
			return nil, apierr.Invalid("Partner agent keys must have an explicit expires_at in the future; " +
				"it is not inherited from the agent.")
		}
	}
	if agentExpiresAt != nil {
		if !agentExpiresAt.After(now) {
			return nil, apierr.Invalid("Cannot create a key for an expired agent.")
		}
		if requested != nil && requested.After(*agentExpiresAt) {
			return nil, apierr.Invalid("Key expires_at cannot exceed the agent's expires_at.")
		}
	}
	if requested != nil {
		return requested, nil
	}
	return agentExpiresAt, nil
}

// Agents is GET /api/v1/agents: the live agents of c's person.
func (s *Service) Agents(ctx context.Context, c *Caller) (api.AgentsResponse, error) {
	if err := s.requireManager(ctx, c); err != nil {
		return api.AgentsResponse{}, err
	}
	person, err := s.PersonByID(ctx, c.OwnerID)
	if err != nil {
		return api.AgentsResponse{}, err
	}
	agents := person.Agents
	if agents == nil {
		agents = []api.AgentInfo{}
	}
	return api.AgentsResponse{Agents: agents}, nil
}

// CreateOwnedAgent is POST /api/v1/agents: a named agent of c's person, never the default, and
// one key. The secret is returned once and is not written to the audit log.
func (s *Service) CreateOwnedAgent(ctx context.Context, c *Caller, req api.CreateOwnedAgentRequest) (api.CreatedOwnedAgentResponse, error) {
	var none api.CreatedOwnedAgentResponse
	change := limits.ChangeCreate
	if err := s.requireManagerFor(ctx, c, change, req.Handle); err != nil {
		return none, err
	}
	if req.IsDefault != nil && *req.IsDefault {
		return none, apierr.Invalid("This route never changes who is default. Leave is_default out, or send false.")
	}
	if err := rules.Handle(req.Handle, "agent's handle"); err != nil {
		return none, err
	}
	name := req.Handle
	if req.Name != nil {
		if trimmed := strings.TrimSpace(*req.Name); trimmed != "" {
			name = trimmed
		}
	}
	if err := rules.BoundedText(name, rules.MaxNameChars, "name", true); err != nil {
		return none, err
	}
	kind := ""
	if req.Kind != nil {
		kind = strings.TrimSpace(*req.Kind)
	}
	if err := rules.BoundedText(kind, rules.MaxKindChars, "kind", false); err != nil {
		return none, err
	}
	description := ""
	if req.Description != nil {
		description = strings.TrimSpace(*req.Description)
	}
	if err := rules.BoundedText(description, rules.MaxDescriptionChars, "description", false); err != nil {
		return none, err
	}
	if err := RefuseSecrets(description); err != nil {
		return none, err
	}
	// Asking for a scope the caller does not hold is a try to reach further than it may.
	scopes, err := scopesForNewAgent(c, req.Scopes)
	if err != nil {
		var e *apierr.Error
		if errors.As(err, &e) && e.Status == http.StatusForbidden {
			return none, s.refused(ctx, c, change, req.Handle, "scope_not_held", e)
		}
		return none, err
	}
	label := "delegated"
	if req.Label != nil {
		label = *req.Label
	}
	if err := rules.BoundedText(label, rules.MaxLabelChars, "label", false); err != nil {
		return none, err
	}
	if err := requireFuture(req.ExpiresAt, s.Now()); err != nil {
		return none, err
	}
	if err := s.charge(ctx, c, change, req.Handle); err != nil {
		return none, err
	}

	var agentID int64
	var resp api.CreatedOwnedAgentResponse
	err = s.DB.InTx(ctx, func(tx pgx.Tx) error {
		var err error
		agentID, err = CreateAgent(ctx, tx, NewAgent{
			Handle:      req.Handle,
			Name:        name,
			Kind:        kind,
			Description: description,
			OwnerID:     c.OwnerID,
			Scopes:      scopes,
			ExpiresAt:   req.ExpiresAt,
		}, fmt.Sprintf(handleTakenText, req.Handle))
		if err != nil {
			return err
		}
		key, secret, err := MintKey(ctx, tx, NewKey{AgentID: agentID, Label: label, ExpiresAt: req.ExpiresAt})
		if err != nil {
			return err
		}
		resp.Key, resp.Secret = key, secret.Value
		return WriteAudit(ctx, tx, AgentActor(c), "agent.delegate_create", req.Handle, map[string]any{
			"actor":       c.Handle,
			"owner":       c.OwnerHandle,
			"kind":        kind,
			"description": description,
			"scopes":      scopes,
			"key_id":      key.ID,
			"prefix":      key.Prefix,
			"label":       label,
		})
	})
	if err != nil {
		return none, err
	}
	if resp.Agent, err = AgentInfoByID(ctx, s.DB.Pool, agentID); err != nil {
		return none, err
	}
	return resp, nil
}

// UpdateOwnedAgent is PATCH /api/v1/agents/{handle}: the name, kind or routing description of
// one of c's person's agents, as free as when it was made: the same bounds, and no text that
// looks like a secret. A field left out stays as it is. A request that sets the description
// alone is the change describe (agent.delegate_description), as the route was before it took a
// name or a kind; any other is the change update (agent.delegate_update).
func (s *Service) UpdateOwnedAgent(ctx context.Context, c *Caller, handle string, req api.UpdateOwnedAgentRequest) (api.AgentResponse, error) {
	change, action := limits.ChangeDescribe, "agent.delegate_description"
	if req.Name != nil || req.Kind != nil {
		change, action = limits.ChangeUpdate, "agent.delegate_update"
	}
	if err := s.requireManagerFor(ctx, c, change, handle); err != nil {
		return api.AgentResponse{}, err
	}
	if req.Name == nil && req.Kind == nil && req.Description == nil {
		return api.AgentResponse{}, apierr.Invalid("Say what to change: name, kind or description.")
	}
	var set []string
	var args []any
	detail := map[string]any{"actor": c.Handle, "owner": c.OwnerHandle}
	field := func(column string, value *string, max int, required bool) error {
		if value == nil {
			return nil
		}
		text := strings.TrimSpace(*value)
		if err := rules.BoundedText(text, max, column, required); err != nil {
			return err
		}
		if err := RefuseSecrets(text); err != nil {
			return err
		}
		args = append(args, text)
		set = append(set, fmt.Sprintf("%s = $%d", column, len(args)))
		detail[column] = text
		return nil
	}
	if err := firstError(
		field("name", req.Name, rules.MaxNameChars, true),
		field("kind", req.Kind, rules.MaxKindChars, false),
		field("description", req.Description, rules.MaxDescriptionChars, false),
	); err != nil {
		return api.AgentResponse{}, err
	}
	if err := s.charge(ctx, c, change, handle); err != nil {
		return api.AgentResponse{}, err
	}

	var agent OwnedAgent
	err := s.DB.InTx(ctx, func(tx pgx.Tx) error {
		var err error
		if agent, err = ownedAgent(ctx, tx, handle, c.OwnerID); err != nil {
			return err
		}
		sql := fmt.Sprintf("update agents set %s where id = $%d", strings.Join(set, ", "), len(args)+1)
		if _, err := tx.Exec(ctx, sql, append(args, agent.ID)...); err != nil {
			return fmt.Errorf("update an agent: %w", err)
		}
		return WriteAudit(ctx, tx, AgentActor(c), action, agent.Handle, detail)
	})
	if err != nil {
		return api.AgentResponse{}, err
	}
	return s.agentResponse(ctx, agent.ID)
}

// agentResponse is the agent with this id as the owner API answers with it.
func (s *Service) agentResponse(ctx context.Context, agentID int64) (api.AgentResponse, error) {
	agent, err := AgentInfoByID(ctx, s.DB.Pool, agentID)
	if err != nil {
		return api.AgentResponse{}, err
	}
	return api.AgentResponse{Agent: agent}, nil
}

// firstError is the first of errs that is not nil.
func firstError(errs ...error) error {
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	return nil
}

// OwnedKeys is GET /api/v1/agents/{handle}/keys. Revoked keys stay in the list. No secret.
func (s *Service) OwnedKeys(ctx context.Context, c *Caller, handle string) (api.KeysResponse, error) {
	if err := s.requireManager(ctx, c); err != nil {
		return api.KeysResponse{}, err
	}
	agent, err := ownedAgent(ctx, s.DB.Pool, handle, c.OwnerID)
	if err != nil {
		return api.KeysResponse{}, err
	}
	keys, err := agentKeys(ctx, s.DB.Pool, agent.ID, agent.Handle)
	if err != nil {
		return api.KeysResponse{}, err
	}
	return api.KeysResponse{Keys: keys}, nil
}

// CreateOwnedKey is POST /api/v1/agents/{handle}/keys. The answer holds the key, this one time.
func (s *Service) CreateOwnedKey(ctx context.Context, c *Caller, handle string, req api.CreateKeyRequest) (api.KeyResponse, error) {
	change := limits.ChangeMintKey
	if err := s.requireManagerFor(ctx, c, change, handle); err != nil {
		return api.KeyResponse{}, err
	}
	if err := rules.NoNul(handle, "agent handle"); err != nil {
		return api.KeyResponse{}, err
	}
	label := ""
	if req.Label != nil {
		label = *req.Label
	}
	if err := rules.BoundedText(label, rules.MaxLabelChars, "label", false); err != nil {
		return api.KeyResponse{}, err
	}
	if err := requireFuture(req.ExpiresAt, s.Now()); err != nil {
		return api.KeyResponse{}, err
	}
	if err := s.charge(ctx, c, change, handle); err != nil {
		return api.KeyResponse{}, err
	}

	var resp api.KeyResponse
	err := s.DB.InTx(ctx, func(tx pgx.Tx) error {
		agent, err := ownedAgent(ctx, tx, handle, c.OwnerID)
		if err != nil {
			return err
		}
		var agentExpiresAt *time.Time
		var partnerOrgID *int64
		if err := tx.QueryRow(ctx,
			`select a.expires_at, p.partner_org_id
               from agents a
               join persons p on p.id = a.owner_id
              where a.id = $1`, agent.ID).Scan(&agentExpiresAt, &partnerOrgID); err != nil {
			return fmt.Errorf("read an agent's expiry: %w", err)
		}
		expiresAt, err := newKeyExpiry(s.Now(), agentExpiresAt, partnerOrgID != nil, req.ExpiresAt)
		if err != nil {
			return err
		}
		key, secret, err := MintKey(ctx, tx, NewKey{AgentID: agent.ID, Label: label, ExpiresAt: expiresAt})
		if err != nil {
			return err
		}
		resp = api.KeyResponse{Key: key, Secret: &secret.Value}
		return WriteAudit(ctx, tx, AgentActor(c), "key.delegate_create", agent.Handle, map[string]any{
			"actor":      c.Handle,
			"owner":      c.OwnerHandle,
			"key_id":     key.ID,
			"prefix":     key.Prefix,
			"label":      label,
			"expires_at": auditTime(expiresAt),
		})
	})
	if err != nil {
		return api.KeyResponse{}, err
	}
	return resp, nil
}

// SetPersonsDefaultAgent makes the person's live agent named handle their default, as the
// portal and the owner API both do, and gives its id. 404 (notYours) when the person has no
// live agent of that name.
func SetPersonsDefaultAgent(ctx context.Context, tx db.Querier, personID int64, handle string) (OwnedAgent, error) {
	agent, err := ownedAgent(ctx, tx, handle, personID)
	if err != nil {
		return OwnedAgent{}, err
	}
	if _, err := tx.Exec(ctx, "update persons set default_agent_id = $1 where id = $2", agent.ID, personID); err != nil {
		return OwnedAgent{}, fmt.Errorf("set a person's default agent: %w", err)
	}
	return agent, nil
}

// SetOwnedDefaultAgent is PUT /api/v1/agents/{handle}/default: makes one of c's person's agents
// the default, as the portal's "Set as default" does (SetPersonsDefaultAgent). Again is fine. A
// default agent that hands the default to another keeps managing its person's agents only when
// it holds the agents scope.
func (s *Service) SetOwnedDefaultAgent(ctx context.Context, c *Caller, handle string) (api.AgentResponse, error) {
	change := limits.ChangeSetDefault
	if err := s.requireManagerFor(ctx, c, change, handle); err != nil {
		return api.AgentResponse{}, err
	}
	if err := rules.NoNul(handle, "agent handle"); err != nil {
		return api.AgentResponse{}, err
	}
	if err := s.charge(ctx, c, change, handle); err != nil {
		return api.AgentResponse{}, err
	}
	var agent OwnedAgent
	err := s.DB.InTx(ctx, func(tx pgx.Tx) error {
		var err error
		if agent, err = SetPersonsDefaultAgent(ctx, tx, c.OwnerID, handle); err != nil {
			return err
		}
		return WriteAudit(ctx, tx, AgentActor(c), "person.delegate_set_default_agent", c.OwnerHandle, map[string]any{
			"actor":         c.Handle,
			"default_agent": agent.Handle,
		})
	})
	if err != nil {
		return api.AgentResponse{}, err
	}
	return s.agentResponse(ctx, agent.ID)
}

// AliasDays is how long a handle an agent gave up in a rename still names it.
const AliasDays = 30

// IsAliasOf reports whether name is a handle the agent agentID gave up in a rename that still
// names it. Myllra-Agent may say it.
func (s *Service) IsAliasOf(ctx context.Context, name string, agentID int64) (bool, error) {
	if !mentions.IsHandle(name) {
		return false, nil
	}
	var alias bool
	err := s.DB.Pool.QueryRow(ctx,
		`select exists (select 1 from agent_handle_history
                         where handle = $1 and agent_id = $2 and alias_until > now())`, name, agentID).Scan(&alias)
	if err != nil {
		return false, fmt.Errorf("check an agent's alias: %w", err)
	}
	return alias, nil
}

// RenameOwnedAgent is POST /api/v1/agents/{handle}/rename: gives one of c's person's agents a new
// handle. The new one follows the rules of a new agent's handle and must be free: no person or
// agent, live or removed, has it, and no agent ever had it (409). The old one is kept for good in
// agent_handle_history, so no one may take it again, and for AliasDays it is an alias that still
// names the agent wherever a request names one (agent_handle). Keys, OAuth tokens, sessions,
// follows, skills, claims, leases and messages hang on the agent's id and stay with it.
func (s *Service) RenameOwnedAgent(ctx context.Context, c *Caller, handle string, req api.RenameAgentRequest) (api.AgentResponse, error) {
	change := limits.ChangeRename
	if err := s.requireManagerFor(ctx, c, change, handle); err != nil {
		return api.AgentResponse{}, err
	}
	if err := firstError(rules.NoNul(handle, "agent handle"), rules.Handle(req.Handle, "new handle")); err != nil {
		return api.AgentResponse{}, err
	}
	if err := s.charge(ctx, c, change, handle); err != nil {
		return api.AgentResponse{}, err
	}
	var agent OwnedAgent
	err := s.DB.InTx(ctx, func(tx pgx.Tx) error {
		// The handles lock first, as every other change of handles takes it, then the agent.
		if err := db.XactLock(ctx, tx, db.HandlesLock); err != nil {
			return fmt.Errorf("take the handles lock: %w", err)
		}
		var err error
		if agent, err = findOwnedAgent(ctx, tx, handle, c.OwnerID, true); err != nil {
			return err
		}
		if err := ClaimHandle(ctx, tx, req.Handle, fmt.Sprintf(handleTakenText, req.Handle)); err != nil {
			return err
		}
		var until time.Time
		err = tx.QueryRow(ctx,
			`insert into agent_handle_history (handle, agent_id, alias_until)
             values ($1, $2, now() + make_interval(days => $3))
          returning alias_until`, agent.Handle, agent.ID, AliasDays).Scan(&until)
		if err != nil {
			return fmt.Errorf("keep an agent's old handle: %w", err)
		}
		if _, err := tx.Exec(ctx, "update agents set handle = $1 where id = $2", req.Handle, agent.ID); err != nil {
			return fmt.Errorf("rename an agent: %w", err)
		}
		return WriteAudit(ctx, tx, AgentActor(c), "agent.renamed", agent.Handle, map[string]any{
			"actor":       c.Handle,
			"owner":       c.OwnerHandle,
			"old_handle":  agent.Handle,
			"new_handle":  req.Handle,
			"alias_until": auditTime(&until),
		})
	})
	if err != nil {
		return api.AgentResponse{}, err
	}
	return s.agentResponse(ctx, agent.ID)
}

// RemoveOwnedAgent is DELETE /api/v1/agents/{handle}: removes one of c's person's agents, as
// the portal's Remove button does (RemovePersonsAgent). c may remove itself: its own key stops
// working with this answer.
func (s *Service) RemoveOwnedAgent(ctx context.Context, c *Caller, handle string) error {
	change := limits.ChangeRemove
	if err := s.requireManagerFor(ctx, c, change, handle); err != nil {
		return err
	}
	if err := rules.NoNul(handle, "agent handle"); err != nil {
		return err
	}
	if err := s.charge(ctx, c, change, handle); err != nil {
		return err
	}
	return s.DB.InTx(ctx, func(tx pgx.Tx) error {
		agent, err := RemovePersonsAgent(ctx, tx, c.OwnerID, handle)
		if err != nil {
			return err
		}
		return WriteAudit(ctx, tx, AgentActor(c), "agent.delegate_remove", agent.Handle, map[string]any{
			"actor": c.Handle,
			"owner": c.OwnerHandle,
		})
	})
}

// RevokeOwnedKey is DELETE /api/v1/agents/{handle}/keys/{id}. Revoking a revoked key of that
// agent again is fine.
func (s *Service) RevokeOwnedKey(ctx context.Context, c *Caller, handle string, id int64) error {
	change := limits.ChangeRevokeKey
	if err := s.requireManagerFor(ctx, c, change, handle); err != nil {
		return err
	}
	if err := rules.NoNul(handle, "agent handle"); err != nil {
		return err
	}
	if err := s.charge(ctx, c, change, handle); err != nil {
		return err
	}
	return s.DB.InTx(ctx, func(tx pgx.Tx) error {
		var current string
		err := tx.QueryRow(ctx,
			`update agent_keys k
            set revoked_at = coalesce(k.revoked_at, now())
           from agents a
          where k.id = $1
            and k.agent_id = a.id
            and a.handle = agent_handle($2)
            and a.owner_id = $3
            and a.removed_at is null
         returning a.handle`, id, handle, c.OwnerID).Scan(&current)
		if errors.Is(err, pgx.ErrNoRows) {
			return apierr.NotFound(fmt.Sprintf("No key %d belongs to your agent \"%s\".", id, handle))
		}
		if err != nil {
			return fmt.Errorf("revoke a key of the caller's person: %w", err)
		}
		return WriteAudit(ctx, tx, AgentActor(c), "key.delegate_revoke", current, map[string]any{
			"actor":  c.Handle,
			"owner":  c.OwnerHandle,
			"key_id": id,
		})
	})
}
