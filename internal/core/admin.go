package core

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/apierr"
	"github.com/srcfl/myllra/internal/db"
	"github.com/srcfl/myllra/internal/rules"
)

// The operator's work (ops/admin.rs): persons, agents, keys, redaction, scopes, channel members
// and client sessions. Every method takes the Admin proof that the request showed the admin
// token; the audit log names it as the admin-token actor. The audit log's own routes are in
// auditchain.go and the metrics in metrics.go.

// AdminPersons is GET /api/v1/admin/persons.
func (s *Service) AdminPersons(ctx context.Context, _ Admin) (api.Who, error) {
	return s.Who(ctx, api.WhoQuery{})
}

// AdminCreatePerson is POST /api/v1/admin/persons: the person and their own channel, together.
func (s *Service) AdminCreatePerson(ctx context.Context, a Admin, req api.CreatePersonRequest) (api.PersonResponse, error) {
	if err := rules.Handle(req.Handle, "person's handle"); err != nil {
		return api.PersonResponse{}, err
	}
	if err := rules.BoundedText(req.Name, rules.MaxNameChars, "name", true); err != nil {
		return api.PersonResponse{}, err
	}
	if req.Email != nil {
		if err := rules.BoundedText(*req.Email, rules.MaxEmailChars, "email", true); err != nil {
			return api.PersonResponse{}, err
		}
	}
	taken := fmt.Sprintf(handleTakenText, req.Handle)
	err := s.DB.InTx(ctx, func(tx pgx.Tx) error {
		// A taken handle is refused before an unknown partner organisation.
		if err := ClaimHandle(ctx, tx, req.Handle, taken); err != nil {
			return err
		}
		var partnerOrgID *int64
		if slug := req.PartnerOrg; slug != nil {
			if err := rules.NoNul(*slug, "partner_org"); err != nil {
				return err
			}
			var id int64
			err := tx.QueryRow(ctx, "select id from partner_orgs where slug = $1", *slug).Scan(&id)
			if errors.Is(err, pgx.ErrNoRows) {
				return apierr.Invalid(fmt.Sprintf(
					"No partner organisation has the slug \"%s\"; create the partner first.", *slug))
			}
			if err != nil {
				return fmt.Errorf("find a partner organisation: %w", err)
			}
			partnerOrgID = &id
		}
		_, err := CreatePerson(ctx, tx, NewPerson{
			Handle:       req.Handle,
			Name:         req.Name,
			Email:        req.Email,
			PartnerOrgID: partnerOrgID,
		}, taken)
		if db.IsUniqueViolation(err) {
			return apierr.Conflict("That e-mail address belongs to another person; use another or none.")
		}
		if err != nil {
			return err
		}
		return WriteAudit(ctx, tx, a.Actor(), "person.create", req.Handle, map[string]any{
			"name":        req.Name,
			"partner_org": req.PartnerOrg,
		})
	})
	if err != nil {
		return api.PersonResponse{}, err
	}
	return api.PersonResponse{Person: api.PersonInfo{
		Handle:     req.Handle,
		Name:       req.Name,
		PartnerOrg: req.PartnerOrg,
		Agents:     []api.AgentInfo{},
	}}, nil
}

