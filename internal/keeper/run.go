package keeper

// The keeper's loop. Each watch looks at one part of the system on its own clock; what it finds
// becomes a post, or an ask that the keeper claims and hands to a worker. The watching is plain
// code; only the worker thinks.
//
// Inside, this differs from run.rs in ways that do not show outside:
//   - The durations in keeper.toml are read once, when the keeper is made, not on each look.
//   - What a watch says is made by functions that only make text (ciFailure, healthDown,
//     routingSummary, routingDetails, period.text), apart from the calls that find it out, so
//     every text is tested without a server.
//   - The asks watch and the digest read the open asks of the team channels through one helper.
//   - Work runs in goroutines that hand back their Report on a channel. Only the goroutine that
//     calls the Keeper's methods touches its state, so the state needs no lock.
//   - The clock and the worker are fields, so that tests set them.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"net"
	"net/http"
	"net/http/httptrace"
	"os"
	"os/exec"
	"os/signal"
	"slices"
	"strings"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/bridge"
	"github.com/srcfl/myllra/internal/cli/cmdenv"
	"github.com/srcfl/myllra/internal/client"
	"github.com/srcfl/myllra/internal/render"
	"github.com/srcfl/myllra/internal/rustcompat"
	"github.com/srcfl/myllra/internal/tlsx"
	"github.com/srcfl/myllra/internal/version"
)

// Watch is one thing the keeper looks at.
type Watch string

const (
	WatchCI      Watch = "ci"
	WatchHealth  Watch = "health"
	WatchAsks    Watch = "asks"
	WatchRouting Watch = "routing"
	WatchGate    Watch = "gate"
	WatchDigest  Watch = "digest"
)

// WatchEvery is a watch and how often it runs.
type WatchEvery struct {
	Watch Watch
	Every time.Duration
}

const (
	// digestLook is how often the digest watch looks. The digest keeps its own clock in the
	// state; looking each minute is enough.
	digestLook = time.Minute
	// The longest and shortest the loop waits for news between looks, in seconds. The server
	// holds a wait for at most 25.
	waitAtLeast, waitAtMost = 1, 25
	// probeConnect and probeTimeout bound one look at /healthz.
	probeConnect = 5 * time.Second
	probeTimeout = 10 * time.Second
	// alertLimit is how long the alert command may run.
	alertLimit = 30 * time.Second
)

// Watches are the watches cfg turns on, in the order they run, with how often each looks.
func Watches(cfg *Config) []WatchEvery {
	every := func(raw string) time.Duration { return durationOr(raw, 60) }
	var out []WatchEvery
	if cfg.CI != nil {
		out = append(out, WatchEvery{WatchCI, every(cfg.CI.Every)})
	}
	if cfg.Health != nil {
		out = append(out, WatchEvery{WatchHealth, every(cfg.Health.Every)})
	}
	// Asks need someone to do them.
	if cfg.Asks != nil && cfg.Worker != nil {
		out = append(out, WatchEvery{WatchAsks, every(cfg.Asks.Every)})
	}
	if cfg.Routing != nil {
		out = append(out, WatchEvery{WatchRouting, every(cfg.Routing.Every)})
	}
	if cfg.Gate != nil {
		out = append(out, WatchEvery{WatchGate, every(cfg.Gate.Every)})
	}
	if cfg.Digest != nil {
		out = append(out, WatchEvery{WatchDigest, digestLook})
	}
	return out
}

// timing is every duration in keeper.toml that the watches use, read once.
type timing struct {
	watches []WatchEvery
	// takeAfter is [asks] take_after: how long an ask that only reaches the keeper waits for
	// someone else.
	takeAfter time.Duration
	// staleAfter is [asks] stale_after; 0 when it is not set, since a set one is at least 1 s.
	staleAfter time.Duration
	// digestEvery is [digest] every.
	digestEvery time.Duration
	// updateEvery is [update] every; 0 when the keeper does not update itself.
	updateEvery time.Duration
}

func newTiming(cfg *Config) timing {
	t := timing{watches: Watches(cfg)}
	if every, ok := cfg.UpdateEvery(); ok {
		t.updateEvery = max(every, time.Second)
	}
	if cfg.Asks != nil {
		t.takeAfter = durationOr(cfg.Asks.TakeAfter, 600)
		if cfg.Asks.StaleAfter != nil {
			t.staleAfter = durationOr(*cfg.Asks.StaleAfter, 7200)
		}
	}
	if cfg.Digest != nil {
		t.digestEvery = durationOr(cfg.Digest.Every, 86_400)
	}
	return t
}

// durationOr is raw read as the bridge reads a duration, else fallback seconds. LoadConfig has
// refused a duration that does not read, so the fallback is only a guard.
func durationOr(raw string, fallback uint64) time.Duration {
	secs, err := bridge.ParseDurationSecs(raw)
	if err != nil {
		secs = fallback
	}
	return seconds(secs)
}

// seconds is n seconds, or the longest Duration when n is more than one holds (292 years).
func seconds(n uint64) time.Duration {
	if n > math.MaxInt64/uint64(time.Second) {
		return math.MaxInt64
	}
	return time.Duration(n) * time.Second
}

// Keeper runs the watches. Its methods are called from one goroutine; the work it starts runs in
// goroutines of its own, which hand back a Report on ended.
type Keeper struct {
	cfg        Config
	client     *client.Client
	statePath  string
	state      State
	place      *Place // nil without [worker]: the keeper only watches and tells
	maxWorkers int
	running    int
	ended      chan workEnd
	me         *api.Me
	escalation string // "@fredrik" and the like, from escalate_to
	timing     timing
	prober     *http.Client
	stderr     io.Writer

	// exe is this program, which an update replaces; "" when it cannot be told, and then the
	// keeper does not update itself.
	exe     string
	updater selfUpdater
	// updateTrouble says why the last update did not install, for the digest; "" when none failed.
	updateTrouble string

	// now is the time on the wall; work runs a begun job to its end. Tests set both.
	now  func() time.Time
	work func(context.Context, *Begun, Place) Report
}

// workEnd is a piece of work that ended: its report, or why its goroutine failed.
type workEnd struct {
	report  Report
	failure string
}

