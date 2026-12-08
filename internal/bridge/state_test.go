package bridge

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/srcfl/myllra/internal/jsonx"
)

// unlessStubbed runs fn, and skips the test when fn reaches code another unit has not ported
// yet (a "not ported" panic).
func unlessStubbed(t *testing.T, fn func()) {
	t.Helper()
	defer func() {
		if p := recover(); p != nil {
			if text, ok := p.(string); ok && strings.HasPrefix(text, "not ported") {
				t.Skip("needs another unit:", text)
			}
			panic(p)
		}
	}()
	fn()
}

func testRoute(name string, lifecycle Lifecycle) Route {
	return Route{Name: name, Adapter: AdapterClaude, Lifecycle: lifecycle}
}

func atTime(t *testing.T, raw string) time.Time {
	t.Helper()
	at, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil {
		t.Fatal(err)
	}
	return at
}

// state_tests::uuid_v4_has_valid_shape_and_version_bits
func TestUUIDv4HasValidShapeAndVersionBits(t *testing.T) {
	for range 100 {
		u := NewUUIDv4()
		if len(u) != 36 {
			t.Fatalf("length %d: %s", len(u), u)
		}
		parts := strings.Split(u, "-")
		if len(parts) != 5 || len(parts[0]) != 8 || len(parts[1]) != 4 || len(parts[2]) != 4 || len(parts[3]) != 4 || len(parts[4]) != 12 {
			t.Fatalf("shape: %s", u)
		}
		if !strings.HasPrefix(parts[2], "4") {
			t.Fatalf("version 4 expected: %s", u)
		}
		if !strings.ContainsAny(parts[3][:1], "89ab") {
			t.Fatalf("RFC 4122 variant expected: %s", u)
		}
		if strings.ToLower(u) != u {
			t.Fatalf("lower-case hex expected: %s", u)
		}
	}
	if NewUUIDv4() == NewUUIDv4() {
		t.Fatal("two UUIDs are the same")
	}
}

// state_tests::warm_thread_resumes_within_ttl_and_rotates_after_expiry
func TestWarmThreadResumesWithinTTLAndRotatesAfterExpiry(t *testing.T) {
	var s State
	warm := testRoute("claude-warm", LifecycleWarm)
	t0 := time.Now()

	id1, resume1 := s.ResolveThread(&warm, "thread-10", t0, 60)
	if resume1 {
		t.Fatal("the first dispatch resumed")
	}
	id2, resume2 := s.ResolveThread(&warm, "thread-10", t0.Add(30*time.Second), 60)
	if !resume2 || id2 != id1 {
		t.Fatalf("within the TTL: %s %v, want %s resumed", id2, resume2, id1)
	}
	// Idle from 30 s to 95 s: longer than 60 s.
	id3, resume3 := s.ResolveThread(&warm, "thread-10", t0.Add(95*time.Second), 60)
	if resume3 || id3 == id1 {
		t.Fatalf("after the TTL: %s %v, want a new session", id3, resume3)
	}
	rec := s.Threads["claude-warm:thread-10"]
	if rec.Dispatches != 1 || rec.SessionID != id3 || !rec.CreatedAt.Equal(t0.Add(95*time.Second)) {
		t.Fatalf("the new thread: %+v", rec)
	}
}

// state_tests::ephemeral_never_resumes_and_persistent_survives_long_idle
func TestEphemeralNeverResumesAndPersistentSurvivesLongIdle(t *testing.T) {
	var s State
	eph := testRoute("eph", LifecycleEphemeral)
	pers := testRoute("pers", LifecyclePersistent)
	t0 := time.Now()

	e1, r1 := s.ResolveThread(&eph, "msg-1", t0, 60)
	e2, r2 := s.ResolveThread(&eph, "msg-1", t0.Add(time.Second), 60)
	if r1 || r2 || e1 == e2 {
		t.Fatalf("ephemeral: %s %v, %s %v", e1, r1, e2, r2)
	}

	p1, pr1 := s.ResolveThread(&pers, "main", t0, 60)
	p2, pr2 := s.ResolveThread(&pers, "main", t0.Add(10*24*time.Hour), 60)
	if pr1 || !pr2 || p1 != p2 {
		t.Fatalf("persistent: %s %v, %s %v", p1, pr1, p2, pr2)
	}
	if got := s.Threads["pers:main"].Dispatches; got != 2 {
		t.Fatalf("dispatches %d, want 2", got)
	}
}

