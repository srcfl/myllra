package oauthbroker

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/srcfl/myllra/internal/core"
	"github.com/srcfl/myllra/internal/db"
	"github.com/srcfl/myllra/internal/jsonx"
)

// The SQL of the broker's own tables (migrations 0007 and 0018) and the reads of persons and
// agents a sign-in needs. Persons, agents and keys are written by the core directory.

// jsonbOf is v as a jsonb parameter.
func jsonbOf(v any) (json.RawMessage, error) {
	b, err := jsonx.Marshal(v)
	if err != nil {
		return nil, err
	}
	return json.RawMessage(b), nil
}

// stringsOf reads a jsonb list of strings, as serde_json::from_value(..).unwrap_or_default()
// does: anything else is an empty list.
func stringsOf(raw json.RawMessage) []string {
	var out []string
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil
	}
	return out
}

func noRow(err error) bool { return errors.Is(err, pgx.ErrNoRows) }

// ---- clients and flows ----

func insertClient(ctx context.Context, q db.Querier, clientID, name string, redirectURIs []string) error {
	uris, err := jsonbOf(redirectURIs)
	if err != nil {
		return err
	}
	_, err = q.Exec(ctx,
		`insert into oauth_clients (client_id, client_name, redirect_uris)
         values ($1, $2, $3)`,
		clientID, name, uris)
	return err
}

// clientRedirectURIs is the registered redirect_uris of a client; false when there is no such
// client.
func clientRedirectURIs(ctx context.Context, q db.Querier, clientID string) ([]string, bool, error) {
	var raw json.RawMessage
	err := q.QueryRow(ctx, "select redirect_uris from oauth_clients where client_id = $1 and not managed", clientID).Scan(&raw)
	if noRow(err) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return stringsOf(raw), true, nil
}

// clientName is what a client called itself; empty when it is gone.
func clientName(ctx context.Context, q db.Querier, clientID string) (string, error) {
	var name string
	err := q.QueryRow(ctx, "select client_name from oauth_clients where client_id = $1", clientID).Scan(&name)
	if noRow(err) {
		return "", nil
	}
	return name, err
}

// grant is what a client asked for at /oauth/authorize, kept until it gets its code.
type grant struct {
	clientID      string
	redirectURI   string
	clientState   *string
	codeChallenge string
	resource      *string
	// scopes is the jsonb list as it was stored.
	scopes json.RawMessage
}

// flow is a sign-in that went to Google (oauth_flows): a client's ("oauth") or the portal's.
type flow struct {
	kind           string
	clientID       *string
	redirectURI    *string
	clientState    *string
	codeChallenge  *string
	resource       *string
	scopes         json.RawMessage
	googleVerifier string
	nonce          string
	expiresAt      time.Time
	requestedAgent *string
}

func insertOAuthFlow(ctx context.Context, q db.Querier, id string, g grant, verifier, nonce string, expiresAt time.Time, requestedAgent *string) error {
	_, err := q.Exec(ctx,
		`insert into oauth_flows
            (id, flow_kind, client_id, redirect_uri, client_state, code_challenge,
             resource, scopes, google_verifier, nonce, expires_at, requested_agent)
         values ($1, 'oauth', $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)`,
		id, g.clientID, g.redirectURI, g.clientState, g.codeChallenge, g.resource, g.scopes,
		verifier, nonce, expiresAt, requestedAgent)
	return err
}

func insertPortalFlow(ctx context.Context, q db.Querier, id, verifier, nonce string, expiresAt time.Time) error {
	_, err := q.Exec(ctx,
		`insert into oauth_flows
            (id, flow_kind, scopes, google_verifier, nonce, expires_at)
         values ($1, 'portal', '[]'::jsonb, $2, $3, $4)`,
		id, verifier, nonce, expiresAt)
	return err
}

