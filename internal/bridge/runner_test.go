package bridge

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/cli/cmdenv"
	"github.com/srcfl/myllra/internal/client"
	"github.com/srcfl/myllra/internal/jsonx"
)

func runnerListener() Listener {
	return Listener{
		Agent:   "fredrik-claude",
		Session: "macmini-bridge",
		Skills:  []SkillEntry{{Name: "macmini-claude", About: "Mac Mini"}},
	}
}

func boxed[T any](v T) *T { return &v }

func runnerRoute() Route {
	return Route{
		Name:                   "r1",
		MatchSkill:             boxed("macmini-claude"),
		Adapter:                AdapterClaude,
		Lifecycle:              LifecycleWarm,
		MaxDispatchesPerMinute: boxed(uint32(2)),
	}
}

func writtenBy(handle, owner, session string) api.Author {
	return api.Author{Kind: api.AuthorAgent, Handle: handle, Name: handle, Owner: owner, Session: session}
}

func runnerMessage() api.Message {
	return api.Message{
		ID:        10,
		Channel:   "own-fredrik",
		Author:    writtenBy("fredrik-agy", "fredrik", "agy-myllra"),
		Text:      "@macmini-claude check build",
		Ask:       true,
		Mentions:  []string{"macmini-claude"},
		CreatedAt: time.Now(),
	}
}

// runner_tests::route_matching_respects_untrusted_own_and_skill
func TestRouteMatchingRespectsUntrustedOwnAndSkill(t *testing.T) {
	listener := runnerListener()
	route := runnerRoute()
	route.MatchChannel = boxed("own")
	msg := runnerMessage()

	if !MatchesRoute(&route, &listener, &msg) {
		t.Fatal("own channel, skill mentioned")
	}
	msg.UntrustedExternal = true
	if MatchesRoute(&route, &listener, &msg) {
		t.Fatal("untrusted text went through")
	}
	route.AllowUntrustedExternal = true
	if !MatchesRoute(&route, &listener, &msg) {
		t.Fatal("allow_untrusted_external")
	}
	msg.Mentions = []string{"other-skill"}
	if MatchesRoute(&route, &listener, &msg) {
		t.Fatal("another skill")
	}
}

// runner_tests::a_copy_relayed_from_another_person_runs_an_own_route_only_when_it_opts_in
func TestACopyRelayedFromAnotherPersonRunsAnOwnRouteOnlyWhenItOptsIn(t *testing.T) {
	listener := runnerListener()
	route := runnerRoute()
	route.MatchChannel = boxed("own")
	msg := runnerMessage()
	msg.RelayedFrom = &api.RelayedFrom{Channel: "deals", MessageID: 7}
	check := func(want bool, what string) {
		t.Helper()
		if got := MatchesRoute(&route, &listener, &msg); got != want {
			t.Fatalf("%s: %v", what, got)
		}
	}
	// A copy one of fredrik's own agents passed on still counts as his own.
	check(true, "his own agent's copy")

	msg.Author = writtenBy("viktor-a", "viktor", "default")
	check(false, "another person's copy")
	route.AllowRelayed = true
	check(true, "allow_relayed")

	// Naming the own channel by its full name is the same.
	route.AllowRelayed = false
	route.MatchChannel = boxed("own-fredrik")
	check(false, "own-fredrik")
	route.AllowRelayed = true
	check(true, "own-fredrik, allow_relayed")

	// A route on no channel is not affected.
	route.AllowRelayed = false
	route.MatchChannel = nil
	check(true, "no channel")
	// Nor is a post another person wrote that is no copy.
	route.MatchChannel = boxed("own")
	msg.RelayedFrom = nil
	check(true, "no copy")

	// A copy from a hook is never the person's own.
	msg.RelayedFrom = &api.RelayedFrom{Channel: "deals", MessageID: 7}
	msg.Author = api.Author{Kind: api.AuthorHook, Name: "ci", Owner: "fredrik"}
	check(false, "a hook's copy")
}

func TestRouteConditionsEach(t *testing.T) {
	listener := runnerListener()
	msg := runnerMessage()
	msg.Channel = "Ops"
	msg.Ask = false
	msg.Mentions = []string{"Fredrik-Claude"}
	cases := []struct {
		name  string
		route Route
		want  bool
	}{
		{"nothing set", Route{}, true},
		{"only asks", Route{OnlyAsks: true}, false},
		{"this listener", Route{MatchListener: boxed("MacMini-Bridge")}, true},
		{"another listener", Route{MatchListener: boxed("other")}, false},
		{"this channel", Route{MatchChannel: boxed("ops")}, true},
		{"another channel", Route{MatchChannel: boxed("dev")}, false},
		{"own, not an own channel", Route{MatchChannel: boxed("OWN")}, false},
		{"the agent", Route{MatchAgent: boxed("fredrik-claude")}, true},
		{"another agent", Route{MatchAgent: boxed("fredrik-agy")}, false},
		{"a skill not named", Route{MatchSkill: boxed("macmini-claude")}, false},
	}
	for _, c := range cases {
		if got := MatchesRoute(&c.route, &listener, &msg); got != c.want {
			t.Errorf("%s: %v", c.name, got)
		}
	}
}

// runner_tests::self_echo_and_rate_limiter_protect_against_loops
func TestSelfEchoAndRateLimiterProtectAgainstLoops(t *testing.T) {
	listener := runnerListener()
	all := []Listener{listener}
	msg := runnerMessage()
	if IsBridgeSelf(&msg, &listener, all) {
		t.Fatal("another agent's message counts as the bridge's own")
	}
	msg.Author = writtenBy("Fredrik-Claude", "fredrik", "MacMini-Bridge")
	if !IsBridgeSelf(&msg, &listener, all) {
		t.Fatal("the listener's own message")
	}
	// Another listener of the same bridge, and the same agent in another session.
	other := Listener{Agent: "fredrik-agy", Session: "agy-myllra"}
	msg.Author = writtenBy("fredrik-agy", "fredrik", "agy-myllra")
	if !IsBridgeSelf(&msg, &listener, []Listener{listener, other}) {
		t.Fatal("another listener's message")
	}
	msg.Author = writtenBy("fredrik-claude", "fredrik", "laptop")
	if IsBridgeSelf(&msg, &listener, all) {
		t.Fatal("the agent from another session")
	}
	msg.Author = api.Author{Kind: api.AuthorHook, Name: "fredrik-claude", Owner: "fredrik"}
	if IsBridgeSelf(&msg, &listener, all) {
		t.Fatal("a hook")
	}

	route := runnerRoute()
	guard := newRouteGuard(1, *route.MaxDispatchesPerMinute)
	if guard.reserve(route.Name) != nil || guard.reserve(route.Name) != nil {
		t.Fatal("within the limit")
	}
	err := guard.reserve(route.Name)
	if err == nil || err.Error() != `route "r1" hit rate limit (2 dispatches/min)` {
		t.Fatal(err)
	}
	// A minute later the slots are free again.
	guard.started[0] = guard.started[0].Add(-61 * time.Second)
	if guard.reserve(route.Name) != nil {
		t.Fatal("the oldest dispatch is over a minute old")
	}
}

// runner_tests::the_bridge_header_names_the_adapters_that_serve_the_listener
func TestTheBridgeHeaderNamesTheAdaptersThatServeTheListener(t *testing.T) {
	listener := runnerListener()
	claude := runnerRoute()
	agy := runnerRoute()
	agy.Adapter = AdapterAntigravity
	other := runnerRoute()
	other.Adapter = AdapterHerdr
	other.MatchListener = boxed("another-session")
	twice := runnerRoute()
	twice.MatchListener = boxed("MacMini-Bridge")
	cfg := Config{Listeners: []Listener{listener}, Routes: []Route{agy, claude, other, twice}}
	// Claude once, agy once, and not the route of another session; sorted.
	if got := listenerAdapters(&cfg, &listener); !slices.Equal(got, []string{"antigravity", "claude"}) {
		t.Fatal(got)
	}
	cfg.Routes = nil
	if got := listenerAdapters(&cfg, &listener); len(got) != 0 {
		t.Fatal(got)
	}
}

