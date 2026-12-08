package core

import (
	"context"
	"time"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/db"
)

// ---- delivery.rs ----

// RecheckEvery is how often a held wait or stream looks in the database without a wake-up.
// SPEC.md says 5 s; the code says 30 s, and the code is the contract: the delivery unit fixes
// SPEC.md in the same change.
const RecheckEvery = 30 * time.Second

// Reader is whose messages a look finds.
type Reader struct {
	AgentID int64
	OwnerID int64
	Session string
	// AllowUntrustedExternal: deliver inbound messages marked untrusted_external.
	AllowUntrustedExternal bool
}

// ReaderOf is the reader for c, which takes untrusted_external messages.
func ReaderOf(c *Caller) Reader {
	return Reader{AgentID: c.AgentID, OwnerID: c.OwnerID, Session: c.Session, AllowUntrustedExternal: true}
}

// Look is what one look above the cursor found.
type Look struct {
	// Messages, oldest first, at most the limit, with why set.
	Messages []api.Message
	// More is true when more than the limit wait.
	More bool
	// Top is the newest id when the look began; with no messages, the cursor may move to it.
	Top int64
}

// LookAbove finds the messages above cursor that r should get, at most limit.
func LookAbove(ctx context.Context, q db.Querier, r Reader, cursor int64, limit uint32) (Look, error) {
	panic("not ported: delivery")
}

// Wait is GET /api/v1/wait: held until a message comes, the timeout runs out, or the Hub stops.
func (s *Service) Wait(ctx context.Context, c *Caller, q api.WaitQuery) (api.WaitResponse, error) {
	panic("not ported: delivery")
}

// Ack is POST /api/v1/ack.
func (s *Service) Ack(ctx context.Context, c *Caller, req api.AckRequest) (api.AckResponse, error) {
	panic("not ported: delivery")
}

// OpenStream acks up to lastEventID (Last-Event-ID) and returns the cursor the stream starts at.
func (s *Service) OpenStream(ctx context.Context, c *Caller, lastEventID *int64) (int64, error) {
	panic("not ported: delivery")
}

// RunStream sends c's messages from start into out until ctx ends or the Hub stops; with ack,
// it moves the cursor past each message as it is sent. It closes out when it returns.
func (s *Service) RunStream(ctx context.Context, c *Caller, start int64, ack bool, out chan<- api.Message) {
	panic("not ported: delivery")
}

// CursorOf is a session's cursor.
func CursorOf(ctx context.Context, q db.Querier, agentID int64, session string) (int64, error) {
	panic("not ported: delivery")
}

// ---- webhooks.rs ----

// MaxWebhooksPerAgent is how many webhooks one agent may have.
const MaxWebhooksPerAgent = 10

// CreateWebhook is POST /api/v1/webhooks.
func (s *Service) CreateWebhook(ctx context.Context, c *Caller, req api.CreateWebhookRequest) (api.WebhookResponse, error) {
	panic("not ported: delivery")
}

// Webhooks is GET /api/v1/webhooks.
func (s *Service) Webhooks(ctx context.Context, c *Caller) (api.WebhooksResponse, error) {
	panic("not ported: delivery")
}

// RemoveWebhook is DELETE /api/v1/webhooks/{id}.
func (s *Service) RemoveWebhook(ctx context.Context, c *Caller, id int64) error {
	panic("not ported: delivery")
}

// WebhookAnswered marks the webhooks of c's session answered: it posted or claimed after the ask
// that woke it (ops::webhooks::answered).
func (s *Service) WebhookAnswered(ctx context.Context, q db.Querier, c *Caller) error {
	panic("not ported: delivery")
}

// UnansweredSQL is the SQL fragment that tells whether a webhook's wake-up is unanswered
// (ops::webhooks::unanswered), shared with people.go's session list.
const UnansweredSQL = ""
