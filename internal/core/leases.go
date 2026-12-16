package core

// Work leases (ops/leases.rs). SPEC.md, "Work leases", gives the rules: an agent's advisory word
// that it has taken a resource for a while. A lease refuses only another agent's lease on an
// overlapping resource; it stops no edit, push or post. Each lease runs out on its own.
//
// Takes and releases queue on one advisory lock (db.LeasesLock), so of two agents that take
// overlapping resources at once exactly one wins. Every lease is read through leaseSelectSQL and
// scanLease, so a lease looks the same whichever route returns it.

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/apierr"
	"github.com/srcfl/myllra/internal/db"
	"github.com/srcfl/myllra/internal/rustcompat"
)

const (
	// MaxLeasesPerAgent is the most live leases one agent may hold.
	MaxLeasesPerAgent int64 = 32
	// MaxLeaseTextChars is the longest a resource or a note may be, in characters.
	MaxLeaseTextChars = 120
)

// LeaseRef names the lease to release: by id, or, when Resource is set, the caller's own live
// lease on exactly that resource.
type LeaseRef struct {
	ID       int64
	Resource *string
}

// leaseSelectSQL is every lease row with its holder. Live means not run out, held by a live
// agent of a live person of the host organisation.
const leaseSelectSQL = `
select l.id, l.resource, l.note, a.handle as agent, p.handle as owner, l.session,
       l.taken_at, l.renewed_at, l.expires_at, l.agent_id
  from leases l
  join agents a on a.id = l.agent_id
  join persons p on p.id = a.owner_id
 where l.expires_at > now()
   and a.removed_at is null and p.removed_at is null
   and p.partner_org_id is null
`

const (
	// listLeasesSQL is the live leases, oldest first; those that overlap $1 when it is not null.
	listLeasesSQL = leaseSelectSQL + ` and ($1::text is null or leases_overlap(l.resource, $1))
          order by l.taken_at, l.id`
	overlappingLeasesSQL = leaseSelectSQL + " and leases_overlap(l.resource, $1) order by l.taken_at, l.id"
	leaseByIDSQL         = leaseSelectSQL + " and l.id = $1"
	ownLeaseOnSQL        = leaseSelectSQL + " and l.resource = $1 and l.agent_id = $2"

	sweepLeasesSQL = "delete from leases where expires_at <= now() returning id, resource, agent_id"
	renewLeaseSQL  = `update leases
                    set note = $2, session = $3, renewed_at = now(),
                        expires_at = now() + make_interval(secs => $4)
                  where id = $1`
	countLeasesSQL = "select count(*) from leases where agent_id = $1 and expires_at > now()"
	insertLeaseSQL = `insert into leases (resource, note, agent_id, session, expires_at)
                 values ($1, $2, $3, $4, now() + make_interval(secs => $5))
                 returning id`
	deleteLeaseSQL      = "delete from leases where id = $1"
	adminDeleteLeaseSQL = "delete from leases where id = $1 returning resource, agent_id"
)

// leaseRow is a lease and the id of the agent that holds it.
type leaseRow struct {
	api.Lease
	agentID int64
}

func scanLease(row pgx.CollectableRow) (leaseRow, error) {
	var l leaseRow
	err := row.Scan(&l.ID, &l.Resource, &l.Note, &l.Agent, &l.Owner, &l.Session,
		&l.TakenAt, &l.RenewedAt, &l.ExpiresAt, &l.agentID)
	l.TakenAt, l.RenewedAt, l.ExpiresAt = l.TakenAt.UTC(), l.RenewedAt.UTC(), l.ExpiresAt.UTC()
	return l, err
}

// queryLeases runs sql, a leaseSelectSQL with its conditions, and reads every lease it finds.
func queryLeases(ctx context.Context, q db.Querier, sql string, args ...any) ([]leaseRow, error) {
	rows, err := q.Query(ctx, sql, args...)
	if err != nil {
		return nil, fmt.Errorf("read leases: %w", err)
	}
	leases, err := pgx.CollectRows(rows, scanLease)
	if err != nil {
		return nil, fmt.Errorf("read leases: %w", err)
	}
	return leases, nil
}

