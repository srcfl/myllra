package db

import "context"

// Advisory locks, in one place, so that two kinds of work never share a key by accident and a
// Rust and a Go process running side by side exclude each other: every key and every form
// (one bigint, or two ints) must stay exactly as the Rust build has it.
const (
	// MessagesLock (bigint form) serialises hook posts that dedupe on a key (ops/hooks.rs).
	MessagesLock int64 = 7_586_001
	// HandlesLock (bigint form) guards the shared namespace of agent and person handles
	// (ops/admin.rs, ops/agents.rs, oauth.rs, google_oauth.rs).
	HandlesLock int64 = 7_586_002
	// SkillsLockNamespace (two-int form, with agent_id & 0x7fffffff) guards one agent's skills.
	SkillsLockNamespace int32 = 7_586_003
	// WebhooksLockNamespace (two-int form, with agent_id & 0x7fffffff) guards one agent's
	// webhook count.
	WebhooksLockNamespace int32 = 7_586_004
	// LeasesLock (bigint form) serialises lease takes and releases.
	LeasesLock int64 = 7_586_005
)

// XactLock takes a transaction-level advisory lock in the bigint form.
func XactLock(ctx context.Context, q Querier, key int64) error {
	_, err := q.Exec(ctx, "select pg_advisory_xact_lock($1)", key)
	return err
}

// XactLock2 takes a transaction-level advisory lock in the two-int form, keyed by an agent:
// (namespace, agent_id & 0x7fffffff), as skills.rs and webhooks.rs do.
func XactLock2(ctx context.Context, q Querier, namespace int32, agentID int64) error {
	_, err := q.Exec(ctx, "select pg_advisory_xact_lock($1, $2)", namespace, int32(agentID&0x7fffffff))
	return err
}