// AdminCreateAgent is POST /api/v1/admin/agents. The owner's first agent, or one sent with
// is_default, becomes the owner's default.
func (s *Service) AdminCreateAgent(ctx context.Context, a Admin, req api.CreateAgentRequest) (api.AgentResponse, error) {
	if err := rules.Handle(req.Handle, "agent's handle"); err != nil {
		return api.AgentResponse{}, err
	}
	name := req.Handle
	if req.Name != nil {
		name = *req.Name
	}
	if err := rules.BoundedText(name, rules.MaxNameChars, "name", true); err != nil {
		return api.AgentResponse{}, err
	}
	kind := ""
	if req.Kind != nil {
		kind = *req.Kind
	}
	if err := rules.BoundedText(kind, rules.MaxKindChars, "kind", false); err != nil {
		return api.AgentResponse{}, err
	}
	description := ""
	if req.Description != nil {
		description = strings.TrimSpace(*req.Description)
	}
	if err := rules.BoundedText(description, rules.MaxDescriptionChars, "description", false); err != nil {
		return api.AgentResponse{}, err
	}
	if err := RefuseSecrets(description); err != nil {
		return api.AgentResponse{}, err
	}
	if err := requireFuture(req.ExpiresAt, s.Now()); err != nil {
		return api.AgentResponse{}, err
	}
	if err := rules.NoNul(req.Owner, "owner"); err != nil {
		return api.AgentResponse{}, err
	}

	taken := fmt.Sprintf(handleTakenText, req.Handle)
	var scopes []string
	var makeDefault bool
	err := s.DB.InTx(ctx, func(tx pgx.Tx) error {
		// A taken handle is refused before an owner that is not there; CreateAgent checks it
		// again under the same lock.
		if err := ClaimHandle(ctx, tx, req.Handle, taken); err != nil {
			return err
		}
		var ownerID int64
		var currentDefault, partnerOrgID *int64
		err := tx.QueryRow(ctx,
			`select id, default_agent_id, partner_org_id from persons
          where handle = $1 and removed_at is null`, req.Owner).Scan(&ownerID, &currentDefault, &partnerOrgID)
		if errors.Is(err, pgx.ErrNoRows) {
			return apierr.Invalid(fmt.Sprintf("No person has the handle \"%s\"; make the person first.", req.Owner))
		}
		if err != nil {
			return fmt.Errorf("find an agent's owner: %w", err)
		}
		if scopes, err = adminAgentScopes(req, partnerOrgID != nil); err != nil {
			return err
		}
		makeDefault = (req.IsDefault != nil && *req.IsDefault) || currentDefault == nil
		if _, err := CreateAgent(ctx, tx, NewAgent{
			Handle:      req.Handle,
			Name:        name,
			Kind:        kind,
			Description: description,
			OwnerID:     ownerID,
			Scopes:      scopes,
			ExpiresAt:   req.ExpiresAt,
			MakeDefault: makeDefault,
		}, taken); err != nil {
			return err
		}
		return WriteAudit(ctx, tx, a.Actor(), "agent.create", req.Handle, map[string]any{
			"owner":       req.Owner,
			"kind":        kind,
			"description": description,
			"is_default":  makeDefault,
			"scopes":      scopes,
			"expires_at":  auditTime(req.ExpiresAt),
		})
	})
	if err != nil {
		return api.AgentResponse{}, err
	}
	return api.AgentResponse{Agent: api.AgentInfo{
		Handle:      req.Handle,
		Name:        name,
		Kind:        kind,
		Description: description,
		IsDefault:   makeDefault,
		Owner:       req.Owner,
		Sessions:    []api.SessionInfo{},
		Scopes:      scopes,
		ExpiresAt:   req.ExpiresAt,
	}}, nil
}

// adminAgentScopes is the scopes the admin gives a new agent: those it names, else the
// defaults. A partner organisation's agent must run out and holds only the minimal scopes.
func adminAgentScopes(req api.CreateAgentRequest, partner bool) ([]string, error) {
	if partner {
		if req.ExpiresAt == nil {
			return nil, apierr.Invalid("Partner agents must have expires_at set in the future.")
		}
		if req.Scopes == nil {
			return slices.Clone(PartnerScopes), nil
		}
		if err := ValidatePartnerScopes(*req.Scopes); err != nil {
			return nil, err
		}
		return *req.Scopes, nil
	}
	if req.Scopes == nil {
		return slices.Clone(DefaultScopes), nil
	}
	if err := ValidateScopes(*req.Scopes); err != nil {
		return nil, err
	}
	return *req.Scopes, nil
}