// runner_tests::the_ended_worker_note_says_how_and_where
func TestTheEndedWorkerNoteSaysHowAndWhere(t *testing.T) {
	text := endedWorkerNote("fixer", WorkerEnd{Kind: "exited", Code: boxed(int32(3))}, nil, "mac/bridge")
	want := "myllra bridge: the worker for route fixer ended (exit code 3) without closing this ask. I released the claim, so another agent can take it."
	if text != want {
		t.Fatalf("%q", text)
	}
	text = endedWorkerNote("fixer", WorkerEnd{Kind: "timed_out", Secs: 300}, boxed("/state/worktrees/fixer/msg-9"), "mac/bridge")
	if !strings.Contains(text, "timed out after 300 s") || !strings.HasSuffix(text, " It left changes; its worktree is kept at /state/worktrees/fixer/msg-9 on mac/bridge.") {
		t.Fatalf("%q", text)
	}
}

// countingClaimer counts claims.
type countingClaimer struct{ n atomic.Int32 }

func (c *countingClaimer) Claim(ctx context.Context, id int64, req *api.ClaimRequest) (client.Reply[api.ClaimResponse], error) {
	c.n.Add(1)
	return client.Reply[api.ClaimResponse]{}, nil
}

// runner_tests::a_claim_is_renewed_while_the_work_runs
func TestAClaimIsRenewedWhileTheWorkRuns(t *testing.T) {
	var c countingClaimer
	out := renewingClaim(context.Background(), &c, 12, 100*time.Millisecond, func(string) {}, func() string {
		time.Sleep(550 * time.Millisecond)
		return "done"
	})
	if out != "done" {
		t.Fatal(out)
	}
	if n := c.n.Load(); n < 4 || n > 6 {
		t.Fatalf("renewed %d times", n)
	}
	// Work done before the first tick claims nothing.
	c.n.Store(0)
	renewingClaim(context.Background(), &c, 12, time.Minute, func(string) {}, func() int { return 0 })
	if c.n.Load() != 0 {
		t.Fatal("claimed")
	}
}

// ---- the loop, against a fake server and a fake worker ----

// fakeMyllra answers the runner's calls from what a test put in it, and logs them.
type fakeMyllra struct {
	mu       sync.Mutex
	log      []string
	waits    []api.WaitResponse
	claims   map[int64]error
	messages map[int64]api.Message
	posts    []api.PostRequest
	acks     []int64
	ackErr   error
	// streams are what Follow does, one after another; after the last it waits for ctx.
	streams []func(last *int64, fn func(client.Event) error) error
	follows []string
	acked   chan int64
}

func (f *fakeMyllra) record(format string, args ...any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.log = append(f.log, fmt.Sprintf(format, args...))
}

func (f *fakeMyllra) calls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.log)
}

func (f *fakeMyllra) SetSkill(ctx context.Context, name string, req *api.SetSkillRequest) (client.Reply[api.SkillsResponse], error) {
	f.record("skill %s %s", name, req.About)
	return client.Reply[api.SkillsResponse]{}, nil
}

func (f *fakeMyllra) Wait(ctx context.Context, q *api.WaitQuery) (client.Reply[api.WaitResponse], error) {
	f.record("wait timeout=%d limit=%d ack=%v", *q.Timeout, *q.Limit, *q.Ack)
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.waits) == 0 {
		return client.Reply[api.WaitResponse]{}, nil
	}
	next := f.waits[0]
	f.waits = f.waits[1:]
	return client.Reply[api.WaitResponse]{Value: next}, nil
}

func (f *fakeMyllra) Ack(ctx context.Context, upTo int64) (client.Reply[api.AckResponse], error) {
	f.record("ack %d", upTo)
	f.mu.Lock()
	err := f.ackErr
	if err == nil {
		f.acks = append(f.acks, upTo)
	}
	f.mu.Unlock()
	if err == nil && f.acked != nil {
		f.acked <- upTo
	}
	return client.Reply[api.AckResponse]{Value: api.AckResponse{Cursor: upTo}}, err
}

func (f *fakeMyllra) Claim(ctx context.Context, id int64, req *api.ClaimRequest) (client.Reply[api.ClaimResponse], error) {
	f.record("claim %d", id)
	f.mu.Lock()
	defer f.mu.Unlock()
	return client.Reply[api.ClaimResponse]{}, f.claims[id]
}

func (f *fakeMyllra) Message(ctx context.Context, id int64) (client.Reply[api.MessageResponse], error) {
	f.record("message %d", id)
	f.mu.Lock()
	defer f.mu.Unlock()
	msg, ok := f.messages[id]
	if !ok {
		return client.Reply[api.MessageResponse]{}, errors.New("no such message")
	}
	return client.Reply[api.MessageResponse]{Value: api.MessageResponse{Message: msg}}, nil
}

func (f *fakeMyllra) Release(ctx context.Context, id int64) error {
	f.record("release %d", id)
	return nil
}

func (f *fakeMyllra) Post(ctx context.Context, channel string, req *api.PostRequest) (client.Reply[api.PostResponse], error) {
	f.record("post %s", channel)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.posts = append(f.posts, *req)
	return client.Reply[api.PostResponse]{}, nil
}

func (f *fakeMyllra) Follow(ctx context.Context, last *int64, fn func(client.Event) error) error {
	from := "none"
	if last != nil {
		from = fmt.Sprint(*last)
	}
	f.mu.Lock()
	f.follows = append(f.follows, from)
	var stream func(*int64, func(client.Event) error) error
	if len(f.streams) > 0 {
		stream, f.streams = f.streams[0], f.streams[1:]
	}
	f.mu.Unlock()
	if stream == nil {
		<-ctx.Done()
		return ctx.Err()
	}
	return stream(last, fn)
}

// fakeDispatch is the dispatcher: it keeps each request and answers from results, in order, else
// with a clean exit.
type fakeDispatch struct {
	mu      sync.Mutex
	reqs    []DispatchRequest
	results []workerResult
}

func (w *fakeDispatch) dispatch(ctx context.Context, req DispatchRequest) (DispatchOutcome, *DispatchFailure) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.reqs = append(w.reqs, req)
	if len(w.results) == 0 {
		return DispatchOutcome{End: WorkerEnd{Kind: "exited", Code: boxed(int32(0))}}, nil
	}
	next := w.results[0]
	w.results = w.results[1:]
	return next.out, next.fail
}

func (w *fakeDispatch) requests() []DispatchRequest {
	w.mu.Lock()
	defer w.mu.Unlock()
	return slices.Clone(w.reqs)
}

// memState keeps what the runner writes, in place of the state file.
type memState struct {
	mu    sync.Mutex
	saves int
	last  string
	fail  error
}

func (m *memState) save(path string, s *State) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.fail != nil {
		return m.fail
	}
	b, err := jsonx.MarshalPretty(s)
	if err != nil {
		return err
	}
	m.saves++
	m.last = string(b)
	return nil
}

// loopHarness is a runner with fakes for everything outside it.
type loopHarness struct {
	rn     *runner
	srv    *fakeMyllra
	worker *fakeDispatch
	state  *memState
	l      *listenerRun
	mu     sync.Mutex
	notes  []string
}

func (h *loopHarness) noted() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.notes)
}

