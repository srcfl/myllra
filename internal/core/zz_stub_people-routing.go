package core

import (
	"context"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/db"
)

// ---- people.rs ----

// Catalog lists each person's agents as a sender needs them.
func Catalog(ctx context.Context, q db.Querier, personIDs []int64) ([]api.PersonAgents, error) {
	panic("not ported: people-routing")
}

// AgentsOf is GET /api/v1/persons/{person}/agents.
func (s *Service) AgentsOf(ctx context.Context, c *Caller, person string) (api.PersonAgents, error) {
	panic("not ported: people-routing")
}

// PersonByID renders one person.
func (s *Service) PersonByID(ctx context.Context, personID int64) (api.PersonInfo, error) {
	panic("not ported: people-routing")
}

// Who lists every person (the admin's view).
func (s *Service) Who(ctx context.Context, q api.WhoQuery) (api.Who, error) {
	panic("not ported: people-routing")
}

// WhoScoped is GET /api/v1/who: what c may see.
func (s *Service) WhoScoped(ctx context.Context, c *Caller, q api.WhoQuery) (api.Who, error) {
	panic("not ported: people-routing")
}

// Me is GET /api/v1/me.
func (s *Service) Me(ctx context.Context, c *Caller) (api.Me, error) {
	panic("not ported: people-routing")
}

// UpdateProfile is PATCH /api/v1/me/profile.
func (s *Service) UpdateProfile(ctx context.Context, c *Caller, req api.UpdateAgentProfileRequest) (api.AgentResponse, error) {
	panic("not ported: people-routing")
}

// ---- routing.rs ----

// ResolvedRoute is a route and what it resolved to.
type ResolvedRoute struct {
	Response       api.RouteResponse
	TargetAgentID  *int64
	TargetPersonID *int64
}

// Tokenize splits text into the router's terms. It must count and classify characters as Rust
// does (chars(), char::is_alphanumeric), not as Go's unicode package does where they differ.
func Tokenize(text string) []string { panic("not ported: people-routing") }

// ResolveAndRecord resolves a person-first route and records it in routing_events.
func (s *Service) ResolveAndRecord(ctx context.Context, c *Caller, targetQuery, intent string) (ResolvedRoute, error) {
	panic("not ported: people-routing")
}

// Route is GET /api/v1/route.
func (s *Service) Route(ctx context.Context, c *Caller, q api.RouteQuery) (api.RouteResponse, error) {
	panic("not ported: people-routing")
}

// RoutingFeedback is GET /api/v1/routing/feedback.
func (s *Service) RoutingFeedback(ctx context.Context, c *Caller, q api.RoutingFeedbackQuery) (api.RoutingFeedbackResponse, error) {
	panic("not ported: people-routing")
}