func TestAClosedThreadIsNeverResumed(t *testing.T) {
	var s State
	t0 := time.Now()
	for _, lifecycle := range []Lifecycle{LifecycleWarm, LifecyclePersistent} {
		route := testRoute("r-"+string(lifecycle), lifecycle)
		first, _ := s.ResolveThread(&route, "k", t0, 3600)
		s.MarkClosed(route.Name, "k")
		again, resumed := s.ResolveThread(&route, "k", t0.Add(time.Second), 3600)
		if resumed || again == first {
			t.Fatalf("%s: a closed thread resumed", lifecycle)
		}
		if s.Threads[ThreadMapKey(route.Name, "k")].Status != ThreadActive {
			t.Fatalf("%s: the new thread is not active", lifecycle)
		}
	}
}

func TestThreadKeysFollowReplyChains(t *testing.T) {
	var s State
	warm := testRoute("w", LifecycleWarm)
	pers := testRoute("p", LifecyclePersistent)
	ten := int64(10)
	eleven := int64(11)

	if got := s.ResolveThreadKey(&pers, 10, &ten); got != "persistent" {
		t.Fatalf("persistent: %s", got)
	}
	if got := s.ResolveThreadKey(&warm, 10, nil); got != "msg-10" {
		t.Fatalf("a new message: %s", got)
	}
	// A reply to a message the bridge has not seen: the parent's own thread.
	if got := s.ResolveThreadKey(&warm, 11, &ten); got != "msg-10" {
		t.Fatalf("an unknown parent: %s", got)
	}
	// Two hops: 12 replies to 11, which is on the thread of 10.
	s.RememberMessageThread(11, "msg-10")
	if got := s.ResolveThreadKey(&warm, 12, &eleven); got != "msg-10" {
		t.Fatalf("two hops: %s", got)
	}
}

func TestMessageThreadsKeepTheNewestIDs(t *testing.T) {
	var s State
	for id := int64(1); id <= maxMessageThreads+5; id++ {
		s.RememberMessageThread(id, "msg-"+strconv.FormatInt(id, 10))
	}
	if len(s.MessageThreads) != maxMessageThreads {
		t.Fatalf("%d ids kept", len(s.MessageThreads))
	}
	for id := int64(1); id <= 5; id++ {
		if _, ok := s.MessageThreads[id]; ok {
			t.Fatalf("#%d is still kept", id)
		}
	}
	if s.MessageThreads[maxMessageThreads+5] != "msg-2005" || s.MessageThreads[6] != "msg-6" {
		t.Fatal("the newest ids went")
	}
	// The smallest id goes, not the one written first.
	s.RememberMessageThread(-1, "old")
	if _, ok := s.MessageThreads[-1]; ok {
		t.Fatal("the smallest id stayed")
	}
}

func TestPruneExpiredClosesOnlyIdleThreadsOfTheRoutesGiven(t *testing.T) {
	t0 := atTime(t, "2026-12-08T10:00:00Z")
	s := State{Threads: map[string]ThreadRecord{
		"w:idle":  {Route: "w", ThreadKey: "idle", LastUsedAt: t0.Add(-61 * time.Second), Status: ThreadActive},
		"w:edge":  {Route: "w", ThreadKey: "edge", LastUsedAt: t0.Add(-60 * time.Second), Status: ThreadActive},
		"w:fresh": {Route: "w", ThreadKey: "fresh", LastUsedAt: t0, Status: ThreadActive},
		"p:old":   {Route: "p", ThreadKey: "old", LastUsedAt: t0.Add(-1000 * time.Hour), Status: ThreadActive},
	}}
	s.PruneExpired(t0, map[string]uint64{"w": 60})
	want := map[string]ThreadStatus{"w:idle": ThreadClosed, "w:edge": ThreadActive, "w:fresh": ThreadActive, "p:old": ThreadActive}
	for key, status := range want {
		if got := s.Threads[key].Status; got != status {
			t.Errorf("%s: %s, want %s", key, got, status)
		}
	}
}

