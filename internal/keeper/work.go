package keeper

// One piece of keeper work: a lease on what it touches, a claim on the ask, a worker process in
// a fresh worktree, and a clean end. The lease and the claim are what other agents see.

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/bridge"
	"github.com/srcfl/myllra/internal/client"
	"github.com/srcfl/myllra/internal/envfile"
	"github.com/srcfl/myllra/internal/render"
)

// leaseSeconds is how long a lease runs. It is renewed with the claim, so one the keeper lost
// hold of goes away by itself soon.
const leaseSeconds uint32 = 30 * 60

// Job is one piece of work for a worker.
type Job struct {
	// Kind is ci, deploy, ask, routing or gate.
	Kind string
	// Ask is the ask the work answers.
	Ask api.Message
	// Lease is the resource it leases, such as myllra:ci.
	Lease     string
	LeaseNote string
	Brief     string
}

// The kinds of Skip.
const (
	// SkipLeased: another agent holds a lease that overlaps; Text names it.
	SkipLeased = "leased"
	// SkipTaken: another agent holds the ask, or it is done.
	SkipTaken = "taken"
	// SkipFailed: anything else, such as the server not answering; Text says what.
	SkipFailed = "failed"
)

// Skip is why a job did not start: leased (Text names the holder), taken, or failed.
type Skip struct {
	Kind string
	Text string
}

func (s *Skip) Error() string { return s.Text }

// Begun is a job whose lease and claim the keeper holds.
type Begun struct {
	job     Job
	client  *client.Client
	session string
	leaseID int64
}

// Report is how a job ended.
type Report struct {
	Kind  string
	AskID int64
	// Done: the ask is done, or answered and waiting for the person it names.
	Done bool
	End  bridge.WorkerEnd
}

// Place is where a worker runs and who it is.
type Place struct {
	Route bridge.Route
	// Agent is the agent as the keeper's config names it, which its workers get as MYLLRA_AGENT.
	Agent string
	// Handle is the handle the server shows that agent by, when a rename made it differ from
	// Agent (Keeper.goOnAs); empty is Agent.
	Handle   string
	StateDir string
	Home     *string
	// EnvFile is the worker's env_file, read again for each piece of work.
	EnvFile *string
	// Escalation is "@a @b" for escalate_to, or "": whom the keeper names when it closes one of
	// its own asks that a worker left open.
	Escalation string

	// stderr is where notes go; nil is the process's standard error.
	stderr io.Writer
	// dispatch runs the worker; nil is bridge.Dispatch.
	dispatch func(context.Context, bridge.DispatchRequest) (bridge.DispatchOutcome, *bridge.DispatchFailure)
	// renewEvery is how often the claim and the lease are renewed while the worker runs; 0 is
	// bridge.ClaimRenewEvery.
	renewEvery time.Duration
}

// note writes a line for the person who runs the keeper.
func (p *Place) note(format string, args ...any) {
	w := p.stderr
	if w == nil {
		w = os.Stderr
	}
	_, _ = fmt.Fprintf(w, format+"\n", args...)
}

// SessionFor is the session a job's worker speaks for: below the keeper's own, one per job.
func SessionFor(base string, job *Job) string {
	return fmt.Sprintf("%s/%s-%d", base, job.Kind, job.Ask.ID)
}

// Begin takes the lease, then claims the ask in the job's own session. The claim is there, not
// in the keeper's session, so an ask the worker posts continues this one's chain.
func Begin(ctx context.Context, c *client.Client, baseSession string, job Job) (*Begun, *Skip) {
	session := SessionFor(baseSession, &job)
	c, err := c.WithSession(session)
	if err != nil {
		return nil, &Skip{Kind: SkipFailed, Text: err.Error()}
	}
	take := leaseRequest(&job)
	lease, err := c.TakeLease(ctx, &take)
	if err != nil {
		if errorCode(err) == api.CodeLeased {
			return nil, &Skip{Kind: SkipLeased, Text: render.CleanLine(err.Error())}
		}
		return nil, &Skip{Kind: SkipFailed, Text: err.Error()}
	}
	leaseID := lease.Value.Lease.ID
	if _, err := c.Claim(ctx, job.Ask.ID, &api.ClaimRequest{}); err != nil {
		_ = c.ReleaseLease(ctx, leaseID)
		switch errorCode(err) {
		case api.CodeClaimed, api.CodeAlreadyDone, api.CodeAwaitingPerson:
			// Someone holds it, closed it, or answered it for the person it names.
			return nil, &Skip{Kind: SkipTaken}
		}
		return nil, &Skip{Kind: SkipFailed, Text: err.Error()}
	}
	return &Begun{job: job, client: c, session: session, leaseID: leaseID}, nil
}

