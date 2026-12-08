package portal

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/srcfl/myllra/internal/db"
)

// The portal's reads, and the two changes it makes itself (an agent's description, the default
// agent). Agents and keys are made and removed by the core directory.

// agentRow is one of the person's agents on the dashboard, removed ones too.
type agentRow struct {
	id          int64
	handle      string
	name        string
	kind        string
	description string
	isDefault   bool
	scopes      []string
	lastSeenAt  *time.Time
	removedAt   *time.Time
}

// agentsOf lists a person's agents, the live ones first. is_default is null for a person without
// a default agent, which the Rust build fails on (500) when it has any agent left; it is read
// into a bool all the same, so the Go build fails alike.
func agentsOf(ctx context.Context, q db.Querier, personID int64) ([]agentRow, error) {
	rows, err := q.Query(ctx,
		`select a.id, a.handle, a.name, a.kind, a.description,
                (p.default_agent_id = a.id) as is_default,
                a.scopes, a.last_seen_at, a.removed_at
           from agents a
           join persons p on p.id = a.owner_id
          where a.owner_id = $1
          order by a.removed_at nulls first, a.id`,
		personID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (agentRow, error) {
		var a agentRow
		err := row.Scan(&a.id, &a.handle, &a.name, &a.kind, &a.description, &a.isDefault,
			&a.scopes, &a.lastSeenAt, &a.removedAt)
		return a, err
	})
}

// keyRow is one key of an agent on the dashboard.
type keyRow struct {
	agentID    int64
	prefix     string
	label      string
	createdAt  time.Time
	lastUsedAt *time.Time
	revokedAt  *time.Time
	expiresAt  *time.Time
}

// keysOf lists the keys of agents, oldest first.
func keysOf(ctx context.Context, q db.Querier, agentIDs []int64) ([]keyRow, error) {
	if len(agentIDs) == 0 {
		return nil, nil
	}
	rows, err := q.Query(ctx,
		`select agent_id, prefix, label, created_at, last_used_at, revoked_at, expires_at
           from agent_keys
          where agent_id = any($1)
          order by id`,
		agentIDs)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (keyRow, error) {
		var k keyRow
		err := row.Scan(&k.agentID, &k.prefix, &k.label, &k.createdAt, &k.lastUsedAt, &k.revokedAt, &k.expiresAt)
		return k, err
	})
}

// liveAgentID is the id of the person's live agent named handle; false when there is none.
// forUpdate locks its row.
func liveAgentID(ctx context.Context, q db.Querier, personID int64, handle string, forUpdate bool) (int64, bool, error) {
	sql := `select id from agents
          where handle = $1 and owner_id = $2 and removed_at is null`
	if forUpdate {
		sql += " for update"
	}
	var id int64
	err := q.QueryRow(ctx, sql, handle, personID).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, false, nil
	}
	return id, err == nil, err
}

// setDescription changes the description of the person's live agent named handle; false when
// there is none.
func setDescription(ctx context.Context, q db.Querier, personID int64, handle, description string) (bool, error) {
	var id int64
	err := q.QueryRow(ctx,
		`update agents set description = $1
          where handle = $2 and owner_id = $3 and removed_at is null
         returning id`,
		description, handle, personID).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

func setDefaultAgent(ctx context.Context, q db.Querier, personID, agentID int64) error {
	_, err := q.Exec(ctx, "update persons set default_agent_id = $1 where id = $2", agentID, personID)
	return err
}

// setDefaultAgentIfNone makes agentID the person's default agent when they have none.
func setDefaultAgentIfNone(ctx context.Context, q db.Querier, personID, agentID int64) error {
	_, err := q.Exec(ctx,
		"update persons set default_agent_id = coalesce(default_agent_id, $1) where id = $2",
		agentID, personID)
	return err
}
