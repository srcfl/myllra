package limits

import (
	"sync/atomic"
	"time"
)

const (
	AgentPostsPerMinute      = 120
	HookPostsPerMinute       = 60
	ChannelCreatesPerMinute  = 30
	HookCreatesPerMinute     = 30
	LeaseTakesPerMinute      = 60
	AgentManagementPerMinute = 10
	DefaultAuthFailPerMinute = 60
	MaxSSEStreamsPerAgent    = 20
	SeenEvery                = 60 * time.Second
	DenialAuditEvery         = 60 * time.Second
)

// RateLimiter allows max hits per key in any sliding minute.
type RateLimiter[K comparable] struct{ max int }

// PerMinute makes a limiter of max hits a minute.
func PerMinute[K comparable](max int) *RateLimiter[K] { panic("not ported: leaves") }

// Hit counts one hit now, or returns the whole seconds until one would pass.
func (l *RateLimiter[K]) Hit(key K) (retryAfter uint64, ok bool) { panic("not ported: leaves") }

// HitAt is Hit with the clock passed in.
func (l *RateLimiter[K]) HitAt(key K, now time.Time) (retryAfter uint64, ok bool) {
	panic("not ported: leaves")
}

// Throttle lets a thing through at most once per period, per id.
type Throttle struct{ every time.Duration }

// NewThrottle makes a throttle.
func NewThrottle(every time.Duration) *Throttle { panic("not ported: leaves") }

// Due reports whether id may go now, and if so starts its period.
func (t *Throttle) Due(id int64) bool { panic("not ported: leaves") }

// DueAt is Due with the clock passed in.
func (t *Throttle) DueAt(id int64, now time.Time) bool { panic("not ported: leaves") }

// AuditSampler admits one audit entry per key per period and counts what it held back.
type AuditSampler[K comparable] struct{ every time.Duration }

// NewAuditSampler makes a sampler.
func NewAuditSampler[K comparable](every time.Duration) *AuditSampler[K] {
	panic("not ported: leaves")
}

// Admit returns how many tries the entry stands for when one may be written now.
func (s *AuditSampler[K]) Admit(key K) (tries uint64, ok bool) { panic("not ported: leaves") }

// AdmitAt is Admit with the clock passed in.
func (s *AuditSampler[K]) AdmitAt(key K, now time.Time) (tries uint64, ok bool) {
	panic("not ported: leaves")
}

// GiveBack returns tries when the entry could not be written.
func (s *AuditSampler[K]) GiveBack(key K, tries uint64) { panic("not ported: leaves") }

// AgentChange is a kind of agent-management change, for denial counts and audit sampling.
type AgentChange int

// The agent changes, in the order of the Rust enum; Label is the metrics label and
// DeniedAction the audit action.
const (
	ChangeCreate AgentChange = iota
	ChangeDescribe
	ChangeMintKey
	ChangeRevokeKey
)

func (c AgentChange) Label() string        { panic("not ported: leaves") }
func (c AgentChange) DeniedAction() string { panic("not ported: leaves") }

// Denial is why an agent-management change was refused.
type Denial int

const (
	DenialForbidden Denial = iota
	DenialRateLimited
)

func (d Denial) Label() string { panic("not ported: leaves") }

// StreamTracker caps the open SSE streams per agent.
type StreamTracker struct{ max int }

// NewStreamTracker makes a tracker.
func NewStreamTracker(maxPerAgent int) *StreamTracker { panic("not ported: leaves") }

// Acquire takes a slot for agentID; release it with the returned func. False when full.
func (t *StreamTracker) Acquire(agentID int64) (release func(), ok bool) {
	panic("not ported: leaves")
}

// TotalActive counts the open streams.
func (t *StreamTracker) TotalActive() int { panic("not ported: leaves") }

// Metrics are the counters GET /api/v1/admin/metrics prints.
type Metrics struct {
	ActiveWaiters     atomic.Int64
	TotalRequests     atomic.Uint64
	AuthRateLimited   atomic.Uint64
	WebhookDeliveries atomic.Uint64
	WebhookFailures   atomic.Uint64
	RoutingMatched    atomic.Uint64
	RoutingFallback   atomic.Uint64
	RoutingUnroutable atomic.Uint64
	// agentMgmtDenied counts refused agent changes by change and denial.
	agentMgmtDenied [4][2]atomic.Uint64
}

// CountDenied counts one refused agent change.
func (m *Metrics) CountDenied(change AgentChange, denial Denial) { panic("not ported: leaves") }

// Denied returns the count for one change and denial.
func (m *Metrics) Denied(change AgentChange, denial Denial) uint64 { panic("not ported: leaves") }
