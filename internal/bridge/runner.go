package bridge

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/cli/cmdenv"
	"github.com/srcfl/myllra/internal/client"
	"github.com/srcfl/myllra/internal/render"
	"github.com/srcfl/myllra/internal/rustcompat"
)

// The bridge's loop (src/cli/bridge/runner.rs): one stream per listener, each message matched
// against the routes, handed to a worker, and acked; or with --once, what is queued now.

const (
	// firstPause and lastPause bound the pause before a stream that failed is opened again, and
	// before a message that could not be handled is tried again; it doubles from one to the other.
	firstPause = time.Second
	lastPause  = 30 * time.Second
	// maxFailedDispatches is how many dispatches of one message may fail in a row before the
	// bridge gives up on it: it acks the message and goes on with the next.
	maxFailedDispatches = 5
	// skillRefreshEvery is how often a listener announces its skills again.
	skillRefreshEvery = 6 * time.Hour
	// maxOnceBatches bounds --once: at most this many waits of 100 messages per listener.
	maxOnceBatches = 50
	// shutdownGrace is how long a worker that runs when the bridge is told to stop (Ctrl-C,
	// SIGTERM) has to end by itself; it is acked when it does. Then the bridge stops it, which
	// takes up to stopGrace more. Both together stay within the 20 seconds launchd gives a job
	// between SIGTERM and SIGKILL.
	shutdownGrace = 10 * time.Second
)

// ClaimRenewEvery is how often the bridge renews a claim it holds while a worker runs. A claim
// lasts 30 minutes.
const ClaimRenewEvery = 10 * time.Minute

// server is what the loop asks of the server: a *client.Client, or a fake in the tests (the
// Rust loop could only be tested against a real server).
type server interface {
	SetSkill(ctx context.Context, name string, req *api.SetSkillRequest) (client.Reply[api.SkillsResponse], error)
	Wait(ctx context.Context, q *api.WaitQuery) (client.Reply[api.WaitResponse], error)
	Ack(ctx context.Context, upTo int64) (client.Reply[api.AckResponse], error)
	Claim(ctx context.Context, id int64, req *api.ClaimRequest) (client.Reply[api.ClaimResponse], error)
	Message(ctx context.Context, id int64) (client.Reply[api.MessageResponse], error)
	Release(ctx context.Context, id int64) error
	Post(ctx context.Context, channel string, req *api.PostRequest) (client.Reply[api.PostResponse], error)
	Follow(ctx context.Context, lastEventID *int64, fn func(client.Event) error) error
}

var _ server = (*client.Client)(nil)

// listenerRun is one listener, its key in the state, and its connection.
type listenerRun struct {
	Listener
	key string
	srv server
	// tried is the message handle last failed on, and doneBy the routes that are done with it,
	// so a new try runs only the others. Only the listener's own loop touches them.
	tried  int64
	doneBy map[string]bool
}

// routePlan is one route with what the loop works out for it once, at the start.
type routePlan struct {
	route Route
	// ttl is the idle TTL in seconds: the route's, else the config's default.
	ttl uint64
	// workdir is the route's workdir with ~ expanded.
	workdir *string
	// csrf is the Antigravity CSRF token, from the variable the route names.
	csrf *string
	// oneProcess: each message starts one process that is the whole worker.
	oneProcess bool
	guard      *routeGuard
}

// routeGuard holds a route to max_concurrent workers at once and max_dispatches_per_minute.
type routeGuard struct {
	slots     chan struct{}
	perMinute uint32
	mu        sync.Mutex
	started   []time.Time // the dispatches of the last minute, oldest first
}

func newRouteGuard(maxConcurrent int, perMinute uint32) *routeGuard {
	return &routeGuard{slots: make(chan struct{}, maxConcurrent), perMinute: perMinute}
}

// reserve counts a dispatch against the rate limit, or says the route hit it.
func (g *routeGuard) reserve(routeName string) error {
	now := time.Now()
	cutoff := now.Add(-time.Minute)
	g.mu.Lock()
	defer g.mu.Unlock()
	drop := 0
	for drop < len(g.started) && g.started[drop].Before(cutoff) {
		drop++
	}
	g.started = g.started[drop:]
	if len(g.started) >= int(g.perMinute) {
		return &rateLimitError{route: routeName, perMinute: g.perMinute}
	}
	g.started = append(g.started, now)
	return nil
}

// rateLimitError is a message a route's rate limit held back. Its worker never ran, so it does
// not count as a failed dispatch: the message is tried again until the limit lets it through.
type rateLimitError struct {
	route     string
	perMinute uint32
}

