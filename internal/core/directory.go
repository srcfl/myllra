package core

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/apierr"
	"github.com/srcfl/myllra/internal/db"
	"github.com/srcfl/myllra/internal/rules"
	"github.com/srcfl/myllra/internal/tokens"
)

// The agent directory: the one place that writes persons, agents and keys and removes agents.
// Five entry points used to write that SQL each (the admin API, the owner API, the portal,
// Google sign-in and external OAuth), and the copies had begun to drift. Each entry point still
// makes its own checks, says its own texts and writes its own audit entry; the directory does
// the writes and keeps what they all share:
//
//   - persons and agents share one namespace of handles, live or removed, checked and taken
//     under db.HandlesLock, so "@name" in a message means one thing; a handle an agent gave up
//     in a rename (agent_handle_history) stays in it for good;
//   - a person comes with their own channel, own-<handle>;
//   - a key is shown once and the database keeps its SHA-256;
//   - an agent that goes takes its keys and its open claims with it, and leaves its person a
//     default when it was theirs.
//
// Every function here runs inside the caller's transaction, so a refusal the caller makes after
// it leaves nothing behind.

// handleTakenSQL is true when a person or an agent, live or removed, has the handle $1, or an
// agent had it before a rename.
const handleTakenSQL = `select exists (select 1 from persons where handle = $1)
             or exists (select 1 from agents where handle = $1)
             or exists (select 1 from agent_handle_history where handle = $1)`

// HandleTaken reports whether a person or an agent, live or removed, has handle, or an agent
// had it before a rename. The answer
// holds until the transaction ends only while it holds db.HandlesLock: take it first
// (ClaimHandle does both), as Google sign-in does while it picks a free handle.
func HandleTaken(ctx context.Context, q db.Querier, handle string) (bool, error) {
	var taken bool
	if err := q.QueryRow(ctx, handleTakenSQL, handle).Scan(&taken); err != nil {
		return false, fmt.Errorf("check whether a handle is taken: %w", err)
	}
	return taken, nil
}

// ClaimHandle takes db.HandlesLock inside tx and is 409 conflict with the message taken when a
// person or an agent, live or removed, has handle, or an agent had it (HandleTaken). The lock is held until tx ends, and taking
// it again in the same transaction is free.
func ClaimHandle(ctx context.Context, tx db.Querier, handle, taken string) error {
	if err := db.XactLock(ctx, tx, db.HandlesLock); err != nil {
		return fmt.Errorf("take the handles lock: %w", err)
	}
	isTaken, err := HandleTaken(ctx, tx, handle)
	if err != nil {
		return err
	}
	if isTaken {
		return apierr.Conflict(taken)
	}
	return nil
}

// NewPerson is a person to create.
type NewPerson struct {
	Handle       string
	Name         string
	Email        *string
	PartnerOrgID *int64
}

// CreatePerson writes a person and their own channel inside tx, under HandlesLock. A taken
// handle is 409 conflict with the caller's message (taken). Since the handle was free under the
// lock, a unique violation from the insert means the e-mail address belongs to someone else: it
// is returned wrapped, for the caller to word (db.IsUniqueViolation).
func CreatePerson(ctx context.Context, tx db.Querier, p NewPerson, taken string) (personID int64, err error) {
	if err := ClaimHandle(ctx, tx, p.Handle, taken); err != nil {
		return 0, err
	}
	err = tx.QueryRow(ctx,
		"insert into persons (handle, name, email, partner_org_id) values ($1, $2, $3, $4) returning id",
		p.Handle, p.Name, p.Email, p.PartnerOrgID).Scan(&personID)
	if err != nil {
		return 0, fmt.Errorf("insert a person: %w", err)
	}
	if _, err := tx.Exec(ctx, "insert into channels (name, kind, owner_id) values ($1, 'own', $2)",
		"own-"+p.Handle, personID); err != nil {
		return 0, fmt.Errorf("insert a person's own channel: %w", err)
	}
	return personID, nil
}

// NewAgent is an agent to create.
type NewAgent struct {
	Handle      string
	Name        string
	Kind        string
	Description string
	OwnerID     int64
	Scopes      []string
	ExpiresAt   *time.Time
	// MakeDefault makes it its owner's default agent.
	MakeDefault bool
	// DefaultIfNone makes it its owner's default only when they have none yet, as the portal
	// and Google sign-in do for an agent they were not asked to make the default.
	DefaultIfNone bool
}

