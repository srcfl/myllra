package limits

import (
	"net/netip"
	"sync"
	"sync/atomic"
	"time"
)

// The limits SPEC.md, "Limits & Security", sets, per server process.
const (
	// AgentPostsPerMinute is how many messages an agent posts at most a minute, done included.
	AgentPostsPerMinute = 120
	// HookPostsPerMinute is how many messages a hook posts at most a minute.
	HookPostsPerMinute = 60
	// ChannelCreatesPerMinute is how many channels one agent creates at most a minute.
	ChannelCreatesPerMinute = 30
	// HookCreatesPerMinute is how many hooks one agent creates at most a minute.
	HookCreatesPerMinute = 30
	// LeaseTakesPerMinute is how many leases one agent takes or renews at most a minute.
	LeaseTakesPerMinute = 60
	// StatusSetsPerMinute is how many times one agent sets a session's status at most a minute.
	StatusSetsPerMinute = 60
	// AttachmentUploadsPerMinute is how many files one agent uploads at most a minute.
	AttachmentUploadsPerMinute = 30
	// AgentManagementPerMinute is how many agent changes (create, describe, mint, revoke) one
	// person makes at most a minute.
	AgentManagementPerMinute = 10
	// DefaultAuthFailPerMinute is how many failed authentications one IP may have a minute
	// unless MYLLRA_AUTH_FAIL_LIMIT says otherwise.
	DefaultAuthFailPerMinute = 60
	// DefaultRegistrationsPerHour is how many OAuth clients one client address may register an
	// hour (POST /oauth/register) unless MYLLRA_REGISTER_LIMIT says otherwise. claude.ai
	// registers its connectors from its own servers, so a whole team's may share one address.
	DefaultRegistrationsPerHour = 60
	// DefaultSignInsPerMinute is how many sign-ins one client address may start a minute
	// (GET /oauth/authorize and GET /portal/login together) unless MYLLRA_SIGNIN_LIMIT says
	// otherwise.
	DefaultSignInsPerMinute = 60
	// MaxSSEStreamsPerAgent is how many streams (GET /api/v1/stream or GET /mcp) one agent holds
	// open at most.
	MaxSSEStreamsPerAgent = 20
	// SeenEvery is how often at most a "last seen" stamp is written for one agent or key.
	SeenEvery = 60 * time.Second
	// DenialAuditEvery is how often at most a refused agent change reaches the audit log for one
	// key (a person and a change for a 403, a person for a 429); the metrics count every one.
	DenialAuditEvery = 60 * time.Second
)

const minute = 60 * time.Second

// PruneAbove is how many keys a Keys holds before it sweeps out the ones it no longer needs.
const PruneAbove = 10_000

// TrackAtMost is how many keys a Keys holds at most. A key it has no room for (after the sweep,
// when one is due) is answered as a key seen for the first time and is not kept: it passes a
// RateLimiter, is due on a Throttle and is admitted by an AuditSampler, as if the limit were off
// for it. The keys it holds keep their counts, and a sweep once a period makes room again.
//
// Honest traffic does not use that many keys within a period. A caller without a key can, on the
// failed sign-ins of MYLLRA_AUTH_FAIL_LIMIT; auth.Authenticator.RecordFailure says why letting
// the keys there is no room for through is the answer that fails safe.
const TrackAtMost = 100_000

// Keys holds state per key for a limiter, a throttle or a sampler, and keeps itself small without
// making each call pay for every key it holds.
//
// Once it holds more than PruneAbove keys it sweeps out the stale ones, which looks at every key.
// A sweep runs only when the keys have doubled since the last one or a period has passed since
// it, so its cost is spread over the keys added since the last sweep, or over the period: many
// keys that all stay in use do not make every call look at all of them. It holds at most
// TrackAtMost keys. Not safe for concurrent use: its owner's lock guards it. Make one with
// NewKeys.
type Keys[K comparable, V any] struct {
	held  map[K]V
	every time.Duration
	stale func(v V, now time.Time) bool
	// swept is when the last sweep ran; grown is twice the keys it left, the count that makes the
	// next one due before every has passed.
	swept time.Time
	grown int
}