func (e *rateLimitError) Error() string {
	return fmt.Sprintf("route %s hit rate limit (%d dispatches/min)", rustcompat.Debug(e.route), e.perMinute)
}

func (g *routeGuard) acquire() { g.slots <- struct{}{} }
func (g *routeGuard) release() { <-g.slots }

// stateStore is the state, shared by the listeners, and the file it is kept in.
type stateStore struct {
	mu    sync.Mutex
	path  string
	state State
	save  func(path string, s *State) error
}

// update changes the state and writes it.
func (st *stateStore) update(change func(*State)) error {
	st.mu.Lock()
	defer st.mu.Unlock()
	change(&st.state)
	return st.save(st.path, &st.state)
}

// with changes or reads the state without writing it.
func (st *stateStore) with(look func(*State)) {
	st.mu.Lock()
	defer st.mu.Unlock()
	look(&st.state)
}

// dispatchFunc runs a worker: Dispatch, or a fake in the tests.
type dispatchFunc func(ctx context.Context, req DispatchRequest) (DispatchOutcome, *DispatchFailure)

// runner is one run of the bridge.
type runner struct {
	cfg       *Config
	plans     []*routePlan
	routeTTLs map[string]uint64 // the warm routes', for PruneExpired
	stateDir  string
	home      *string
	agyLS     *string
	agyProj   *string
	store     *stateStore
	dispatch  dispatchFunc
	now       func() time.Time
	note      func(string)
	// pauses, refresh and the grace at shutdown, shorter in the tests
	firstPause, lastPause, skillEvery, shutdownGrace time.Duration
	// running counts the workers that run now, for the note at shutdown.
	running atomic.Int32
}

// newRunner works out the routes and loads the state, failing as the Rust build did, in its
// order.
func newRunner(r *cmdenv.Run, cfg *Config) (*runner, error) {
	statePath, err := cfg.StatePath(r.Env)
	if err != nil {
		return nil, asFail(err)
	}
	initial, err := LoadState(statePath)
	if err != nil {
		return nil, asFail(err)
	}
	defaultTTL, err := cfg.DefaultIdleTTLSecs()
	if err != nil {
		return nil, asFail(err)
	}
	home := optVar(r.Env, "HOME")
	rn := &runner{
		cfg:           cfg,
		routeTTLs:     map[string]uint64{},
		stateDir:      rustParent(statePath),
		home:          home,
		agyLS:         optVar(r.Env, "ANTIGRAVITY_LS_ADDRESS"),
		agyProj:       optVar(r.Env, "ANTIGRAVITY_PROJECT_ID"),
		store:         &stateStore{path: statePath, state: initial, save: SaveState},
		dispatch:      Dispatch,
		now:           time.Now,
		note:          lockedNote(r),
		firstPause:    firstPause,
		lastPause:     lastPause,
		skillEvery:    skillRefreshEvery,
		shutdownGrace: shutdownGrace,
	}
	for i := range cfg.Routes {
		route := cfg.Routes[i]
		route.Lifecycle = lifecycleOf(&route)
		ttl, err := route.IdleTTLSecs(defaultTTL)
		if route.Lifecycle == LifecycleWarm {
			if err != nil {
				return nil, asFail(err)
			}
			rn.routeTTLs[route.Name] = ttl
		} else if err != nil {
			ttl = defaultTTL
		}
		csrfVar := "ANTIGRAVITY_CSRF_TOKEN"
		if route.AntigravityCSRFEnv != nil {
			csrfVar = *route.AntigravityCSRFEnv
		}
		var workdir *string
		if dir, ok := route.ResolvedWorkdir(home); ok {
			workdir = &dir
		}
		rn.plans = append(rn.plans, &routePlan{
			route:      route,
			ttl:        ttl,
			workdir:    workdir,
			csrf:       optVar(r.Env, csrfVar),
			oneProcess: route.RunsOneProcessPerMessage(),
			guard:      newRouteGuard(route.MaxConcurrentOrDefault(), route.MaxDispatchesPerMinuteOrDefault()),
		})
	}
	return rn, nil
}