// CreateAgent writes an agent inside tx, under HandlesLock. A taken handle is 409 conflict with
// the caller's message (taken).
func CreateAgent(ctx context.Context, tx db.Querier, a NewAgent, taken string) (agentID int64, err error) {
	if err := ClaimHandle(ctx, tx, a.Handle, taken); err != nil {
		return 0, err
	}
	scopes := a.Scopes
	if scopes == nil {
		// pgx writes a nil slice as null, and an agent with no scopes holds an empty array.
		scopes = []string{}
	}
	err = tx.QueryRow(ctx,
		`insert into agents (handle, name, kind, description, owner_id, scopes, expires_at)
         values ($1, $2, $3, $4, $5, $6, $7)
         returning id`,
		a.Handle, a.Name, a.Kind, a.Description, a.OwnerID, scopes, a.ExpiresAt).Scan(&agentID)
	if db.IsUniqueViolation(err) {
		return 0, apierr.Conflict(taken)
	}
	if err != nil {
		return 0, fmt.Errorf("insert an agent: %w", err)
	}
	switch {
	case a.MakeDefault:
		_, err = tx.Exec(ctx, "update persons set default_agent_id = $1 where id = $2", agentID, a.OwnerID)
	case a.DefaultIfNone:
		_, err = tx.Exec(ctx,
			"update persons set default_agent_id = coalesce(default_agent_id, $1) where id = $2",
			agentID, a.OwnerID)
	}
	if err != nil {
		return 0, fmt.Errorf("make an agent its person's default: %w", err)
	}
	return agentID, nil
}

// NewKey is a key to mint.
type NewKey struct {
	AgentID   int64
	Label     string
	ExpiresAt *time.Time
}

// keyColumns are what a KeyInfo is read from, in scanKeyInfo's order.
const keyColumns = "id, prefix, label, created_at, last_used_at, revoked_at, expires_at"

// scanKeyInfo reads keyColumns into a KeyInfo of agent.
func scanKeyInfo(row pgx.Row, agent string) (api.KeyInfo, error) {
	k := api.KeyInfo{Agent: agent}
	err := row.Scan(&k.ID, &k.Prefix, &k.Label, &k.CreatedAt, &k.LastUsedAt, &k.RevokedAt, &k.ExpiresAt)
	return k, err
}

// agentKeys lists every key of an agent, revoked ones too, oldest first. No secret.
func agentKeys(ctx context.Context, q db.Querier, agentID int64, handle string) ([]api.KeyInfo, error) {
	rows, err := q.Query(ctx, "select "+keyColumns+"\n           from agent_keys where agent_id = $1 order by id", agentID)
	if err != nil {
		return nil, fmt.Errorf("list an agent's keys: %w", err)
	}
	keys := []api.KeyInfo{}
	for rows.Next() {
		k, err := scanKeyInfo(rows, handle)
		if err != nil {
			rows.Close()
			return nil, fmt.Errorf("read an agent's key: %w", err)
		}
		keys = append(keys, k)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list an agent's keys: %w", err)
	}
	return keys, nil
}

// MintKey writes a new key for an agent inside tx and returns it once; the database keeps its
// hash. The KeyInfo names the agent by its handle.
func MintKey(ctx context.Context, tx db.Querier, k NewKey) (api.KeyInfo, tokens.Secret, error) {
	key, err := tokens.NewAgentKey()
	if err != nil {
		return api.KeyInfo{}, tokens.Secret{}, fmt.Errorf("the OS random source failed: %w", err)
	}
	var agent string
	row := tx.QueryRow(ctx,
		`insert into agent_keys (agent_id, hash, prefix, label, expires_at)
         values ($1, $2, $3, $4, $5)
         returning `+keyColumns+`, (select handle from agents where id = $1)`,
		k.AgentID, key.Hash[:], key.Prefix(), k.Label, k.ExpiresAt)
	info := api.KeyInfo{}
	err = row.Scan(&info.ID, &info.Prefix, &info.Label, &info.CreatedAt, &info.LastUsedAt,
		&info.RevokedAt, &info.ExpiresAt, &agent)
	if err != nil {
		return api.KeyInfo{}, tokens.Secret{}, fmt.Errorf("insert an agent key: %w", err)
	}
	info.Agent = agent
	return info, key, nil
}

// Removal says what RemoveAgent revokes beyond the agent's keys. The portal revokes the agent's
// OAuth tokens and the admin API does not; both stay as they are until a decision changes it.
type Removal struct {
	RevokeOAuthTokens bool
}