// NewKeys makes a Keys whose sweeps drop the keys stale says are of no more use at now. While it
// holds more than PruneAbove keys, a call sweeps once every has passed since the last sweep or
// the keys have doubled since.
func NewKeys[K comparable, V any](every time.Duration, stale func(v V, now time.Time) bool) Keys[K, V] {
	return Keys[K, V]{held: map[K]V{}, every: every, stale: stale}
}

// Get is key's state at now, after a sweep when one is due, and whether key is held.
func (k *Keys[K, V]) Get(key K, now time.Time) (v V, held bool) {
	k.sweep(now)
	v, held = k.held[key]
	return v, held
}

// Put keeps v as key's state. A key not held yet is not kept while TrackAtMost keys are held: the
// caller answers it as a key seen for the first time, and it is forgotten.
func (k *Keys[K, V]) Put(key K, v V) {
	if _, held := k.held[key]; held || len(k.held) < TrackAtMost {
		k.held[key] = v
	}
}

// Len is how many keys are held.
func (k *Keys[K, V]) Len() int { return len(k.held) }

// sweep drops the stale keys when it is time to: more than PruneAbove keys are held, and they
// have doubled since the last sweep or every has passed since it.
func (k *Keys[K, V]) sweep(now time.Time) {
	n := len(k.held)
	if n <= PruneAbove || n <= k.grown && since(now, k.swept) < k.every {
		return
	}
	for key, v := range k.held {
		if k.stale(v, now) {
			delete(k.held, key)
		}
	}
	k.swept, k.grown = now, 2*len(k.held)
}

// RateLimiter is a sliding window: at most max hits per key in any window, a minute unless it
// was made with another. It keeps the time of each hit, so the answer is exact, and a caller
// that is turned away learns when the oldest hit leaves. Safe for concurrent use; make one with
// PerMinute or PerWindow.
type RateLimiter[K comparable] struct {
	max    int
	window time.Duration
	mu     sync.Mutex
	hits   Keys[K, []time.Time]
}

// PerMinute makes a limiter of max hits a minute.
func PerMinute[K comparable](max int) *RateLimiter[K] { return PerWindow[K](max, minute) }

// PerWindow makes a limiter of max hits in any window.
func PerWindow[K comparable](max int, window time.Duration) *RateLimiter[K] {
	stale := func(hits []time.Time, now time.Time) bool {
		return len(hits) == 0 || since(now, hits[len(hits)-1]) >= window
	}
	return &RateLimiter[K]{max: max, window: window, hits: NewKeys[K](window, stale)}
}

// AddressKey is what a limit per client address counts ip under: an IPv4 address as it is, also
// one mapped into IPv6, and an IPv6 address by its /64, which is what one host or one home gets.
// Counted by the whole address, an IPv6 client would get a fresh limit with every address it
// takes from its /64.
func AddressKey(ip netip.Addr) netip.Addr {
	ip = ip.Unmap().WithZone("")
	if ip.Is6() {
		if prefix, err := ip.Prefix(64); err == nil {
			return prefix.Addr()
		}
	}
	return ip
}

// Hit counts a hit for key now. When the key is over its limit the hit is not counted, ok is
// false, and retryAfter is the whole seconds until a hit can pass again.
func (l *RateLimiter[K]) Hit(key K) (retryAfter uint64, ok bool) { return l.HitAt(key, time.Now()) }

// HitAt is Hit with the clock passed in.
func (l *RateLimiter[K]) HitAt(key K, now time.Time) (retryAfter uint64, ok bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	hits, _ := l.hits.Get(key, now)
	gone := 0
	for gone < len(hits) && since(now, hits[gone]) >= l.window {
		gone++
	}
	hits = append(hits[:0], hits[gone:]...)
	if len(hits) >= l.max {
		l.hits.Put(key, hits)
		wait := l.window
		if len(hits) > 0 {
			wait = since(hits[0].Add(l.window), now)
		}
		return wholeSeconds(wait), false
	}
	l.hits.Put(key, append(hits, now))
	return 0, true
}

// Throttle answers "is it time to write again?" at most once per period for each id. Safe for
// concurrent use; make one with NewThrottle.
type Throttle struct {
	every time.Duration
	mu    sync.Mutex
	last  Keys[int64, time.Time]
}

