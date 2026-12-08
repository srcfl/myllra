package limits

import (
	"sync"
	"testing"
	"time"
)

const second = time.Second

// limiter is a RateLimiter under test, with a clock that starts at t0.
type limiter struct {
	t  *testing.T
	l  *RateLimiter[int64]
	t0 time.Time
}

func newLimiter(t *testing.T, max int) limiter {
	return limiter{t: t, l: PerMinute[int64](max), t0: time.Now()}
}

func (l limiter) pass(key int64, at time.Duration) {
	l.t.Helper()
	if r, ok := l.l.HitAt(key, l.t0.Add(at)); !ok {
		l.t.Fatalf("key %d at %s: refused, Retry-After %d", key, at, r)
	}
}

// refuse wants a refusal with retryAfter, or with any Retry-After when retryAfter is 0.
func (l limiter) refuse(key int64, at time.Duration, retryAfter uint64) {
	l.t.Helper()
	r, ok := l.l.HitAt(key, l.t0.Add(at))
	if ok || retryAfter != 0 && r != retryAfter {
		l.t.Fatalf("key %d at %s: got (%d, %v), want a refusal with Retry-After %d", key, at, r, ok, retryAfter)
	}
}

// limits.rs tests::allows_up_to_max_then_refuses
func TestAllowsUpToMaxThenRefuses(t *testing.T) {
	l := newLimiter(t, 3)
	for range 3 {
		l.pass(1, 0)
	}
	l.refuse(1, 0, 60)
}

func TestKeysAreCountedApart(t *testing.T) {
	l := newLimiter(t, 1)
	l.pass(1, 0)
	l.pass(2, 0)
	l.refuse(1, 0, 0)
}

func TestTheWindowSlides(t *testing.T) {
	l := newLimiter(t, 2)
	l.pass(7, 0)
	l.pass(7, 30*second)
	// At 45 s both hits are inside the window; the first leaves at 60 s.
	l.refuse(7, 45*second, 15)
	l.pass(7, 60*second)
	l.refuse(7, 61*second, 0)
	l.pass(7, 90*second)
}

func TestRetryAfterRoundsUpAndIsAtLeastOne(t *testing.T) {
	l := newLimiter(t, 1)
	l.pass(1, 0)
	l.refuse(1, 59_500*time.Millisecond, 1)
	l.refuse(1, 500*time.Millisecond, 60)
}

func TestARefusedHitIsNotCounted(t *testing.T) {
	l := newLimiter(t, 1)
	l.pass(1, 0)
	for s := time.Duration(1); s < 10; s++ {
		l.refuse(1, s*second, 0)
	}
	l.pass(1, 60*second)
}

// A time before the last hit (two goroutines that read the clock in one order and lock in the
// other) keeps that hit in the window, as Instant::saturating_duration_since does, and the wait
// runs from the earlier time.
func TestAnEarlierTimeKeepsTheHitInTheWindow(t *testing.T) {
	l := newLimiter(t, 1)
	l.pass(1, 0)
	l.refuse(1, -5*second, 65)
}

func TestKeysWithNoRecentHitAreDropped(t *testing.T) {
	limiter := PerMinute[int64](1)
	t0 := time.Now()
	for k := range int64(pruneAbove + 1) {
		limiter.HitAt(k, t0)
	}
	limiter.HitAt(-1, t0.Add(61*second))
	if len(limiter.hits) != 1 {
		t.Fatalf("%d keys left", len(limiter.hits))
	}
}

func TestTheAuditSamplerLetsOneThroughAWindowAndCountsTheRest(t *testing.T) {
	type key struct {
		person int64
		change AgentChange
	}
	sampler := NewAuditSampler[key](60 * second)
	t0 := time.Now()
	admit := func(k key, at time.Time, want uint64, wantOK bool) {
		t.Helper()
		if tries, ok := sampler.AdmitAt(k, at); tries != want || ok != wantOK {
			t.Fatalf("got (%d, %v), want (%d, %v)", tries, ok, want, wantOK)
		}
	}
	admit(key{1, ChangeCreate}, t0, 0, true)
	for s := time.Duration(1); s <= 5; s++ {
		admit(key{1, ChangeCreate}, t0.Add(s*second), 0, false)
	}
	// Another change, or another person, has a window of its own.
	admit(key{1, ChangeMintKey}, t0, 0, true)
	admit(key{2, ChangeCreate}, t0, 0, true)
	// After the window the next entry says how many it stands for, and the count starts over.
	admit(key{1, ChangeCreate}, t0.Add(60*second), 5, true)
	admit(key{1, ChangeCreate}, t0.Add(61*second), 0, false)
	admit(key{1, ChangeCreate}, t0.Add(120*second), 1, true)
}