func TestSessionIDsAreUpdatedOnlyForKnownThreads(t *testing.T) {
	var s State
	route := testRoute("agy", LifecycleWarm)
	s.ResolveThread(&route, "msg-1", time.Now(), 60)
	s.UpdateSessionID("agy", "msg-1", "conv-agy-789")
	s.UpdateSessionID("agy", "msg-2", "nobody")
	s.MarkClosed("agy", "msg-2")
	if len(s.Threads) != 1 || s.Threads["agy:msg-1"].SessionID != "conv-agy-789" {
		t.Fatalf("%+v", s.Threads)
	}
}

func TestListenerKeysAreTrimmedAndASCIILowerCase(t *testing.T) {
	if got := ListenerKey(" Fredrik-Claude ", "\tMacMini-Bridge\n"); got != "fredrik-claude:macmini-bridge" {
		t.Fatal(got)
	}
	// Only A to Z fold, as Rust's to_ascii_lowercase.
	if got := ListenerKey("ÅSA", "K"); got != "Åsa:k" {
		t.Fatal(got)
	}
	if !equalFoldASCII("MacMini", "macmini") || equalFoldASCII("Å", "å") || equalFoldASCII("k", "K") {
		t.Fatal("equalFoldASCII folds more than ASCII")
	}
	if ThreadMapKey("claude-warm", "msg-10") != "claude-warm:msg-10" {
		t.Fatal("thread key")
	}
}

func TestListenerCountersAndCursor(t *testing.T) {
	var s State
	t0 := atTime(t, "2026-12-08T10:00:00Z")
	s.recordAck("a:b", 7, t0)
	s.recordAck("a:b", 5, t0.Add(time.Second)) // never back
	s.recordError("a:b")
	s.recordDispatch("a:b", false, t0)
	s.recordDispatch("a:b", true, t0.Add(2*time.Second))
	got := s.Listeners["a:b"]
	if got.LastAckedID != 7 || got.Errors != 2 || got.Dispatched != 2 || !got.LastEventAt.Equal(t0.Add(2*time.Second)) {
		t.Fatalf("%+v", got)
	}
	if saturatingInc(^uint64(0)) != ^uint64(0) {
		t.Fatal("the counter wrapped")
	}
}

// goldenState is state_in.json of the Rust golden, read by serde_json and written back with
// to_vec_pretty by the Rust build.
func goldenState(t *testing.T) State {
	at := func(raw string) time.Time { return atTime(t, raw) }
	event := at("2026-12-08T10:00:00.123456789Z")
	return State{
		Listeners: map[string]ListenerState{
			"fredrik-claude:macmini-bridge": {LastAckedID: 42, LastEventAt: &event, Dispatched: 4, Errors: 1},
			"fredrik-agy:agy":               {},
		},
		Threads: map[string]ThreadRecord{
			"herdr-pane:persistent": {Route: "herdr-pane", ThreadKey: "persistent", SessionID: "11111111-2222-4333-8444-555555555555",
				CreatedAt: at("2020-01-01T00:00:00Z"), LastUsedAt: at("2020-01-01T00:00:00.5Z"), Dispatches: 7, Status: ThreadActive},
			"claude-warm:msg-5": {Route: "claude-warm", ThreadKey: "msg-5", SessionID: "aaaaaaaa-2222-4333-8444-555555555555",
				CreatedAt: at("2020-01-01T00:00:00.123456Z"), LastUsedAt: at("2020-01-01T02:00:00+02:00"), Dispatches: 1, Status: ThreadActive},
			"claude-warm:msg-10": {Route: "claude-warm", ThreadKey: "msg-10", SessionID: "conv-agy-789",
				CreatedAt: at("2026-12-08T09:00:00.000000001Z"), LastUsedAt: at("2999-01-01T00:00:00Z"), Dispatches: 2, Status: ThreadActive},
			"ops-exec:msg-7": {Route: "ops-exec", ThreadKey: "msg-7", SessionID: "bbbbbbbb-2222-4333-8444-555555555555",
				CreatedAt: at("2026-12-08T09:00:00.120Z"), LastUsedAt: at("2026-12-08T09:00:01.100Z"), Dispatches: 1, Status: ThreadClosed},
		},
		MessageThreads: map[int64]string{11: "msg-10", 5: "msg-5", 10: "msg-10", -3: "x", 100: "msg-100"},
	}
}