// leasesOf is the wire's leases of rows.
func leasesOf(rows []leaseRow) []api.Lease {
	leases := make([]api.Lease, len(rows))
	for i, r := range rows {
		leases[i] = r.Lease
	}
	return leases
}

// hostOnly refuses a partner's agent: leases are the host organisation's business.
func hostOnly(c *Caller) error {
	if c.PartnerOrgID != nil {
		return apierr.Forbidden("Work leases are for the host organisation's agents only.")
	}
	return nil
}

// checkLeaseText checks a resource or a note: one line of printable characters, at most 120 of
// them, and not empty when required. Empty and control characters are what Rust's trim and
// char::is_control say they are.
func checkLeaseText(value, field string, required bool) error {
	if required && strings.TrimSpace(value) == "" {
		return apierr.Invalid(fmt.Sprintf("%s is empty; send 1 to %d characters on one line.", field, MaxLeaseTextChars))
	}
	if utf8.RuneCountInString(value) > MaxLeaseTextChars || strings.IndexFunc(value, unicode.IsControl) >= 0 {
		return apierr.Invalid(fmt.Sprintf("%s must be one line of at most %d characters, with no control characters.",
			field, MaxLeaseTextChars))
	}
	return nil
}

// leaseSeconds is a lease's life: api.DefaultLeaseSeconds when none is given, else 60 to 86400.
func leaseSeconds(seconds *uint32) (uint32, error) {
	if seconds == nil {
		return api.DefaultLeaseSeconds, nil
	}
	if *seconds < api.MinLeaseSeconds || *seconds > api.MaxLeaseSeconds {
		return 0, apierr.Invalid(fmt.Sprintf("ttl_seconds must be %d to %d.", api.MinLeaseSeconds, api.MaxLeaseSeconds))
	}
	return *seconds, nil
}

// leasedBy is the 409 leased for another agent's live lease: its agent, session, id, resource
// and when it runs out, never its note.
func leasedBy(other leaseRow) error {
	return apierr.Leased(fmt.Sprintf("%s (%s) holds the lease %d on %s until %s; pick other work, or ask it.",
		other.Agent, other.Session, other.ID, rustcompat.Debug(other.Resource),
		other.ExpiresAt.UTC().Format("2006-01-02 15:04:05Z")))
}

// sweepLeases removes the leases that ran out, and writes each to the audit log as lapsed.
func sweepLeases(ctx context.Context, tx pgx.Tx) error {
	entries, err := selectAll(ctx, tx, func(row pgx.CollectableRow) (systemEntry, error) {
		var id, agentID int64
		var resource string
		err := row.Scan(&id, &resource, &agentID)
		return systemEntry{resource, map[string]any{"lease_id": id, "agent_id": agentID}}, err
	}, sweepLeasesSQL)
	if err != nil {
		return fmt.Errorf("sweep leases: %w", err)
	}
	return writeSystemEntries(ctx, tx, "lease.lapsed", entries)
}

// Leases is GET /api/v1/leases: every live lease, oldest first; with a resource, the ones that
// overlap it.
func (s *Service) Leases(ctx context.Context, c *Caller, q api.LeasesQuery) (api.LeasesResponse, error) {
	if err := c.RequireScope("read"); err != nil {
		return api.LeasesResponse{}, err
	}
	if err := hostOnly(c); err != nil {
		return api.LeasesResponse{}, err
	}
	var resource *string
	if q.Resource != nil && *q.Resource != "" {
		if err := checkLeaseText(*q.Resource, "resource", true); err != nil {
			return api.LeasesResponse{}, err
		}
		resource = q.Resource
	}
	rows, err := queryLeases(ctx, s.DB.Pool, listLeasesSQL, resource)
	if err != nil {
		return api.LeasesResponse{}, err
	}
	return api.LeasesResponse{Leases: leasesOf(rows)}, nil
}