// newLoopHarness runs routes for runnerListener. A route that runs one process per message is an
// ephemeral exec or claude route; every route has the default limits and a TTL of 30 minutes.
func newLoopHarness(routes ...Route) *loopHarness {
	listener := runnerListener()
	cfg := &Config{Listeners: []Listener{listener}, Routes: routes}
	h := &loopHarness{srv: &fakeMyllra{claims: map[int64]error{}, messages: map[int64]api.Message{}}, worker: &fakeDispatch{}, state: &memState{}}
	h.rn = &runner{
		cfg:           cfg,
		routeTTLs:     map[string]uint64{},
		stateDir:      "/state",
		home:          boxed("/home/f"),
		store:         &stateStore{path: "/state/bridge.json", save: h.state.save},
		dispatch:      h.worker.dispatch,
		now:           time.Now,
		firstPause:    time.Millisecond,
		lastPause:     4 * time.Millisecond,
		skillEvery:    time.Hour,
		shutdownGrace: time.Minute,
	}
	h.rn.note = func(text string) {
		h.mu.Lock()
		defer h.mu.Unlock()
		h.notes = append(h.notes, text)
	}
	for _, route := range routes {
		route.Lifecycle = lifecycleOf(&route)
		if route.Lifecycle == LifecycleWarm {
			h.rn.routeTTLs[route.Name] = 1800
		}
		h.rn.plans = append(h.rn.plans, &routePlan{
			route:      route,
			ttl:        1800,
			workdir:    route.Workdir,
			oneProcess: route.Lifecycle == LifecycleEphemeral && (route.Adapter == AdapterExec || route.Adapter == AdapterClaude),
			guard:      newRouteGuard(1, 20),
		})
	}
	h.l = &listenerRun{Listener: listener, key: ListenerKey(listener.Agent, listener.Session), srv: h.srv}
	return h
}

func (h *loopHarness) listenerState() ListenerState {
	var st ListenerState
	h.rn.store.with(func(s *State) { st = s.Listeners[h.l.key] })
	return st
}

func (h *loopHarness) thread(key string) ThreadRecord {
	var rec ThreadRecord
	h.rn.store.with(func(s *State) { rec = s.Threads[key] })
	return rec
}

func replyOf(msg api.Message, id, to int64) api.Message {
	msg.ID = id
	msg.ReplyTo = &to
	msg.Ask = false
	return msg
}

func TestAWarmThreadCarriesAReplyChainThroughTheBridgesOwnReplies(t *testing.T) {
	route := runnerRoute()
	route.Workdir = boxed("/repo")
	h := newLoopHarness(route)
	ctx := context.Background()
	ask := runnerMessage()
	ask.Ask = false

	if err := h.rn.handle(ctx, h.l, &ask); err != nil {
		t.Fatal(err)
	}
	followUp := replyOf(ask, 11, 10)
	if err := h.rn.handle(ctx, h.l, &followUp); err != nil {
		t.Fatal(err)
	}
	// The bridge's own answer to 11 is not dispatched, but stays on the thread,
	echo := replyOf(ask, 12, 11)
	echo.Author = writtenBy("fredrik-claude", "fredrik", "macmini-bridge")
	if err := h.rn.handle(ctx, h.l, &echo); err != nil {
		t.Fatal(err)
	}
	// so a reply to it resumes the same thread.
	third := replyOf(ask, 13, 12)
	if err := h.rn.handle(ctx, h.l, &third); err != nil {
		t.Fatal(err)
	}

	reqs := h.worker.requests()
	if len(reqs) != 3 {
		t.Fatalf("%d dispatches", len(reqs))
	}
	first := reqs[0]
	if first.ThreadKey != "msg-10" || first.IsResume || first.Msg.ID != 10 || first.ListenerAgent != "fredrik-claude" ||
		first.ListenerSession != "macmini-bridge" || first.StateDir != "/state" || *first.Home != "/home/f" || *first.Workdir != "/repo" ||
		first.Brief != nil || first.Route.Name != "r1" {
		t.Fatalf("first: %+v", first)
	}
	for i, r := range reqs[1:] {
		if r.ThreadKey != "msg-10" || !r.IsResume || r.ThreadID != first.ThreadID {
			t.Fatalf("dispatch %d: %s %v %s, want resumed %s", i+2, r.ThreadKey, r.IsResume, r.ThreadID, first.ThreadID)
		}
	}
	if rec := h.thread("r1:msg-10"); rec.Dispatches != 3 || rec.Status != ThreadActive {
		t.Fatalf("%+v", rec)
	}
	st := h.listenerState()
	if st.Dispatched != 3 || st.Errors != 0 || st.LastEventAt == nil {
		t.Fatalf("%+v", st)
	}
	var threads map[int64]string
	h.rn.store.with(func(s *State) { threads = maps.Clone(s.MessageThreads) })
	for _, id := range []int64{10, 11, 12, 13} {
		if threads[id] != "msg-10" {
			t.Fatalf("message threads %v", threads)
		}
	}
	if len(h.noted()) != 0 || len(h.srv.calls()) != 0 {
		t.Fatalf("notes %q, calls %q", h.noted(), h.srv.calls())
	}
}

func TestAnEphemeralThreadClosesAndTheRuntimesSessionIsKept(t *testing.T) {
	eph := Route{Name: "eph", Adapter: AdapterExec, Lifecycle: LifecycleEphemeral, MatchChannel: boxed("ops")}
	agy := Route{Name: "agy", Adapter: AdapterAntigravity, Lifecycle: LifecycleWarm, MatchChannel: boxed("ops")}
	h := newLoopHarness(eph, agy)
	h.worker.results = []workerResult{
		{out: DispatchOutcome{End: WorkerEnd{Kind: "exited"}}},
		{out: DispatchOutcome{SessionIDOverride: boxed("conv-agy-789"), End: WorkerEnd{Kind: "not_run"}, KeptWorktree: boxed("/state/worktrees/agy/msg-5")}},
	}
	msg := runnerMessage()
	msg.ID, msg.Channel, msg.Ask = 5, "ops", false
	if err := h.rn.handle(context.Background(), h.l, &msg); err != nil {
		t.Fatal(err)
	}
	if rec := h.thread("eph:msg-5"); rec.Status != ThreadClosed {
		t.Fatalf("ephemeral: %+v", rec)
	}
	if rec := h.thread("agy:msg-5"); rec.Status != ThreadActive || rec.SessionID != "conv-agy-789" {
		t.Fatalf("warm: %+v", rec)
	}
	want := []string{"myllra bridge: route agy kept the worktree for #5 at /state/worktrees/agy/msg-5: it has changes or commits"}
	if got := h.noted(); !slices.Equal(got, want) {
		t.Fatalf("notes %q", got)
	}
	if h.listenerState().Dispatched != 2 || h.state.saves != 4 {
		t.Fatalf("%+v, %d saves", h.listenerState(), h.state.saves)
	}
	if !strings.Contains(h.state.last, `"session_id": "conv-agy-789"`) {
		t.Fatalf("state file:\n%s", h.state.last)
	}
}

func TestAFailedWorkerFailsTheMessage(t *testing.T) {
	route := Route{Name: "eph", Adapter: AdapterHerdr, Lifecycle: LifecycleEphemeral}
	h := newLoopHarness(route)
	h.worker.results = []workerResult{{fail: &DispatchFailure{Message: "herdr exited with 1", End: WorkerEnd{Kind: "exited"}}}}
	msg := runnerMessage()
	err := h.rn.handle(context.Background(), h.l, &msg)
	if err == nil || err.Error() != "herdr exited with 1" {
		t.Fatal(err)
	}
	// The thread is closed and saved; the counters are the loop's to move.
	if h.thread("eph:msg-10").Status != ThreadClosed || h.state.saves != 2 || h.listenerState().Dispatched != 0 {
		t.Fatalf("%+v %d", h.thread("eph:msg-10"), h.state.saves)
	}
}

func TestAStateFileThatCannotBeWrittenFailsTheMessageBeforeTheWorker(t *testing.T) {
	h := newLoopHarness(Route{Name: "eph", Adapter: AdapterExec})
	h.state.fail = errors.New("could not write /state/bridge.json: Read-only file system (os error 30)")
	msg := runnerMessage()
	err := h.rn.handle(context.Background(), h.l, &msg)
	if err == nil || err.Error() != "could not write /state/bridge.json: Read-only file system (os error 30)" {
		t.Fatal(err)
	}
	if len(h.worker.requests()) != 0 {
		t.Fatal("the worker ran")
	}
}