// NewKeeper makes the keeper for cfg: its client, its state, and where its workers run.
func NewKeeper(r *cmdenv.Run, cfg Config) (*Keeper, error) {
	url := cfg.URL
	if url == nil {
		url = r.URL
	}
	agent := cfg.Agent
	target, err := client.AgentTarget(&cmdenv.Global{URL: url, Key: r.Key, ActingAs: &agent}, r.Env)
	if err != nil {
		return nil, asFail(err)
	}
	c, err := client.New(target.URL, target.Token, cfg.Session)
	if err != nil {
		return nil, err
	}
	c = c.URLFrom(target.URLFrom)
	if target.Refresh != nil {
		c = c.RenewingFrom(client.Refresher(target.Refresh))
	}
	if c, err = c.ActingAs(cfg.Agent); err != nil {
		return nil, err
	}
	statePath, err := cfg.StatePath(r.Env)
	if err != nil {
		return nil, asFail(err)
	}
	state, err := LoadState(statePath)
	if err != nil {
		return nil, asFail(err)
	}
	stateDir, ok := rustcompat.Parent(statePath)
	if !ok {
		stateDir = "."
	}
	var envFile *string
	if path, ok := cfg.EnvFilePath(r.Env); ok {
		envFile = &path
	}
	k := &Keeper{
		cfg:        cfg,
		client:     c,
		statePath:  statePath,
		state:      state,
		escalation: cfg.Escalation(),
		timing:     newTiming(&cfg),
		prober:     newProber(),
		stderr:     r.Stderr,
		updater:    newSelfUpdater(&cfg),
		now:        func() time.Time { return time.Now().UTC() },
		work:       RunJob,
	}
	if exe, err := os.Executable(); err == nil {
		k.exe = exe
	}
	if _, err := WorkerEnv(envFile); err != nil {
		k.note("myllra keeper: %s; no worker starts until that is fixed", err)
	}
	if route, ok := cfg.WorkerRoute(); ok {
		k.place = &Place{Route: route, Agent: cfg.Agent, StateDir: stateDir, Home: home(r.Env), EnvFile: envFile,
			Escalation: k.escalation}
		k.maxWorkers = route.MaxConcurrentOrDefault()
	}
	k.maxWorkers = max(k.maxWorkers, 1)
	// Room for every report, so a worker that ends never waits for the loop.
	k.ended = make(chan workEnd, k.maxWorkers)
	return k, nil
}

// note writes a line for the person who runs the keeper.
func (k *Keeper) note(format string, args ...any) {
	w := k.stderr
	if w == nil {
		w = os.Stderr
	}
	_, _ = fmt.Fprintf(w, format+"\n", args...)
}

// Start checks who the key belongs to and starts the session's cursor, so the keeper hears from
// now on.
func (k *Keeper) Start(ctx context.Context) error {
	me, err := k.client.Me(ctx)
	if err != nil {
		return err
	}
	timeout, limit, ack := uint64(0), uint32(1), false
	if _, err := k.client.Wait(ctx, &api.WaitQuery{Timeout: &timeout, Limit: &limit, Ack: &ack}); err != nil {
		return err
	}
	k.me = &me.Value
	k.goOnAs(me.Value.Agent.Handle)
	return nil
}

// goOnAs takes the handle the server shows the keeper's agent by when the config names it by
// another: an old handle the agent gave up in a rename, which still names it for 30 days. The
// server shows authors, mentions and claims by the handle the agent has now, so that is what the
// keeper compares with from then on, or it would take its own asks and lose track of its claims.
// Its requests and its workers keep the configured name, under which the key is kept, while it
// works.
func (k *Keeper) goOnAs(handle string) {
	if handle == "" || asciiEqualFold(handle, k.cfg.Agent) {
		return
	}
	k.note("myllra keeper: %s is now %s, and the keeper goes on as %s; the old handle stops working 30 days "+
		"after the rename: set agent = %q in the keeper's config, and move its key with myllra agent rename or "+
		"myllra login", k.cfg.Agent, render.CleanLine(handle), render.CleanLine(handle), render.CleanLine(handle))
	k.cfg.Agent = handle
	if k.place != nil {
		k.place.Handle = handle
	}
}

// Save forgets what was handled long ago and writes the state. A state that cannot be written
// is said, and the keeper goes on.
func (k *Keeper) Save() {
	k.state.Prune(k.now())
	if err := SaveState(k.statePath, &k.state); err != nil {
		k.note("myllra keeper: %s", err)
	}
}

// RunWatch looks once with w, says what went wrong if anything did, and saves the state.
func (k *Keeper) RunWatch(ctx context.Context, w Watch) {
	var err error
	switch w {
	case WatchCI:
		err = k.ci(ctx)
	case WatchHealth:
		err = k.health(ctx)
	case WatchAsks:
		err = k.asks(ctx)
	case WatchRouting:
		err = k.routing(ctx)
	case WatchGate:
		err = k.gate(ctx)
	case WatchDigest:
		err = k.digest(ctx)
	}
	if err != nil {
		k.note("myllra keeper: %s watch: %s", w, render.CleanLine(err.Error()))
	}
	k.Save()
}

// Once runs every watch once, then waits for the work it started. For --once and tests.
func (k *Keeper) Once(ctx context.Context) {
	for _, w := range k.timing.watches {
		k.RunWatch(ctx, w.Watch)
	}
	for k.running > 0 {
		k.finished(<-k.ended)
	}
	k.Save()
}