// runBridge is myllra bridge run: with once, it hands on what is queued for each listener and ends;
// else it follows every listener's stream until Ctrl-C or SIGTERM.
func runBridge(ctx context.Context, r *cmdenv.Run, cfg *Config, once bool) (cmdenv.Outcome, error) {
	rn, err := newRunner(r, cfg)
	if err != nil {
		return cmdenv.Done, err
	}
	listeners := make([]*listenerRun, 0, len(cfg.Listeners))
	for _, l := range cfg.Listeners {
		c, err := listenerClient(r, cfg, &l)
		if err != nil {
			return cmdenv.Done, err
		}
		listeners = append(listeners, &listenerRun{Listener: l, key: ListenerKey(l.Agent, l.Session), srv: c})
	}
	for _, l := range listeners {
		if err := registerSkills(ctx, l); err != nil {
			return cmdenv.Done, asFail(err)
		}
	}
	// Ctrl-C, and SIGTERM, which launchd and systemd stop the service with, end the streams and
	// start no worker after that. A worker that runs gets shutdownGrace to end and is acked when
	// it does; the bridge stops the rest, so none outlives it, and their messages run again when
	// it starts. The Rust bridge caught Ctrl-C alone, and left its workers running when it died
	// of SIGTERM, each in its own process group.
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()
	if once {
		defer rn.noteStopping(ctx)()
		for _, l := range listeners {
			if err := rn.drainOnce(ctx, l); err != nil {
				return cmdenv.Done, err
			}
		}
		return cmdenv.Done, nil
	}
	rn.serve(ctx, listeners)
	return cmdenv.Done, nil
}

// noteStopping says, once ctx ends, that the bridge stops, and how long the workers that still
// run get. The function it returns waits for that note when ctx has ended, else makes sure it
// does not come.
func (rn *runner) noteStopping(ctx context.Context) func() {
	noted := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		defer close(noted)
		text := "myllra bridge: stopping"
		if n := rn.running.Load(); n > 0 {
			text += fmt.Sprintf("; %d worker(s) still running get %s to end before they are stopped", n, rn.shutdownGrace)
		}
		rn.note(text)
	})
	return func() {
		if !stop() {
			<-noted
		}
	}
}

// workersContext is what the workers started under ctx run in: it ends shutdownGrace after ctx
// ends, which stops the workers that still run then. cancel ends it at once.
func (rn *runner) workersContext(ctx context.Context) (workers context.Context, cancel context.CancelFunc) {
	workers, cancel = context.WithCancel(context.WithoutCancel(ctx))
	go func() {
		select {
		case <-workers.Done():
			return
		case <-ctx.Done():
		}
		grace := time.NewTimer(rn.shutdownGrace)
		defer grace.Stop()
		select {
		case <-workers.Done():
		case <-grace.C:
			cancel()
		}
	}()
	return workers, cancel
}

// stoppedError is a message whose worker the bridge stopped, or did not start, because it shuts
// down. The message is not acked, so it is handled again when the bridge next starts.
type stoppedError struct {
	route string
	id    int64
}

func (e *stoppedError) Error() string {
	return fmt.Sprintf("stopped the worker of route %s for #%d at shutdown; the message is handled again when the bridge next starts",
		rustcompat.Debug(e.route), e.id)
}

// errOnceStopped ends --once when Ctrl-C or SIGTERM came before the queue was drained.
var errOnceStopped = cmdenv.Failf("stopped before every queued message was handled; the rest are handled on the next run")

// listenerClient connects as the listener's agent and session. The url in bridge.toml wins
// over --url; the key comes from --key, MYLLRA_KEY or the agent's login.
func listenerClient(r *cmdenv.Run, cfg *Config, l *Listener) (*client.Client, error) {
	url := cfg.URL
	if url == nil {
		url = r.URL
	}
	agent := l.Agent
	target, err := client.AgentTarget(&cmdenv.Global{URL: url, Key: r.Key, ActingAs: &agent}, r.Env)
	if err != nil {
		return nil, asFail(err)
	}
	c, err := client.New(target.URL, target.Token, l.Session)
	if err != nil {
		return nil, asFail(err)
	}
	c = c.URLFrom(target.URLFrom)
	if target.Refresh != nil {
		c = c.RenewingFrom(client.Refresher(target.Refresh))
	}
	c = c.Bridging(listenerAdapters(cfg, l))
	if target.Agent != nil {
		agent = *target.Agent
	}
	c, err = c.ActingAs(agent)
	if err != nil {
		return nil, asFail(err)
	}
	return c, nil
}

// listenerAdapters are the adapters of the routes that can serve l, once each and sorted, for
// the Myllra-Bridge header.
func listenerAdapters(cfg *Config, l *Listener) []string {
	var names []string
	for _, route := range cfg.Routes {
		if route.MatchListener == nil || equalFoldASCII(*route.MatchListener, l.Session) {
			names = append(names, string(route.Adapter))
		}
	}
	slices.Sort(names)
	return slices.Compact(names)
}