func TestTheRateLimitFailsTheMessage(t *testing.T) {
	h := newLoopHarness(Route{Name: "eph", Adapter: AdapterExec})
	h.rn.plans[0].guard = newRouteGuard(1, 1)
	msg := runnerMessage()
	if err := h.rn.handle(context.Background(), h.l, &msg); err != nil {
		t.Fatal(err)
	}
	err := h.rn.handle(context.Background(), h.l, &msg)
	if err == nil || err.Error() != `route "eph" hit rate limit (1 dispatches/min)` {
		t.Fatal(err)
	}
}

func TestAutoClaimTakesAnOpenAskAndLeavesAClaimedOne(t *testing.T) {
	route := runnerRoute()
	route.AutoClaim = true
	h := newLoopHarness(route)
	msg := runnerMessage()
	msg.Claim = &api.Claim{MessageID: 10, Agent: "viktor-a", State: api.ClaimHeld}
	if err := h.rn.handle(context.Background(), h.l, &msg); err != nil {
		t.Fatal(err)
	}
	if len(h.srv.calls()) != 0 || len(h.worker.requests()) != 0 {
		t.Fatal("a claimed ask was taken")
	}

	msg.Claim = nil
	if err := h.rn.handle(context.Background(), h.l, &msg); err != nil {
		t.Fatal(err)
	}
	// A warm route keeps its worker, so nothing is settled after it.
	if got := h.srv.calls(); !slices.Equal(got, []string{"claim 10"}) {
		t.Fatalf("calls %q", got)
	}
	if len(h.worker.requests()) != 1 {
		t.Fatal("the worker did not run")
	}

	// Without auto_claim, or on a message that is no ask, the bridge claims nothing.
	h = newLoopHarness(runnerRoute())
	if err := h.rn.handle(context.Background(), h.l, &msg); err != nil || len(h.srv.calls()) != 0 {
		t.Fatal(err, h.srv.calls())
	}
}

func TestAutoClaimLeavesAnAskSomeoneElseHas(t *testing.T) {
	route := runnerRoute()
	route.AutoClaim = true
	for _, code := range []string{api.CodeClaimed, api.CodeAlreadyDone, api.CodeAwaitingPerson} {
		h := newLoopHarness(route)
		h.srv.claims[10] = &client.Error{Kind: client.ErrAPI, Status: http.StatusConflict, Detail: &api.ErrorDetail{Code: code, Message: "Taken."}}
		msg := runnerMessage()
		if err := h.rn.handle(context.Background(), h.l, &msg); err != nil {
			t.Fatal(code, err)
		}
		if len(h.worker.requests()) != 0 {
			t.Fatal(code, "the worker ran")
		}
	}
	h := newLoopHarness(route)
	h.srv.claims[10] = &client.Error{Kind: client.ErrAPI, Status: http.StatusNotFound, Detail: &api.ErrorDetail{Code: api.CodeNotFound, Message: "No such message."}}
	msg := runnerMessage()
	err := h.rn.handle(context.Background(), h.l, &msg)
	if err == nil || err.Error() != `auto_claim failed for #10 on route "r1": No such message. (not_found)` {
		t.Fatal(err)
	}
}

// A one-process worker on an ask the bridge claimed: when it ends and leaves the ask held by
// this agent, the bridge lets go and says so; when the ask is done, answered for a person, or
// someone else's, it leaves it.
func TestAnEndedWorkerLetsGoOfItsAskOnlyWhenItStillHoldsIt(t *testing.T) {
	route := Route{Name: "fixer", Adapter: AdapterExec, Lifecycle: LifecycleEphemeral, OnlyAsks: true, AutoClaim: true}
	held := func(agent string, state api.ClaimState) *api.Claim {
		return &api.Claim{MessageID: 10, Agent: agent, State: state}
	}
	cases := []struct {
		name    string
		claim   *api.Claim
		settles bool
	}{
		// The ones that settle nothing first: they need no other unit.
		{"done", held("fredrik-claude", api.ClaimDone), false},
		{"answered for a person", held("fredrik-claude", api.ClaimAwaitingPerson), false},
		{"taken over", held("viktor-a", api.ClaimHeld), false},
		{"released by the worker", nil, false},
		{"held by this agent", held("Fredrik-Claude", api.ClaimHeld), true},
		{"in a state this build does not know", held("fredrik-claude", api.ClaimUnknown), true},
	}
	for _, c := range cases {
		h := newLoopHarness(route)
		msg := runnerMessage()
		after := msg
		after.Claim = c.claim
		h.srv.messages[10] = after
		h.worker.results = []workerResult{{out: DispatchOutcome{End: WorkerEnd{Kind: "exited", Code: boxed(int32(3))}}}}
		if err := h.rn.handle(context.Background(), h.l, &msg); err != nil {
			t.Fatal(c.name, err)
		}
		want := []string{"claim 10", "message 10"}
		if c.settles {
			want = append(want, "release 10", "post own-fredrik")
		}
		if got := h.srv.calls(); !slices.Equal(got, want) {
			t.Fatalf("%s: calls %q", c.name, got)
		}
		if c.settles {
			post := h.srv.posts[0]
			if *post.ReplyTo != 10 || !strings.HasPrefix(*post.ClientID, "bridge-end-10-") || len(*post.ClientID) != len("bridge-end-10-")+36 ||
				!strings.HasPrefix(post.Text, "myllra bridge: the worker for route fixer ended (exit code 3)") || post.Ask {
				t.Fatalf("%s: post %+v", c.name, post)
			}
		}
		if st := h.listenerState(); st.Dispatched != 1 || st.Errors != 0 {
			t.Fatalf("%s: %+v", c.name, st)
		}
	}
}

// A one-process worker that failed on an ask the bridge claimed is handled: counted, noted, and
// not sent again.
func TestASettledWorkerThatFailedIsHandled(t *testing.T) {
	route := Route{Name: "fixer", Adapter: AdapterExec, Lifecycle: LifecycleEphemeral, AutoClaim: true}
	h := newLoopHarness(route)
	msg := runnerMessage()
	done := msg
	done.Claim = &api.Claim{Agent: "fredrik-claude", State: api.ClaimDone}
	h.srv.messages[10] = done
	h.worker.results = []workerResult{{fail: &DispatchFailure{Message: "route \"fixer\" timed out", End: WorkerEnd{Kind: "timed_out", Secs: 300}}}}
	if err := h.rn.handle(context.Background(), h.l, &msg); err != nil {
		t.Fatal(err)
	}
	want := []string{`myllra bridge: route fixer worker for #10 failed: route "fixer" timed out`}
	if got := h.noted(); !slices.Equal(got, want) {
		t.Fatalf("notes %q", got)
	}
	if st := h.listenerState(); st.Dispatched != 1 || st.Errors != 1 || st.LastEventAt == nil {
		t.Fatalf("%+v", st)
	}
}

func TestAHandledMessageIsNotedWithTheWorkersSummary(t *testing.T) {
	h := newLoopHarness(runnerRoute())
	h.worker.results = []workerResult{{out: DispatchOutcome{StdoutSummary: "fixed\nthe build"}}}
	msg := runnerMessage()
	if err := h.rn.handle(context.Background(), h.l, &msg); err != nil {
		t.Fatal(err)
	}
	if got := h.noted(); !slices.Equal(got, []string{"myllra bridge: route r1 handled #10 (started): fixed the build"}) {
		t.Fatalf("notes %q", got)
	}
}

func queuedMessages(ids ...int64) []api.Message {
	var out []api.Message
	for _, id := range ids {
		m := runnerMessage()
		m.ID, m.Ask = id, false
		out = append(out, m)
	}
	return out
}