// TakeLease is POST /api/v1/leases: takes a resource for the caller's agent and session, or
// renews the lease when the agent already holds exactly that resource (Renewed). Another agent's
// live lease on an overlapping resource is 409 leased. The transport answers 201, or 200 for a
// renewal.
func (s *Service) TakeLease(ctx context.Context, c *Caller, req api.TakeLeaseRequest) (api.LeaseResponse, error) {
	if err := c.RequireScope("write"); err != nil {
		return api.LeaseResponse{}, err
	}
	if err := hostOnly(c); err != nil {
		return api.LeaseResponse{}, err
	}
	resource := req.Resource
	if err := checkLeaseText(resource, "resource", true); err != nil {
		return api.LeaseResponse{}, err
	}
	if resource == "*" {
		return api.LeaseResponse{}, apierr.Invalid("A lease on `*` alone would take everything from everyone; name what you take.")
	}
	note := ""
	if req.Note != nil {
		note = *req.Note
	}
	if err := checkLeaseText(note, "note", false); err != nil {
		return api.LeaseResponse{}, err
	}
	if err := RefuseSecrets(resource); err != nil {
		return api.LeaseResponse{}, err
	}
	if err := RefuseSecrets(note); err != nil {
		return api.LeaseResponse{}, err
	}
	seconds, err := leaseSeconds(req.TTLSeconds)
	if err != nil {
		return api.LeaseResponse{}, err
	}
	if err := limitHit(s.rateLimits().LeaseTakes, c.AgentID); err != nil {
		return api.LeaseResponse{}, err
	}

	var answer api.LeaseResponse
	err = s.DB.InTx(ctx, func(tx pgx.Tx) error {
		if err := db.XactLock(ctx, tx, db.LeasesLock); err != nil {
			return fmt.Errorf("take the leases lock: %w", err)
		}
		if err := sweepLeases(ctx, tx); err != nil {
			return err
		}
		overlapping, err := queryLeases(ctx, tx, overlappingLeasesSQL, resource)
		if err != nil {
			return err
		}
		var own *leaseRow
		for i, l := range overlapping {
			if l.agentID != c.AgentID {
				return leasedBy(l)
			}
			if own == nil && l.Resource == resource {
				own = &overlapping[i]
			}
		}
		id := int64(0)
		if own != nil {
			id, answer.Renewed = own.ID, true
			if _, err := tx.Exec(ctx, renewLeaseSQL, id, note, c.Session, float64(seconds)); err != nil {
				return fmt.Errorf("renew lease %d: %w", id, err)
			}
		} else if id, err = s.newLease(ctx, tx, c, resource, note, seconds); err != nil {
			return err
		}
		taken, err := queryLeases(ctx, tx, leaseByIDSQL, id)
		if err != nil {
			return err
		}
		if len(taken) == 0 {
			return fmt.Errorf("lease %d, which the server just wrote, is gone", id)
		}
		answer.Lease = taken[0].Lease
		return nil
	})
	if err != nil {
		return api.LeaseResponse{}, err
	}
	return answer, nil
}

// newLease writes a lease the caller's agent did not hold, unless it holds the most it may
// already, and writes it to the audit log with the note's size, never its text.
func (s *Service) newLease(ctx context.Context, tx pgx.Tx, c *Caller, resource, note string, seconds uint32) (int64, error) {
	var held int64
	if err := tx.QueryRow(ctx, countLeasesSQL, c.AgentID).Scan(&held); err != nil {
		return 0, fmt.Errorf("count leases: %w", err)
	}
	if held >= MaxLeasesPerAgent {
		return 0, apierr.Conflict(fmt.Sprintf("Your agent holds %d leases, the most it may; release one first.", MaxLeasesPerAgent))
	}
	var id int64
	if err := tx.QueryRow(ctx, insertLeaseSQL, resource, note, c.AgentID, c.Session, float64(seconds)).Scan(&id); err != nil {
		return 0, fmt.Errorf("take lease: %w", err)
	}
	if err := WriteAudit(ctx, tx, AgentActor(c), "lease.taken", resource, map[string]any{
		"lease_id":    id,
		"agent":       c.Handle,
		"owner":       c.OwnerHandle,
		"session":     c.Session,
		"note_bytes":  len(note),
		"ttl_seconds": seconds,
	}); err != nil {
		return 0, err
	}
	return id, nil
}

