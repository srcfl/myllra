package core

import (
	"context"

	"github.com/srcfl/myllra/internal/api"
)

// AdminCreatePartner is POST /api/v1/admin/partners.
func (s *Service) AdminCreatePartner(ctx context.Context, a Admin, req api.CreatePartnerRequest) (api.PartnerResponse, error) {
	panic("not ported: partners")
}

// AdminPartners is GET /api/v1/admin/partners.
func (s *Service) AdminPartners(ctx context.Context, a Admin) (api.PartnersResponse, error) {
	panic("not ported: partners")
}

// AdminUpdateAllowlist is PUT /api/v1/admin/partners/{org}/allowlist.
func (s *Service) AdminUpdateAllowlist(ctx context.Context, a Admin, org string, allowlist api.PartnerAllowlist) (api.PartnerResponse, error) {
	panic("not ported: partners")
}

// AdminSetLocalEnabled is PUT /api/v1/admin/partners/{org}/local.
func (s *Service) AdminSetLocalEnabled(ctx context.Context, a Admin, org string, req api.UpdatePartnerSideRequest) (api.PartnerResponse, error) {
	panic("not ported: partners")
}

// Partners is GET /api/v1/partners: those c may see.
func (s *Service) Partners(ctx context.Context, c *Caller) (api.PartnersResponse, error) {
	panic("not ported: partners")
}

// SetOwnSide is PUT /api/v1/partners/{org}/side.
func (s *Service) SetOwnSide(ctx context.Context, c *Caller, org string, req api.UpdatePartnerSideRequest) (api.PartnerResponse, error) {
	panic("not ported: partners")
}

// PostPartnerMessage posts into a partner:<org> channel through the gate; pending is true when
// the gate holds it for the owner.
func (s *Service) PostPartnerMessage(ctx context.Context, c *Caller, ch ChannelRef, req api.PostRequest) (resp api.PostResponse, pending bool, err error) {
	panic("not ported: partners")
}

// PartnerDoneReply is what done needs to know of a reply it may post in a partner channel.
type PartnerDoneReply struct {
	// PartnerOrg is the partner org's slug.
	PartnerOrg string
	// Channel is the partner channel's name, partner:<org>.
	Channel string
	// Inbound is true when the replying agent belongs to the partner org itself: its reply is
	// untrusted_external and passes no gate. False means the gate let a host reply out (green).
	Inbound bool
}

// CheckPartnerDoneReply runs the gate over a done reply in a partner channel.
func (s *Service) CheckPartnerDoneReply(ctx context.Context, c *Caller, channelID int64, text string) (*PartnerDoneReply, error) {
	panic("not ported: partners")
}

// Approver is who decides on a gate item: the partner's owning person (an agent of theirs) or
// the admin. The refactor folds the six release, mask and stop functions into Decide; only an
// agent approver is checked for approving its own message, and each keeps its own texts and
// audit actor.
type Approver struct {
	Caller *Caller
	Admin  *Admin
}

// GateAction is what an approver does with a held item.
type GateAction struct {
	// Kind is release, mask or stop.
	Kind string
	// Text is the replacement for mask.
	Text *string
	Note *string
}

// GateQueue is GET /api/v1/gate/queue and GET /api/v1/admin/gate/queue.
func (s *Service) GateQueue(ctx context.Context, who Approver, q api.GateQueueQuery) (api.GateQueueResponse, error) {
	panic("not ported: partners")
}

// GateItem is GET /api/v1/gate/queue/{id}.
func (s *Service) GateItem(ctx context.Context, c *Caller, id int64) (api.GateItemResponse, error) {
	panic("not ported: partners")
}

// Decide is POST /api/v1/gate/queue/{id}/{release,mask,stop} and the admin's same routes.
func (s *Service) Decide(ctx context.Context, who Approver, id int64, action GateAction) (api.GateActionResponse, error) {
	panic("not ported: partners")
}