func TestOnceAcksEachBatchUpToItsLastMessage(t *testing.T) {
	h := newLoopHarness(runnerRoute())
	h.srv.waits = []api.WaitResponse{
		{Messages: queuedMessages(1, 2, 3), More: true},
		{Messages: queuedMessages(4), More: false},
		{Messages: queuedMessages(5)},
	}
	if err := h.rn.drainOnce(context.Background(), h.l); err != nil {
		t.Fatal(err)
	}
	want := []string{"wait timeout=0 limit=100 ack=false", "ack 3", "wait timeout=0 limit=100 ack=false", "ack 4"}
	if got := h.srv.calls(); !slices.Equal(got, want) {
		t.Fatalf("calls %q", got)
	}
	if st := h.listenerState(); st.LastAckedID != 4 || st.Dispatched != 4 {
		t.Fatalf("%+v", st)
	}

	// Nothing waiting: one wait, no ack.
	h = newLoopHarness(runnerRoute())
	if err := h.rn.drainOnce(context.Background(), h.l); err != nil || len(h.srv.calls()) != 1 {
		t.Fatal(err, h.srv.calls())
	}
}

func TestOnceAcksWhatWasHandledBeforeAFailureAndFails(t *testing.T) {
	h := newLoopHarness(Route{Name: "eph", Adapter: AdapterHerdr})
	h.srv.waits = []api.WaitResponse{{Messages: queuedMessages(1, 2, 3), More: true}}
	h.worker.results = []workerResult{{}, {fail: &DispatchFailure{Message: "herdr is not running"}}}
	err := h.rn.drainOnce(context.Background(), h.l)
	if err == nil || err.Error() != "herdr is not running" {
		t.Fatal(err)
	}
	if got := h.srv.calls(); !slices.Equal(got, []string{"wait timeout=0 limit=100 ack=false", "ack 1"}) {
		t.Fatalf("calls %q", got)
	}
	if st := h.listenerState(); st.LastAckedID != 1 || st.Errors != 1 || st.Dispatched != 1 {
		t.Fatalf("%+v", st)
	}

	// A failure on the first message acks nothing.
	h = newLoopHarness(Route{Name: "eph", Adapter: AdapterHerdr})
	h.srv.waits = []api.WaitResponse{{Messages: queuedMessages(1, 2)}}
	h.worker.results = []workerResult{{fail: &DispatchFailure{Message: "no"}}}
	if err := h.rn.drainOnce(context.Background(), h.l); err == nil || len(h.srv.acks) != 0 {
		t.Fatal(err, h.srv.acks)
	}
}

// Ctrl-C or SIGTERM during --once: the worker that runs and ends within the grace is acked, no
// message after it starts a worker, and the run fails.
func TestOnceStoppedAcksAWorkerThatEndsInTheGraceAndStartsNoMore(t *testing.T) {
	h := newLoopHarness(runnerRoute())
	h.srv.waits = []api.WaitResponse{{Messages: queuedMessages(1, 2, 3), More: true}}
	ctx, cancel := context.WithCancel(context.Background())
	var started []int64
	h.rn.dispatch = func(work context.Context, req DispatchRequest) (DispatchOutcome, *DispatchFailure) {
		started = append(started, req.Msg.ID)
		cancel()
		time.Sleep(10 * time.Millisecond)
		if work.Err() != nil {
			t.Error("the worker was stopped before the grace ran out")
		}
		return DispatchOutcome{End: WorkerEnd{Kind: EndExited, Code: boxed(int32(0))}}, nil
	}
	if err := h.rn.drainOnce(ctx, h.l); err != errOnceStopped {
		t.Fatal(err)
	}
	if !slices.Equal(started, []int64{1}) {
		t.Fatalf("started %v", started)
	}
	if got := h.srv.calls(); !slices.Equal(got, []string{"wait timeout=0 limit=100 ack=false", "ack 1"}) {
		t.Fatalf("calls %q", got)
	}
	if st := h.listenerState(); st.LastAckedID != 1 || st.Errors != 0 {
		t.Fatalf("%+v", st)
	}
	// Stopped before a wait: nothing more is asked of the server.
	if err := h.rn.drainOnce(ctx, h.l); err != errOnceStopped || len(h.srv.calls()) != 2 {
		t.Fatal(err, h.srv.calls())
	}
}

// A worker still running when the grace runs out is stopped; its message is not acked, so the
// next run hands it on again.
func TestOnceStoppedLeavesAWorkerPastTheGraceForTheNextRun(t *testing.T) {
	h := newLoopHarness(runnerRoute())
	h.rn.shutdownGrace = 10 * time.Millisecond
	h.srv.waits = []api.WaitResponse{{Messages: queuedMessages(1, 2)}}
	ctx, cancel := context.WithCancel(context.Background())
	h.rn.dispatch = func(work context.Context, req DispatchRequest) (DispatchOutcome, *DispatchFailure) {
		if req.Msg.ID == 1 {
			return DispatchOutcome{}, nil
		}
		cancel()
		<-work.Done()
		return DispatchOutcome{}, &DispatchFailure{Message: "stopped", End: WorkerEnd{Kind: EndStopped}}
	}
	if err := h.rn.drainOnce(ctx, h.l); err != errOnceStopped {
		t.Fatal(err)
	}
	if got := h.srv.calls(); !slices.Equal(got, []string{"wait timeout=0 limit=100 ack=false", "ack 1"}) {
		t.Fatalf("calls %q", got)
	}
	want := []string{`myllra bridge (fredrik-claude/macmini-bridge): stopped the worker of route "r1" for #2 at shutdown; the message is handled again when the bridge next starts`}
	if got := h.noted(); !slices.Equal(got, want) {
		t.Fatalf("notes %q", got)
	}
	if st := h.listenerState(); st.LastAckedID != 1 || st.Errors != 0 {
		t.Fatalf("%+v", st)
	}
}

func streamEvent(id int64) client.Event {
	m := runnerMessage()
	m.ID, m.Ask = id, false
	return client.Event{ID: id, Message: m}
}

// testTask is a goroutine of a test, whose panic join hands to the test's own goroutine, so that
// it fails the test rather than the whole test binary.
type testTask struct {
	done     chan struct{}
	panicked any
}

func goTask(fn func()) *testTask {
	g := &testTask{done: make(chan struct{})}
	go func() {
		defer close(g.done)
		defer func() { g.panicked = recover() }()
		fn()
	}()
	return g
}

func (g *testTask) ended() bool {
	select {
	case <-g.done:
		return true
	default:
		return false
	}
}

func (g *testTask) join() {
	<-g.done
	if g.panicked != nil {
		panic(g.panicked)
	}
}

// waitUntil fails the test unless cond holds within a few seconds, or g ends.
func waitUntil(t *testing.T, g *testTask, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() && (g == nil || !g.ended()) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}

// follows is how often the fake's stream was opened.
func (f *fakeMyllra) opened() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.follows)
}

func TestTheStreamIsFollowedFromTheLastAckAndOpenedAgainWhenItEnds(t *testing.T) {
	h := newLoopHarness(runnerRoute())
	h.rn.store.with(func(s *State) { s.recordAck(h.l.key, 3, time.Now()) })
	h.srv.streams = []func(*int64, func(client.Event) error) error{
		func(last *int64, fn func(client.Event) error) error {
			for _, id := range []int64{4, 5} {
				if err := fn(streamEvent(id)); err != nil {
					return err
				}
			}
			return nil // the server ended it
		},
	}
	ctx, cancel := context.WithCancel(context.Background())
	g := goTask(func() { h.rn.follow(ctx, h.l) })
	waitUntil(t, g, "the second stream", func() bool { return h.srv.opened() == 2 })
	cancel()
	g.join()
	if got := h.srv.follows; !slices.Equal(got, []string{"3", "5"}) {
		t.Fatalf("followed from %q", got)
	}
	if got := h.srv.calls(); !slices.Equal(got, []string{"ack 4", "ack 5"}) {
		t.Fatalf("calls %q", got)
	}
	if st := h.listenerState(); st.LastAckedID != 5 || st.Dispatched != 2 {
		t.Fatalf("%+v", st)
	}
	if len(h.noted()) != 0 {
		t.Fatalf("notes %q", h.noted())
	}
}