// Forever runs the watches on their clocks until Ctrl-C (or until ctx ends). Between looks it
// waits for news in its session: an ask that comes may be for the keeper, so the asks watch
// looks at once rather than on its clock. Work that has started runs on after the keeper stops.
func (k *Keeper) Forever(ctx context.Context) {
	list := k.timing.watches
	start := time.Now()
	next := make(map[Watch]time.Time, len(list))
	names := make([]string, len(list))
	for i, w := range list {
		next[w.Watch] = start
		names[i] = string(w.Watch)
	}
	k.note("myllra keeper: %s watching: %s", k.cfg.Agent, strings.Join(names, ", "))
	// Ctrl-C ends the loop, as it did in the Rust build, which caught it and exited 0. Any other
	// signal ends the process.
	stop, unhook := signal.NotifyContext(ctx, os.Interrupt)
	defer unhook()
	// The first look for a newer release is at the start: a keeper that was down a while may lag.
	nextUpdate := start
	for stop.Err() == nil {
		now := time.Now()
		for _, w := range list {
			if !next[w.Watch].After(now) {
				k.RunWatch(ctx, w.Watch)
				next[w.Watch] = time.Now().Add(w.Every)
			}
		}
		// A look that waited for a worker comes again at the next turn, not an hour later.
		if every := k.timing.updateEvery; every > 0 && !nextUpdate.After(now) && k.selfUpdate(stop) {
			nextUpdate = time.Now().Add(every)
		}
		secs := waitSeconds(next, now)
		heard, failed := k.waitForNews(stop, secs)
		if heard {
			if _, ok := next[WatchAsks]; ok {
				next[WatchAsks] = time.Now()
			}
		}
		if failed {
			// Myllra did not answer: wait as long as the wait would have, then look again.
			select {
			case <-stop.Done():
			case <-time.After(time.Duration(secs) * time.Second):
			}
		}
	}
	if k.running > 0 {
		k.note("myllra keeper: stopping; %d worker(s) go on alone and close or release their asks", k.running)
	}
	k.Save()
}

// waitSeconds is how long the loop may wait for news before the next watch is due, in whole
// seconds, from 1 to 25.
func waitSeconds(next map[Watch]time.Time, now time.Time) uint64 {
	earliest := now
	first := true
	for _, due := range next {
		if first || due.Before(earliest) {
			earliest, first = due, false
		}
	}
	wait := max(time.Until(earliest), 0)
	return min(max(uint64(wait/time.Second), waitAtLeast), waitAtMost)
}

// waitForNews waits up to secs for messages in the keeper's session, acking them. It ends
// sooner when a worker ends (the work is settled and the state saved) or when stop ends. heard:
// an ask came; failed: the wait itself failed.
func (k *Keeper) waitForNews(stop context.Context, secs uint64) (heard, failed bool) {
	ctx, cancel := context.WithCancel(stop)
	defer cancel()
	limit, ack := uint32(100), true
	type waited struct {
		reply client.Reply[api.WaitResponse]
		err   error
	}
	woke := make(chan waited, 1)
	go func() {
		reply, err := k.client.Wait(ctx, &api.WaitQuery{Timeout: &secs, Limit: &limit, Ack: &ack})
		woke <- waited{reply, err}
	}()
	var w waited
	select {
	case w = <-woke:
	case end := <-k.ended:
		k.finished(end)
		k.Save()
		// The wait is called off. What it brought before it was is still news.
		cancel()
		if w = <-woke; w.err != nil {
			return false, false
		}
	case <-stop.Done():
		cancel()
		<-woke
		return false, false
	}
	if w.err != nil {
		return false, true
	}
	return slices.ContainsFunc(w.reply.Value.Messages, func(m api.Message) bool { return m.Ask }), false
}

// finished counts a piece of work that ended and says how.
func (k *Keeper) finished(end workEnd) {
	k.running--
	if end.failure != "" {
		k.note("myllra keeper: a worker task failed: %s", end.failure)
		return
	}
	r := end.report
	state := "open"
	if r.Done {
		k.state.Tally.Done++
		state = "done"
	} else {
		k.state.Tally.HandedBack++
	}
	k.note("myllra keeper: %s work on #%d ended (%s); the ask is %s", r.Kind, r.AskID, r.End.Describe(), state)
}

// hasRoom reports whether a worker may start now.
func (k *Keeper) hasRoom() bool {
	return k.place != nil && k.running < k.maxWorkers
}

// who is what a brief for work on askID in channel needs.
func (k *Keeper) who(channel string, askID int64) *Who {
	return &Who{Agent: k.cfg.Agent, Channel: channel, AskID: askID, Escalation: k.escalation}
}

// post posts req in channel from the keeper's session and gives back the message.
func (k *Keeper) post(ctx context.Context, channel string, req api.PostRequest) (api.Message, error) {
	reply, err := k.client.Post(ctx, channel, &req)
	if err != nil {
		return api.Message{}, err
	}
	return reply.Value.Message, nil
}

// startJob leases what the job touches, claims its ask in a session of its own and starts the
// worker. False when it did not start: the reason is noted, and a lease another agent holds is
// said in a reply to the ask.
func (k *Keeper) startJob(ctx context.Context, job Job) bool {
	if k.place == nil {
		return false
	}
	askID, channel, lease := job.Ask.ID, job.Ask.Channel, job.Lease
	begun, skip := Begin(ctx, k.client, k.cfg.Session, job)
	if skip == nil {
		k.state.Tally.Took++
		k.spawn(ctx, begun, *k.place)
		return true
	}
	// The kinds of Skip: leased, taken and failed.
	switch skip.Kind {
	case "leased":
		k.note("myllra keeper: left #%d: another agent leases %s", askID, lease)
		text := fmt.Sprintf("I leave this to whoever holds the lease on %s: %s", lease, skip.Text)
		_, _ = k.post(ctx, channel, api.PostRequest{Text: text, ReplyTo: &askID})
	case "taken":
	default:
		k.note("myllra keeper: could not start work on #%d: %s", askID, render.CleanLine(skip.Text))
	}
	return false
}

// spawn runs a begun job in a goroutine of its own. The work does not end with ctx: a worker
// that has started runs to its end, as in the Rust build. A panic in it ends that piece of work
// and not the keeper, as a panic in a tokio task did.
func (k *Keeper) spawn(ctx context.Context, begun *Begun, place Place) {
	k.running++
	work, ended := k.work, k.ended
	ctx = context.WithoutCancel(ctx)
	go func() {
		var end workEnd
		defer func() {
			if p := recover(); p != nil {
				end = workEnd{failure: fmt.Sprint(p)}
			}
			ended <- end
		}()
		end.report = work(ctx, begun, place)
	}()
}

// ---- ci ----------------------------------------------------------------------------------