// ErrAgentNotLive is RemoveAgent's answer for an agent that was removed already, as when two
// removals race. Each entry point answers it with its own 404.
var ErrAgentNotLive = errors.New("the agent is not live")

// RemoveAgent marks a live agent removed inside tx: its keys revoked, its open claims let go
// (an answered claim keeps its answer), the next agent made default when it was the default.
// Returns the owner's id, or ErrAgentNotLive.
func RemoveAgent(ctx context.Context, tx db.Querier, agentID int64, r Removal) (ownerID int64, err error) {
	err = tx.QueryRow(ctx,
		`update agents set removed_at = now()
          where id = $1 and removed_at is null
         returning owner_id`, agentID).Scan(&ownerID)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, ErrAgentNotLive
	}
	if err != nil {
		return 0, fmt.Errorf("mark an agent removed: %w", err)
	}
	if _, err := tx.Exec(ctx,
		`update persons
            set default_agent_id = (
                select a.id from agents a
                 where a.owner_id = $1 and a.removed_at is null
                 order by a.id asc limit 1
            )
          where id = $1 and default_agent_id = $2`, ownerID, agentID); err != nil {
		return 0, fmt.Errorf("give a person a new default agent: %w", err)
	}
	if _, err := tx.Exec(ctx,
		"update agent_keys set revoked_at = now() where agent_id = $1 and revoked_at is null",
		agentID); err != nil {
		return 0, fmt.Errorf("revoke a removed agent's keys: %w", err)
	}
	if r.RevokeOAuthTokens {
		if _, err := tx.Exec(ctx,
			`update oauth_tokens set revoked_at = coalesce(revoked_at, now())
          where agent_id = $1 and revoked_at is null`, agentID); err != nil {
			return 0, fmt.Errorf("revoke a removed agent's OAuth tokens: %w", err)
		}
	}
	// An answered claim keeps its answer: the ask waits for a person, not for this agent.
	if _, err := tx.Exec(ctx,
		"delete from claims where agent_id = $1 and done_at is null and answered_at is null",
		agentID); err != nil {
		return 0, fmt.Errorf("let go of a removed agent's claims: %w", err)
	}
	return ownerID, nil
}

// The SQL AgentInfoByID reads an agent with. It renders one agent exactly as people.go's person
// list renders each of a person's agents (ops/people.rs persons, with only its owner): an
// expired agent is still there, is_default is the owner's default_agent_id, and the sessions
// are those seen in the last 24 hours or with a live status, newest first, each with its skills
// by name (when seen), unanswered_since when its webhook woke it for an ask it has not answered,
// and its status.
const (
	agentInfoSQL = `select a.handle, a.name, a.kind, a.description,
                coalesce(p.default_agent_id = a.id, false) as is_default,
                p.handle as owner, a.last_seen_at, a.scopes, a.expires_at
           from agents a join persons p on p.id = a.owner_id
          where a.id = $1 and a.removed_at is null and p.removed_at is null`
	agentSessionsSQL = `select c.session, c.last_seen_at, c.seen,
                case when ` + UnansweredSQL + ` then w.woke_at end as unanswered_since,
                st.text, st.since, st.expires_at
           from ` + recentSessionsSQL + ` c
           left join webhooks w on w.agent_id = c.agent_id and w.session = c.session` +
		sessionStatusJoinSQL + `
          order by c.last_seen_at desc, c.session`
	agentSkillsSQL = `select session, name, about from skills
          where agent_id = $1 order by name`
)