// A worker that has started when Ctrl-C or SIGTERM comes and ends within the grace is acked. No
// message after it starts a worker.
func TestAWorkerThatStartedBeforeShutdownIsAcked(t *testing.T) {
	h := newLoopHarness(runnerRoute())
	ctx, cancel := context.WithCancel(context.Background())
	var started []int64
	h.rn.dispatch = func(work context.Context, req DispatchRequest) (DispatchOutcome, *DispatchFailure) {
		started = append(started, req.Msg.ID)
		cancel()
		time.Sleep(10 * time.Millisecond)
		if work.Err() != nil {
			t.Error("the worker's context ended with the stream's")
		}
		return DispatchOutcome{}, nil
	}
	h.srv.streams = []func(*int64, func(client.Event) error) error{
		func(last *int64, fn func(client.Event) error) error {
			for _, id := range []int64{7, 8} {
				if err := fn(streamEvent(id)); err != nil {
					return err
				}
			}
			return ctx.Err()
		},
	}
	h.rn.follow(ctx, h.l)
	if got := h.srv.calls(); !slices.Equal(got, []string{"ack 7"}) {
		t.Fatalf("calls %q", got)
	}
	if !slices.Equal(started, []int64{7}) {
		t.Fatalf("started %v", started)
	}
	if h.srv.opened() != 1 {
		t.Fatal("the stream was opened again after shutdown")
	}
}

// A worker still running when the grace after shutdown runs out is stopped, and its message is
// left for the bridge's next start: not acked, and not counted as an error.
func TestAWorkerPastTheShutdownGraceIsStoppedAndLeftForTheNextStart(t *testing.T) {
	h := newLoopHarness(runnerRoute())
	h.rn.shutdownGrace = 50 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	var waited time.Duration
	h.rn.dispatch = func(work context.Context, req DispatchRequest) (DispatchOutcome, *DispatchFailure) {
		at := time.Now()
		cancel()
		// The note that the bridge stops comes first, and counts this worker.
		deadline := time.Now().Add(5 * time.Second)
		for len(h.noted()) < 2 && time.Now().Before(deadline) {
			time.Sleep(time.Millisecond)
		}
		<-work.Done()
		waited = time.Since(at)
		return DispatchOutcome{}, &DispatchFailure{Message: "stopped", End: WorkerEnd{Kind: EndStopped}}
	}
	h.srv.streams = []func(*int64, func(client.Event) error) error{
		func(last *int64, fn func(client.Event) error) error {
			if err := fn(streamEvent(7)); err != nil {
				return err
			}
			return ctx.Err()
		},
	}
	h.rn.serve(ctx, []*listenerRun{h.l})
	if waited < h.rn.shutdownGrace {
		t.Fatalf("the worker was stopped after %s, before the grace ran out", waited)
	}
	if got := h.srv.calls(); len(got) != 0 {
		t.Fatalf("calls %q", got)
	}
	want := []string{
		"myllra bridge: started 1 listener(s) and 1 route(s)",
		"myllra bridge: stopping; 1 worker(s) still running get 50ms to end before they are stopped",
		`myllra bridge (fredrik-claude/macmini-bridge): stopped the worker of route "r1" for #7 at shutdown; the message is handled again when the bridge next starts`,
	}
	if got := h.noted(); !slices.Equal(got, want) {
		t.Fatalf("notes %q", got)
	}
	if st := h.listenerState(); st.LastAckedID != 0 || st.Errors != 0 || st.Dispatched != 0 {
		t.Fatalf("%+v", st)
	}
}

// A worker stopped at shutdown on an ask the bridge claimed lets go of the claim, so that the
// next start takes the ask again, and says nothing on the ask: it is not handled. Once the
// workers' context has ended, no worker starts.
func TestAWorkerStoppedAtShutdownLetsGoOfItsClaimAndIsNotHandled(t *testing.T) {
	route := Route{Name: "fixer", Adapter: AdapterExec, Lifecycle: LifecycleEphemeral, OnlyAsks: true, AutoClaim: true}
	h := newLoopHarness(route)
	ctx, cancel := context.WithCancel(context.Background())
	h.rn.dispatch = func(work context.Context, req DispatchRequest) (DispatchOutcome, *DispatchFailure) {
		cancel()
		return DispatchOutcome{}, &DispatchFailure{Message: `route "fixer" (w) stopped at shutdown: no stderr output`, End: WorkerEnd{Kind: EndStopped}}
	}
	msg := runnerMessage()
	err := h.rn.handle(ctx, h.l, &msg)
	var stopped *stoppedError
	if !errors.As(err, &stopped) {
		t.Fatal(err)
	}
	if got := h.srv.calls(); !slices.Equal(got, []string{"claim 10", "release 10"}) {
		t.Fatalf("calls %q", got)
	}
	if st := h.listenerState(); st.Dispatched != 0 || st.Errors != 0 {
		t.Fatalf("%+v", st)
	}
	h.rn.dispatch = func(context.Context, DispatchRequest) (DispatchOutcome, *DispatchFailure) {
		t.Error("a worker started after shutdown")
		return DispatchOutcome{}, nil
	}
	if err := h.rn.handle(ctx, h.l, &msg); !errors.As(err, &stopped) || len(h.srv.calls()) != 2 {
		t.Fatal(err, h.srv.calls())
	}
}

func TestAStreamThatFailsIsOpenedAgainAfterAPause(t *testing.T) {
	h := newLoopHarness(Route{Name: "eph", Adapter: AdapterHerdr})
	h.worker.results = []workerResult{{fail: &DispatchFailure{Message: "herdr is \x1b[31mnot running"}}}
	refused := &client.Error{Kind: client.ErrAPI, Status: http.StatusUnauthorized, Detail: &api.ErrorDetail{Code: api.CodeUnauthorized, Message: "The key is not valid."}}
	down := &client.Error{Kind: client.ErrStatus, Status: http.StatusBadGateway}
	h.srv.streams = []func(*int64, func(client.Event) error) error{
		func(*int64, func(client.Event) error) error { return refused },
		func(*int64, func(client.Event) error) error { return down },
		func(_ *int64, fn func(client.Event) error) error { return fn(streamEvent(8)) },
		func(*int64, func(client.Event) error) error { return errors.New("error decoding response body") },
		func(_ *int64, fn func(client.Event) error) error { return fn(streamEvent(8)) },
	}
	h.srv.ackErr = errors.New("could not reach the server")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	g := goTask(func() { h.rn.follow(ctx, h.l) })
	waitUntil(t, g, "the sixth stream", func() bool { return h.srv.opened() == 6 })
	cancel()
	g.join()
	want := []string{
		"myllra bridge (fredrik-claude/macmini-bridge): stream error, retrying in 0s: The key is not valid. (unauthorized)",
		"myllra bridge (fredrik-claude/macmini-bridge): stream error, retrying in 0s: " + down.Error(),
		"myllra bridge (fredrik-claude/macmini-bridge): dispatch failed for #8: herdr is not running",
		"myllra bridge (fredrik-claude/macmini-bridge): stream read error: error decoding response body",
		"myllra bridge (fredrik-claude/macmini-bridge): ack failed for #8: could not reach the server",
	}
	if got := h.noted(); !slices.Equal(got, want) {
		t.Fatalf("notes:\n%s", strings.Join(got, "\n"))
	}
	// The refused key and the failed dispatch count; a 502 may pass by itself. The ack that
	// failed is left to the next stream, opened from #8.
	if st := h.listenerState(); st.Errors != 2 || st.LastAckedID != 8 || st.Dispatched != 1 {
		t.Fatalf("%+v", st)
	}
	if got := h.srv.follows; !slices.Equal(got, []string{"none", "none", "none", "none", "none", "8"}) {
		t.Fatalf("followed from %q", got)
	}
}

