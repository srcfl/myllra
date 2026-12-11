package core

// What a session says it is doing right now (SPEC.md, "Status"), like Discord's "Playing …"
// line: "in the FTW worktree on the energy-plan import". It belongs to a session, not an agent,
// for the reason a skill does: one agent may run in two worktrees at once.
//
// A status is presence, not an action. Setting one writes no audit entry, makes no cursor and
// stamps no session as seen, so nothing that decides delivery, routing, @skill mentions or
// webhooks moves. who lists a session that has a live status even when it was not seen in the
// last day (recentSessionsSQL), and each read checks expires_at itself, so a status that ran out
// shows nowhere whether or not its row is still there.

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/apierr"
	"github.com/srcfl/myllra/internal/db"
)

const (
	// recentSessionsSQL is every session of the agents $1 that who lists, with when it was seen:
	// those whose cursor was seen in the last day (seen), and those with a live status, which
	// show as seen when they last set it. A skill shows only on a seen session, as only those
	// are reached by @skill. It is a table: put it after from, with an alias.
	recentSessionsSQL = `(select c.agent_id, c.session, c.last_seen_at, true as seen
           from cursors c
          where c.agent_id = any($1) and c.last_seen_at > now() - interval '24 hours'
         union all
         select st.agent_id, st.session, st.updated_at, false
           from session_statuses st
          where st.agent_id = any($1) and st.expires_at > now()
            and not exists (select 1 from cursors c
                             where c.agent_id = st.agent_id and c.session = st.session
                               and c.last_seen_at > now() - interval '24 hours'))`

	// sessionStatusJoinSQL joins each listed session c to its live status st, if it has one.
	sessionStatusJoinSQL = `
           left join session_statuses st on st.agent_id = c.agent_id and st.session = c.session
                                         and st.expires_at > now()`

	// setStatusSQL sets the status of session $2 of agent $1 to $3 for $4 seconds. The same text
	// keeps its since; another starts anew. Only a live row can be in the way: setStatus clears
	// the agent's statuses that ran out first.
	setStatusSQL = `insert into session_statuses (agent_id, session, text, expires_at)
         values ($1, $2, $3, now() + make_interval(secs => $4))
         on conflict (agent_id, session) do update
            set since = case when session_statuses.text = excluded.text
                             then session_statuses.since else now() end,
                text = excluded.text, updated_at = now(), expires_at = excluded.expires_at
         returning text, since, expires_at`
	clearRanOutStatusesSQL = "delete from session_statuses where agent_id = $1 and expires_at <= now()"
	statusOfSessionSQL     = `select text, since, expires_at from session_statuses
          where agent_id = $1 and session = $2 and expires_at > now()`
	// clearStatusSQL takes the session's status away, and says whether it was still live.
	clearStatusSQL = `delete from session_statuses where agent_id = $1 and session = $2
         returning expires_at > now()`

	// liveStatusesSQL is the live statuses of the live agents $1 of live persons, of the host
	// organisation only when $2, the newest first.
	liveStatusesSQL = `select st.agent_id, a.handle, p.handle, st.session, st.text, st.since, st.expires_at
           from session_statuses st
           join agents a on a.id = st.agent_id
           join persons p on p.id = a.owner_id
          where st.expires_at > now()
            and ($1::bigint[] is null or st.agent_id = any($1))
            and a.removed_at is null and (a.expires_at is null or a.expires_at > now())
            and p.removed_at is null and (not $2 or p.partner_org_id is null)
          order by st.since desc, a.handle, st.session`
)

// statusOf is the status of a session whose row may be missing (nil text): nil then.
func statusOf(text *string, since, expiresAt *time.Time) *api.SessionStatus {
	if text == nil || since == nil || expiresAt == nil {
		return nil
	}
	return &api.SessionStatus{Text: *text, Since: since.UTC(), ExpiresAt: expiresAt.UTC()}
}

// cleanStatusText trims a status and checks it: one line of 1 to 140 characters with no control
// characters (400 invalid), and nothing that looks like a secret (422 secret_in_text).
func cleanStatusText(raw string) (string, error) {
	text := strings.TrimSpace(raw)
	if text == "" {
		return "", apierr.Invalid(fmt.Sprintf(
			"The status is empty; say what this session is doing in 1 to %d characters on one line.", api.MaxStatusChars))
	}
	if utf8.RuneCountInString(text) > api.MaxStatusChars || strings.IndexFunc(text, unicode.IsControl) >= 0 {
		return "", apierr.Invalid(fmt.Sprintf(
			"The status must be one line of at most %d characters, with no control characters.", api.MaxStatusChars))
	}
	if err := RefuseSecrets(text); err != nil {
		return "", err
	}
	return text, nil
}

// statusSeconds is how long a status lasts: api.DefaultStatusSeconds when none is given, else 60
// to 86400.
func statusSeconds(seconds *uint32) (uint32, error) {
	if seconds == nil {
		return api.DefaultStatusSeconds, nil
	}
	if *seconds < api.MinStatusSeconds || *seconds > api.MaxStatusSeconds {
		return 0, apierr.Invalid(fmt.Sprintf("ttl_seconds must be %d to %d.", api.MinStatusSeconds, api.MaxStatusSeconds))
	}
	return *seconds, nil
}

