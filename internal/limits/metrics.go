package limits

import "sync/atomic"

// AgentChange is what an agent tried to change about its person's agents, for the denial
// counts and the audit sampling of refused changes.
type AgentChange int

// The agent changes: those of the Rust enum in its order, then those added since.
const (
	ChangeCreate AgentChange = iota
	ChangeDescribe
	ChangeMintKey
	ChangeRevokeKey
	// ChangeUpdate sets an agent's name or kind, with or without its description.
	ChangeUpdate
	// ChangeRemove removes an agent.
	ChangeRemove
	// ChangeSetDefault makes an agent its person's default.
	ChangeSetDefault
	// ChangeRename gives an agent a new handle.
	ChangeRename
)

// AgentChanges lists every AgentChange, in order (AgentChange::ALL).
var AgentChanges = [...]AgentChange{ChangeCreate, ChangeDescribe, ChangeMintKey, ChangeRevokeKey, ChangeUpdate,
	ChangeRemove, ChangeSetDefault, ChangeRename}

// Label is the action label in the metrics: the word the MCP agent tool uses for the change.
func (c AgentChange) Label() string {
	return [...]string{"create", "describe", "mint_key", "revoke_key", "update", "remove", "set_default", "rename"}[c]
}

// DeniedAction is the audit action of a refused try.
func (c AgentChange) DeniedAction() string {
	return [...]string{"agent.create_denied", "agent.describe_denied", "key.create_denied", "key.revoke_denied",
		"agent.update_denied", "agent.remove_denied", "agent.set_default_denied", "agent.rename_denied"}[c]
}

// Denial is why an agent change was refused.
type Denial int

const (
	// DenialForbidden is a 403: not the default agent and no agents scope, a partner agent, or a
	// scope not held.
	DenialForbidden Denial = iota
	// DenialRateLimited is a 429: the person's budget of changes a minute is spent.
	DenialRateLimited
)

// Denials lists every Denial, in order (Denial::ALL).
var Denials = [...]Denial{DenialForbidden, DenialRateLimited}

// Label is the reason label in the metrics.
func (d Denial) Label() string { return [...]string{"forbidden", "rate_limited"}[d] }

// Metrics are the in-process counters GET /api/v1/admin/metrics prints. The zero value is ready
// to use, and every counter is safe for concurrent use.
type Metrics struct {
	ActiveWaiters     atomic.Int64
	TotalRequests     atomic.Uint64
	AuthRateLimited   atomic.Uint64
	WebhookDeliveries atomic.Uint64
	WebhookFailures   atomic.Uint64
	RoutingMatched    atomic.Uint64
	RoutingFallback   atomic.Uint64
	RoutingUnroutable atomic.Uint64
	// agentMgmtDenied counts every refused agent change, by change and denial
	// (myllra_agent_mgmt_denied_total).
	agentMgmtDenied [len(AgentChanges)][len(Denials)]atomic.Uint64
}

// CountDenied counts one refused agent change.
func (m *Metrics) CountDenied(change AgentChange, denial Denial) {
	m.agentMgmtDenied[change][denial].Add(1)
}

// Denied returns the count for one change and denial.
func (m *Metrics) Denied(change AgentChange, denial Denial) uint64 {
	return m.agentMgmtDenied[change][denial].Load()
}