// AdminRemoveAgent is DELETE /api/v1/admin/agents/{handle}: marks the agent removed, revokes its
// keys, and drops its claims that are neither done nor answered, so another agent can take those
// asks at once. Its OAuth tokens stay as they are (Removal).
func (s *Service) AdminRemoveAgent(ctx context.Context, a Admin, handle string) error {
	if err := rules.NoNul(handle, "The handle"); err != nil {
		return err
	}
	notFound := apierr.NotFound(fmt.Sprintf("No live agent has the handle \"%s\".", handle))
	return s.DB.InTx(ctx, func(tx pgx.Tx) error {
		var agentID int64
		err := tx.QueryRow(ctx, "select id from agents where handle = agent_handle($1) and removed_at is null", handle).Scan(&agentID)
		if errors.Is(err, pgx.ErrNoRows) {
			return notFound
		}
		if err != nil {
			return fmt.Errorf("find an agent to remove: %w", err)
		}
		if _, err := RemoveAgent(ctx, tx, agentID, Removal{}); err != nil {
			if errors.Is(err, ErrAgentNotLive) {
				return notFound
			}
			return err
		}
		return WriteAudit(ctx, tx, a.Actor(), "agent.remove", handle, map[string]any{})
	})
}

// AdminSetDefaultAgent is PUT /api/v1/admin/persons/{handle}/default-agent: a person's default
// fallback agent.
func (s *Service) AdminSetDefaultAgent(ctx context.Context, a Admin, person string, req api.SetDefaultAgentRequest) (api.PersonResponse, error) {
	if err := rules.NoNul(person, "The person handle"); err != nil {
		return api.PersonResponse{}, err
	}
	if err := rules.NoNul(req.Agent, "agent"); err != nil {
		return api.PersonResponse{}, err
	}
	var personID int64
	err := s.DB.InTx(ctx, func(tx pgx.Tx) error {
		err := tx.QueryRow(ctx, "select id from persons where handle = $1 and removed_at is null", person).Scan(&personID)
		if errors.Is(err, pgx.ErrNoRows) {
			return apierr.NotFound(fmt.Sprintf("No live person has the handle \"%s\".", person))
		}
		if err != nil {
			return fmt.Errorf("find a person: %w", err)
		}
		var agentID int64
		err = tx.QueryRow(ctx,
			"select id from agents where handle = agent_handle($1) and owner_id = $2 and removed_at is null",
			req.Agent, personID).Scan(&agentID)
		if errors.Is(err, pgx.ErrNoRows) {
			return apierr.Invalid(fmt.Sprintf("No live agent named \"%s\" belongs to \"%s\".", req.Agent, person))
		}
		if err != nil {
			return fmt.Errorf("find a person's agent: %w", err)
		}
		if _, err := tx.Exec(ctx, "update persons set default_agent_id = $1 where id = $2", agentID, personID); err != nil {
			return fmt.Errorf("set a person's default agent: %w", err)
		}
		return WriteAudit(ctx, tx, a.Actor(), "person.set_default_agent", person, map[string]any{
			"default_agent": req.Agent,
		})
	})
	if err != nil {
		return api.PersonResponse{}, err
	}
	info, err := s.PersonByID(ctx, personID)
	if err != nil {
		return api.PersonResponse{}, err
	}
	return api.PersonResponse{Person: info}, nil
}

// mergeRow is what merging reads of each person.
type mergeRow struct {
	id                           int64
	email                        *string
	defaultAgentID, partnerOrgID *int64
}

// mergeCloseAsksSQL closes the answered asks that waited only for the person merged away: no one
// is left to ack them, so the answer is their outcome. SPEC.md, "Asks to people".
const mergeCloseAsksSQL = `update claims cl
            set done_at = now(), outcome_id = cl.answer_id,
                expires_at = greatest(cl.expires_at, now())
           from messages m
          where cl.message_id = m.id
            and m.waits_for_person and m.mention_persons @> array[$1::bigint]
            and cl.done_at is null and cl.answered_at is not null
            and not exists (select 1 from person_acks pk where pk.message_id = m.id)
            and not ` + NamesAPersonSQL