// AgentInfoByID renders one live agent of a live person. An agent that is not there is an
// error the caller did not expect, and so a 500.
func AgentInfoByID(ctx context.Context, q db.Querier, agentID int64) (api.AgentInfo, error) {
	a := api.AgentInfo{Sessions: []api.SessionInfo{}}
	err := q.QueryRow(ctx, agentInfoSQL, agentID).Scan(&a.Handle, &a.Name, &a.Kind, &a.Description,
		&a.IsDefault, &a.Owner, &a.LastSeenAt, &a.Scopes, &a.ExpiresAt)
	if err != nil {
		return api.AgentInfo{}, fmt.Errorf("read agent %d: %w", agentID, err)
	}
	if a.Scopes == nil {
		a.Scopes = []string{}
	}

	type sessionSkill struct {
		session string
		skill   api.Skill
	}
	var skills []sessionSkill
	rows, err := q.Query(ctx, agentSkillsSQL, agentID)
	if err != nil {
		return api.AgentInfo{}, fmt.Errorf("read an agent's skills: %w", err)
	}
	for rows.Next() {
		var s sessionSkill
		if err := rows.Scan(&s.session, &s.skill.Name, &s.skill.About); err != nil {
			rows.Close()
			return api.AgentInfo{}, fmt.Errorf("read an agent's skill: %w", err)
		}
		skills = append(skills, s)
	}
	if err := rows.Err(); err != nil {
		return api.AgentInfo{}, fmt.Errorf("read an agent's skills: %w", err)
	}

	rows, err = q.Query(ctx, agentSessionsSQL, []int64{agentID})
	if err != nil {
		return api.AgentInfo{}, fmt.Errorf("read an agent's sessions: %w", err)
	}
	for rows.Next() {
		s := api.SessionInfo{Skills: []api.Skill{}}
		var seen bool
		var statusText *string
		var statusSince, statusExpires *time.Time
		if err := rows.Scan(&s.Session, &s.LastSeenAt, &seen, &s.UnansweredSince,
			&statusText, &statusSince, &statusExpires); err != nil {
			rows.Close()
			return api.AgentInfo{}, fmt.Errorf("read an agent's session: %w", err)
		}
		s.Status = statusOf(statusText, statusSince, statusExpires)
		for _, k := range skills {
			if seen && k.session == s.Session {
				s.Skills = append(s.Skills, k.skill)
			}
		}
		a.Sessions = append(a.Sessions, s)
	}
	if err := rows.Err(); err != nil {
		return api.AgentInfo{}, fmt.Errorf("read an agent's sessions: %w", err)
	}
	aliases, err := liveAliases(ctx, q, []int64{agentID})
	if err != nil {
		return api.AgentInfo{}, err
	}
	a.Aliases = aliases[agentID]
	return a, nil
}

// liveAliasesSQL is the handles these agents gave up in a rename that still name them, newest
// first.
const liveAliasesSQL = `select agent_id, handle, alias_until from agent_handle_history
          where agent_id = any($1) and alias_until > now()
          order by renamed_at desc, handle`

// liveAliases gives each of these agents' aliases that still name it, newest first; an agent
// with none is not in the map.
func liveAliases(ctx context.Context, q db.Querier, agentIDs []int64) (map[int64][]api.AgentAlias, error) {
	rows, err := q.Query(ctx, liveAliasesSQL, agentIDs)
	if err != nil {
		return nil, fmt.Errorf("read agents' aliases: %w", err)
	}
	out := map[int64][]api.AgentAlias{}
	for rows.Next() {
		var id int64
		var alias api.AgentAlias
		if err := rows.Scan(&id, &alias.Handle, &alias.Until); err != nil {
			rows.Close()
			return nil, fmt.Errorf("read an agent's alias: %w", err)
		}
		alias.Until = alias.Until.UTC()
		out[id] = append(out[id], alias)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read agents' aliases: %w", err)
	}
	return out, nil
}

// AgentFields are the words a person types to make an agent for themselves in a form, trimmed
// and checked.
type AgentFields struct {
	Handle      string
	Name        string
	Kind        string
	Description string
}

// CleanAgentFields checks what a person typed into an agent form (the portal's, and the
// sign-in page's "create a new agent") with the one set of rules: a handle that fits, a name (the
// handle when left empty) and a kind and description within bounds, the description free of
// anything that looks like a secret. The error is the 400 for the first that fails.
func CleanAgentFields(handle, name, kind, description string) (AgentFields, error) {
	f := AgentFields{
		Handle:      strings.TrimSpace(handle),
		Name:        strings.TrimSpace(name),
		Kind:        strings.TrimSpace(kind),
		Description: strings.TrimSpace(description),
	}
	if err := rules.Handle(f.Handle, "agent's handle"); err != nil {
		return f, err
	}
	if f.Name == "" {
		f.Name = f.Handle
	}
	if err := rules.BoundedText(f.Name, rules.MaxNameChars, "name", true); err != nil {
		return f, err
	}
	if err := rules.BoundedText(f.Kind, rules.MaxKindChars, "kind", false); err != nil {
		return f, err
	}
	if err := rules.BoundedText(f.Description, rules.MaxDescriptionChars, "description", false); err != nil {
		return f, err
	}
	if err := RefuseSecrets(f.Description); err != nil {
		return f, err
	}
	return f, nil
}