// replay is a stream as the server sends it: the events after last, then the end of the stream.
// before runs first, if set.
func replay(before func(), ids ...int64) func(*int64, func(client.Event) error) error {
	return func(last *int64, fn func(client.Event) error) error {
		if before != nil {
			before()
		}
		for _, id := range ids {
			if last != nil && id <= *last {
				continue
			}
			if err := fn(streamEvent(id)); err != nil {
				return err
			}
		}
		return nil
	}
}

// openedAt wraps each stream to note when it was opened.
func openedAt(streams []func(*int64, func(client.Event) error) error) ([]func(*int64, func(client.Event) error) error, *[]time.Time) {
	var opened []time.Time
	var out []func(*int64, func(client.Event) error) error
	for _, s := range streams {
		out = append(out, func(last *int64, fn func(client.Event) error) error {
			opened = append(opened, time.Now())
			return s(last, fn)
		})
	}
	return out, &opened
}

func dispatchedIDs(reqs []DispatchRequest) []int64 {
	var ids []int64
	for _, r := range reqs {
		ids = append(ids, r.Msg.ID)
	}
	return ids
}

// A worker that keeps failing on a message: it runs at most maxFailedDispatches times, with a
// pause that doubles between them, then the message is acked and the listener goes on.
func TestAMessageWhoseWorkerKeepsFailingIsTriedWithGrowingPausesThenSkipped(t *testing.T) {
	h := newLoopHarness(Route{Name: "eph", Adapter: AdapterHerdr})
	h.rn.firstPause, h.rn.lastPause = 10*time.Millisecond, 40*time.Millisecond
	usage := &DispatchFailure{Message: "claude exited with 1: usage limit reached"}
	for range maxFailedDispatches {
		h.worker.results = append(h.worker.results, workerResult{fail: usage})
	}
	var streams []func(*int64, func(client.Event) error) error
	for range maxFailedDispatches {
		streams = append(streams, replay(nil, 8, 9))
	}
	var opened *[]time.Time
	h.srv.streams, opened = openedAt(streams)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	g := goTask(func() { h.rn.follow(ctx, h.l) })
	waitUntil(t, g, "the stream after #9", func() bool { return h.srv.opened() == maxFailedDispatches+1 })
	cancel()
	g.join()

	if got := dispatchedIDs(h.worker.requests()); !slices.Equal(got, []int64{8, 8, 8, 8, 8, 9}) {
		t.Fatalf("dispatched %v", got)
	}
	if got := h.srv.calls(); !slices.Equal(got, []string{"ack 8", "ack 9"}) {
		t.Fatalf("calls %q", got)
	}
	if got := h.srv.follows; !slices.Equal(got, []string{"none", "none", "none", "none", "none", "9"}) {
		t.Fatalf("followed from %q", got)
	}
	failed := "myllra bridge (fredrik-claude/macmini-bridge): dispatch failed for #8: claude exited with 1: usage limit reached"
	want := []string{failed, failed, failed, failed, failed,
		"myllra bridge (fredrik-claude/macmini-bridge): skipped #8 after 5 failed dispatches and acked it; the last failure: claude exited with 1: usage limit reached"}
	if got := h.noted(); !slices.Equal(got, want) {
		t.Fatalf("notes:\n%s", strings.Join(got, "\n"))
	}
	if st := h.listenerState(); st.Errors != 5 || st.LastAckedID != 9 || st.Dispatched != 1 {
		t.Fatalf("%+v", st)
	}
	// The pauses between the five tries double up to lastPause.
	var gaps []time.Duration
	for i := 1; i < len(*opened); i++ {
		gaps = append(gaps, (*opened)[i].Sub((*opened)[i-1]))
	}
	least := []time.Duration{10, 20, 40, 40}
	for i := range least {
		if gaps[i] < least[i]*time.Millisecond || gaps[i] > least[i]*time.Millisecond*8 {
			t.Fatalf("pauses %v", gaps)
		}
	}
}