func (k *Keeper) ci(ctx context.Context) error {
	ci := k.cfg.CI
	if ci == nil {
		return nil
	}
	runs, err := GhRuns(ctx, ci)
	if err != nil {
		return err
	}
	run, ok := GhNewest(runs)
	// A run that goes on may be the fix: wait for its end.
	if !ok || !run.Finished() {
		return nil
	}
	if run.Conclusion == "success" {
		if k.state.CI.Red {
			text := fmt.Sprintf("CI on %s is green again at %s (%s): %s", ci.Branch, run.ShortSHA(), run.Title, run.URL)
			clientID := fmt.Sprintf("keeper-ci-green-%d", run.ID)
			if _, err := k.post(ctx, k.cfg.Channel, api.PostRequest{Text: text, ClientID: &clientID}); err != nil {
				return err
			}
		}
		lastRun := run.ID
		k.state.CI = CIState{LastRun: &lastRun}
		return nil
	}
	if !run.Failed() {
		return nil
	}
	key := fmt.Sprintf("ci:%d", run.ID)
	if k.state.WasHandled(key) {
		return nil
	}
	failed, err := GhFailedJobs(ctx, ci, run.ID)
	if err != nil {
		return err
	}
	what, jobs, deployOnly := ciFailure(ci.Branch, run, failed)
	clientID := "keeper-" + key
	tries := k.state.CI.Tries
	triedEnough := tries >= ci.MaxTries
	// Once a person has been asked, one open ask is enough until CI is green again.
	if k.state.CI.Escalated {
		k.state.MarkHandled(key, k.now())
		return nil
	}
	if k.place == nil || triedEnough {
		help := "Can someone take it?"
		if len(k.cfg.EscalateTo) > 0 {
			help = k.escalation + " can someone take it?"
		}
		text := what + "\n" + help
		if triedEnough {
			text = fmt.Sprintf("%s\nCI has been red %d times in a row and I have tried %d times. %s", what, tries+1, tries, help)
		}
		if _, err := k.post(ctx, k.cfg.Channel, api.PostRequest{Text: text, Ask: true, ClientID: &clientID}); err != nil {
			return err
		}
		k.state.CI.Red = true
		k.state.CI.Escalated = true
		k.state.Tally.Found++
		k.state.MarkHandled(key, k.now())
		return nil
	}
	if !k.hasRoom() {
		return nil
	}
	ask, err := k.post(ctx, k.cfg.Channel, api.PostRequest{Text: what, Ask: true, ClientID: &clientID})
	if err != nil {
		return err
	}
	k.state.CI.Red = true
	k.state.Tally.Found++
	k.state.MarkHandled(key, k.now())
	who := k.who(ask.Channel, ask.ID)
	kind, brief := "ci", ""
	if deployOnly {
		healthz := "the server's /healthz"
		if k.cfg.Health != nil {
			healthz = k.cfg.Health.URL
		}
		kind, brief = "deploy", BriefDeploy(who, ci.Repo, run.ID, run.URL, run.ShortSHA(), healthz)
	} else {
		brief = BriefCI(who, ci.Repo, run.ID, run.URL, run.ShortSHA(), jobs)
	}
	job := Job{
		Kind:      kind,
		Ask:       ask,
		Lease:     "myllra:ci",
		LeaseNote: fmt.Sprintf("keeper: red %s run %d on %s", kind, run.ID, ci.Branch),
		Brief:     brief,
	}
	if k.startJob(ctx, job) {
		k.state.CI.Tries++
	}
	return nil
}

// ciFailure is what the keeper says of a red run on branch: what failed, the failed jobs as a
// list, and whether only the deploy failed.
func ciFailure(branch string, run *GhRun, failed []string) (what, jobs string, deployOnly bool) {
	deployOnly = len(failed) > 0 && !slices.ContainsFunc(failed, func(j string) bool { return j != "deploy" })
	jobs = "none named"
	if len(failed) > 0 {
		jobs = strings.Join(failed, ", ")
	}
	if deployOnly {
		what = fmt.Sprintf("The deploy of %s to the team's Myllra failed: job deploy in run %d (%s). %s",
			run.ShortSHA(), run.ID, run.Title, run.URL)
	} else {
		what = fmt.Sprintf("CI on %s failed: run %d at %s (%s), failed jobs: %s. %s",
			branch, run.ID, run.ShortSHA(), run.Title, jobs, run.URL)
	}
	return what, jobs, deployOnly
}

// ---- health ------------------------------------------------------------------------------

func (k *Keeper) health(ctx context.Context) error {
	health := k.cfg.Health
	if health == nil {
		return nil
	}
	now := k.now()
	if reason, up := look(ctx, k.prober, health.URL); !up {
		return k.healthDown(ctx, health, now, reason)
	}
	return k.healthBack(ctx, now)
}

// healthBack is a look that Myllra answered. After an outage it closes the alarm with what
// happened, or says it in the channel when no alarm got out.
func (k *Keeper) healthBack(ctx context.Context, now time.Time) error {
	was := k.state.Health
	k.state.Health = HealthState{DownSecs: was.DownSecs}
	if was.DownSince == nil {
		return nil
	}
	since := *was.DownSince
	k.state.Health.DownSecs += max(wholeSeconds(now.Sub(since)), 0)
	text := fmt.Sprintf("Myllra answers again at %s. It did not answer from %s (%s): %s.",
		when(now), when(since), howLong(since, now), was.Reason)
	if was.AlarmID == nil {
		_, err := k.post(ctx, k.cfg.Channel, api.PostRequest{Text: text + " I could not say so while it was down."})
		return err
	}
	alarm := *was.AlarmID
	_, err := k.client.Done(ctx, alarm, &api.DoneRequest{Text: text})
	// The alarm names a person, so done leaves it for them to ack. When someone else holds,
	// closed or answered it, the note goes as a reply.
	switch errorCode(err) {
	case api.CodeClaimed, api.CodeAlreadyDone, api.CodeAwaitingPerson:
		_, err := k.post(ctx, k.cfg.Channel, api.PostRequest{Text: text, ReplyTo: &alarm})
		return err
	}
	return nil
}