// registerSkills announces the listener's skills for its session.
func registerSkills(ctx context.Context, l *listenerRun) error {
	for _, skill := range l.Skills {
		if _, err := l.srv.SetSkill(ctx, skill.Name, &api.SetSkillRequest{About: skill.About}); err != nil {
			return err
		}
	}
	return nil
}

// drainOnce hands on what waits for l now, acking as it goes. When a message fails it acks
// those before it and fails. When ctx ends it starts no message after that, gives a worker that
// runs shutdownGrace to end, acks what was handled, and fails.
func (rn *runner) drainOnce(ctx context.Context, l *listenerRun) error {
	workers, cancel := rn.workersContext(ctx)
	defer cancel()
	work := context.WithoutCancel(ctx)
	timeout, limit, ack := uint64(0), uint32(100), false
	for range maxOnceBatches {
		if ctx.Err() != nil {
			return errOnceStopped
		}
		reply, err := l.srv.Wait(ctx, &api.WaitQuery{Timeout: &timeout, Limit: &limit, Ack: &ack})
		if err != nil {
			if ctx.Err() != nil {
				return errOnceStopped
			}
			return asFail(err)
		}
		messages := reply.Value.Messages
		if len(messages) == 0 {
			break
		}
		var handled *int64
		var failure error
		for i := range messages {
			if ctx.Err() != nil {
				failure = errOnceStopped
				break
			}
			if err := rn.handle(workers, l, &messages[i]); err != nil {
				var stopped *stoppedError
				if errors.As(err, &stopped) {
					rn.note(fmt.Sprintf("myllra bridge (%s/%s): %s", l.Agent, l.Session, err))
					failure = errOnceStopped
				} else {
					rn.recordError(l)
					failure = asFail(err)
				}
				break
			}
			handled = &messages[i].ID
		}
		if handled != nil {
			if err := rn.ack(work, l, *handled); err != nil {
				return err
			}
		}
		if failure != nil {
			return failure
		}
		if !reply.Value.More {
			break
		}
	}
	return nil
}

// ack acks up to id on the server, then in the state.
func (rn *runner) ack(ctx context.Context, l *listenerRun, id int64) error {
	if _, err := l.srv.Ack(ctx, id); err != nil {
		return asFail(err)
	}
	return asFail(rn.recordAck(l, id))
}

// serve follows every listener until ctx ends, then waits for its workers (follow).
func (rn *runner) serve(ctx context.Context, listeners []*listenerRun) {
	rn.note(fmt.Sprintf("myllra bridge: started %d listener(s) and %d route(s)", len(listeners), len(rn.cfg.Routes)))
	defer rn.noteStopping(ctx)()
	var tasks sync.WaitGroup
	for _, l := range listeners {
		tasks.Go(func() {
			defer rn.survive()
			ctx, stop := context.WithCancel(ctx)
			var refresh sync.WaitGroup
			defer refresh.Wait()
			defer stop()
			refresh.Go(func() {
				defer rn.survive()
				rn.refreshSkills(ctx, l)
			})
			rn.follow(ctx, l)
		})
	}
	tasks.Wait()
}

// survive notes a listener task that panicked, so the others carry on, as tokio's JoinSet let
// them.
func (rn *runner) survive() {
	if p := recover(); p != nil {
		rn.note(fmt.Sprintf("myllra bridge: listener task error: task panicked with message %s", rustcompat.Debug(fmt.Sprint(p))))
	}
}

// refreshSkills announces l's skills again every skillEvery until ctx ends. A refresh that has
// begun runs to its end.
func (rn *runner) refreshSkills(ctx context.Context, l *listenerRun) {
	work := context.WithoutCancel(ctx)
	tick := time.NewTicker(rn.skillEvery)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			if err := registerSkills(work, l); err != nil {
				rn.note(fmt.Sprintf("myllra bridge (%s/%s): skill refresh failed: %s", l.Agent, l.Session, render.CleanLine(err.Error())))
			}
		}
	}
}

// errStop ends a stream after a message that could not be handled or acked; the reason is
// already noted.
var errStop = errors.New("stream stopped")