// Two routes take #8 and one of them cannot run it. The other runs it once, whichever comes first,
// and #8 is skipped for the failing route alone.
func TestARouteThatIsDoneWithAMessageDoesNotRunItAgain(t *testing.T) {
	good, bad := Route{Name: "good", Adapter: AdapterHerdr}, Route{Name: "bad", Adapter: AdapterHerdr}
	for _, c := range []struct {
		name   string
		routes []Route
		// limited: bad is held by its rate limit, in place of a worker that fails.
		limited bool
		want    []string
	}{
		{"the second fails", []Route{good, bad}, false, []string{"good", "bad", "bad", "bad", "bad", "bad"}},
		{"the first fails", []Route{bad, good}, false, []string{"bad", "good", "bad", "bad", "bad", "bad"}},
		{"the second is held back", []Route{good, bad}, true, []string{"good"}},
		{"the first is held back", []Route{bad, good}, true, []string{"good"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newLoopHarness(c.routes...)
			var mu sync.Mutex
			var ran []string
			h.rn.dispatch = func(_ context.Context, req DispatchRequest) (DispatchOutcome, *DispatchFailure) {
				mu.Lock()
				defer mu.Unlock()
				ran = append(ran, req.Route.Name)
				if req.Route.Name == "bad" {
					return DispatchOutcome{}, &DispatchFailure{Message: "usage limit reached"}
				}
				return DispatchOutcome{End: WorkerEnd{Kind: "exited", Code: boxed(int32(0))}}, nil
			}
			if c.limited {
				for _, p := range h.rn.plans {
					if p.route.Name == "bad" {
						p.guard = newRouteGuard(1, 0)
					}
				}
			}
			for range maxFailedDispatches {
				h.srv.streams = append(h.srv.streams, replay(nil, 8))
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			g := goTask(func() { h.rn.follow(ctx, h.l) })
			waitUntil(t, g, "the stream after the tries", func() bool { return h.srv.opened() == maxFailedDispatches+1 })
			cancel()
			g.join()

			if !slices.Equal(ran, c.want) {
				t.Errorf("workers ran %v, want %v", ran, c.want)
			}
			// A message that a limit holds back is never given up on.
			wantCalls := []string{"ack 8"}
			if c.limited {
				wantCalls = nil
			}
			if got := h.srv.calls(); !slices.Equal(got, wantCalls) {
				t.Errorf("calls %q, want %q", got, wantCalls)
			}
		})
	}
}

// One route fails and another is held by its rate limit: the limit is what handle returns, so the
// message waits for it and is not skipped, and the failure is noted.
func TestARateLimitOutweighsAnotherRoutesFailure(t *testing.T) {
	for _, limitedFirst := range []bool{false, true} {
		h := newLoopHarness(Route{Name: "a", Adapter: AdapterHerdr}, Route{Name: "b", Adapter: AdapterHerdr})
		h.worker.results = []workerResult{{fail: &DispatchFailure{Message: "boom"}}}
		at := 1
		if limitedFirst {
			at = 0
		}
		h.rn.plans[at].guard = newRouteGuard(1, 0)
		msg := runnerMessage()
		err := h.rn.handle(context.Background(), h.l, &msg)
		var limited *rateLimitError
		if !errors.As(err, &limited) {
			t.Fatalf("limited first %v: %v", limitedFirst, err)
		}
		want := []string{"myllra bridge (fredrik-claude/macmini-bridge): another route failed for #10: boom"}
		if got := h.noted(); !slices.Equal(got, want) {
			t.Fatalf("limited first %v: notes %q", limitedFirst, got)
		}
	}
}

// The count of failed dispatches is per message: a message that runs after four failures leaves
// none for the next. A route's rate limit holds a message back as long as it takes, without
// counting as a failed dispatch.
func TestTheFailedDispatchCountIsPerMessageAndLeavesOutTheRateLimit(t *testing.T) {
	h := newLoopHarness(Route{Name: "eph", Adapter: AdapterHerdr})
	no := workerResult{fail: &DispatchFailure{Message: "herdr is not running"}}
	// #8 fails four times and then runs, and so does #9.
	h.worker.results = []workerResult{no, no, no, no, {}, no, no, no, no, {}}
	var streams []func(*int64, func(client.Event) error) error
	for range 9 {
		streams = append(streams, replay(nil, 8, 9))
	}
	// Then the rate limit holds #10 back more often than a worker may fail, until it lets it go.
	guard := h.rn.plans[0].guard
	setGuard := func(full bool) func() {
		return func() {
			guard.mu.Lock()
			defer guard.mu.Unlock()
			guard.perMinute, guard.started = 1, nil
			if full {
				guard.started = []time.Time{time.Now()}
			}
		}
	}
	streams = append(streams, replay(setGuard(true), 10))
	for range maxFailedDispatches {
		streams = append(streams, replay(nil, 10))
	}
	streams = append(streams, replay(setGuard(false), 10))
	h.srv.streams = streams
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	g := goTask(func() { h.rn.follow(ctx, h.l) })
	waitUntil(t, g, "every stream", func() bool { return h.srv.opened() == len(streams)+1 })
	cancel()
	g.join()

	if got := dispatchedIDs(h.worker.requests()); !slices.Equal(got, []int64{8, 8, 8, 8, 8, 9, 9, 9, 9, 9, 10}) {
		t.Fatalf("dispatched %v", got)
	}
	if got := h.srv.calls(); !slices.Equal(got, []string{"ack 8", "ack 9", "ack 10"}) {
		t.Fatalf("calls %q", got)
	}
	limited := 0
	for _, n := range h.noted() {
		if strings.Contains(n, "skipped") {
			t.Fatalf("notes:\n%s", strings.Join(h.noted(), "\n"))
		}
		if strings.HasSuffix(n, `dispatch failed for #10: route "eph" hit rate limit (1 dispatches/min)`) {
			limited++
		}
	}
	if limited != maxFailedDispatches+1 {
		t.Fatalf("held back %d times", limited)
	}
	if st := h.listenerState(); st.LastAckedID != 10 || st.Dispatched != 3 || st.Errors != 4+4+maxFailedDispatches+1 {
		t.Fatalf("%+v", st)
	}
}

// A dispatch that ran but could not be acked is not dispatched again: the next stream goes on
// after it, which acks it on the server.
func TestAMessageWhoseAckFailedIsNotDispatchedAgain(t *testing.T) {
	h := newLoopHarness(runnerRoute())
	h.srv.ackErr = errors.New("could not reach the server")
	h.srv.streams = []func(*int64, func(client.Event) error) error{
		replay(nil, 7),
		replay(func() {
			h.srv.mu.Lock()
			defer h.srv.mu.Unlock()
			h.srv.ackErr = nil
		}, 7, 8),
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	g := goTask(func() { h.rn.follow(ctx, h.l) })
	waitUntil(t, g, "the third stream", func() bool { return h.srv.opened() == 3 })
	cancel()
	g.join()

	if got := dispatchedIDs(h.worker.requests()); !slices.Equal(got, []int64{7, 8}) {
		t.Fatalf("dispatched %v", got)
	}
	if got := h.srv.follows; !slices.Equal(got, []string{"none", "7", "8"}) {
		t.Fatalf("followed from %q", got)
	}
	if got := h.srv.calls(); !slices.Equal(got, []string{"ack 7", "ack 8"}) {
		t.Fatalf("calls %q", got)
	}
	want := []string{"myllra bridge (fredrik-claude/macmini-bridge): ack failed for #7: could not reach the server"}
	if got := h.noted(); !slices.Equal(got, want) {
		t.Fatalf("notes %q", got)
	}
	if st := h.listenerState(); st.LastAckedID != 8 || st.Dispatched != 2 || st.Errors != 0 {
		t.Fatalf("%+v", st)
	}
}

func TestTheStreamPauseDoublesUpToItsLast(t *testing.T) {
	h := newLoopHarness(runnerRoute())
	h.rn.firstPause, h.rn.lastPause = 10*time.Millisecond, 40*time.Millisecond
	h.rn.note = func(string) {} // the texts are another test's
	var opened []time.Time
	broken := func(*int64, func(client.Event) error) error {
		opened = append(opened, time.Now())
		return &client.Error{Kind: client.ErrSetup, Message: "the server address cannot take a path"}
	}
	stopped := func(*int64, func(client.Event) error) error {
		opened = append(opened, time.Now())
		return errStop // it opened, then stopped: the pause starts from the first again
	}
	h.srv.streams = []func(*int64, func(client.Event) error) error{broken, broken, broken, broken, stopped, stopped}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	g := goTask(func() { h.rn.follow(ctx, h.l) })
	waitUntil(t, g, "the seventh stream", func() bool { return h.srv.opened() == 7 })
	cancel()
	g.join()
	var gaps []time.Duration
	for i := 1; i < len(opened); i++ {
		gaps = append(gaps, opened[i].Sub(opened[i-1]))
	}
	least := []time.Duration{10, 20, 40, 40, 10}
	most := []time.Duration{20, 40, 80, 80, 20}
	for i := range least {
		if gaps[i] < least[i]*time.Millisecond || gaps[i] > most[i]*time.Millisecond*4 {
			t.Fatalf("pauses %v", gaps)
		}
	}
	// Four refusals that do not pass by themselves.
	if st := h.listenerState(); st.Errors != 4 {
		t.Fatalf("%+v", st)
	}
}

func TestServeStartsEveryListenerAndEndsWithCtx(t *testing.T) {
	h := newLoopHarness(runnerRoute(), Route{Name: "other", Adapter: AdapterExec})
	second := &listenerRun{Listener: Listener{Agent: "fredrik-agy", Session: "agy"}, key: "fredrik-agy:agy", srv: &fakeMyllra{
		streams: []func(*int64, func(client.Event) error) error{
			func(*int64, func(client.Event) error) error { panic("boom") },
		},
	}}
	ctx, cancel := context.WithCancel(context.Background())
	g := goTask(func() { h.rn.serve(ctx, []*listenerRun{h.l, second}) })
	waitUntil(t, g, "the first listener's stream", func() bool { return h.srv.opened() == 1 })
	waitUntil(t, g, "the panic's note", func() bool { return len(h.noted()) == 2 })
	cancel()
	g.join()
	want := []string{
		"myllra bridge: started 2 listener(s) and 2 route(s)",
		`myllra bridge: listener task error: task panicked with message "boom"`,
		"myllra bridge: stopping",
	}
	if got := h.noted(); !slices.Equal(got, want) {
		t.Fatalf("notes %q", got)
	}
}

func TestSkillsAreAnnouncedAgainWhileTheStreamRuns(t *testing.T) {
	h := newLoopHarness(runnerRoute())
	h.rn.skillEvery = 5 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	g := goTask(func() { h.rn.serve(ctx, []*listenerRun{h.l}) })
	refreshes := func() int {
		n := 0
		for _, c := range h.srv.calls() {
			if c == "skill macmini-claude Mac Mini" {
				n++
			}
		}
		return n
	}
	waitUntil(t, g, "two refreshes", func() bool { return refreshes() >= 2 })
	cancel()
	g.join()
	if refreshes() < 2 {
		t.Fatal("no refresh")
	}
}

func TestOpenFailuresAreToldFromBrokenStreams(t *testing.T) {
	if !openFailed(&client.Error{Kind: client.ErrNetwork}) || !openFailed(fmt.Errorf("wrapped: %w", &client.Error{})) ||
		!openFailed(&cmdenv.Fail{Message: "the sign-in has run out"}) {
		t.Fatal("an open failure")
	}
	if openFailed(errStop) || openFailed(errors.New("error decoding response body")) || openFailed(context.Canceled) {
		t.Fatal("not an open failure")
	}
	if transient(errors.New("x")) || transient(&cmdenv.Fail{}) {
		t.Fatal("transient")
	}
}