func TestTriesGivenBackAreCountedByTheNextEntry(t *testing.T) {
	sampler := NewAuditSampler[int64](60 * second)
	t0 := time.Now()
	admit := func(at time.Time, want uint64, wantOK bool) {
		t.Helper()
		if tries, ok := sampler.AdmitAt(3, at); tries != want || ok != wantOK {
			t.Fatalf("got (%d, %v), want (%d, %v)", tries, ok, want, wantOK)
		}
	}
	admit(t0, 0, true)
	admit(t0.Add(1*second), 0, false)
	// The entry let through at 61 s held 1 back; its write fails, so it gives back both.
	admit(t0.Add(61*second), 1, true)
	sampler.GiveBack(3, 2)
	// The window stays shut: no write is tried again within it.
	admit(t0.Add(62*second), 0, false)
	// Two given back and one held.
	admit(t0.Add(121*second), 3, true)
}

func TestDeniedChangesCountApart(t *testing.T) {
	var m Metrics
	m.CountDenied(ChangeMintKey, DenialForbidden)
	m.CountDenied(ChangeMintKey, DenialForbidden)
	m.CountDenied(ChangeDescribe, DenialRateLimited)
	for _, c := range []struct {
		change AgentChange
		denial Denial
		want   uint64
	}{
		{ChangeMintKey, DenialForbidden, 2},
		{ChangeMintKey, DenialRateLimited, 0},
		{ChangeDescribe, DenialRateLimited, 1},
		{ChangeCreate, DenialForbidden, 0},
	} {
		if got := m.Denied(c.change, c.denial); got != c.want {
			t.Errorf("%s %s: %d", c.change.Label(), c.denial.Label(), got)
		}
	}
}

func TestThrottleFiresOncePerPeriod(t *testing.T) {
	throttle := NewThrottle(60 * second)
	t0 := time.Now()
	for _, c := range []struct {
		id   int64
		at   time.Duration
		want bool
	}{{1, 0, true}, {1, 59 * second, false}, {2, 0, true}, {1, 60 * second, true}, {1, 61 * second, false}} {
		if got := throttle.DueAt(c.id, t0.Add(c.at)); got != c.want {
			t.Fatalf("%d at %s: %v", c.id, c.at, got)
		}
	}
}

func TestLabelsAndActions(t *testing.T) {
	labels := map[AgentChange][2]string{
		ChangeCreate:    {"create", "agent.create_denied"},
		ChangeDescribe:  {"describe", "agent.describe_denied"},
		ChangeMintKey:   {"mint_key", "key.create_denied"},
		ChangeRevokeKey: {"revoke_key", "key.revoke_denied"},
	}
	for _, c := range AgentChanges {
		if got := [2]string{c.Label(), c.DeniedAction()}; got != labels[c] {
			t.Errorf("%d: %v", c, got)
		}
	}
	if DenialForbidden.Label() != "forbidden" || DenialRateLimited.Label() != "rate_limited" || len(Denials) != 2 {
		t.Fatal("denials")
	}
}

func TestStreamsAreCappedPerAgent(t *testing.T) {
	tracker := NewStreamTracker(2)
	releaseA, ok := tracker.Acquire(1)
	if !ok {
		t.Fatal("first")
	}
	releaseB, _ := tracker.Acquire(1)
	if _, ok := tracker.Acquire(1); ok {
		t.Fatal("a third stream for agent 1")
	}
	releaseC, ok := tracker.Acquire(2)
	if !ok || tracker.TotalActive() != 3 {
		t.Fatal(tracker.TotalActive())
	}
	releaseA()
	releaseA() // a second call gives back nothing more
	if tracker.TotalActive() != 2 {
		t.Fatal(tracker.TotalActive())
	}
	if _, ok := tracker.Acquire(1); !ok {
		t.Fatal("a slot was given back")
	}
	releaseB()
	releaseC()
	if tracker.TotalActive() != 1 || len(tracker.counts) != 1 {
		t.Fatal(tracker.TotalActive(), tracker.counts)
	}
}

func TestTheLimitersAreSafeForConcurrentUse(t *testing.T) {
	limiter := PerMinute[int64](800)
	tracker := NewStreamTracker(1000)
	var m Metrics
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for range 100 {
				limiter.Hit(1)
				release, _ := tracker.Acquire(1)
				release()
				m.CountDenied(ChangeCreate, DenialForbidden)
				m.TotalRequests.Add(1)
			}
		})
	}
	wg.Wait()
	if _, ok := limiter.Hit(1); ok {
		t.Fatal("800 hits from 8 goroutines spend a limit of 800")
	}
	if tracker.TotalActive() != 0 || m.Denied(ChangeCreate, DenialForbidden) != 800 || m.TotalRequests.Load() != 800 {
		t.Fatal(tracker.TotalActive(), m.Denied(ChangeCreate, DenialForbidden))
	}
}