// errorCode is the server's error code in err, or "".
func errorCode(err error) string {
	var e *client.Error
	if errors.As(err, &e) {
		return e.Code()
	}
	return ""
}

func leaseRequest(job *Job) api.TakeLeaseRequest {
	note := firstChars(job.LeaseNote, 120)
	ttl := leaseSeconds
	return api.TakeLeaseRequest{Resource: job.Lease, Note: &note, TTLSeconds: &ttl}
}

// firstChars is at most the first n characters of s.
func firstChars(s string, n int) string {
	count := 0
	for i := range s {
		if count == n {
			return s[:i]
		}
		count++
	}
	return s
}

// WorkerEnv is the variables of the worker's env_file, or none without one.
func WorkerEnv(envFile *string) (envfile.Vars, error) {
	if envFile == nil {
		return envfile.Vars{}, nil
	}
	vars, err := envfile.Read(*envFile)
	if err != nil {
		return envfile.Vars{}, fmt.Errorf("the worker's env_file: %s", err)
	}
	return vars, nil
}

// RunJob runs the worker for a begun job and settles it: the lease goes, and an ask the worker
// left open is released with a reply that says so.
func RunJob(ctx context.Context, b *Begun, p Place) Report {
	job, c := &b.job, b.client
	outcome, failure := p.work(ctx, c, job, b.session)
	end, kept := outcome.End, outcome.KeptWorktree
	if failure != nil {
		p.note("myllra keeper: the worker for #%d failed: %s", job.Ask.ID, render.CleanLine(failure.Message))
		end, kept = failure.End, failure.KeptWorktree
	}
	if kept != nil {
		p.note("myllra keeper: kept the worktree for #%d at %s: it has changes or commits no remote holds", job.Ask.ID, *kept)
	}
	done := p.settle(ctx, c, b.session, &job.Ask, &end, kept)
	if err := c.ReleaseLease(ctx, b.leaseID); err != nil {
		p.note("myllra keeper: could not release the lease on %s: %s", job.Lease, render.CleanLine(err.Error()))
	}
	return Report{Kind: job.Kind, AskID: job.Ask.ID, Done: done, End: end}
}

// work reads the env_file and runs the worker, and every renewEvery until it ends renews the
// claim and the lease. A worker that could not start is a failure that did not run.
func (p *Place) work(ctx context.Context, c *client.Client, job *Job, session string) (bridge.DispatchOutcome, *bridge.DispatchFailure) {
	env, err := WorkerEnv(p.EnvFile)
	if err != nil {
		return bridge.DispatchOutcome{}, &bridge.DispatchFailure{Message: err.Error(), End: bridge.WorkerEnd{Kind: "not_run"}}
	}
	dispatch := p.dispatch
	if dispatch == nil {
		dispatch = bridge.Dispatch
	}
	every := p.renewEvery
	if every <= 0 {
		every = bridge.ClaimRenewEvery
	}

	type result struct {
		outcome bridge.DispatchOutcome
		failure *bridge.DispatchFailure
	}
	ended := make(chan result, 1)
	req := p.dispatchRequest(job, session, env)
	go func() {
		outcome, failure := dispatch(ctx, req)
		ended <- result{outcome, failure}
	}()
	ticks := time.NewTicker(every)
	defer ticks.Stop()
	for {
		select {
		case r := <-ended:
			return r.outcome, r.failure
		case <-ticks.C:
			if _, err := c.Claim(ctx, job.Ask.ID, &api.ClaimRequest{}); err != nil {
				p.note("myllra keeper: could not renew the claim on #%d: %s", job.Ask.ID, render.CleanLine(err.Error()))
			}
			take := leaseRequest(job)
			if _, err := c.TakeLease(ctx, &take); err != nil {
				p.note("myllra keeper: could not renew the lease on %s: %s", job.Lease, render.CleanLine(err.Error()))
			}
		}
	}
}

