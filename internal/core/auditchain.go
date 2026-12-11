package core

import (
	"context"
	"fmt"
	"strings"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/db"
	"github.com/srcfl/myllra/internal/jsonx"
	"github.com/srcfl/myllra/internal/rules"
)

// Reading the audit log: its newest entries, and its hash chain walked from the start.
// WriteAudit (actor.go) writes it; the database fills in each entry's place in the chain and
// its hash (migrations 0013 and 0016) and refuses any change to an entry.

// AdminAudit is GET /api/v1/admin/audit: the newest 100 audit log entries, newest first. With
// actor, the newest 100 that actor did: its id or its name, without regard to case, or an actor
// type (unknown for the entries written before actors were recorded).
func (s *Service) AdminAudit(ctx context.Context, _ Admin, q api.AuditQuery) (api.AuditResponse, error) {
	var actor *string
	if q.Actor != nil {
		if trimmed := strings.TrimSpace(*q.Actor); trimmed != "" {
			if err := rules.NoNul(trimmed, "actor"); err != nil {
				return api.AuditResponse{}, err
			}
			actor = &trimmed
		}
	}
	entries, err := queryAudit(ctx, s.DB.Pool, auditSelect+`
          where $1::text is null
             or lower(actor_id) = lower($1)
             or lower(actor_name) = lower($1)
             or coalesce(actor_type, 'unknown') = lower($1)
          order by seq desc
          limit 100`, actor)
	if err != nil {
		return api.AuditResponse{}, err
	}
	return api.AuditResponse{Entries: entries}, nil
}

// auditSelect is the select every read of audit entries starts with; queryAudit reads its rows.
const auditSelect = `select id, action, target, detail, created_at, seq, hash,
                actor_type, actor_id, actor_name, actor_session, actor_client
           from audit_log`

// queryAudit runs sql, an auditSelect with its where, order by and limit, and reads each entry
// in the order the query gives them.
func queryAudit(ctx context.Context, q db.Querier, sql string, args ...any) ([]api.AuditEntry, error) {
	rows, err := q.Query(ctx, sql, args...)
	if err != nil {
		return nil, fmt.Errorf("read the audit log: %w", err)
	}
	entries := []api.AuditEntry{}
	for rows.Next() {
		var e api.AuditEntry
		var detail []byte
		var actorType *string
		if err := rows.Scan(&e.ID, &e.Action, &e.Target, &detail, &e.CreatedAt, &e.Seq, &e.Hash,
			&actorType, &e.ActorID, &e.ActorName, &e.ActorSession, &e.ActorClient); err != nil {
			rows.Close()
			return nil, fmt.Errorf("read an audit entry: %w", err)
		}
		if e.Detail, err = jsonx.Parse(detail); err != nil {
			rows.Close()
			return nil, fmt.Errorf("read an audit entry's detail: %w", err)
		}
		e.ActorType = ActorUnknown
		if actorType != nil {
			e.ActorType = *actorType
		}
		entries = append(entries, e)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read the audit log: %w", err)
	}
	return entries, nil
}

// auditVerifySQL walks the hash chain in seq order inside the database, which computes each hash
// with the very function its trigger used (audit_log_entry_hash_actor, which falls back to
// migration 0013's hash for an entry without an actor), so the check is byte for byte the one
// that wrote it. It answers how many entries there are, the newest (the head), and the first
// entry where the chain breaks with why: a place missing before it (gap), fields that no longer
// give its hash (changed), or a prev_hash that is not the hash before it (unlinked).
const auditVerifySQL = `with walk as (
             select id, seq, hash,
                    hash = audit_log_entry_hash_actor(
                               prev_hash, seq, action, target, detail, created_at,
                               actor_type, actor_id, actor_name, actor_session,
                               actor_client) as holds,
                    prev_hash = coalesce(lag(hash) over w, repeat('0', 64)) as linked,
                    seq = coalesce(lag(seq) over w, 0) + 1 as in_place
               from audit_log
             window w as (order by seq)
         ),
         bad as (
             select id, seq,
                    case when not in_place then 'gap'
                         when not holds then 'changed'
                         else 'unlinked' end as reason
               from walk
              where not (holds and linked and in_place)
              order by seq
              limit 1
         ),
         head as (select id, seq, hash from walk order by seq desc limit 1)
         select (select count(*) from walk) as entries,
                head.seq as head_seq, head.id as head_id, head.hash as head_hash,
                bad.seq as bad_seq, bad.id as bad_id, bad.reason as bad_reason
           from (select 1) one
           left join head on true
           left join bad on true`

// AdminAuditVerify is GET /api/v1/admin/audit/verify: the hash chain, walked from its start
// (VerifyAuditChain).
func (s *Service) AdminAuditVerify(ctx context.Context, _ Admin) (api.AuditVerifyResponse, error) {
	return s.VerifyAuditChain(ctx)
}

// VerifyAuditChain walks the audit log's hash chain from its start, with the hash computed byte
// for byte as migration 0013/0016's trigger computes it. The admin route and the portal's ledger
// (PersonLedger with verify) both answer with it.
func (s *Service) VerifyAuditChain(ctx context.Context) (api.AuditVerifyResponse, error) {
	var w auditWalk
	err := s.DB.Pool.QueryRow(ctx, auditVerifySQL).Scan(&w.entries, &w.headSeq, &w.headID, &w.headHash,
		&w.badSeq, &w.badID, &w.badReason)
	if err != nil {
		return api.AuditVerifyResponse{}, fmt.Errorf("walk the audit chain: %w", err)
	}
	return w.response(), nil
}

// auditWalk is the one row auditVerifySQL answers.
type auditWalk struct {
	entries         int64
	headSeq, headID *int64
	headHash        *string
	badSeq, badID   *int64
	badReason       *string
}

func (w auditWalk) response() api.AuditVerifyResponse {
	r := api.AuditVerifyResponse{Entries: w.entries}
	if w.headSeq != nil && w.headID != nil && w.headHash != nil {
		r.Head = &api.AuditChainLink{Seq: *w.headSeq, ID: *w.headID, Hash: *w.headHash}
	}
	if w.badSeq != nil && w.badID != nil && w.badReason != nil {
		reason := api.AuditUnlinked
		switch *w.badReason {
		case "gap":
			reason = api.AuditGap
		case "changed":
			reason = api.AuditChanged
		}
		r.Broken = &api.AuditBreak{Seq: *w.badSeq, ID: *w.badID, Reason: reason}
	}
	r.OK = r.Broken == nil
	return r
}
