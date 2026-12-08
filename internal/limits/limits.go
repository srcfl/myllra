package limits

import (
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
	// AgentManagementPerMinute is how many agent changes (create, describe, mint, revoke) one
	// person makes at most a minute.
	AgentManagementPerMinute = 10
	// DefaultAuthFailPerMinute is how many failed authentications one IP may have a minute
	// unless MYLLRA_AUTH_FAIL_LIMIT says otherwise.
	DefaultAuthFailPerMinute = 60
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

// pruneAbove is how many keys a map tracks before the ones with no recent hit are dropped.
const pruneAbove = 10_000

// RateLimiter is a sliding window: at most max hits per key in any minute. It keeps the time of
// each hit, so the answer is exact, and a caller that is turned away learns when the oldest hit
// leaves. Safe for concurrent use; make one with PerMinute.
type RateLimiter[K comparable] struct {
	max    int
	window time.Duration
	mu     sync.Mutex
	hits   map[K][]time.Time
}

// PerMinute makes a limiter of max hits a minute.
func PerMinute[K comparable](max int) *RateLimiter[K] {
	return &RateLimiter[K]{max: max, window: minute, hits: map[K][]time.Time{}}
}

// Hit counts a hit for key now. When the key is over its limit the hit is not counted, ok is
// false, and retryAfter is the whole seconds until a hit can pass again.
func (l *RateLimiter[K]) Hit(key K) (retryAfter uint64, ok bool) { return l.HitAt(key, time.Now()) }

// HitAt is Hit with the clock passed in.
func (l *RateLimiter[K]) HitAt(key K, now time.Time) (retryAfter uint64, ok bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.hits) > pruneAbove {
		for k, hits := range l.hits {
			if len(hits) == 0 || since(now, hits[len(hits)-1]) >= l.window {
				delete(l.hits, k)
			}
		}
	}
	hits := l.hits[key]
	gone := 0
	for gone < len(hits) && since(now, hits[gone]) >= l.window {
		gone++
	}
	hits = append(hits[:0], hits[gone:]...)
	l.hits[key] = hits
	if len(hits) >= l.max {
		wait := l.window
		if len(hits) > 0 {
			wait = since(hits[0].Add(l.window), now)
		}
		return wholeSeconds(wait), false
	}
	l.hits[key] = append(hits, now)
	return 0, true
}

// Throttle answers "is it time to write again?" at most once per period for each id. Safe for
// concurrent use; make one with NewThrottle.
type Throttle struct {
	every time.Duration
	mu    sync.Mutex
	last  map[int64]time.Time
}

// NewThrottle makes a throttle that lets each id through once per every.
func NewThrottle(every time.Duration) *Throttle {
	return &Throttle{every: every, last: map[int64]time.Time{}}
}

// Due reports whether id may go now, and if so starts its period.
func (t *Throttle) Due(id int64) bool { return t.DueAt(id, time.Now()) }

// DueAt is Due with the clock passed in.
func (t *Throttle) DueAt(id int64, now time.Time) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(t.last) > pruneAbove {
		for k, last := range t.last {
			if since(now, last) >= t.every {
				delete(t.last, k)
			}
		}
	}
	if last, seen := t.last[id]; seen && since(now, last) < t.every {
		return false
	}
	t.last[id] = now
	return true
}

// AuditSampler lets at most one audit entry through for each key in each period, and counts the
// ones it held back, so the next entry can say how many tries it stands for. An agent that loops
// on a refused call then costs the audit log one entry a period instead of one a try. Safe for
// concurrent use; make one with NewAuditSampler.
type AuditSampler[K comparable] struct {
	every time.Duration
	mu    sync.Mutex
	seen  map[K]*sample
}

type sample struct {
	last time.Time
	held uint64
}

// NewAuditSampler makes a sampler that admits one entry per key per every.
func NewAuditSampler[K comparable](every time.Duration) *AuditSampler[K] {
	return &AuditSampler[K]{every: every, seen: map[K]*sample{}}
}

// Admit reports whether an entry for key may be written now (ok), and if so how many tries since
// the last written entry were held back. When one was written within the period, the try is
// counted as held back and ok is false.
func (s *AuditSampler[K]) Admit(key K) (tries uint64, ok bool) { return s.AdmitAt(key, time.Now()) }

// AdmitAt is Admit with the clock passed in.
func (s *AuditSampler[K]) AdmitAt(key K, now time.Time) (tries uint64, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.seen) > pruneAbove {
		for k, entry := range s.seen {
			if since(now, entry.last) >= s.every {
				delete(s.seen, k)
			}
		}
	}
	entry, seen := s.seen[key]
	switch {
	case !seen:
		s.seen[key] = &sample{last: now}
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
	entry, seen := s.seen[key]
	if !seen {
		entry = &sample{last: time.Now()}
		s.seen[key] = entry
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