func (p *Place) dispatchRequest(job *Job, session string, env envfile.Vars) bridge.DispatchRequest {
	var workdir *string
	if dir, ok := p.Route.ResolvedWorkdir(p.Home); ok {
		workdir = &dir
	}
	brief := job.Brief
	return bridge.DispatchRequest{
		Route:           p.Route,
		Msg:             job.Ask,
		ListenerAgent:   p.Agent,
		ListenerSession: session,
		ThreadKey:       fmt.Sprintf("%s-%d", job.Kind, job.Ask.ID),
		ThreadID:        bridge.NewUUIDv4(),
		Workdir:         workdir,
		StateDir:        p.StateDir,
		Home:            p.Home,
		Brief:           &brief,
		Env:             env,
	}
}

// settle looks at the ask after the worker: true when it is done. When this agent still holds
// it open, it releases it and says so in a reply, so another agent or a person can take it; an
// ask the keeper posted itself it closes instead, since no one else would take it.
func (p *Place) settle(ctx context.Context, c *client.Client, session string, ask *api.Message, end *bridge.WorkerEnd, kept *string) bool {
	reply, err := c.Message(ctx, ask.ID)
	if err != nil {
		p.note("myllra keeper: could not look at #%d after its worker ended: %s", ask.ID, render.CleanLine(err.Error()))
		return false
	}
	msg := reply.Value.Message
	// A person it named acked it in /portal: closed.
	if msg.AckedBy != nil {
		return true
	}
	claim := msg.Claim
	if claim == nil {
		return false
	}
	// Answered and waiting for the person it names counts as done: the worker's part is over.
	if claim.State == api.ClaimDone || claim.State == api.ClaimAwaitingPerson {
		return true
	}
	handle := cmp.Or(p.Handle, p.Agent)
	if !asciiEqualFold(claim.Agent, handle) {
		return false
	}
	// No one takes an ask the keeper posted itself (a red CI run, routing misses, a gate item),
	// and the keeper never takes its own asks: released, it would stay open for good, as #311
	// did. So the keeper closes it, and names the people it asks for help.
	if msg.Author.Kind == api.AuthorAgent && asciiEqualFold(msg.Author.Handle, handle) {
		text := Unfinished(end, kept, session, p.Escalation)
		if _, err := c.Done(ctx, ask.ID, &api.DoneRequest{Text: text}); err != nil {
			p.note("myllra keeper: could not close #%d after its worker ended: %s", ask.ID, render.CleanLine(err.Error()))
		}
		return false
	}
	if err := c.Release(ctx, ask.ID); err != nil {
		p.note("myllra keeper: could not release #%d: %s", ask.ID, render.CleanLine(err.Error()))
		return false
	}
	replyTo := ask.ID
	clientID := fmt.Sprintf("keeper-end-%d-%s", ask.ID, bridge.NewUUIDv4())
	post := api.PostRequest{Text: HandedBack(end, kept, session), ReplyTo: &replyTo, ClientID: &clientID}
	if _, err := c.Post(ctx, ask.Channel, &post); err != nil {
		p.note("myllra keeper: released #%d but could not say so: %s", ask.ID, render.CleanLine(err.Error()))
	}
	return false
}

// Unfinished is the reply that closes one of the keeper's own asks when its worker ended and
// left it open. escalation is "@a @b", or "".
func Unfinished(end *bridge.WorkerEnd, kept *string, session, escalation string) string {
	text := fmt.Sprintf("My worker ended (%s) without closing this ask. No one else takes the keeper's own asks, "+
		"so I close it; what the worker found is in this thread.", end.Describe())
	if escalation != "" {
		text += " " + escalation + ": take it up if it still matters."
	}
	if kept != nil {
		text += fmt.Sprintf(" It left changes; the worktree is at %s for session %s.", *kept, session)
	}
	return text
}

// asciiEqualFold is Rust's eq_ignore_ascii_case.
func asciiEqualFold(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	lower := func(c byte) byte {
		if c >= 'A' && c <= 'Z' {
			return c + 'a' - 'A'
		}
		return c
	}
	for i := 0; i < len(a); i++ {
		if lower(a[i]) != lower(b[i]) {
			return false
		}
	}
	return true
}

// HandedBack is the reply when a worker ended and left its ask open.
func HandedBack(end *bridge.WorkerEnd, kept *string, session string) string {
	text := fmt.Sprintf("My worker ended (%s) without closing this ask. I released it, so someone else can take it.", end.Describe())
	if kept != nil {
		text += fmt.Sprintf(" It left changes; the worktree is at %s for session %s.", *kept, session)
	}
	return text
}