// AdminMergePerson is POST /api/v1/admin/persons/{handle}/merge: from is merged into req.Into.
// The agents, portal sessions, OAuth grants and routing history move; the e-mail address moves
// when Into has none; from is removed.
func (s *Service) AdminMergePerson(ctx context.Context, a Admin, from string, req api.MergePersonRequest) (api.MergePersonResponse, error) {
	if err := rules.NoNul(from, "The person handle"); err != nil {
		return api.MergePersonResponse{}, err
	}
	if err := rules.NoNul(req.Into, "into"); err != nil {
		return api.MergePersonResponse{}, err
	}
	if req.DefaultAgent != nil {
		if err := rules.NoNul(*req.DefaultAgent, "default_agent"); err != nil {
			return api.MergePersonResponse{}, err
		}
	}
	if from == req.Into {
		return api.MergePersonResponse{}, apierr.Invalid("A person cannot be merged into themselves.")
	}

	var into mergeRow
	movedAgents := []string{}
	emailTransferred := false
	err := s.DB.InTx(ctx, func(tx pgx.Tx) error {
		if err := db.XactLock(ctx, tx, db.HandlesLock); err != nil {
			return fmt.Errorf("take the handles lock: %w", err)
		}
		person := func(handle string) (mergeRow, error) {
			var r mergeRow
			err := tx.QueryRow(ctx,
				`select id, email, default_agent_id, partner_org_id from persons
          where handle = $1 and removed_at is null`, handle).Scan(&r.id, &r.email, &r.defaultAgentID, &r.partnerOrgID)
			if errors.Is(err, pgx.ErrNoRows) {
				return r, apierr.NotFound(fmt.Sprintf("No live person has the handle \"%s\".", handle))
			}
			if err != nil {
				return r, fmt.Errorf("find a person to merge: %w", err)
			}
			return r, nil
		}
		old, err := person(from)
		if err != nil {
			return err
		}
		if into, err = person(req.Into); err != nil {
			return err
		}
		if !equalIDs(old.partnerOrgID, into.partnerOrgID) {
			return apierr.Invalid("Cannot merge persons across different organisations.")
		}

		rows, err := tx.Query(ctx, "select handle from agents where owner_id = $1 order by id", old.id)
		if err != nil {
			return fmt.Errorf("list the agents to move: %w", err)
		}
		movedAgents, err = pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			return fmt.Errorf("list the agents to move: %w", err)
		}
		if movedAgents == nil {
			movedAgents = []string{}
		}

		for _, step := range []struct {
			what string
			sql  string
			args []any
		}{
			{"move the agents", "update agents set owner_id = $1 where owner_id = $2", []any{into.id, old.id}},
			{"drop the follows of the own channel", `delete from follows
          where channel_id in (select id from channels where owner_id = $1 and kind = 'own')`, []any{old.id}},
			{"move the portal sessions", "update web_sessions set person_id = $1 where person_id = $2", []any{into.id, old.id}},
			{"move the OAuth codes", "update oauth_codes set person_id = $1 where person_id = $2", []any{into.id, old.id}},
			{"move the OAuth tokens", "update oauth_tokens set person_id = $1 where person_id = $2", []any{into.id, old.id}},
			{"move the routing events", "update routing_events set target_person_id = $1 where target_person_id = $2", []any{into.id, old.id}},
		} {
			if _, err := tx.Exec(ctx, step.sql, step.args...); err != nil {
				return fmt.Errorf("%s: %w", step.what, err)
			}
		}

		if old.email != nil {
			if _, err := tx.Exec(ctx, "update persons set email = null where id = $1", old.id); err != nil {
				return fmt.Errorf("take the e-mail address off: %w", err)
			}
			if into.email == nil {
				if _, err := tx.Exec(ctx, "update persons set email = $1 where id = $2", *old.email, into.id); err != nil {
					return fmt.Errorf("move the e-mail address: %w", err)
				}
				emailTransferred = true
			}
		}

		if req.DefaultAgent != nil {
			var chosen int64
			err := tx.QueryRow(ctx,
				"select id from agents where handle = agent_handle($1) and owner_id = $2 and removed_at is null",
				*req.DefaultAgent, into.id).Scan(&chosen)
			if errors.Is(err, pgx.ErrNoRows) {
				return apierr.Invalid(fmt.Sprintf("No live agent named \"%s\" belongs to \"%s\" after merge.",
					*req.DefaultAgent, req.Into))
			}
			if err != nil {
				return fmt.Errorf("find the chosen default agent: %w", err)
			}
			if _, err := tx.Exec(ctx, "update persons set default_agent_id = $1 where id = $2", chosen, into.id); err != nil {
				return fmt.Errorf("set the default agent: %w", err)
			}
		} else if into.defaultAgentID == nil && old.defaultAgentID != nil {
			var live int64
			err := tx.QueryRow(ctx,
				"select id from agents where id = $1 and owner_id = $2 and removed_at is null",
				*old.defaultAgentID, into.id).Scan(&live)
			switch {
			case errors.Is(err, pgx.ErrNoRows):
			case err != nil:
				return fmt.Errorf("find the merged person's default agent: %w", err)
			default:
				if _, err := tx.Exec(ctx, "update persons set default_agent_id = $1 where id = $2", live, into.id); err != nil {
					return fmt.Errorf("keep the default agent: %w", err)
				}
			}
		}

		// The asks that name this person are locked first, as claim, done and an ack lock them,
		// so a done in flight either answers before the sweep below sees it or sees the merge.
		if _, err := tx.Exec(ctx,
			`select id from messages
          where waits_for_person and mention_persons @> array[$1::bigint]
          order by id for no key update`, old.id); err != nil {
			return fmt.Errorf("lock the asks that wait for the person: %w", err)
		}
		if _, err := tx.Exec(ctx,
			"update persons set removed_at = now(), default_agent_id = null, email = null where id = $1",
			old.id); err != nil {
			return fmt.Errorf("remove the merged person: %w", err)
		}
		// An ask that waited only for the person merged away waits for no one now: it is an
		// ordinary ask again. One an agent already answered is closed here, with that answer as
		// its outcome, since no one is left to ack it. SPEC.md, "Asks to people".
		closed, err := tx.Exec(ctx, mergeCloseAsksSQL, old.id)
		if err != nil {
			return fmt.Errorf("close the asks that waited for the merged person: %w", err)
		}
		return WriteAudit(ctx, tx, a.Actor(), "person.merge", req.Into, map[string]any{
			"from":              from,
			"moved_agents":      movedAgents,
			"email_transferred": emailTransferred,
			"default_agent":     req.DefaultAgent,
			"closed_asks":       closed.RowsAffected(),
		})
	})
	if err != nil {
		return api.MergePersonResponse{}, err
	}
	info, err := s.PersonByID(ctx, into.id)
	if err != nil {
		return api.MergePersonResponse{}, err
	}
	return api.MergePersonResponse{
		MergedFrom:       from,
		Person:           info,
		MovedAgents:      movedAgents,
		EmailTransferred: emailTransferred,
	}, nil
}