// healthDown is a look that failed. Once down_after looks in a row failed, Myllra is down since
// the first of them, and the keeper posts an alarm; when even that fails it says so once and
// runs the alert command.
func (k *Keeper) healthDown(ctx context.Context, health *HealthConfig, now time.Time, reason string) error {
	h := &k.state.Health
	h.Fails++
	if h.Fails == 1 {
		first := now
		h.FirstFailAt = &first
	}
	h.Reason = reason
	if h.Fails >= health.DownAfter && h.DownSince == nil {
		since := now
		if h.FirstFailAt != nil {
			since = *h.FirstFailAt
		}
		h.DownSince = &since
		k.state.Tally.Found++
	}
	if h.DownSince == nil || h.AlarmID != nil {
		return nil
	}
	text := healthAlarm(health.URL, *h.DownSince, h.Reason)
	if len(k.cfg.EscalateTo) > 0 {
		text = k.escalation + " " + text
	}
	clientID := fmt.Sprintf("keeper-down-%d", h.DownSince.Unix())
	alarm, err := k.post(ctx, k.cfg.Channel, api.PostRequest{Text: text, Ask: true, ClientID: &clientID})
	if err == nil {
		h.AlarmID = &alarm.ID
		return nil
	}
	// Once an outage: the keeper tries to post on each look, but says so once.
	if h.Alerted {
		return nil
	}
	h.Alerted = true
	k.note("myllra keeper: Myllra is down and the alarm could not be posted: %s", render.CleanLine(err.Error()))
	if len(health.AlertCommand) > 0 {
		// The alert runs on when the keeper is told to stop, as it did in the Rust build.
		if err := runAlert(context.WithoutCancel(ctx), health.AlertCommand, text, alertLimit); err != nil {
			k.note("myllra keeper: %s", err)
		}
	}
	return nil
}

// healthAlarm is the alarm for a Myllra at url that has not answered since then.
func healthAlarm(url string, since time.Time, reason string) string {
	return fmt.Sprintf("Myllra at %s has not answered {\"ok\":true} since %s: %s. Someone with the "+
		"launcher token: `deploy/launcher.py status`, then `deploy/launcher.py logs 100`.",
		url, when(since), reason)
}

// newProber is the HTTP client for /healthz, made as the Rust build made its own: 5 seconds to
// connect, 10 for the whole look, and tlsx.Transport's Mozilla roots alone, HTTP/1.1, no
// compression and the proxy from the environment.
func newProber() *http.Client {
	return &http.Client{Transport: tlsx.Transport(probeConnect), Timeout: probeTimeout}
}

// look is one look at /healthz: up when it answers 2xx with {"ok":true} in the body (spaces
// aside), else what it did instead, such as HTTP 503 or no connection.
func look(ctx context.Context, hc *http.Client, url string) (reason string, up bool) {
	// connected: this hop of the look has a connection, so a failure from here on is no
	// answer, not no connection.
	var connected atomic.Bool
	trace := &httptrace.ClientTrace{
		GetConn: func(string) { connected.Store(false) },
		GotConn: func(httptrace.GotConnInfo) { connected.Store(true) },
	}
	req, err := http.NewRequestWithContext(httptrace.WithClientTrace(ctx, trace), http.MethodGet, url, nil)
	if err != nil {
		return "no answer", false
	}
	// What reqwest sent: Accept */*, and no User-Agent.
	req.Header.Set("Accept", "*/*")
	req.Header.Set("User-Agent", "")
	resp, err := hc.Do(req)
	if err != nil {
		return lookFailure(err, connected.Load()), false
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		// reqwest's text() gave nothing at all for a body that broke off.
		body = nil
	}
	compact := strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) {
			return -1
		}
		return r
	}, string(body))
	if resp.StatusCode >= 200 && resp.StatusCode <= 299 && strings.Contains(compact, `"ok":true`) {
		return "", true
	}
	return fmt.Sprintf("HTTP %d", resp.StatusCode), false
}

// lookFailure words a look that got no answer as the Rust build did: no connection when it
// could not connect, no answer within 10 s when the time ran out after that, else no answer.
func lookFailure(err error, connected bool) string {
	var op *net.OpError
	if errors.As(err, &op) && op.Op == "dial" {
		return "no connection"
	}
	var ne net.Error
	timedOut := errors.As(err, &ne) && ne.Timeout()
	switch {
	case timedOut:
		return "no answer within 10 s"
	case !connected:
		// TLS or a proxy refused it before a connection stood.
		return "no connection"
	}
	return "no answer"
}

// runAlert runs command with text on its standard input, for at most limit. Whatever it exits
// with is fine; only one that cannot start or runs too long is an error.
func runAlert(ctx context.Context, command []string, text string, limit time.Duration) error {
	if len(command) == 0 {
		return errors.New("empty alert_command")
	}
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	cmd := exec.CommandContext(ctx, command[0], command[1:]...)
	cmd.Stdin = strings.NewReader(text)
	cmd.WaitDelay = time.Second
	if err := cmd.Start(); err != nil {
		return errors.New("could not start alert_command")
	}
	if err := cmd.Wait(); err != nil && ctx.Err() != nil {
		return errors.New("alert_command ran too long")
	}
	return nil
}

// ---- asks --------------------------------------------------------------------------------

// pick is an ask the keeper means to take, with why, for the brief.
type pick struct {
	msg api.Message
	why string
}

func (k *Keeper) asks(ctx context.Context) error {
	if k.cfg.Asks == nil || !k.hasRoom() {
		return nil
	}
	now := k.now()
	var picked []pick
	reaching, err := k.client.Open(ctx, &api.OpenQuery{})
	if err != nil {
		return err
	}
	for _, msg := range reaching.Value.Messages {
		if !k.mayTake(&msg) {
			continue
		}
		switch {
		case mentions(&msg, k.cfg.Agent):
			picked = append(picked, pick{msg, "it names you"})
		case now.Sub(msg.CreatedAt) >= k.timing.takeAfter:
			picked = append(picked, pick{msg, fmt.Sprintf("it reached you in #%s and no one took it for %d min",
				msg.Channel, minutes(msg.CreatedAt, now))})
		}
	}
	if k.timing.staleAfter > 0 {
		open, err := k.teamAsks(ctx)
		if err != nil {
			return err
		}
		for _, msg := range open {
			if !k.mayTake(&msg) || now.Sub(msg.CreatedAt) < k.timing.staleAfter ||
				slices.ContainsFunc(picked, func(p pick) bool { return p.msg.ID == msg.ID }) {
				continue
			}
			picked = append(picked, pick{msg, fmt.Sprintf("no one has taken it in #%s for %d min",
				msg.Channel, minutes(msg.CreatedAt, now))})
		}
	}
	for _, p := range picked {
		if !k.hasRoom() {
			break
		}
		id := p.msg.ID
		key := fmt.Sprintf("ask:%d", id)
		job := Job{
			Kind:      "ask",
			Ask:       p.msg,
			Lease:     key,
			LeaseNote: fmt.Sprintf("keeper: working on ask %d in #%s", id, p.msg.Channel),
			Brief:     BriefAsk(k.who(p.msg.Channel, id), p.why),
		}
		// Started, or someone else has it: either way it is not the keeper's to take again. An
		// ask left for a lease holder stays open and is looked at again later.
		if k.startJob(ctx, job) || k.askIsTaken(ctx, id) {
			k.state.MarkHandled(key, k.now())
		}
	}
	return nil
}