const goldenStateFile = `{
  "listeners": {
    "fredrik-agy:agy": {
      "last_acked_id": 0,
      "dispatched": 0,
      "errors": 0
    },
    "fredrik-claude:macmini-bridge": {
      "last_acked_id": 42,
      "last_event_at": "2026-12-08T10:00:00.123456789Z",
      "dispatched": 4,
      "errors": 1
    }
  },
  "threads": {
    "claude-warm:msg-10": {
      "route": "claude-warm",
      "thread_key": "msg-10",
      "session_id": "conv-agy-789",
      "created_at": "2026-12-08T09:00:00.000000001Z",
      "last_used_at": "2999-01-01T00:00:00Z",
      "dispatches": 2,
      "status": "active"
    },
    "claude-warm:msg-5": {
      "route": "claude-warm",
      "thread_key": "msg-5",
      "session_id": "aaaaaaaa-2222-4333-8444-555555555555",
      "created_at": "2020-01-01T00:00:00.123456Z",
      "last_used_at": "2020-01-01T00:00:00Z",
      "dispatches": 1,
      "status": "active"
    },
    "herdr-pane:persistent": {
      "route": "herdr-pane",
      "thread_key": "persistent",
      "session_id": "11111111-2222-4333-8444-555555555555",
      "created_at": "2020-01-01T00:00:00Z",
      "last_used_at": "2020-01-01T00:00:00.500Z",
      "dispatches": 7,
      "status": "active"
    },
    "ops-exec:msg-7": {
      "route": "ops-exec",
      "thread_key": "msg-7",
      "session_id": "bbbbbbbb-2222-4333-8444-555555555555",
      "created_at": "2026-12-08T09:00:00.120Z",
      "last_used_at": "2026-12-08T09:00:01.100Z",
      "dispatches": 1,
      "status": "closed"
    }
  },
  "message_threads": {
    "-3": "x",
    "5": "msg-5",
    "10": "msg-10",
    "11": "msg-10",
    "100": "msg-100"
  }
}`

func TestTheStateFileIsWrittenAsTheRustBuildWroteIt(t *testing.T) {
	s := goldenState(t)
	got, err := jsonx.MarshalPretty(&s)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != goldenStateFile {
		t.Fatalf("state file:\n%s\nwant:\n%s", got, goldenStateFile)
	}
	var empty State
	got, _ = jsonx.MarshalPretty(&empty)
	if want := "{\n  \"listeners\": {},\n  \"threads\": {},\n  \"message_threads\": {}\n}"; string(got) != want {
		t.Fatalf("empty state file:\n%s", got)
	}
}

func TestAStateFileThatIsNotThereIsAnEmptyState(t *testing.T) {
	s, err := LoadState(filepath.Join(t.TempDir(), "no", "bridge.json"))
	if err != nil {
		t.Fatal(err)
	}
	if len(s.Listeners)+len(s.Threads)+len(s.MessageThreads) != 0 {
		t.Fatalf("%+v", s)
	}
	// It can be used as it is.
	s.recordAck("a:b", 1, time.Now())
	s.RememberMessageThread(1, "msg-1")
	route := testRoute("r", LifecycleWarm)
	s.ResolveThread(&route, "msg-1", time.Now(), 60)
}