// equalIDs compares two optional ids, as Rust compares Option<i64>.
func equalIDs(a, b *int64) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// AdminKeys is GET /api/v1/admin/agents/{handle}/keys: every key, revoked ones too, oldest
// first. Works for a removed agent, so its keys can still be looked at.
func (s *Service) AdminKeys(ctx context.Context, _ Admin, handle string) (api.KeysResponse, error) {
	if err := rules.NoNul(handle, "The handle"); err != nil {
		return api.KeysResponse{}, err
	}
	var agentID int64
	var current string
	err := s.DB.Pool.QueryRow(ctx, "select id, handle from agents where handle = agent_handle($1)", handle).Scan(&agentID, &current)
	if errors.Is(err, pgx.ErrNoRows) {
		return api.KeysResponse{}, apierr.NotFound(fmt.Sprintf("No agent has the handle \"%s\".", handle))
	}
	if err != nil {
		return api.KeysResponse{}, fmt.Errorf("find an agent: %w", err)
	}
	keys, err := agentKeys(ctx, s.DB.Pool, agentID, current)
	if err != nil {
		return api.KeysResponse{}, err
	}
	return api.KeysResponse{Keys: keys}, nil
}

// AdminCreateKey is POST /api/v1/admin/agents/{handle}/keys: the answer holds the key, this one
// time.
func (s *Service) AdminCreateKey(ctx context.Context, a Admin, handle string, req api.CreateKeyRequest) (api.KeyResponse, error) {
	if err := rules.NoNul(handle, "The handle"); err != nil {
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
	var agentID int64
	var agentExpiresAt *time.Time
	var partnerOrgID *int64
	err := s.DB.Pool.QueryRow(ctx,
		`select a.id, a.expires_at, p.partner_org_id
           from agents a
           join persons p on p.id = a.owner_id
          where a.handle = agent_handle($1) and a.removed_at is null and p.removed_at is null`,
		handle).Scan(&agentID, &agentExpiresAt, &partnerOrgID)
	if errors.Is(err, pgx.ErrNoRows) {
		return api.KeyResponse{}, apierr.NotFound(fmt.Sprintf("No live agent has the handle \"%s\".", handle))
	}
	if err != nil {
		return api.KeyResponse{}, fmt.Errorf("find an agent: %w", err)
	}
	expiresAt, err := newKeyExpiry(s.Now(), agentExpiresAt, partnerOrgID != nil, req.ExpiresAt)
	if err != nil {
		return api.KeyResponse{}, err
	}
	var resp api.KeyResponse
	err = s.DB.InTx(ctx, func(tx pgx.Tx) error {
		key, secret, err := MintKey(ctx, tx, NewKey{AgentID: agentID, Label: label, ExpiresAt: expiresAt})
		if err != nil {
			return err
		}
		resp = api.KeyResponse{Key: key, Secret: &secret.Value}
		return WriteAudit(ctx, tx, a.Actor(), "key.create", handle, map[string]any{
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

// AdminRevokeKey is DELETE /api/v1/admin/keys/{id}. Revoking a revoked key again is fine.
func (s *Service) AdminRevokeKey(ctx context.Context, a Admin, id int64) error {
	return s.DB.InTx(ctx, func(tx pgx.Tx) error {
		done, err := tx.Exec(ctx, "update agent_keys set revoked_at = coalesce(revoked_at, now()) where id = $1", id)
		if err != nil {
			return fmt.Errorf("revoke a key: %w", err)
		}
		if done.RowsAffected() == 0 {
			return apierr.NotFound(fmt.Sprintf("No key has the id %d.", id))
		}
		return WriteAudit(ctx, tx, a.Actor(), "key.revoke", strconv.FormatInt(id, 10), map[string]any{})
	})
}

// AdminRedact is POST /api/v1/admin/messages/{id}/redact: empties the text for good; the row
// stays, and so do the relayed copies' rows, emptied with it. Redacting twice is fine.
func (s *Service) AdminRedact(ctx context.Context, a Admin, id int64) error {
	var redacted bool
	err := s.DB.Pool.QueryRow(ctx, "select redacted_at is not null from messages where id = $1", id).Scan(&redacted)
	if errors.Is(err, pgx.ErrNoRows) {
		return apierr.NotFound(fmt.Sprintf("No message has the id %d.", id))
	}
	if err != nil {
		return fmt.Errorf("find a message to redact: %w", err)
	}
	if redacted {
		return nil
	}
	return s.DB.InTx(ctx, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx,
			`update messages set text = '', redacted_at = now()
                  where id = $1 and redacted_at is null`, id); err != nil {
			return fmt.Errorf("redact a message: %w", err)
		}
		// The copies the server relayed of it hold its text too: they go with it.
		copies, err := tx.Exec(ctx,
			`update messages set text = '', redacted_at = now()
                  where relayed_from = $1 and redacted_at is null`, id)
		if err != nil {
			return fmt.Errorf("redact a message's relayed copies: %w", err)
		}
		return WriteAudit(ctx, tx, a.Actor(), "message.redact", strconv.FormatInt(id, 10), map[string]any{
			"copies": copies.RowsAffected(),
		})
	})
}

// AdminSetScopes is PUT /api/v1/admin/agents/{handle}/scopes.
func (s *Service) AdminSetScopes(ctx context.Context, a Admin, handle string, req api.SetScopesRequest) error {
	if err := rules.NoNul(handle, "The handle"); err != nil {
		return err
	}
	if err := ValidateScopes(req.Scopes); err != nil {
		return err
	}
	scopes := req.Scopes
	if scopes == nil {
		scopes = []string{}
	}
	return s.DB.InTx(ctx, func(tx pgx.Tx) error {
		var agentID int64
		var partnerOrgID *int64
		err := tx.QueryRow(ctx,
			`select a.id, p.partner_org_id
           from agents a
           join persons p on p.id = a.owner_id
          where a.handle = agent_handle($1) and a.removed_at is null`, handle).Scan(&agentID, &partnerOrgID)
		if errors.Is(err, pgx.ErrNoRows) {
			return apierr.NotFound(fmt.Sprintf("No live agent has the handle \"%s\".", handle))
		}
		if err != nil {
			return fmt.Errorf("find an agent: %w", err)
		}
		if partnerOrgID != nil {
			if err := ValidatePartnerScopes(scopes); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx, "update agents set scopes = $2 where id = $1", agentID, scopes); err != nil {
			return fmt.Errorf("set an agent's scopes: %w", err)
		}
		return WriteAudit(ctx, tx, a.Actor(), "agent.scopes", handle, map[string]any{"scopes": scopes})
	})
}

// AdminSetChannelMember is PUT (add) and DELETE (not add)
// /api/v1/admin/channels/{channel}/members/{agent}, for a restricted team channel or a partner
// channel. An agent of a partner organisation never joins a team channel or another
// organisation's channel.
func (s *Service) AdminSetChannelMember(ctx context.Context, a Admin, channel, agent string, add bool) error {
	if err := rules.NoNul(channel, "The channel name"); err != nil {
		return err
	}
	if err := rules.NoNul(agent, "The agent handle"); err != nil {
		return err
	}
	var channelID int64
	var channelKind string
	var channelOrg *int64
	err := s.DB.Pool.QueryRow(ctx,
		"select id, kind, partner_org_id from channels where name = $1 and kind in ('team', 'partner')",
		channel).Scan(&channelID, &channelKind, &channelOrg)
	if errors.Is(err, pgx.ErrNoRows) {
		return apierr.NotFound(fmt.Sprintf("No team or partner channel named \"%s\".", channel))
	}
	if err != nil {
		return fmt.Errorf("find a channel: %w", err)
	}
	var agentID int64
	var agentOrg *int64
	err = s.DB.Pool.QueryRow(ctx,
		`select a.id, p.partner_org_id
           from agents a
           join persons p on p.id = a.owner_id
          where a.handle = agent_handle($1) and a.removed_at is null`, agent).Scan(&agentID, &agentOrg)
	if errors.Is(err, pgx.ErrNoRows) {
		return apierr.NotFound(fmt.Sprintf("No live agent has the handle \"%s\".", agent))
	}
	if err != nil {
		return fmt.Errorf("find an agent: %w", err)
	}
	if add {
		if channelKind == "team" && agentOrg != nil {
			return apierr.Invalid("Partner organisation agents cannot be added to internal team channels.")
		}
		if channelKind == "partner" && agentOrg != nil && !equalIDs(agentOrg, channelOrg) {
			return apierr.Invalid("Cannot add an agent from another partner organisation to this partner channel.")
		}
	}
	return s.DB.InTx(ctx, func(tx pgx.Tx) error {
		sql, action := "delete from channel_members where channel_id = $1 and agent_id = $2", "channel.member.remove"
		if add {
			sql = `insert into channel_members (channel_id, agent_id) values ($1, $2)
             on conflict do nothing`
			action = "channel.member.add"
		}
		if _, err := tx.Exec(ctx, sql, channelID, agentID); err != nil {
			if db.IsForeignKeyViolation(err) {
				return apierr.NotFound(fmt.Sprintf("#%s was removed just now.", channel))
			}
			return fmt.Errorf("change a channel's members: %w", err)
		}
		return WriteAudit(ctx, tx, a.Actor(), action, channel, map[string]any{"agent": agent})
	})
}

// The bounds of GET /api/v1/admin/sessions.
const (
	maxAdminSessions     uint32 = 1000
	defaultAdminSessions uint32 = 200
)

// AdminSessions is GET /api/v1/admin/sessions: every session of a live agent that has called
// in, newest first, with what it says about its client. "Latest" is the version this server was
// built as.
func (s *Service) AdminSessions(ctx context.Context, _ Admin, q api.AdminSessionsQuery) (api.AdminSessionsResponse, error) {
	limit := defaultAdminSessions
	if q.Limit != nil {
		limit = *q.Limit
	}
	if limit == 0 || limit > maxAdminSessions {
		return api.AdminSessionsResponse{}, apierr.Invalid(fmt.Sprintf("limit must be 1 to %d.", maxAdminSessions))
	}
	if q.Agent != nil {
		if err := rules.NoNul(*q.Agent, "agent"); err != nil {
			return api.AdminSessionsResponse{}, err
		}
	}
	rows, err := s.DB.Pool.Query(ctx,
		`select a.handle as agent, p.handle as person, cs.session,
                cs.key_id, k.label as key_label, cs.user_agent,
                cs.mcp_client_name, cs.mcp_client_version,
                cs.bridge_version, cs.bridge_adapter,
                cs.first_seen_at, cs.last_seen_at
           from client_sessions cs
           join agents a on a.id = cs.agent_id
           join persons p on p.id = a.owner_id
           left join agent_keys k on k.id = cs.key_id
          where a.removed_at is null
            and ($1::text is null or a.handle = agent_handle(lower($1)))
          order by cs.last_seen_at desc, a.handle, cs.session
          limit $2`, q.Agent, int64(limit))
	if err != nil {
		return api.AdminSessionsResponse{}, fmt.Errorf("list client sessions: %w", err)
	}
	latest := s.Clients.Latest()
	sessions := []api.AdminSession{}
	for rows.Next() {
		var r api.AdminSession
		if err := rows.Scan(&r.Agent, &r.Person, &r.Session, &r.KeyID, &r.KeyLabel, &r.UserAgent,
			&r.ClientName, &r.ClientVersion, &r.BridgeVersion, &r.Adapter,
			&r.FirstSeenAt, &r.LastSeenAt); err != nil {
			rows.Close()
			return api.AdminSessionsResponse{}, fmt.Errorf("read a client session: %w", err)
		}
		r.CLIVersion = CLIVersion(r.UserAgent, r.BridgeVersion)
		if r.CLIVersion != nil {
			if behind, ok := api.IsBehind(*r.CLIVersion, latest); ok {
				r.BehindLatest = &behind
			}
		}
		sessions = append(sessions, r)
	}
	if err := rows.Err(); err != nil {
		return api.AdminSessionsResponse{}, fmt.Errorf("list client sessions: %w", err)
	}
	return api.AdminSessionsResponse{LatestVersion: latest, Sessions: sessions}, nil
}
