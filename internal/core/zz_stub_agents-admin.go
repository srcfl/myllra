package core

import (
	"context"
	"time"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/db"
	"github.com/srcfl/myllra/internal/tokens"
)

// ---- the directory (refactor: one place that creates persons, agents and keys, and removes
// agents; five entry points used to write that SQL each) ----
//
// Each entry point (admin API, owner API, portal, Google sign-in, external OAuth) keeps its own
// checks, messages, audit action and detail; the directory does the writes and the invariants
// they share: HandlesLock, a handle unique across agents and persons, the own channel, the
// default agent.

// NewPerson is a person to create.
type NewPerson struct {
	Handle       string
	Name         string
	Email        *string
	PartnerOrgID *int64
}

// CreatePerson writes a person and their own channel inside tx, under HandlesLock. A taken
// handle is 409 conflict with the caller's message (taken).
func CreatePerson(ctx context.Context, tx db.Querier, p NewPerson, taken string) (personID int64, err error) {
	panic("not ported: agents-admin")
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
}

// CreateAgent writes an agent inside tx, under HandlesLock. A taken handle is 409 conflict with
// the caller's message (taken).
func CreateAgent(ctx context.Context, tx db.Querier, a NewAgent, taken string) (agentID int64, err error) {
	panic("not ported: agents-admin")
}

// NewKey is a key to mint.
type NewKey struct {
	AgentID   int64
	Label     string
	ExpiresAt *time.Time
}

// MintKey writes a new key for an agent inside tx and returns it once; the database keeps its
// hash.
func MintKey(ctx context.Context, tx db.Querier, k NewKey) (api.KeyInfo, tokens.Secret, error) {
	panic("not ported: agents-admin")
}

// Removal says what RemoveAgent revokes beyond the agent's keys. The portal revokes the agent's
// OAuth tokens and the admin API does not; both stay as they are until a decision changes it.
type Removal struct {
	RevokeOAuthTokens bool
}

// RemoveAgent marks a live agent removed inside tx: its keys revoked, its open claims let go
// (an answered claim keeps its answer), the next agent made default when it was the default.
// Returns the owner's id.
func RemoveAgent(ctx context.Context, tx db.Querier, agentID int64, r Removal) (ownerID int64, err error) {
	panic("not ported: agents-admin")
}

// AgentInfoByID renders one agent.
func AgentInfoByID(ctx context.Context, q db.Querier, agentID int64) (api.AgentInfo, error) {
	panic("not ported: agents-admin")
}

// ---- agents.rs (the owner API) ----

// Agents is GET /api/v1/agents.
func (s *Service) Agents(ctx context.Context, c *Caller) (api.AgentsResponse, error) {
	panic("not ported: agents-admin")
}

// CreateOwnedAgent is POST /api/v1/agents.
func (s *Service) CreateOwnedAgent(ctx context.Context, c *Caller, req api.CreateOwnedAgentRequest) (api.CreatedOwnedAgentResponse, error) {
	panic("not ported: agents-admin")
}

// UpdateAgentDescription is PATCH /api/v1/agents/{handle}.
func (s *Service) UpdateAgentDescription(ctx context.Context, c *Caller, handle string, req api.UpdateAgentProfileRequest) (api.AgentResponse, error) {
	panic("not ported: agents-admin")
}

// OwnedKeys is GET /api/v1/agents/{handle}/keys.
func (s *Service) OwnedKeys(ctx context.Context, c *Caller, handle string) (api.KeysResponse, error) {
	panic("not ported: agents-admin")
}

// CreateOwnedKey is POST /api/v1/agents/{handle}/keys.
func (s *Service) CreateOwnedKey(ctx context.Context, c *Caller, handle string, req api.CreateKeyRequest) (api.KeyResponse, error) {
	panic("not ported: agents-admin")
}

// RevokeOwnedKey is DELETE /api/v1/agents/{handle}/keys/{id}.
func (s *Service) RevokeOwnedKey(ctx context.Context, c *Caller, handle string, id int64) error {
	panic("not ported: agents-admin")
}

