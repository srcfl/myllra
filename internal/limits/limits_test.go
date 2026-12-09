package limits

import (
	"net/netip"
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
	for k := range int64(PruneAbove + 1) {
		limiter.HitAt(k, t0)
	}
	limiter.HitAt(-1, t0.Add(61*second))
	if n := limiter.hits.Len(); n != 1 {
		t.Fatalf("%d keys left", n)
	}
}

// The failed sign-ins are a map a caller without a key fills, from addresses that all stay in
// use. A review measured 2.6 ms a hit once it held 60k of them, as every hit then looked at every
// key: 200k hits over 100k keys would have taken minutes.
func TestManyKeysInUseDoNotSlowEachHit(t *testing.T) {
	limiter := PerMinute[int64](60)
	t0 := time.Now()
	const live = 100_000
	start := time.Now()
	for k := range int64(live) {
		limiter.HitAt(k, t0)
	}
	for i := range int64(live) {
		// Over 100 s, so a minute passes and a sweep comes due.
		at := t0.Add(time.Duration(i) * time.Millisecond)
		limiter.HitAt(i, at)
		limiter.HitAt(live+i, at)
	}
	if took := time.Since(start); took > 2*time.Second {
		t.Fatalf("%d hits over %d keys took %s", 3*live, live, took)
	}
}

// A sweep looks at every key, and runs only when the keys have doubled since the last one or a
// minute has passed: its cost is spread over the calls in between.
func TestASweepRunsWhenTheKeysDoubledOrAMinutePassed(t *testing.T) {
	looks := 0
	keys := NewKeys[int](minute, func(time.Time, time.Time) bool { looks++; return false })
	t0 := time.Now()
	for i := range 3 * TrackAtMost {
		at := t0.Add(time.Duration(i) * 100 * time.Microsecond) // 30 s in all
		if _, held := keys.Get(i, at); !held {
			keys.Put(i, at)
		}
	}
	// Sweeps over 10k, 20k, 40k and 80k keys: 150k looks for 300k calls, where a look at every key
	// on every call past PruneAbove was some 25 billion.
	if looks > 2*TrackAtMost || keys.Len() != TrackAtMost {
		t.Fatalf("%d looks, %d keys", looks, keys.Len())
	}
	before := looks
	keys.Get(-1, t0.Add(2*minute))
	keys.Get(-1, t0.Add(2*minute+59*second))
	if looks-before != TrackAtMost {
		t.Fatalf("%d looks in a minute, want one sweep of %d", looks-before, TrackAtMost)
	}
}

// A key there is no room for is answered as one seen for the first time and is not kept; the
// keys held keep their counts, and a sweep a minute later makes room again.
func TestAKeyThereIsNoRoomForPassesUncounted(t *testing.T) {
	limiter := PerMinute[int64](1)
	t0 := time.Now()
	for k := range int64(TrackAtMost) {
		limiter.HitAt(k, t0)
	}
	if _, ok := limiter.HitAt(7, t0.Add(second)); ok {
		t.Fatal("a key it holds passed its limit")
	}
	for range 3 {
		if r, ok := limiter.HitAt(-1, t0.Add(second)); !ok {
			t.Fatalf("a key there is no room for was refused, Retry-After %d", r)
		}
	}
	if n := limiter.hits.Len(); n != TrackAtMost {
		t.Fatalf("%d keys held", n)
	}
	if _, ok := limiter.HitAt(-1, t0.Add(61*second)); !ok {
		t.Fatal("refused after the sweep")
	}
	if _, ok := limiter.HitAt(-1, t0.Add(62*second)); ok {
		t.Fatal("the key is not counted after the sweep made room")
	}
	if n := limiter.hits.Len(); n != 1 {
		t.Fatalf("%d keys held after the sweep", n)
	}
}

func TestThrottlesAndSamplersAnswerAKeyThereIsNoRoomForAsNew(t *testing.T) {
	throttle := NewThrottle(minute)
	sampler := NewAuditSampler[int64](minute)
	t0 := time.Now()
	for id := range int64(TrackAtMost) {
		throttle.DueAt(id, t0)
		sampler.AdmitAt(id, t0)
	}
	for range 3 {
		if !throttle.DueAt(-1, t0.Add(second)) {
			t.Fatal("the throttle holds back an id there is no room for")
		}
		if tries, ok := sampler.AdmitAt(-1, t0.Add(second)); !ok || tries != 0 {
			t.Fatalf("the sampler: (%d, %v) for a key there is no room for", tries, ok)
		}
	}
	if throttle.DueAt(1, t0.Add(second)) {
		t.Error("an id the throttle holds is due again within its period")
	}
	if _, ok := sampler.AdmitAt(1, t0.Add(second)); ok {
		t.Error("a key the sampler holds is admitted again within its period")
	}
	if throttle.last.Len() != TrackAtMost || sampler.seen.Len() != TrackAtMost {
		t.Fatalf("%d ids, %d keys held", throttle.last.Len(), sampler.seen.Len())
	}
}

// A limiter of an hour counts its hits for an hour, and says how long until the oldest leaves.
func TestALimiterMayHaveAWindowOfItsOwn(t *testing.T) {
	l := limiter{t: t, l: PerWindow[int64](2, time.Hour), t0: time.Now()}
	l.pass(1, 0)
	l.pass(1, 10*time.Minute)
	l.refuse(1, 59*time.Minute, 60)
	l.pass(1, time.Hour)
	l.refuse(1, time.Hour, 600)
	l.pass(1, 70*time.Minute)
}

// IPv4 addresses count apart, also mapped into IPv6; IPv6 addresses count by their /64.
func TestAddressesAreCountedByWhatOneClientHolds(t *testing.T) {
	for _, tc := range []struct{ ip, key string }{
		{"203.0.113.7", "203.0.113.7"},
		{"::ffff:203.0.113.7", "203.0.113.7"},
		{"127.0.0.1", "127.0.0.1"},
		{"2001:db8:1:2:aaaa:bbbb:cccc:dddd", "2001:db8:1:2::"},
		{"2001:db8:1:2::1", "2001:db8:1:2::"},
		{"fe80::1%eth0", "fe80::"},
		{"::1", "::"},
	} {
		if got := AddressKey(netip.MustParseAddr(tc.ip)); got != netip.MustParseAddr(tc.key) {
			t.Errorf("%s counts as %s, want %s", tc.ip, got, tc.key)
		}
	}
	if AddressKey(netip.MustParseAddr("2001:db8:1:3::1")) == AddressKey(netip.MustParseAddr("2001:db8:1:2::1")) {
		t.Error("two /64s count as one")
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
		ChangeCreate:     {"create", "agent.create_denied"},
		ChangeDescribe:   {"describe", "agent.describe_denied"},
		ChangeMintKey:    {"mint_key", "key.create_denied"},
		ChangeRevokeKey:  {"revoke_key", "key.revoke_denied"},
		ChangeUpdate:     {"update", "agent.update_denied"},
		ChangeRemove:     {"remove", "agent.remove_denied"},
		ChangeSetDefault: {"set_default", "agent.set_default_denied"},
		ChangeRename:     {"rename", "agent.rename_denied"},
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