// mayTake reports whether msg is an open ask the keeper may take and has not handled before.
func (k *Keeper) mayTake(msg *api.Message) bool {
	return takeable(msg, k.cfg.Agent) && !k.state.WasHandled(fmt.Sprintf("ask:%d", msg.ID))
}

// takeable reports whether msg is an open ask that agent may take: not its own, not from a
// partner, not held, not done, and not one that waits for a person, unless it names agent too.
func takeable(msg *api.Message, agent string) bool {
	if !msg.Ask || msg.Redacted || msg.UntrustedExternal {
		return false
	}
	if msg.Author.Kind == api.AuthorAgent && asciiEqualFold(msg.Author.Handle, agent) {
		return false
	}
	if len(msg.AwaitingPerson) > 0 && !mentions(msg, agent) {
		return false
	}
	return msg.Claim == nil || msg.Claim.State == api.ClaimExpired
}

// mentions reports whether msg names agent.
func mentions(msg *api.Message, agent string) bool {
	return slices.ContainsFunc(msg.Mentions, func(m string) bool { return asciiEqualFold(m, agent) })
}

// askIsTaken reports whether another agent holds the ask, or it is done; false when the server
// does not say.
func (k *Keeper) askIsTaken(ctx context.Context, id int64) bool {
	reply, err := k.client.Message(ctx, id)
	if err != nil {
		return false
	}
	claim := reply.Value.Message.Claim
	return claim != nil && claim.State != api.ClaimExpired
}

// teamAsks are the open asks in every team channel, channel by channel.
func (k *Keeper) teamAsks(ctx context.Context) ([]api.Message, error) {
	channels, err := k.client.Channels(ctx)
	if err != nil {
		return nil, err
	}
	var asks []api.Message
	for _, channel := range channels.Value.Channels {
		if channel.Kind != api.ChannelTeam {
			continue
		}
		name := channel.Name
		open, err := k.client.Open(ctx, &api.OpenQuery{Channel: &name})
		if err != nil {
			return nil, err
		}
		asks = append(asks, open.Value.Messages...)
	}
	return asks, nil
}

// ---- routing -----------------------------------------------------------------------------

func (k *Keeper) routing(ctx context.Context) error {
	limit := uint32(50)
	reply, err := k.client.RoutingFeedback(ctx, &api.RoutingFeedbackQuery{Limit: &limit})
	if err != nil {
		return err
	}
	events := reply.Value.Events
	if k.state.RoutingCursor == nil {
		// The first look starts from now: old misses are history.
		newest := int64(0)
		for _, e := range events {
			newest = max(newest, e.ID)
		}
		k.state.RoutingCursor = &newest
		return nil
	}
	cursor := *k.state.RoutingCursor
	moved := cursor
	var fresh []api.RoutingEventInfo
	for _, e := range events {
		moved = max(moved, e.ID)
		if e.ID > cursor && !madeBy(&e, k.cfg.Agent) {
			fresh = append(fresh, e)
		}
	}
	if len(fresh) == 0 {
		k.state.RoutingCursor = &moved
		return nil
	}
	// With a worker that is busy, look again later rather than skip these.
	if k.place != nil && !k.hasRoom() {
		return nil
	}
	k.state.RoutingCursor = &moved
	k.state.Tally.Found += uint64(len(fresh))
	summary := routingSummary(fresh)
	if k.place == nil {
		text := fmt.Sprintf("Routing missed %d time(s) since my last look: %s. `myllra route --feedback` lists them.",
			len(fresh), summary)
		_, err := k.post(ctx, k.cfg.Channel, api.PostRequest{Text: text})
		return err
	}
	first := fresh[0].ID
	for _, e := range fresh {
		first = min(first, e.ID)
	}
	text := fmt.Sprintf("Routing missed %d time(s) since my last look: %s. I am looking at why.", len(fresh), summary)
	clientID := fmt.Sprintf("keeper-routing-%d", first)
	ask, err := k.post(ctx, k.cfg.Channel, api.PostRequest{Text: text, Ask: true, ClientID: &clientID})
	if err != nil {
		return err
	}
	k.startJob(ctx, Job{
		Kind:      "routing",
		Ask:       ask,
		Lease:     "myllra:routing",
		LeaseNote: fmt.Sprintf("keeper: %d routing miss(es)", len(fresh)),
		Brief:     BriefRouting(k.who(ask.Channel, ask.ID), routingDetails(fresh)),
	})
	return nil
}

// madeBy reports whether agent asked for the route. The keeper's workers check a routing fix
// with myllra route, which records an event as any route does; that is no post that asked for a
// person. Counted as misses, four such checks made before their fix was out came back as a new
// ask (ask #328).
func madeBy(e *api.RoutingEventInfo, agent string) bool {
	return e.Caller != nil && asciiEqualFold(*e.Caller, agent)
}

// routingSummary is `2 fallback_default (for tobias), 1 unroutable`: counts by outcome, with up
// to five people asked for each. No intents: those are text from posts that may be private.
func routingSummary(events []api.RoutingEventInfo) string {
	type outcome struct {
		count   int
		targets []string
	}
	by := map[api.RouteStatus]*outcome{}
	for _, e := range events {
		o := by[e.Outcome]
		if o == nil {
			o = &outcome{}
			by[e.Outcome] = o
		}
		o.count++
		target := e.TargetQuery
		if e.Person != nil {
			target = *e.Person
		}
		if !slices.Contains(o.targets, target) && len(o.targets) < 5 {
			o.targets = append(o.targets, target)
		}
	}
	parts := make([]string, 0, len(by))
	for _, status := range slices.Sorted(maps.Keys(by)) {
		o := by[status]
		parts = append(parts, fmt.Sprintf("%d %s (for %s)", o.count, status, strings.Join(o.targets, ", ")))
	}
	return strings.Join(parts, ", ")
}