// NewThrottle makes a throttle that lets each id through once per every.
func NewThrottle(every time.Duration) *Throttle {
	return &Throttle{every: every, last: NewKeys[int64](every, func(last, now time.Time) bool {
		return since(now, last) >= every
	})}
}

// Due reports whether id may go now, and if so starts its period.
func (t *Throttle) Due(id int64) bool { return t.DueAt(id, time.Now()) }

// DueAt is Due with the clock passed in.
func (t *Throttle) DueAt(id int64, now time.Time) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if last, seen := t.last.Get(id, now); seen && since(now, last) < t.every {
		return false
	}
	t.last.Put(id, now)
	return true
}

// AuditSampler lets at most one audit entry through for each key in each period, and counts the
// ones it held back, so the next entry can say how many tries it stands for. An agent that loops
// on a refused call then costs the audit log one entry a period instead of one a try. Safe for
// concurrent use; make one with NewAuditSampler.
type AuditSampler[K comparable] struct {
	every time.Duration
	mu    sync.Mutex
	seen  Keys[K, *sample]
}

type sample struct {
	last time.Time
	held uint64
}

// NewAuditSampler makes a sampler that admits one entry per key per every.
func NewAuditSampler[K comparable](every time.Duration) *AuditSampler[K] {
	return &AuditSampler[K]{every: every, seen: NewKeys[K](every, func(entry *sample, now time.Time) bool {
		return since(now, entry.last) >= every
	})}
}

// Admit reports whether an entry for key may be written now (ok), and if so how many tries since
// the last written entry were held back. When one was written within the period, the try is
// counted as held back and ok is false.
func (s *AuditSampler[K]) Admit(key K) (tries uint64, ok bool) { return s.AdmitAt(key, time.Now()) }

// AdmitAt is Admit with the clock passed in.
func (s *AuditSampler[K]) AdmitAt(key K, now time.Time) (tries uint64, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	entry, seen := s.seen.Get(key, now)
	switch {
	case !seen:
		s.seen.Put(key, &sample{last: now})
		return 0, true
	case since(now, entry.last) < s.every:
		entry.held++
		return 0, false
	}
	tries, entry.last, entry.held = entry.held, now, 0
	return tries, true
}

// GiveBack counts tries as held back after all, for an entry that was let through and could not
// be written: the next entry for key then stands for them too. The period stays as it is, so a
// failing write is not tried again on every try.
func (s *AuditSampler[K]) GiveBack(key K, tries uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	entry, seen := s.seen.Get(key, now)
	if !seen {
		entry = &sample{last: now}
		s.seen.Put(key, entry)
	}
	entry.held += tries
}

// StreamTracker caps the open SSE streams per agent. Safe for concurrent use; make one with
// NewStreamTracker.
type StreamTracker struct {
	max    int
	mu     sync.Mutex
	counts map[int64]int
	total  atomic.Int64
}

// NewStreamTracker makes a tracker that lets each agent hold maxPerAgent streams.
func NewStreamTracker(maxPerAgent int) *StreamTracker {
	return &StreamTracker{max: maxPerAgent, counts: map[int64]int{}}
}

// Acquire takes a slot for agentID; false when the agent holds all it may. Call release when
// the stream ends; calling it again does nothing.
func (t *StreamTracker) Acquire(agentID int64) (release func(), ok bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.counts[agentID] >= t.max {
		return nil, false
	}
	t.counts[agentID]++
	t.total.Add(1)
	return sync.OnceFunc(func() { t.release(agentID) }), true
}

func (t *StreamTracker) release(agentID int64) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if count, held := t.counts[agentID]; held {
		if count <= 1 {
			delete(t.counts, agentID)
		} else {
			t.counts[agentID] = count - 1
		}
	}
	t.total.Add(-1)
}

// TotalActive counts the open streams of every agent.
func (t *StreamTracker) TotalActive() int { return int(t.total.Load()) }

// since is now - then, and zero when then is later: Instant::saturating_duration_since.
func since(now, then time.Time) time.Duration { return max(now.Sub(then), 0) }

// wholeSeconds rounds up, and never answers 0: a Retry-After of 0 invites a retry that fails
// again.
func wholeSeconds(wait time.Duration) uint64 {
	secs := uint64(wait / time.Second)
	if wait%time.Second > 0 {
		secs++
	}
	return max(secs, 1)
}