func TestTheStateFileRoundTrips(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state", "bridge.json")
	unlessStubbed(t, func() {
		s := goldenState(t)
		if err := SaveState(path, &s); err != nil {
			t.Fatal(err)
		}
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if mode := info.Mode().Perm(); mode != 0o600 {
			t.Fatalf("mode %o, want 600", mode)
		}
		if dir, _ := os.Stat(filepath.Dir(path)); dir.Mode().Perm() != 0o700 {
			t.Fatalf("folder mode %o, want 700", dir.Mode().Perm())
		}
		raw, _ := os.ReadFile(path)
		if string(raw) != goldenStateFile {
			t.Fatalf("file:\n%s", raw)
		}
		back, err := LoadState(path)
		if err != nil {
			t.Fatal(err)
		}
		again, _ := jsonx.MarshalPretty(&back)
		if string(again) != goldenStateFile {
			t.Fatalf("read back:\n%s", again)
		}
	})
}

// The texts are serde_json's, from the Rust build.
func TestABrokenStateFileSaysWhy(t *testing.T) {
	dir := t.TempDir()
	cases := []struct{ body, want string }{
		{`{`, "EOF while parsing an object at line 1 column 1"},
		{`{"listeners":{"a:b":{"dispatched":1}}}`, "missing field `last_acked_id` at line 1 column 36"},
		{`"x"`, `invalid type: string "x", expected struct BridgeState at line 1 column 3`},
		{`{"listeners":[]}`, "invalid type: sequence, expected a map at line 1 column 13"},
		{`{"threads":{"r:k":3}}`, "invalid type: integer `3`, expected struct ThreadRecord at line 1 column 19"},
		{`{"threads":{"r:k":{"route":"r","thread_key":"k","session_id":"s","created_at":"2020-01-01T00:00:00Z","last_used_at":"2020-01-01T00:00:00Z","dispatches":1,"status":"open"}}}`,
			"unknown variant `open`, expected `active` or `closed` at line 1 column 169"},
		// serde_json adds " at line 1 column 21", the key's place, which jsonx does not give for
		// a map key.
		{`{"message_threads":{"x":"y"}}`, "invalid value: expected key to be a number in quotes"},
	}
	for i, c := range cases {
		path := filepath.Join(dir, strconv.Itoa(i)+".json")
		if err := os.WriteFile(path, []byte(c.body), 0o600); err != nil {
			t.Fatal(err)
		}
		unlessStubbed(t, func() {
			_, err := LoadState(path)
			if want := path + " is not valid bridge state JSON: " + c.want; err == nil || err.Error() != want {
				t.Errorf("got %v\nwant %s", err, want)
			}
		})
	}
	// Unknown fields are left alone.
	path := filepath.Join(dir, "extra.json")
	_ = os.WriteFile(path, []byte(`{"listeners":{},"extra":1}`), 0o600)
	unlessStubbed(t, func() {
		if _, err := LoadState(path); err != nil {
			t.Fatal(err)
		}
	})
}

func TestAStateFileThatIsNoTextCannotBeRead(t *testing.T) {
	path := filepath.Join(t.TempDir(), "bridge.json")
	_ = os.WriteFile(path, []byte{'{', 0xff, '}'}, 0o600)
	_, err := LoadState(path)
	if want := "could not read " + path + ": stream did not contain valid UTF-8"; err == nil || err.Error() != want {
		t.Fatalf("got %v", err)
	}
}

func TestMessageIDKeysAreJSONIntegers(t *testing.T) {
	good := map[string]int64{"0": 0, "5": 5, "-3": -3, "9223372036854775807": 1<<63 - 1, "-9223372036854775808": -1 << 63}
	for key, want := range good {
		if got, ok := messageIDKey(key); !ok || got != want {
			t.Errorf("%q: %d %v", key, got, ok)
		}
	}
	for _, key := range []string{"", "-", "+5", " 5", "05", "-05", "5.0", "1e3", "x", "9223372036854775808"} {
		if _, ok := messageIDKey(key); ok {
			t.Errorf("%q is a key", key)
		}
	}
}

func TestThreadStatusReadsOnlyItsTwoWords(t *testing.T) {
	var s ThreadStatus
	if err := s.UnmarshalText([]byte("closed")); err != nil || s != ThreadClosed {
		t.Fatal(s, err)
	}
	err := s.UnmarshalText([]byte("Active"))
	if err == nil || err.Error() != "unknown variant `Active`, expected `active` or `closed`" {
		t.Fatal(err)
	}
}