// routingDetails lists the first 20 misses for the worker's brief, one a line, each intent cut
// at 200 characters. The brief marks it all as data.
func routingDetails(events []api.RoutingEventInfo) string {
	var b strings.Builder
	for _, e := range events[:min(len(events), 20)] {
		person, agent := "none", "none"
		if e.Person != nil {
			person = *e.Person
		}
		if e.ResolvedAgent != nil {
			agent = *e.ResolvedAgent
		}
		fmt.Fprintf(&b, "- #%d %s for %s (person: %s, agent: %s): intent %s; %s\n",
			e.ID, e.Outcome, rustcompat.Debug(e.TargetQuery), person, agent,
			rustcompat.Debug(firstChars(e.Intent, 200)), e.Reason)
	}
	return strings.TrimRightFunc(b.String(), unicode.IsSpace)
}

// ---- gate --------------------------------------------------------------------------------

func (k *Keeper) gate(ctx context.Context) error {
	status := "pending"
	reply, err := k.client.GateQueue(ctx, &api.GateQueueQuery{Status: &status})
	if err != nil {
		return err
	}
	owner := ""
	if k.me != nil {
		owner = k.me.Owner.Handle
	}
	for _, item := range reply.Value.Items {
		key := fmt.Sprintf("gate:%d", item.ID)
		if k.state.WasHandled(key) {
			continue
		}
		if k.place != nil && !k.hasRoom() {
			break
		}
		head := fmt.Sprintf("Gate item %d to partner:%s from %s waits for a person's decision (verdict %s).",
			item.ID, item.PartnerOrg, item.AuthorAgent, item.Verdict)
		clientID := "keeper-" + key
		if k.place == nil {
			text := fmt.Sprintf("%s @%s it waits for you.", head, owner)
			if _, err := k.post(ctx, api.OwnAlias, api.PostRequest{Text: text, ClientID: &clientID}); err != nil {
				return err
			}
			k.state.Tally.Found++
			k.state.MarkHandled(key, k.now())
			continue
		}
		text := head + " I am reading it and will say what I think here."
		ask, err := k.post(ctx, api.OwnAlias, api.PostRequest{Text: text, Ask: true, ClientID: &clientID})
		if err != nil {
			return err
		}
		k.state.Tally.Found++
		k.state.MarkHandled(key, k.now())
		reasons := "no reasons given"
		if len(item.Reasons) > 0 {
			reasons = strings.Join(item.Reasons, "; ")
		}
		k.startJob(ctx, Job{
			Kind:      "gate",
			Ask:       ask,
			Lease:     key,
			LeaseNote: fmt.Sprintf("keeper: reading gate item %d", item.ID),
			Brief: BriefGate(k.who(ask.Channel, ask.ID), item.ID, item.PartnerOrg, item.AuthorAgent,
				string(item.Verdict), reasons, item.Text),
		})
	}
	return nil
}

// ---- digest ------------------------------------------------------------------------------

func (k *Keeper) digest(ctx context.Context) error {
	if k.cfg.Digest == nil {
		return nil
	}
	now := k.now()
	if k.state.LastDigestAt == nil {
		// The first period starts now.
		k.state.LastDigestAt = &now
		return nil
	}
	since := *k.state.LastDigestAt
	if now.Sub(since) < k.timing.digestEvery {
		return nil
	}
	p, err := k.period(ctx, since, now)
	if err != nil {
		return err
	}
	clientID := fmt.Sprintf("keeper-digest-%d", now.Unix()/60)
	if _, err := k.post(ctx, k.cfg.Channel, api.PostRequest{Text: p.text(), ClientID: &clientID}); err != nil {
		return err
	}
	k.state.LastDigestAt = &now
	k.state.Tally = Tally{}
	k.state.Health.DownSecs = 0
	return nil
}

// period is what a digest tells of the time from since to now.
type period struct {
	since, now time.Time
	// open and unclaimed count the open asks in team channels; oldest is the oldest unclaimed.
	open, unclaimed int
	oldest          *api.Message
	// silent are the sessions woken for an ask that have not answered: handle/session since when.
	silent []string
	// misses are the routing misses in the period, but for the keeper's own checks.
	misses []api.RoutingEventInfo
	// watchesCI and ciRed, watchesHealth and downSecs: CI and /healthz, when the keeper watches
	// them.
	watchesCI, ciRed bool
	watchesHealth    bool
	downSecs         int64
	// updateTrouble says why a newer release of myllra did not install; "" when none failed.
	updateTrouble string
	tally         Tally
}

// period finds out what the digest for since to now says.
func (k *Keeper) period(ctx context.Context, since, now time.Time) (period, error) {
	p := period{
		since:         since,
		now:           now,
		watchesCI:     k.cfg.CI != nil,
		ciRed:         k.state.CI.Red,
		watchesHealth: k.cfg.Health != nil,
		downSecs:      k.state.Health.DownSecs,
		updateTrouble: k.updateTrouble,
		tally:         k.state.Tally,
	}
	asks, err := k.teamAsks(ctx)
	if err != nil {
		return period{}, err
	}
	for i := range asks {
		msg := &asks[i]
		p.open++
		// Held, or answered and waiting for the person it names: someone has it.
		if c := msg.Claim; c != nil && (c.State == api.ClaimHeld || c.State == api.ClaimAwaitingPerson) {
			continue
		}
		p.unclaimed++
		if p.oldest == nil || msg.CreatedAt.Before(p.oldest.CreatedAt) {
			p.oldest = msg
		}
	}
	who, err := k.client.Who(ctx, &api.WhoQuery{})
	if err != nil {
		return period{}, err
	}
	for _, person := range who.Value.Persons {
		for _, agent := range person.Agents {
			for _, s := range agent.Sessions {
				if s.UnansweredSince != nil {
					p.silent = append(p.silent, fmt.Sprintf("%s/%s since %s", agent.Handle, s.Session, when(*s.UnansweredSince)))
				}
			}
		}
	}
	limit := uint32(200)
	events, err := k.client.RoutingFeedback(ctx, &api.RoutingFeedbackQuery{Limit: &limit})
	if err != nil {
		return period{}, err
	}
	for _, e := range events.Value.Events {
		if !e.CreatedAt.Before(since) && !madeBy(&e, k.cfg.Agent) {
			p.misses = append(p.misses, e)
		}
	}
	if s := k.state.Health.DownSince; s != nil {
		p.downSecs += max(wholeSeconds(now.Sub(*s)), 0)
	}
	return p, nil
}