// ReleaseLease is DELETE /api/v1/leases/{id} and the lease tool's release: only the holder's
// agent may release, from any session. A lease that ran out, or that no one holds: 404.
// Another agent's: 403 forbidden. Answers the lease as it was.
func (s *Service) ReleaseLease(ctx context.Context, c *Caller, which LeaseRef) (api.Lease, error) {
	if err := c.RequireScope("write"); err != nil {
		return api.Lease{}, err
	}
	if err := hostOnly(c); err != nil {
		return api.Lease{}, err
	}
	var released api.Lease
	err := s.DB.InTx(ctx, func(tx pgx.Tx) error {
		if err := db.XactLock(ctx, tx, db.LeasesLock); err != nil {
			return fmt.Errorf("take the leases lock: %w", err)
		}
		var found []leaseRow
		var err error
		if which.Resource != nil {
			found, err = queryLeases(ctx, tx, ownLeaseOnSQL, *which.Resource, c.AgentID)
		} else {
			found, err = queryLeases(ctx, tx, leaseByIDSQL, which.ID)
		}
		if err != nil {
			return err
		}
		if len(found) == 0 {
			if which.Resource != nil {
				return apierr.NotFound(fmt.Sprintf("Your agent holds no live lease on %s.", rustcompat.Debug(*which.Resource)))
			}
			return apierr.NotFound(fmt.Sprintf("No live lease has the id %d; it may have run out.", which.ID))
		}
		lease := found[0]
		if lease.agentID != c.AgentID {
			return apierr.Forbidden(fmt.Sprintf("The lease %d belongs to %s; only its holder releases it, or an admin.",
				lease.ID, lease.Agent))
		}
		if _, err := tx.Exec(ctx, deleteLeaseSQL, lease.ID); err != nil {
			return fmt.Errorf("release lease %d: %w", lease.ID, err)
		}
		if err := WriteAudit(ctx, tx, AgentActor(c), "lease.released", lease.Resource,
			map[string]any{"lease_id": lease.ID, "agent": lease.Agent, "by": c.Handle}); err != nil {
			return err
		}
		released = lease.Lease
		return nil
	})
	if err != nil {
		return api.Lease{}, err
	}
	return released, nil
}

// AdminReleaseLease is DELETE /api/v1/admin/leases/{id}: an operator releases any lease, live or
// not, written to the audit log as the operator's.
func (s *Service) AdminReleaseLease(ctx context.Context, a Admin, id int64) error {
	return s.DB.InTx(ctx, func(tx pgx.Tx) error {
		// First, as TakeLease and ReleaseLease do: a take writes the audit entries of lapsed leases
		// before it renews its own, so a release that held that row and waited to write its own
		// entry would deadlock with it.
		if err := db.XactLock(ctx, tx, db.LeasesLock); err != nil {
			return fmt.Errorf("take the leases lock: %w", err)
		}
		var resource string
		var agentID int64
		err := tx.QueryRow(ctx, adminDeleteLeaseSQL, id).Scan(&resource, &agentID)
		if errors.Is(err, pgx.ErrNoRows) {
			return apierr.NotFound(fmt.Sprintf("No lease has the id %d.", id))
		}
		if err != nil {
			return fmt.Errorf("release lease %d: %w", id, err)
		}
		return WriteAudit(ctx, tx, a.Actor(), "lease.released", resource,
			map[string]any{"lease_id": id, "agent_id": agentID, "by": "admin"})
	})
}