// ---- admin.rs ----

// AdminPersons is GET /api/v1/admin/persons.
func (s *Service) AdminPersons(ctx context.Context, a Admin) (api.Who, error) {
	panic("not ported: agents-admin")
}

// AdminCreatePerson is POST /api/v1/admin/persons.
func (s *Service) AdminCreatePerson(ctx context.Context, a Admin, req api.CreatePersonRequest) (api.PersonResponse, error) {
	panic("not ported: agents-admin")
}

// AdminCreateAgent is POST /api/v1/admin/agents.
func (s *Service) AdminCreateAgent(ctx context.Context, a Admin, req api.CreateAgentRequest) (api.AgentResponse, error) {
	panic("not ported: agents-admin")
}

// AdminRemoveAgent is DELETE /api/v1/admin/agents/{handle}.
func (s *Service) AdminRemoveAgent(ctx context.Context, a Admin, handle string) error {
	panic("not ported: agents-admin")
}

// AdminSetDefaultAgent is PUT /api/v1/admin/persons/{handle}/default-agent.
func (s *Service) AdminSetDefaultAgent(ctx context.Context, a Admin, person string, req api.SetDefaultAgentRequest) (api.PersonResponse, error) {
	panic("not ported: agents-admin")
}

// AdminMergePerson is POST /api/v1/admin/persons/{handle}/merge.
func (s *Service) AdminMergePerson(ctx context.Context, a Admin, from string, req api.MergePersonRequest) (api.MergePersonResponse, error) {
	panic("not ported: agents-admin")
}

// AdminKeys is GET /api/v1/admin/agents/{handle}/keys.
func (s *Service) AdminKeys(ctx context.Context, a Admin, handle string) (api.KeysResponse, error) {
	panic("not ported: agents-admin")
}

// AdminCreateKey is POST /api/v1/admin/agents/{handle}/keys.
func (s *Service) AdminCreateKey(ctx context.Context, a Admin, handle string, req api.CreateKeyRequest) (api.KeyResponse, error) {
	panic("not ported: agents-admin")
}

// AdminRevokeKey is DELETE /api/v1/admin/keys/{id}.
func (s *Service) AdminRevokeKey(ctx context.Context, a Admin, id int64) error {
	panic("not ported: agents-admin")
}

// AdminRedact is POST /api/v1/admin/messages/{id}/redact.
func (s *Service) AdminRedact(ctx context.Context, a Admin, id int64) error {
	panic("not ported: agents-admin")
}

// AdminSetScopes is PUT /api/v1/admin/agents/{handle}/scopes.
func (s *Service) AdminSetScopes(ctx context.Context, a Admin, handle string, req api.SetScopesRequest) error {
	panic("not ported: agents-admin")
}

// AdminSetChannelMember is PUT and DELETE /api/v1/admin/channels/{channel}/members/{agent}.
func (s *Service) AdminSetChannelMember(ctx context.Context, a Admin, channel, agent string, add bool) error {
	panic("not ported: agents-admin")
}

// AdminAudit is GET /api/v1/admin/audit.
func (s *Service) AdminAudit(ctx context.Context, a Admin, q api.AuditQuery) (api.AuditResponse, error) {
	panic("not ported: agents-admin")
}

// AdminAuditVerify is GET /api/v1/admin/audit/verify: the hash chain, walked from its start,
// with the hash computed byte for byte as migration 0013/0016's trigger computes it.
func (s *Service) AdminAuditVerify(ctx context.Context, a Admin) (api.AuditVerifyResponse, error) {
	panic("not ported: agents-admin")
}

// AdminSessions is GET /api/v1/admin/sessions.
func (s *Service) AdminSessions(ctx context.Context, a Admin, q api.AdminSessionsQuery) (api.AdminSessionsResponse, error) {
	panic("not ported: agents-admin")
}

// AdminMetrics is GET /api/v1/admin/metrics: the Prometheus text.
func (s *Service) AdminMetrics(a Admin) string { panic("not ported: agents-admin") }