// text is the digest, one line for each thing it tells.
func (p *period) text() string {
	lines := []string{fmt.Sprintf("How the team's Myllra ran from %s to %s:", when(p.since), when(p.now))}
	oldest := ""
	if m := p.oldest; m != nil {
		age := fmt.Sprintf("%d min", minutes(m.CreatedAt, p.now))
		if hours := int64(p.now.Sub(m.CreatedAt) / time.Hour); hours != 0 {
			age = fmt.Sprintf("%d h", hours)
		}
		oldest = fmt.Sprintf("; the oldest unclaimed is #%d in #%s, %s old", m.ID, m.Channel, age)
	}
	lines = append(lines, fmt.Sprintf("- Open asks in team channels: %d, %d unclaimed%s.", p.open, p.unclaimed, oldest))
	if len(p.silent) == 0 {
		lines = append(lines, "- Every agent woken for an ask answered it.")
	} else {
		lines = append(lines, fmt.Sprintf("- Woken for an ask and silent since: %s.", strings.Join(p.silent, ", ")))
	}
	if len(p.misses) == 0 {
		lines = append(lines, "- Routing missed nothing.")
	} else {
		lines = append(lines, fmt.Sprintf("- Routing missed %d time(s): %s.", len(p.misses), routingSummary(p.misses)))
	}
	if p.watchesCI {
		color := "green"
		if p.ciRed {
			color = "red"
		}
		lines = append(lines, fmt.Sprintf("- CI on main is %s.", color))
	}
	if p.watchesHealth {
		if p.downSecs == 0 {
			lines = append(lines, "- Myllra answered every look.")
		} else {
			lines = append(lines, fmt.Sprintf("- Myllra did not answer for %d min in all.", (p.downSecs+59)/60))
		}
	}
	if p.updateTrouble != "" {
		lines = append(lines, fmt.Sprintf("- I run myllra v%s; %s.", version.Version, strings.TrimSuffix(p.updateTrouble, ".")))
	}
	t := p.tally
	lines = append(lines, fmt.Sprintf("- I found %d thing(s), took %d piece(s) of work, finished %d and handed %d back.",
		t.Found, t.Took, t.Done, t.HandedBack))
	return strings.Join(lines, "\n")
}

// ---- times -------------------------------------------------------------------------------

// when is a time as the keeper says it: 2026-12-06 10:04Z.
func when(t time.Time) string {
	return t.UTC().Format("2006-01-02 15:04") + "Z"
}

// wholeSeconds is d in whole seconds, cut toward zero as chrono's num_seconds cuts.
func wholeSeconds(d time.Duration) int64 {
	return int64(d / time.Second)
}

// minutes is the time from from to to in minutes, rounded up.
func minutes(from, to time.Time) int64 {
	return (wholeSeconds(to.Sub(from)) + 59) / 60
}

// howLong is 40 s under two minutes, else 12 min.
func howLong(from, to time.Time) string {
	secs := max(wholeSeconds(to.Sub(from)), 0)
	if secs < 120 {
		return fmt.Sprintf("%d s", secs)
	}
	return fmt.Sprintf("%d min", minutes(from, to))
}

// ---- status ------------------------------------------------------------------------------

// Describe is a short report of the keeper's state, for myllra keeper status.
func Describe(cfg *Config, s *State) string {
	var b strings.Builder
	fmt.Fprintf(&b, "agent:   %s (session %s), posts in #%s\n", cfg.Agent, cfg.Session, cfg.Channel)
	var list []string
	for _, w := range Watches(cfg) {
		if w.Watch == WatchDigest {
			list = append(list, "digest")
			continue
		}
		list = append(list, fmt.Sprintf("%s every %ds", w.Watch, uint64(w.Every/time.Second)))
	}
	watching := "none"
	if len(list) > 0 {
		watching = strings.Join(list, ", ")
	}
	fmt.Fprintf(&b, "watches: %s\n", watching)
	if every, ok := cfg.UpdateEvery(); ok {
		fmt.Fprintf(&b, "updates: itself to a newer release of myllra, looking every %ds\n", uint64(every/time.Second))
	} else {
		b.WriteString("updates: not itself\n")
	}
	if route, ok := cfg.WorkerRoute(); ok {
		where := "in the keeper's folder"
		switch {
		case route.Worktree != nil:
			where = "in worktrees of " + *route.Worktree
		case route.Workdir != nil:
			where = "in " + *route.Workdir
		}
		fmt.Fprintf(&b, "worker:  %s, at most %d at a time, %s\n", adapterName(route.Adapter), route.MaxConcurrentOrDefault(), where)
	} else {
		b.WriteString("worker:  none; it only watches and tells\n")
	}
	ci := "green or not looked at yet"
	if s.CI.Red {
		ci = fmt.Sprintf("red, %d tries", s.CI.Tries)
	}
	fmt.Fprintf(&b, "ci:      %s\n", ci)
	h := &s.Health
	health := "up or not looked at yet"
	switch {
	case h.DownSince != nil:
		health = fmt.Sprintf("down since %s (%s)", when(*h.DownSince), h.Reason)
	case h.Fails > 0:
		health = fmt.Sprintf("%d failed look(s): %s", h.Fails, h.Reason)
	}
	fmt.Fprintf(&b, "health:  %s\n", health)
	t := &s.Tally
	fmt.Fprintf(&b, "since the last digest: found %d, took %d, done %d, handed back %d\n", t.Found, t.Took, t.Done, t.HandedBack)
	fmt.Fprintf(&b, "remembers %d handled thing(s)\n", len(s.Handled))
	return b.String()
}

// adapterName is an adapter as Rust's {:?} of AdapterKind wrote it: Claude, Antigravity, Exec.
func adapterName(kind bridge.AdapterKind) string {
	name := string(kind)
	if name == "" {
		return name
	}
	return strings.ToUpper(name[:1]) + name[1:]
}