// follow holds l's stream open until ctx ends: each message is handled and acked in turn, and a
// stream that fails is opened again after a pause that doubles up to lastPause. A message that
// could not be handled is tried again after a pause that doubles with each try, up to lastPause;
// after maxFailedDispatches failed dispatches in a row it is acked and skipped.
//
// When ctx ends no message is handled after that. A worker that runs then has shutdownGrace to
// end and is acked when it does; one that runs longer is stopped, and its message is left for
// the bridge's next start.
func (rn *runner) follow(ctx context.Context, l *listenerRun) {
	work := context.WithoutCancel(ctx)
	workers, cancel := rn.workersContext(ctx)
	defer cancel()
	var last *int64
	rn.store.with(func(s *State) {
		if st, ok := s.Listeners[l.key]; ok && st.LastAckedID > 0 {
			last = &st.LastAckedID
		}
	})
	// retry is the message that could not be handled: how often in a row it was tried and
	// stopped the stream, and how many of those tries were dispatches that failed.
	type retryState struct {
		id            int64
		tries, failed int
	}
	var retry retryState
	pause := rn.firstPause
	for ctx.Err() == nil {
		err := l.srv.Follow(ctx, last, func(ev client.Event) error {
			if ctx.Err() != nil {
				// The bridge stops: a message read now is left for its next start.
				return errStop
			}
			if err := rn.handle(workers, l, &ev.Message); err != nil {
				var stopped *stoppedError
				if errors.As(err, &stopped) {
					rn.note(fmt.Sprintf("myllra bridge (%s/%s): %s", l.Agent, l.Session, err))
					return errStop
				}
				rn.note(fmt.Sprintf("myllra bridge (%s/%s): dispatch failed for #%d: %s", l.Agent, l.Session, ev.Message.ID, render.CleanLine(err.Error())))
				rn.recordError(l)
				if retry.id != ev.ID {
					retry = retryState{id: ev.ID}
				}
				retry.tries++
				var limited *rateLimitError
				if !errors.As(err, &limited) {
					retry.failed++
				}
				if retry.failed < maxFailedDispatches {
					return errStop
				}
				rn.note(fmt.Sprintf("myllra bridge (%s/%s): skipped #%d after %d failed dispatches and acked it; the last failure: %s", l.Agent, l.Session, ev.Message.ID, retry.failed, render.CleanLine(err.Error())))
			}
			retry = retryState{}
			_, ackErr := l.srv.Ack(work, ev.ID)
			if ackErr != nil {
				rn.note(fmt.Sprintf("myllra bridge (%s/%s): ack failed for #%d: %s", l.Agent, l.Session, ev.ID, render.CleanLine(ackErr.Error())))
			}
			// Go on after the message even when the ack failed: the stream opened again with
			// Last-Event-ID acks it first, so its worker does not run a second time.
			last = &ev.ID
			if err := rn.recordAck(l, ev.ID); err != nil {
				rn.note("myllra bridge: " + err.Error())
			}
			if ackErr != nil {
				return errStop
			}
			return nil
		})
		if ctx.Err() != nil {
			return
		}
		switch {
		case err == nil:
			// The server ended the stream: open it again at once.
			pause = rn.firstPause
			continue
		case openFailed(err):
			rn.note(fmt.Sprintf("myllra bridge (%s/%s): stream error, retrying in %ds: %s", l.Agent, l.Session, int64(pause/time.Second), render.CleanLine(err.Error())))
			if !transient(err) {
				rn.recordError(l)
			}
		default:
			// It opened, then broke or was stopped. A message that could not be handled waits
			// longer before each try.
			pause = rn.firstPause
			if errors.Is(err, errStop) {
				for range retry.tries - 1 {
					pause = min(pause*2, rn.lastPause)
				}
			} else {
				rn.note(fmt.Sprintf("myllra bridge (%s/%s): stream read error: %s", l.Agent, l.Session, render.CleanLine(err.Error())))
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(pause):
		}
		pause = min(pause*2, rn.lastPause)
	}
}

// openFailed reports whether Follow failed before the stream opened: the server's answer, no
// answer, or a sign-in that could not be renewed.
func openFailed(err error) bool {
	var answer *client.Error
	var fail *cmdenv.Fail
	return errors.As(err, &answer) || errors.As(err, &fail)
}

// transient reports whether trying again may help: no answer, or a 5xx.
func transient(err error) bool {
	var answer *client.Error
	return errors.As(err, &answer) && answer.IsTransient()
}

// claimTaken reports whether an auto-claim failed because the ask is someone else's or closed,
// which leaves this route nothing to do.
func claimTaken(err error) bool {
	var answer *client.Error
	if !errors.As(err, &answer) {
		return false
	}
	switch answer.Code() {
	case api.CodeClaimed, api.CodeAlreadyDone, api.CodeAwaitingPerson:
		return true
	}
	return false
}

// handle runs msg through every route that takes it. A route that fails does not keep msg from the
// routes after it, and when handle is called again with msg, only the routes that are not done with
// it run: the worker of a route that went well does not run twice because another's failed.
//
// When several routes fail, the rate limit is the error it returns, since a message a limit holds
// back must not be given up on; the others are noted.
func (rn *runner) handle(ctx context.Context, l *listenerRun, msg *api.Message) error {
	// Keep chains of replies on one thread, also through the bridge's own replies.
	if msg.ReplyTo != nil {
		rn.store.with(func(s *State) {
			if key, ok := s.MessageThreads[*msg.ReplyTo]; ok {
				s.RememberMessageThread(msg.ID, key)
			}
		})
	}
	if IsBridgeSelf(msg, &l.Listener, rn.cfg.Listeners) {
		return nil
	}
	if l.doneBy == nil || l.tried != msg.ID {
		l.tried, l.doneBy = msg.ID, map[string]bool{}
	}
	var failure error
	for _, p := range rn.plans {
		if l.doneBy[p.route.Name] || !MatchesRoute(&p.route, &l.Listener, msg) {
			continue
		}
		err := rn.runRoute(ctx, l, p, msg)
		if err == nil {
			l.doneBy[p.route.Name] = true
			continue
		}
		var stopped *stoppedError
		if errors.As(err, &stopped) {
			return err
		}
		if failure == nil {
			failure = err
			continue
		}
		var limited *rateLimitError
		if errors.As(err, &limited) && !errors.As(failure, &limited) {
			failure, err = err, failure
		}
		rn.note(fmt.Sprintf("myllra bridge (%s/%s): another route failed for #%d: %s", l.Agent, l.Session, msg.ID, render.CleanLine(err.Error())))
	}
	if failure == nil {
		l.doneBy = nil
	}
	return failure
}

// workerResult is how a dispatch went: an outcome, or a failure.
type workerResult struct {
	out  DispatchOutcome
	fail *DispatchFailure
}

// runRoute hands msg to p's worker: within the route's limits, claiming an ask first when the
// route says so, on the thread the state resolves, and records how it went.
//
// The worker runs in ctx: when ctx ends the worker is stopped, and none starts after that (a
// stoppedError). What the bridge asks of the server for the worker goes on regardless.
func (rn *runner) runRoute(ctx context.Context, l *listenerRun, p *routePlan, msg *api.Message) error {
	route := &p.route
	if err := p.guard.reserve(route.Name); err != nil {
		return err
	}
	p.guard.acquire()
	defer p.guard.release()
	if ctx.Err() != nil {
		return &stoppedError{route: route.Name, id: msg.ID}
	}
	work := context.WithoutCancel(ctx)

	claimed := false
	if route.AutoClaim && msg.Ask {
		if msg.Claim != nil {
			return nil
		}
		if _, err := l.srv.Claim(work, msg.ID, &api.ClaimRequest{}); err != nil {
			if claimTaken(err) {
				return nil
			}
			return fmt.Errorf("auto_claim failed for #%d on route %s: %s", msg.ID, rustcompat.Debug(route.Name), err)
		}
		claimed = true
	}

	var threadKey, threadID string
	var resumed bool
	now := rn.now()
	if err := rn.store.update(func(s *State) {
		s.PruneExpired(now, rn.routeTTLs)
		threadKey = s.ResolveThreadKey(route, msg.ID, msg.ReplyTo)
		s.RememberMessageThread(msg.ID, threadKey)
		threadID, resumed = s.ResolveThread(route, threadKey, now, p.ttl)
	}); err != nil {
		return err
	}

	req := DispatchRequest{
		Route:                 *route,
		Msg:                   *msg,
		ListenerAgent:         l.Agent,
		ListenerSession:       l.Session,
		ThreadKey:             threadKey,
		ThreadID:              threadID,
		IsResume:              resumed,
		Workdir:               p.workdir,
		StateDir:              rn.stateDir,
		Home:                  rn.home,
		EnvAntigravityLS:      rn.agyLS,
		EnvAntigravityCSRF:    p.csrf,
		EnvAntigravityProject: rn.agyProj,
	}
	run := func() workerResult {
		rn.running.Add(1)
		defer rn.running.Add(-1)
		out, fail := rn.dispatch(ctx, req)
		return workerResult{out, fail}
	}
	var res workerResult
	if claimed {
		res = renewingClaim(work, l.srv, msg.ID, ClaimRenewEvery, rn.note, run)
	} else {
		res = run()
	}

	end, kept := res.out.End, res.out.KeptWorktree
	if res.fail != nil {
		end, kept = res.fail.End, res.fail.KeptWorktree
	}
	if kept != nil {
		rn.note(fmt.Sprintf("myllra bridge: route %s kept the worktree for #%d at %s: it has changes or commits", route.Name, msg.ID, *kept))
	}
	// The bridge stopped the worker as it shut down. The message is not acked and runs again
	// when the bridge next starts; let go of an ask the bridge claimed for it, so that it does
	// not sit claimed by no one meanwhile, and so that the next start does not skip it as taken.
	stopped := res.fail != nil && ctx.Err() != nil
	if stopped && claimed {
		if err := l.srv.Release(work, msg.ID); err != nil {
			rn.note(fmt.Sprintf("myllra bridge: could not release #%d: %s", msg.ID, render.CleanLine(err.Error())))
		}
	}
	// The process was the whole worker and it is gone. If it left the ask open, let go of it,
	// so it does not sit claimed by no one, and treat the message as handled: sending it again
	// would start the same worker on the same ask.
	settles := claimed && p.oneProcess && !stopped
	if settles {
		rn.settleEndedWorker(work, l, route.Name, msg, end, kept)
	}

	if err := rn.store.update(func(s *State) {
		if route.Lifecycle == LifecycleEphemeral {
			s.MarkClosed(route.Name, threadKey)
		}
		switch {
		case res.fail == nil:
			if res.out.SessionIDOverride != nil {
				s.UpdateSessionID(route.Name, threadKey, *res.out.SessionIDOverride)
			}
			s.recordDispatch(l.key, false, rn.now())
		case settles:
			s.recordDispatch(l.key, true, rn.now())
		}
	}); err != nil {
		return err
	}
	switch {
	case res.fail == nil:
		if res.out.StdoutSummary != "" {
			how := "started"
			if resumed {
				how = "resumed"
			}
			rn.note(fmt.Sprintf("myllra bridge: route %s handled #%d (%s): %s", route.Name, msg.ID, how, render.CleanLine(res.out.StdoutSummary)))
		}
	case stopped:
		return &stoppedError{route: route.Name, id: msg.ID}
	case settles:
		rn.note(fmt.Sprintf("myllra bridge: route %s worker for #%d failed: %s", route.Name, msg.ID, render.CleanLine(res.fail.Message)))
	default:
		return errors.New(res.fail.Message)
	}
	return nil
}

// claimer renews claims.
type claimer interface {
	Claim(ctx context.Context, id int64, req *api.ClaimRequest) (client.Reply[api.ClaimResponse], error)
}

// renewingClaim runs work and, every `every` until it is done, claims ask id again, which renews
// a claim this agent holds.
func renewingClaim[T any](ctx context.Context, c claimer, id int64, every time.Duration, note func(string), work func() T) T {
	done := make(chan T, 1)
	go func() { done <- work() }()
	tick := time.NewTicker(every)
	defer tick.Stop()
	for {
		select {
		case out := <-done:
			return out
		case <-tick.C:
			if _, err := c.Claim(ctx, id, &api.ClaimRequest{}); err != nil {
				note(fmt.Sprintf("myllra bridge: could not renew the claim on #%d: %s", id, render.CleanLine(err.Error())))
			}
		}
	}
}

// settleEndedWorker runs after a one-process worker on an ask the bridge claimed has ended: when
// the ask is not done and this agent still holds it, it releases the claim and says so in a
// reply to the ask.
func (rn *runner) settleEndedWorker(ctx context.Context, l *listenerRun, routeName string, msg *api.Message, end WorkerEnd, kept *string) {
	reply, err := l.srv.Message(ctx, msg.ID)
	if err != nil {
		rn.note(fmt.Sprintf("myllra bridge: could not look at #%d after its worker ended: %s", msg.ID, render.CleanLine(err.Error())))
		return
	}
	// Done, answered for a person to ack, released by the worker itself, or taken over by
	// another agent: nothing to do.
	claim := reply.Value.Message.Claim
	if claim == nil || claim.State == api.ClaimDone || claim.State == api.ClaimAwaitingPerson || !equalFoldASCII(claim.Agent, l.Agent) {
		return
	}
	if err := l.srv.Release(ctx, msg.ID); err != nil {
		rn.note(fmt.Sprintf("myllra bridge: could not release #%d: %s", msg.ID, render.CleanLine(err.Error())))
		return
	}
	askID := msg.ID
	clientID := fmt.Sprintf("bridge-end-%d-%s", askID, NewUUIDv4())
	post := api.PostRequest{
		Text:     endedWorkerNote(routeName, end, kept, l.Session),
		ReplyTo:  &askID,
		ClientID: &clientID,
	}
	if _, err := l.srv.Post(ctx, msg.Channel, &post); err != nil {
		rn.note(fmt.Sprintf("myllra bridge: released #%d but could not say so: %s", askID, render.CleanLine(err.Error())))
	}
}

// endedWorkerNote is the reply the bridge posts when a worker ended and left its ask open.
func endedWorkerNote(route string, end WorkerEnd, kept *string, session string) string {
	text := fmt.Sprintf("myllra bridge: the worker for route %s ended (%s) without closing this ask. I released the claim, so another agent can take it.", route, end.Describe())
	if kept != nil {
		text += fmt.Sprintf(" It left changes; its worktree is kept at %s on %s.", *kept, session)
	}
	return text
}

// recordAck moves l's cursor in the state and writes it.
func (rn *runner) recordAck(l *listenerRun, id int64) error {
	return rn.store.update(func(s *State) { s.recordAck(l.key, id, rn.now()) })
}

// recordError counts a failure on l; a state file that cannot be written is left for the next
// write to report.
func (rn *runner) recordError(l *listenerRun) {
	_ = rn.store.update(func(s *State) { s.recordError(l.key) })
}

// IsBridgeSelf reports whether msg was written by the listener that got it or by another
// listener of this bridge, so the bridge never answers itself in a loop.
func IsBridgeSelf(msg *api.Message, current *Listener, all []Listener) bool {
	if msg.Author.Kind != api.AuthorAgent {
		return false
	}
	wrote := func(l *Listener) bool {
		return equalFoldASCII(msg.Author.Handle, l.Agent) && equalFoldASCII(msg.Author.Session, l.Session)
	}
	if wrote(current) {
		return true
	}
	for i := range all {
		if wrote(&all[i]) {
			return true
		}
	}
	return false
}

// relayedFromAnother reports whether msg is a copy the server relayed into an own channel that
// an agent of another person than the channel's wrote. Such text comes from anyone in the
// organisation who named this person.
func relayedFromAnother(msg *api.Message) bool {
	if msg.RelayedFrom == nil {
		return false
	}
	person := ""
	if rest, ok := strings.CutPrefix(msg.Channel, "own-"); ok {
		person = rest
	}
	if msg.Author.Kind == api.AuthorAgent {
		return !equalFoldASCII(msg.Author.Owner, person)
	}
	return true
}

// MatchesRoute reports whether route takes msg for listener: every condition the route sets
// holds.
func MatchesRoute(route *Route, listener *Listener, msg *api.Message) bool {
	if msg.UntrustedExternal && !route.AllowUntrustedExternal {
		return false
	}
	if route.OnlyAsks && !msg.Ask {
		return false
	}
	if route.MatchListener != nil && !equalFoldASCII(*route.MatchListener, listener.Session) {
		return false
	}
	if route.MatchChannel != nil {
		channel := *route.MatchChannel
		own := strings.HasPrefix(msg.Channel, "own-")
		matched := equalFoldASCII(msg.Channel, channel)
		if equalFoldASCII(channel, "own") {
			matched = own
		}
		if !matched {
			return false
		}
		// An own channel, named as own or as own-<handle>: before relaying, only its person's
		// agents wrote there, so a copy from anyone else needs the route to opt in.
		if own && !route.AllowRelayed && relayedFromAnother(msg) {
			return false
		}
	}
	if route.MatchAgent != nil && !mentioned(msg, *route.MatchAgent) {
		return false
	}
	if route.MatchSkill != nil && !mentioned(msg, *route.MatchSkill) {
		return false
	}
	return true
}

// mentioned reports whether msg reached name by an @mention.
func mentioned(msg *api.Message, name string) bool {
	return slices.ContainsFunc(msg.Mentions, func(m string) bool { return equalFoldASCII(m, name) })
}

// lockedNote is r.Note for several listeners at once: one line at a time.
func lockedNote(r *cmdenv.Run) func(string) {
	var mu sync.Mutex
	return func(text string) {
		mu.Lock()
		defer mu.Unlock()
		r.Note(text)
	}
}
