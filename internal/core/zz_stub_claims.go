package core

import (
	"context"
	"time"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/db"
)

// ---- claims.rs ----

// NamesAPersonSQL is the predicate "this ask names a person" (ops/claims.rs NAMES_A_PERSON).
const NamesAPersonSQL = ""

// ClosedSQL is the predicate "this ask is closed" (ops/claims.rs CLOSED).
const ClosedSQL = ""

// Claim is POST /api/v1/messages/{id}/claim.
func (s *Service) Claim(ctx context.Context, c *Caller, id int64, req api.ClaimRequest) (api.ClaimResponse, error) {
	panic("not ported: claims")
}

// Done is POST /api/v1/messages/{id}/done.
func (s *Service) Done(ctx context.Context, c *Caller, id int64, req api.DoneRequest) (api.DoneResponse, error) {
	panic("not ported: claims")
}

// Release is POST /api/v1/messages/{id}/release.
func (s *Service) Release(ctx context.Context, c *Caller, id int64) error {
	panic("not ported: claims")
}

// Open is GET /api/v1/open.
func (s *Service) Open(ctx context.Context, c *Caller, q api.OpenQuery) (api.MessagesResponse, error) {
	panic("not ported: claims")
}

// OpenCount is how many asks Open would list.
func (s *Service) OpenCount(ctx context.Context, c *Caller) (int64, error) {
	panic("not ported: claims")
}

// LockAsk locks an ask's row for a claim change inside tx.
func LockAsk(ctx context.Context, tx db.Querier, id int64) error { panic("not ported: claims") }

// ---- person_asks.rs ----

// AwaitingAsk is an open ask that waits for a person, as the portal shows it.
type AwaitingAsk struct {
	ID         int64
	Channel    string
	Author     string
	CreatedAt  time.Time
	Text       string
	AnswerID   *int64
	AnsweredBy *string
	// AnswerText is empty when the reply was redacted.
	AnswerText     *string
	AnswerRedacted bool
}

// AwaitingAsks lists the open asks that wait for person, newest first.
func (s *Service) AwaitingAsks(ctx context.Context, personID int64) ([]AwaitingAsk, error) {
	panic("not ported: claims")
}

// AckAsk is a person's ack of an ask in /portal, which closes it.
func (s *Service) AckAsk(ctx context.Context, personID int64, personHandle, personName string, id int64) error {
	panic("not ported: claims")
}

// MaskedURL shows a notify address without its path and query.
func MaskedURL(url string) string { panic("not ported: claims") }

// NotifyHost is the host of a person's notify address, if any.
func (s *Service) NotifyHost(ctx context.Context, personID int64) (*string, error) {
	panic("not ported: claims")
}

// SetNotifyURL sets or clears (empty url) a person's notify address.
func (s *Service) SetNotifyURL(ctx context.Context, personID int64, personHandle, personName, url string) error {
	panic("not ported: claims")
}

// NotifyNewAsk posts a note to the notify address of each person ask names. A failure only goes
// to the log.
func (s *Service) NotifyNewAsk(ctx context.Context, askID int64) { panic("not ported: claims") }

// ---- hooks.rs ----

// CreateHook is POST /api/v1/channels/{channel}/hooks.
func (s *Service) CreateHook(ctx context.Context, c *Caller, channel string, req api.CreateHookRequest) (api.HookResponse, error) {
	panic("not ported: claims")
}

// Hooks is GET /api/v1/channels/{channel}/hooks.
func (s *Service) Hooks(ctx context.Context, c *Caller, channel string) (api.HooksResponse, error) {
	panic("not ported: claims")
}

// RevokeHook is DELETE /api/v1/hooks/{id}.
func (s *Service) RevokeHook(ctx context.Context, c *Caller, id int64) error {
	panic("not ported: claims")
}

// HookPost is POST /in/{token}: the transport answers 201, or 200 for a duplicate.
func (s *Service) HookPost(ctx context.Context, token string, queryKey *string, body []byte) (api.IncomingResponse, error) {
	panic("not ported: claims")
}

// ---- leases.rs ----

const (
	MaxLeasesPerAgent int64 = 32
	MaxLeaseTextChars       = 120
)

// LeaseRef names the lease to release: by id, or the caller's own live lease on exactly a
// resource.
type LeaseRef struct {
	ID       int64
	Resource *string
}

// Leases is GET /api/v1/leases.
func (s *Service) Leases(ctx context.Context, c *Caller, q api.LeasesQuery) (api.LeasesResponse, error) {
	panic("not ported: claims")
}

// TakeLease is POST /api/v1/leases: the transport answers 201, or 200 for a renewal.
func (s *Service) TakeLease(ctx context.Context, c *Caller, req api.TakeLeaseRequest) (api.LeaseResponse, error) {
	panic("not ported: claims")
}

// ReleaseLease is DELETE /api/v1/leases/{id} and the lease tool's release.
func (s *Service) ReleaseLease(ctx context.Context, c *Caller, which LeaseRef) (api.Lease, error) {
	panic("not ported: claims")
}

// AdminReleaseLease is DELETE /api/v1/admin/leases/{id}.
func (s *Service) AdminReleaseLease(ctx context.Context, a Admin, id int64) error {
	panic("not ported: claims")
}