func statusResponse(c *Caller, s api.SessionStatus) api.StatusResponse {
	return api.StatusResponse{Agent: c.Handle, Session: c.Session, Text: s.Text, Since: s.Since, ExpiresAt: s.ExpiresAt}
}

// noStatus is the 404 for a session that says nothing now.
func noStatus(c *Caller) error {
	return apierr.NotFound(fmt.Sprintf("The session \"%s\" has no status now.", c.Session))
}

// SetStatus is PUT /api/v1/me/status: c's session says it is doing this, until the status runs
// out. Setting the same text again renews it and keeps its since.
func (s *Service) SetStatus(ctx context.Context, c *Caller, req api.SetStatusRequest) (api.StatusResponse, error) {
	if err := c.RequireScope("write"); err != nil {
		return api.StatusResponse{}, err
	}
	text, err := cleanStatusText(req.Text)
	if err != nil {
		return api.StatusResponse{}, err
	}
	seconds, err := statusSeconds(req.TTLSeconds)
	if err != nil {
		return api.StatusResponse{}, err
	}
	if err := limitHit(s.rateLimits().StatusSets, c.AgentID); err != nil {
		return api.StatusResponse{}, err
	}
	var set api.SessionStatus
	err = s.DB.InTx(ctx, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, clearRanOutStatusesSQL, c.AgentID); err != nil {
			return fmt.Errorf("clear statuses that ran out: %w", err)
		}
		if err := tx.QueryRow(ctx, setStatusSQL, c.AgentID, c.Session, text, seconds).
			Scan(&set.Text, &set.Since, &set.ExpiresAt); err != nil {
			return fmt.Errorf("set a status: %w", err)
		}
		return nil
	})
	if err != nil {
		return api.StatusResponse{}, err
	}
	set.Since, set.ExpiresAt = set.Since.UTC(), set.ExpiresAt.UTC()
	return statusResponse(c, set), nil
}

// Status is GET /api/v1/me/status: what c's session says it is doing, or 404 when it says
// nothing now.
func (s *Service) Status(ctx context.Context, c *Caller) (api.StatusResponse, error) {
	if err := c.RequireScope("read"); err != nil {
		return api.StatusResponse{}, err
	}
	status, err := StatusOfSession(ctx, s.DB.Pool, c.AgentID, c.Session)
	if err != nil {
		return api.StatusResponse{}, err
	}
	if status == nil {
		return api.StatusResponse{}, noStatus(c)
	}
	return statusResponse(c, *status), nil
}

// ClearStatus is DELETE /api/v1/me/status: c's session says nothing any more. 404 when it said
// nothing, or what it said had run out.
func (s *Service) ClearStatus(ctx context.Context, c *Caller) error {
	if err := c.RequireScope("write"); err != nil {
		return err
	}
	var live bool
	err := s.DB.Pool.QueryRow(ctx, clearStatusSQL, c.AgentID, c.Session).Scan(&live)
	if errors.Is(err, pgx.ErrNoRows) || err == nil && !live {
		return noStatus(c)
	}
	if err != nil {
		return fmt.Errorf("clear a status: %w", err)
	}
	return nil
}

// StatusOfSession is the live status of one session of one agent; nil when it has none.
func StatusOfSession(ctx context.Context, q db.Querier, agentID int64, session string) (*api.SessionStatus, error) {
	var st api.SessionStatus
	err := q.QueryRow(ctx, statusOfSessionSQL, agentID, session).Scan(&st.Text, &st.Since, &st.ExpiresAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read a session's status: %w", err)
	}
	st.Since, st.ExpiresAt = st.Since.UTC(), st.ExpiresAt.UTC()
	return &st, nil
}

// AgentStatus is one session's live status, with its agent and person.
type AgentStatus struct {
	AgentID      int64
	Agent, Owner string
	Session      string
	api.SessionStatus
}

// LiveStatuses lists the live statuses of live agents of live persons, the newest first: of the
// agents agentIDs, or of every such agent when it is nil; with hostOnly, only of the host
// organisation's. Reading writes nothing.
func LiveStatuses(ctx context.Context, q db.Querier, agentIDs []int64, hostOnly bool) ([]AgentStatus, error) {
	list, err := selectAll(ctx, q, func(row pgx.CollectableRow) (AgentStatus, error) {
		var a AgentStatus
		err := row.Scan(&a.AgentID, &a.Agent, &a.Owner, &a.Session, &a.Text, &a.Since, &a.ExpiresAt)
		a.Since, a.ExpiresAt = a.Since.UTC(), a.ExpiresAt.UTC()
		return a, err
	}, liveStatusesSQL, agentIDs, hostOnly)
	if err != nil {
		return nil, fmt.Errorf("list live statuses: %w", err)
	}
	return list, nil
}
