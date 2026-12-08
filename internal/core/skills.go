package core

// Skills (ops/skills.rs): what a session can do where it runs, such as a printer at hand or a
// strong machine for tests. Not roles; any agent can do any work. who shows each session's
// skills while the session is seen, and who --skill finds the sessions that have one.

import (
	"context"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/apierr"
	"github.com/srcfl/myllra/internal/db"
	"github.com/srcfl/myllra/internal/rules"
)

// SkillsOfSession lists the skills of one session of one agent, by name.
func SkillsOfSession(ctx context.Context, q db.Querier, agentID int64, session string) ([]api.Skill, error) {
	skills, err := selectAll(ctx, q, func(row pgx.CollectableRow) (api.Skill, error) {
		var k api.Skill
		err := row.Scan(&k.Name, &k.About)
		return k, err
	}, "select name, about from skills where agent_id = $1 and session = $2 order by name", agentID, session)
	if err != nil {
		return nil, fmt.Errorf("list skills: %w", err)
	}
	return skills, nil
}

// SetSkill is PUT /api/v1/me/skills/{name}: c's session has this skill, with this text. Setting
// it again changes the text.
func (s *Service) SetSkill(ctx context.Context, c *Caller, name string, req api.SetSkillRequest) (api.SkillsResponse, error) {
	if err := c.RequireScope("write"); err != nil {
		return api.SkillsResponse{}, err
	}
	if err := rules.SkillName(name); err != nil {
		return api.SkillsResponse{}, err
	}
	about := strings.TrimSpace(req.About)
	if err := rules.BoundedText(about, rules.MaxSkillAboutChars, "about", false); err != nil {
		return api.SkillsResponse{}, err
	}
	if err := RefuseSecrets(about); err != nil {
		return api.SkillsResponse{}, err
	}
	err := s.DB.InTx(ctx, func(tx pgx.Tx) error {
		if err := db.XactLock2(ctx, tx, db.SkillsLockNamespace, c.AgentID); err != nil {
			return fmt.Errorf("lock skills: %w", err)
		}
		var others int64
		if err := tx.QueryRow(ctx, "select count(*) from skills where agent_id = $1 and session = $2 and name <> $3",
			c.AgentID, c.Session, name).Scan(&others); err != nil {
			return fmt.Errorf("count skills: %w", err)
		}
		if others >= rules.MaxSkillsPerSession {
			return apierr.Conflict(fmt.Sprintf("A session has at most %d skills; remove one first.", rules.MaxSkillsPerSession))
		}
		if _, err := tx.Exec(ctx, `insert into skills (agent_id, session, name, about) values ($1, $2, $3, $4)
         on conflict (agent_id, session, name)
         do update set about = excluded.about, updated_at = now()`, c.AgentID, c.Session, name, about); err != nil {
			return fmt.Errorf("set skill: %w", err)
		}
		return nil
	})
	if err != nil {
		return api.SkillsResponse{}, err
	}
	// who lists the sessions it has seen. One that never waited is seen from now, and its cursor
	// starts here, as it would with wait.
	if _, err := CursorOf(ctx, s.DB.Pool, c.AgentID, c.Session); err != nil {
		return api.SkillsResponse{}, err
	}
	return s.sessionSkills(ctx, c)
}

// RemoveSkill is DELETE /api/v1/me/skills/{name}: c's session no longer has this skill.
func (s *Service) RemoveSkill(ctx context.Context, c *Caller, name string) (api.SkillsResponse, error) {
	if err := c.RequireScope("write"); err != nil {
		return api.SkillsResponse{}, err
	}
	if err := rules.NoNul(name, "The skill name"); err != nil {
		return api.SkillsResponse{}, err
	}
	gone, err := s.DB.Pool.Exec(ctx, "delete from skills where agent_id = $1 and session = $2 and name = $3",
		c.AgentID, c.Session, name)
	if err != nil {
		return api.SkillsResponse{}, fmt.Errorf("remove skill: %w", err)
	}
	if gone.RowsAffected() == 0 {
		return api.SkillsResponse{}, apierr.NotFound(fmt.Sprintf("The session \"%s\" has no skill \"%s\".", c.Session, name))
	}
	return s.sessionSkills(ctx, c)
}

// sessionSkills is the answer to a change: c's session and its skills as they now stand.
func (s *Service) sessionSkills(ctx context.Context, c *Caller) (api.SkillsResponse, error) {
	skills, err := SkillsOfSession(ctx, s.DB.Pool, c.AgentID, c.Session)
	if err != nil {
		return api.SkillsResponse{}, err
	}
	return api.SkillsResponse{Agent: c.Handle, Session: c.Session, Skills: skills}, nil
}