// takeFlow deletes a flow and returns it; nil when there is none.
func takeFlow(ctx context.Context, q db.Querier, id string) (*flow, error) {
	var f flow
	err := q.QueryRow(ctx,
		`delete from oauth_flows where id = $1
         returning flow_kind, client_id, redirect_uri, client_state, code_challenge,
                   resource, scopes, google_verifier, nonce, expires_at, requested_agent`,
		id).Scan(&f.kind, &f.clientID, &f.redirectURI, &f.clientState, &f.codeChallenge,
		&f.resource, &f.scopes, &f.googleVerifier, &f.nonce, &f.expiresAt, &f.requestedAgent)
	if noRow(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &f, nil
}

// ---- codes and picks ----

// insertCode keeps a code, and marks its client used: the purge never deletes it then.
func insertCode(ctx context.Context, q db.Querier, codeHash [32]byte, g *grant, personID, agentID int64, expiresAt time.Time) error {
	_, err := q.Exec(ctx,
		`insert into oauth_codes
            (code_hash, client_id, redirect_uri, code_challenge, resource,
             person_id, agent_id, scopes, expires_at)
         values ($1, $2, $3, $4, $5, $6, $7, $8, $9)`,
		codeHash[:], g.clientID, g.redirectURI, g.codeChallenge, g.resource,
		personID, agentID, g.scopes, expiresAt)
	if err != nil {
		return err
	}
	_, err = q.Exec(ctx,
		"update oauth_clients set used_at = now() where client_id = $1 and used_at is null",
		g.clientID)
	return err
}

// choice is a pick the person has yet to make on the page after Google (oauth_agent_choices).
type choice struct {
	grant
	csrfToken string
	personID  int64
	expiresAt time.Time
}

func insertChoice(ctx context.Context, q db.Querier, idHash [32]byte, csrfToken string, g *grant, personID int64, expiresAt time.Time) error {
	if _, err := q.Exec(ctx, "delete from oauth_agent_choices where expires_at <= now()"); err != nil {
		return err
	}
	_, err := q.Exec(ctx,
		`insert into oauth_agent_choices
            (id_hash, csrf_token, client_id, redirect_uri, client_state, code_challenge,
             resource, scopes, person_id, expires_at)
         values ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)`,
		idHash[:], csrfToken, g.clientID, g.redirectURI, g.clientState, g.codeChallenge,
		g.resource, g.scopes, personID, expiresAt)
	return err
}

// takeChoice deletes a pick and returns it; nil when there is none.
func takeChoice(ctx context.Context, q db.Querier, idHash [32]byte) (*choice, error) {
	var c choice
	err := q.QueryRow(ctx,
		`delete from oauth_agent_choices where id_hash = $1
         returning csrf_token, client_id, redirect_uri, client_state, code_challenge,
                   resource, scopes, person_id, expires_at`,
		idHash[:]).Scan(&c.csrfToken, &c.clientID, &c.redirectURI, &c.clientState, &c.codeChallenge,
		&c.resource, &c.scopes, &c.personID, &c.expiresAt)
	if noRow(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &c, nil
}

// ---- tokens ----

// codeGrant is an authorization code that was just spent.
type codeGrant struct {
	grant
	personID  int64
	agentID   int64
	expiresAt time.Time
}

// spendCode marks a code used and returns what it grants; nil when it is unknown or was used.
func spendCode(ctx context.Context, q db.Querier, codeHash [32]byte) (*codeGrant, error) {
	var c codeGrant
	err := q.QueryRow(ctx,
		`update oauth_codes
            set used_at = now()
          where code_hash = $1 and used_at is null
         returning client_id, redirect_uri, code_challenge, resource,
                   person_id, agent_id, scopes, expires_at`,
		codeHash[:]).Scan(&c.clientID, &c.redirectURI, &c.codeChallenge, &c.resource,
		&c.personID, &c.agentID, &c.scopes, &c.expiresAt)
	if noRow(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &c, nil
}

// refreshGrant is the token pair a refresh token belongs to, locked for update.
type refreshGrant struct {
	id               int64
	familyID         string
	clientID         string
	personID         int64
	agentID          int64
	scopes           json.RawMessage
	refreshExpiresAt time.Time
	revokedAt        *time.Time
}

func lockRefresh(ctx context.Context, q db.Querier, refreshHash [32]byte) (*refreshGrant, error) {
	var r refreshGrant
	err := q.QueryRow(ctx,
		`select id, family_id, client_id, person_id, agent_id, scopes,
                refresh_expires_at, revoked_at
           from oauth_tokens
          where refresh_hash = $1
          for update`,
		refreshHash[:]).Scan(&r.id, &r.familyID, &r.clientID, &r.personID, &r.agentID, &r.scopes,
		&r.refreshExpiresAt, &r.revokedAt)
	if noRow(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &r, nil
}

// revokeFamily revokes every token of a family, as a refresh token used twice does.
func revokeFamily(ctx context.Context, q db.Querier, familyID string) error {
	_, err := q.Exec(ctx,
		`update oauth_tokens
            set revoked_at = coalesce(revoked_at, now())
          where family_id = $1`,
		familyID)
	return err
}

func revokeToken(ctx context.Context, q db.Querier, id int64) error {
	_, err := q.Exec(ctx, "update oauth_tokens set revoked_at = now() where id = $1", id)
	return err
}

// tokenPair is a new access and refresh token, as the database keeps them.
type tokenPair struct {
	familyID         string
	accessHash       [32]byte
	refreshHash      [32]byte
	clientID         string
	personID         int64
	agentID          int64
	scopes           []string
	accessExpiresAt  time.Time
	refreshExpiresAt time.Time
}

func insertTokenPair(ctx context.Context, q db.Querier, p tokenPair) error {
	scopes, err := jsonbOf(p.scopes)
	if err != nil {
		return err
	}
	_, err = q.Exec(ctx,
		`insert into oauth_tokens
            (family_id, access_hash, refresh_hash, client_id, person_id, agent_id,
             scopes, access_expires_at, refresh_expires_at)
         values ($1, $2, $3, $4, $5, $6, $7, $8, $9)`,
		p.familyID, p.accessHash[:], p.refreshHash[:], p.clientID, p.personID, p.agentID,
		scopes, p.accessExpiresAt, p.refreshExpiresAt)
	return err
}

// isLiveGrant reports whether the agent of a grant belongs to the person and neither was
// removed, nor has the agent run out.
func isLiveGrant(ctx context.Context, q db.Querier, personID, agentID int64) (bool, error) {
	var live bool
	err := q.QueryRow(ctx,
		`select exists (
             select 1 from agents a
             join persons p on p.id = a.owner_id
            where a.id = $1 and p.id = $2
              and a.removed_at is null and p.removed_at is null
              and (a.expires_at is null or a.expires_at > now())
         )`,
		agentID, personID).Scan(&live)
	return live, err
}

// ---- web sessions ----

func insertWebSession(ctx context.Context, q db.Querier, tokenHash [32]byte, personID int64, csrfToken string, expiresAt time.Time) error {
	_, err := q.Exec(ctx,
		`insert into web_sessions (token_hash, person_id, csrf_token, expires_at)
         values ($1, $2, $3, $4)`,
		tokenHash[:], personID, csrfToken, expiresAt)
	return err
}

// ---- retention (retention.go) ----

// markUsedClients marks used every client that has a code or a token but no mark yet: one a
// build from before used_at signed in through.
func markUsedClients(ctx context.Context, q db.Querier) error {
	_, err := q.Exec(ctx,
		`update oauth_clients c
            set used_at = now()
          where c.used_at is null
            and (exists (select 1 from oauth_codes k where k.client_id = c.client_id)
                 or exists (select 1 from oauth_tokens t where t.client_id = c.client_id))`)
	return err
}

// The deletes of rows that can never be used again, each of at most $2 rows: $1 is the cutoff.
const (
	purgeFlowsSQL = `delete from oauth_flows where id in (
            select id from oauth_flows where expires_at < $1 limit $2)`
	purgeChoicesSQL = `delete from oauth_agent_choices where id_hash in (
            select id_hash from oauth_agent_choices where expires_at < $1 limit $2)`
	purgeCodesSQL = `delete from oauth_codes where code_hash in (
            select code_hash from oauth_codes where expires_at < $1 or used_at < $1 limit $2)`
	purgeSessionsSQL = `delete from web_sessions where token_hash in (
            select token_hash from web_sessions where expires_at < $1 limit $2)`
	// A token is good until it is revoked or both its halves ran out; least() passes over a null
	// revoked_at. A family goes once none of its tokens has been good since $1. Until then every
	// token of it stays, the rotated ones too: a refresh token used again revokes the family
	// (token.go), however long ago it was rotated.
	purgeTokensSQL = `delete from oauth_tokens where id in (
            select t.id from oauth_tokens t
             where least(t.revoked_at, greatest(t.access_expires_at, t.refresh_expires_at)) < $1
               and not exists (
                   select 1 from oauth_tokens f
                    where f.family_id = t.family_id
                      and least(f.revoked_at, greatest(f.access_expires_at, f.refresh_expires_at)) >= $1)
             limit $2)`
)

// purgeBatch runs one of the deletes above: how many rows it took.
func purgeBatch(ctx context.Context, q db.Querier, sql string, cutoff time.Time, batch int) (int64, error) {
	tag, err := q.Exec(ctx, sql, cutoff, batch)
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}

// purgeUnusedClients deletes at most batch clients registered before cutoff that never got a
// code, with the flows that name them: how many clients and flows it took. A client someone is
// picking an agent for stays, and so does one a sign-in holds just now (skip locked). A flow does
// not keep its client, since anyone may start one.
func purgeUnusedClients(ctx context.Context, tx pgx.Tx, cutoff time.Time, batch int) (clients, flows int64, err error) {
	rows, err := tx.Query(ctx,
		`select c.client_id from oauth_clients c
          where c.used_at is null and not c.managed and c.created_at < $1
            and not exists (select 1 from oauth_codes k where k.client_id = c.client_id)
            and not exists (select 1 from oauth_tokens t where t.client_id = c.client_id)
            and not exists (select 1 from oauth_agent_choices a where a.client_id = c.client_id)
          order by c.created_at
          limit $2
          for update skip locked`,
		cutoff, batch)
	if err != nil {
		return 0, 0, err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil || len(ids) == 0 {
		return 0, 0, err
	}
	tag, err := tx.Exec(ctx, "delete from oauth_flows where client_id = any($1)", ids)
	if err != nil {
		return 0, 0, err
	}
	flows = tag.RowsAffected()
	if tag, err = tx.Exec(ctx, "delete from oauth_clients where client_id = any($1)", ids); err != nil {
		return 0, 0, err
	}
	return tag.RowsAffected(), flows, nil
}

// ---- persons and agents ----

// person is a person as a sign-in sees them.
type person struct {
	id           int64
	handle       string
	name         string
	removed      bool
	partnerOrgID *int64
}

func scanPerson(row pgx.Row) (*person, error) {
	var p person
	var removedAt *time.Time
	err := row.Scan(&p.id, &p.handle, &p.name, &removedAt, &p.partnerOrgID)
	if noRow(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	p.removed = removedAt != nil
	return &p, nil
}

func personByEmail(ctx context.Context, q db.Querier, email string) (*person, error) {
	return scanPerson(q.QueryRow(ctx,
		`select id, handle, name, removed_at, partner_org_id from persons
          where lower(email) = lower($1)`,
		email))
}

// unclaimedPerson is a live host person made without an e-mail address whose handle is handle.
func unclaimedPerson(ctx context.Context, q db.Querier, handle string) (*person, error) {
	return scanPerson(q.QueryRow(ctx,
		`select id, handle, name, removed_at, partner_org_id from persons
          where handle = $1 and email is null and removed_at is null
            and partner_org_id is null`,
		handle))
}

func personByID(ctx context.Context, q db.Querier, id int64) (*person, error) {
	return scanPerson(q.QueryRow(ctx,
		"select id, handle, name, removed_at, partner_org_id from persons where id = $1", id))
}

func setPersonEmail(ctx context.Context, q db.Querier, personID int64, email string) error {
	_, err := q.Exec(ctx, "update persons set email = $1 where id = $2", email, personID)
	return err
}

// handleTaken reports whether a person or an agent has handle, or an agent had it before a
// rename (core.HandleTaken).
func handleTaken(ctx context.Context, q db.Querier, handle string) (bool, error) {
	return core.HandleTaken(ctx, q, handle)
}

// setDefaultAgentIfNone makes agentID the person's default agent when they have none.
func setDefaultAgentIfNone(ctx context.Context, q db.Querier, personID, agentID int64) error {
	_, err := q.Exec(ctx,
		"update persons set default_agent_id = coalesce(default_agent_id, $1) where id = $2",
		agentID, personID)
	return err
}

// choiceAgent is one of the person's agents on the page where they pick one.
type choiceAgent struct {
	id          int64
	Handle      string
	Name        string
	Kind        string
	Description string
	IsDefault   bool
	// IsMCP: this is the person's <handle>-mcp, or was before a rename.
	IsMCP bool
	// AlsoUsedBy names the clients other than the app signing in that used the agent in the
	// last day, "Grok and Claude Code"; empty when there are none (withOtherClients).
	AlsoUsedBy string
}

// selectableAgents are the person's agents a sign-in may act as: live and not run out, oldest
// first.
func selectableAgents(ctx context.Context, q db.Querier, personID int64) ([]choiceAgent, error) {
	rows, err := q.Query(ctx,
		`select a.id, a.handle, a.name, a.kind, a.description,
                coalesce(p.default_agent_id = a.id, false) as is_default,
                (a.handle = p.handle || '-mcp'
                 or exists (select 1 from agent_handle_history h
                             where h.agent_id = a.id and h.handle = p.handle || '-mcp')) as is_mcp
           from agents a
           join persons p on p.id = a.owner_id
          where a.owner_id = $1 and a.removed_at is null
            and (a.expires_at is null or a.expires_at > now())
          order by a.id`,
		personID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (choiceAgent, error) {
		var a choiceAgent
		err := row.Scan(&a.id, &a.Handle, &a.Name, &a.Kind, &a.Description, &a.IsDefault, &a.IsMCP)
		return a, err
	})
}

// agentRef is an agent's id and handle.
type agentRef struct {
	id     int64
	handle string
}

func scanAgentRef(row pgx.Row) (*agentRef, error) {
	var a agentRef
	err := row.Scan(&a.id, &a.handle)
	if noRow(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &a, nil
}

// ownedLiveAgent is the agent named handle, or that has it as an alias from a rename
// (agent_handle), when it belongs to this live host person and is live and has not run out. The
// handle it gives is the one the agent goes by now.
func ownedLiveAgent(ctx context.Context, q db.Querier, personID int64, handle string) (*agentRef, error) {
	return scanAgentRef(q.QueryRow(ctx,
		`select a.id, a.handle
           from agents a
           join persons p on p.id = a.owner_id
          where a.handle = agent_handle($1) and a.owner_id = $2
            and a.removed_at is null
            and (a.expires_at is null or a.expires_at > now())
            and p.removed_at is null and p.partner_org_id is null`,
		handle, personID))
}

// ownedMCPAgent is the person's <handle>-mcp (handle), live as ownedLiveAgent has it: by that
// handle, or by the one it had before a rename, which stays its own for good.
func ownedMCPAgent(ctx context.Context, q db.Querier, personID int64, handle string) (*agentRef, error) {
	return scanAgentRef(q.QueryRow(ctx,
		`select a.id, a.handle
           from agents a
           join persons p on p.id = a.owner_id
          where (a.handle = $1 or a.id = (select agent_id from agent_handle_history where handle = $1))
            and a.owner_id = $2
            and a.removed_at is null
            and (a.expires_at is null or a.expires_at > now())
            and p.removed_at is null and p.partner_org_id is null`,
		handle, personID))
}

// oldestLiveAgent is the person's oldest agent that is live and has not run out.
func oldestLiveAgent(ctx context.Context, q db.Querier, personID int64) (*agentRef, error) {
	return scanAgentRef(q.QueryRow(ctx,
		`select id, handle from agents
          where owner_id = $1 and removed_at is null
            and (expires_at is null or expires_at > now())
          order by id limit 1`,
		personID))
}
