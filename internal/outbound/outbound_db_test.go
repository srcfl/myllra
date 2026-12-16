package outbound_test

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"runtime"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/core"
	"github.com/srcfl/myllra/internal/crypto"
	"github.com/srcfl/myllra/internal/db"
	"github.com/srcfl/myllra/internal/egress"
	"github.com/srcfl/myllra/internal/outbound"
	"github.com/srcfl/myllra/internal/testkit"
	"github.com/srcfl/myllra/internal/version"
)

// The worker against a real database and a receiver on this machine (tests/webhooks.rs where it
// reaches no further than this unit).

// post is what the receiver saw of one post.
type post struct {
	header http.Header
	body   []byte
}

type world struct {
	t   *testing.T
	ctx context.Context
	db  *db.DB
	hub *db.Hub
	s   *core.Service

	mu     sync.Mutex
	status int
	posts  chan post
	url    string

	pia, sibling *core.Caller
	own          int64
}

func newWorld(t *testing.T) *world {
	t.Helper()
	d := testkit.NewDB(t)
	ctx := context.Background()
	cipher, err := crypto.NewSecretCipher("a test key that is long enough to use, 0123456789")
	if err != nil {
		t.Fatal(err)
	}
	hub := db.NewHub()
	w := &world{t: t, ctx: ctx, db: d, hub: hub, status: http.StatusNoContent, posts: make(chan post, 16)}
	w.s = core.New(core.Deps{DB: d, Hub: hub, Cipher: cipher, WebhooksLocal: true})
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		w.posts <- post{header: r.Header.Clone(), body: body}
		w.mu.Lock()
		status := w.status
		w.mu.Unlock()
		rw.WriteHeader(status)
	}))
	t.Cleanup(srv.Close)
	w.url = srv.URL + "/in?team=ops"

	person := w.id(`insert into persons (handle, name) values ('pia', 'Pia') returning id`)
	w.own = w.id(`insert into channels (name, kind, owner_id) values ('own-pia', 'own', $1) returning id`, person)
	w.pia = w.agent("pia-a", person)
	w.sibling = w.agent("pia-b", person)
	return w
}

func (w *world) id(sql string, args ...any) int64 {
	w.t.Helper()
	var id int64
	if err := w.db.Pool.QueryRow(w.ctx, sql, args...).Scan(&id); err != nil {
		w.t.Fatalf("%s: %v", sql, err)
	}
	return id
}

func (w *world) agent(handle string, owner int64) *core.Caller {
	c := &core.Caller{Handle: handle, Name: handle, OwnerID: owner, Session: api.DefaultSession, Scopes: []string{"read", "write"}}
	c.AgentID = w.id(`insert into agents (handle, name, owner_id, scopes) values ($1, $1, $2, $3) returning id`, handle, owner, c.Scopes)
	return c
}

func (w *world) answer(status int) {
	w.mu.Lock()
	w.status = status
	w.mu.Unlock()
}

// say writes a message into pia's own channel as pia-b, and wakes the worker.
func (w *world) say(text string, ask bool) int64 {
	w.t.Helper()
	id := w.id(`insert into messages (channel_id, agent_id, session, text, ask) values ($1, $2, 'default', $3, $4) returning id`,
		w.own, w.sibling.AgentID, text, ask)
	w.hub.Bump(id)
	return id
}

// run starts a worker with the given setting for local addresses, and stops it when the test
// ends.
func (w *world) run(local bool) {
	client, err := egress.NewClient(local)
	if err != nil {
		w.t.Fatal(err)
	}
	s := *w.s
	s.WebhooksLocal = local
	ctx, cancel := context.WithCancel(w.ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		outbound.NewWorker(&s, client).Run(ctx)
	}()
	w.t.Cleanup(func() {
		cancel()
		<-done
	})
}

func (w *world) receive() post {
	w.t.Helper()
	select {
	case p := <-w.posts:
		return p
	case <-time.After(10 * time.Second):
		w.t.Fatal("no post came")
	}
	return post{}
}

func (w *world) eventually(what string, ok func() bool) {
	w.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			w.t.Fatalf("%s: timed out", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// webhook makes pia's webhook to the receiver.
func (w *world) webhook() int64 {
	w.t.Helper()
	made, err := w.s.CreateWebhook(w.ctx, w.pia, api.CreateWebhookRequest{URL: w.url})
	if err != nil {
		w.t.Fatal(err)
	}
	return made.Webhook.ID
}

func (w *world) cursor(session string) int64 {
	return w.id(`select acked_id from cursors where agent_id = $1 and session = $2`, w.pia.AgentID, session)
}

type hookRow struct {
	failures  int32
	lastError *string
	nextTry   *time.Time
	delivered *time.Time
	leased    *time.Time
	wokeAsk   *int64
}

func (w *world) hook(id int64) hookRow {
	w.t.Helper()
	var h hookRow
	if err := w.db.Pool.QueryRow(w.ctx, `select failures, last_error, next_try_at, last_delivered_at, leased_until, woke_ask
	        from webhooks where id = $1`, id).Scan(&h.failures, &h.lastError, &h.nextTry, &h.delivered, &h.leased, &h.wokeAsk); err != nil {
		w.t.Fatal(err)
	}
	return h
}

func TestTheWorkerPostsSignedAndMovesTheCursor(t *testing.T) {
	w := newWorld(t)
	auth := "Bearer t0ken"
	made, err := w.s.CreateWebhook(w.ctx, w.pia, api.CreateWebhookRequest{URL: w.url, Authorization: &auth})
	if err != nil {
		t.Fatal(err)
	}
	ask := w.say("@pia-a can you look", true)
	w.run(true)

	p := w.receive()
	ts := p.header.Get("Myllra-Timestamp")
	at, err := strconv.ParseInt(ts, 10, 64)
	if err != nil || time.Since(time.Unix(at, 0)) > time.Minute {
		t.Fatalf("timestamp %q", ts)
	}
	secret := *made.Secret
	for name, want := range map[string]string{
		"Content-Type":         "application/json",
		"Authorization":        auth,
		"User-Agent":           "myllra/" + version.Version,
		"Accept":               "*/*",
		"Myllra-Webhook":       strconv.FormatInt(made.Webhook.ID, 10),
		"Myller-Webhook":       strconv.FormatInt(made.Webhook.ID, 10),
		"Myller-Timestamp":     ts,
		"Myllra-Signature":     api.WebhookSignature(secret, at, p.body),
		"Myller-Signature":     api.WebhookSignature(secret, at, p.body),
		"Myllra-Signature-512": api.WebhookSignature512(secret, at, p.body),
		"Myller-Signature-512": api.WebhookSignature512(secret, at, p.body),
		"X-Hub-Signature-256":  api.WebhookHubSignature(secret, p.body),
	} {
		if got := p.header.Get(name); got != want {
			t.Errorf("%s: %q, want %q", name, got, want)
		}
	}
	var body api.WebhookDelivery
	if err := json.Unmarshal(p.body, &body); err != nil {
		t.Fatal(err)
	}
	if body.WebhookID != made.Webhook.ID || body.Agent != "pia-a" || body.Session != api.DefaultSession || body.More ||
		len(body.Messages) != 1 || body.Messages[0].ID != ask || !slices.Equal(body.Messages[0].Why, []api.Why{api.WhyOwn}) {
		t.Errorf("body %s", p.body)
	}
	w.eventually("the cursor moves past the post", func() bool { return w.cursor(api.DefaultSession) == ask })
	h := w.hook(made.Webhook.ID)
	if h.delivered == nil || h.failures != 0 || h.lastError != nil || h.leased != nil {
		t.Errorf("after a delivery: %+v", h)
	}
	// The post held an open ask for the agent: that is the wake it should answer.
	if h.wokeAsk == nil || *h.wokeAsk != ask {
		t.Errorf("woke_ask %v", h.wokeAsk)
	}
	if n := w.s.Metrics.WebhookDeliveries.Load(); n != 1 {
		t.Errorf("%d deliveries counted", n)
	}
}

func TestAFailedPostIsTriedAgainLater(t *testing.T) {
	w := newWorld(t)
	w.answer(http.StatusInternalServerError)
	made, err := w.s.CreateWebhook(w.ctx, w.pia, api.CreateWebhookRequest{URL: w.url})
	if err != nil {
		t.Fatal(err)
	}
	start := w.cursor(api.DefaultSession)
	first := w.say("one", false)
	w.run(true)
	w.receive()
	w.eventually("the failure is recorded", func() bool { return w.hook(made.Webhook.ID).failures == 1 })
	h := w.hook(made.Webhook.ID)
	if h.lastError == nil || *h.lastError != "HTTP 500" || h.leased != nil || h.nextTry == nil {
		t.Fatalf("after a failure: %+v", h)
	}
	if until := time.Until(*h.nextTry); until < 3*time.Second || until > 6*time.Second {
		t.Errorf("next try in %v, want about 5 s", until)
	}
	if got := w.cursor(api.DefaultSession); got != start {
		t.Errorf("the cursor moved to %d after a failure", got)
	}
	if n := w.s.Metrics.WebhookFailures.Load(); n != 1 {
		t.Errorf("%d failures counted", n)
	}
	// After the pause the same message goes again, with the next.
	w.answer(http.StatusOK)
	second := w.say("two", false)
	var again api.WebhookDelivery
	for {
		if err := json.Unmarshal(w.receive().body, &again); err != nil {
			t.Fatal(err)
		}
		if len(again.Messages) == 2 {
			break
		}
	}
	if again.Messages[0].ID != first || again.Messages[1].ID != second {
		t.Errorf("the retry held %v", again.Messages)
	}
	w.eventually("the webhook is healthy again", func() bool {
		h := w.hook(made.Webhook.ID)
		return h.failures == 0 && h.lastError == nil && w.cursor(api.DefaultSession) == second
	})
}

// Nothing for the session: no post, and the cursor moves up to the newest id.
func TestAQuietRoundMovesTheCursorWithoutAPost(t *testing.T) {
	w := newWorld(t)
	made, err := w.s.CreateWebhook(w.ctx, w.pia, api.CreateWebhookRequest{URL: w.url})
	if err != nil {
		t.Fatal(err)
	}
	ops := w.id(`insert into channels (name, kind) values ('ops', 'team') returning id`)
	noise := w.id(`insert into messages (channel_id, agent_id, session, text) values ($1, $2, 'default', 'for nobody') returning id`, ops, w.sibling.AgentID)
	w.hub.Bump(noise)
	w.run(true)
	w.eventually("the cursor skips to the newest id and the lease goes", func() bool {
		return w.cursor(api.DefaultSession) == noise && w.hook(made.Webhook.ID).leased == nil
	})
	if h := w.hook(made.Webhook.ID); h.delivered != nil {
		t.Errorf("after a quiet round: %+v", h)
	}
	select {
	case p := <-w.posts:
		t.Errorf("posted %s", p.body)
	case <-time.After(200 * time.Millisecond):
	}
}

// The address rules are checked again at each post: an address made while local addresses were
// allowed fails once they are not, and no post leaves.
func TestAnAddressThatNoLongerPassesFails(t *testing.T) {
	w := newWorld(t)
	made, err := w.s.CreateWebhook(w.ctx, w.pia, api.CreateWebhookRequest{URL: w.url})
	if err != nil {
		t.Fatal(err)
	}
	w.say("one", false)
	w.run(false)
	w.eventually("the failure is recorded", func() bool { return w.hook(made.Webhook.ID).failures == 1 })
	if h := w.hook(made.Webhook.ID); h.lastError == nil || *h.lastError != "A webhook address starts with https://." {
		t.Errorf("last_error %v", h.lastError)
	}
	select {
	case <-w.posts:
		t.Error("posted to an address that does not pass")
	default:
	}
}

func TestTheWorkerStopsWithTheServer(t *testing.T) {
	w := newWorld(t)
	client, err := egress.NewClient(true)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		outbound.NewWorker(w.s, client).Run(w.ctx)
	}()
	time.Sleep(100 * time.Millisecond)
	w.hub.Stop()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the worker went on after the server stopped")
	}
}

// A post cut off as the server stops gives its webhook back at once, with the cursor where it was,
// so that the next server need not wait until the lease runs out.
func TestAPostCutOffByAStopFreesTheWebhook(t *testing.T) {
	w := newWorld(t)
	id := w.webhook()
	start := w.cursor(api.DefaultSession)
	posts := stalledPosts{started: make(chan struct{}, 1), release: make(chan struct{})}
	done := make(chan struct{})
	go func() {
		defer close(done)
		outbound.NewWorker(w.s, &http.Client{Transport: posts}).Run(w.ctx)
	}()
	w.say("cut off", true)
	select {
	case <-posts.started:
	case <-time.After(10 * time.Second):
		t.Fatal("no post started")
	}
	if w.hook(id).leased == nil {
		t.Fatal("the webhook is not leased during the post")
	}
	w.hub.Stop()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the worker went on after the server stopped")
	}
	if h := w.hook(id); h.leased != nil || h.failures != 0 || h.nextTry != nil || h.delivered != nil {
		t.Fatalf("after the stop: %+v", h)
	}
	if got := w.cursor(api.DefaultSession); got != start {
		t.Fatalf("the cursor moved from %d to %d", start, got)
	}
}

// A round that cannot look for messages gives the webhook back, and the next round delivers.
func TestARoundThatCannotLookFreesTheWebhook(t *testing.T) {
	w := newWorld(t)
	failed := make(chan struct{}, 16)
	w.s.Log = slog.New(tells{slog.DiscardHandler, failed})
	id := w.webhook()
	w.say("not now", true)
	if _, err := w.db.Pool.Exec(w.ctx, "alter table channels rename to channels_away"); err != nil {
		t.Fatal(err)
	}
	w.run(true)
	select {
	case <-failed:
	case <-time.After(10 * time.Second):
		t.Fatal("the round did not fail")
	}
	if h := w.hook(id); h.leased != nil || h.failures != 0 {
		t.Fatalf("after the failed look: %+v", h)
	}
	if _, err := w.db.Pool.Exec(w.ctx, "alter table channels_away rename to channels"); err != nil {
		t.Fatal(err)
	}
	w.say("there again", true)
	w.receive()
}

// A release that comes after the lease went to another holder changes nothing.
func TestALateReleaseLeavesTheNextLease(t *testing.T) {
	w := newWorld(t)
	id := w.webhook()
	late, err := w.s.LeaseWebhook(w.ctx, id)
	if err != nil || late == nil {
		t.Fatal(late, err)
	}
	if _, err := w.db.Pool.Exec(w.ctx, "update webhooks set leased_until = now() - interval '1 second' where id = $1", id); err != nil {
		t.Fatal(err)
	}
	next, err := w.s.LeaseWebhook(w.ctx, id)
	if err != nil || next == nil {
		t.Fatal(next, err)
	}
	if err := w.s.ReleaseWebhook(w.ctx, late); err != nil {
		t.Fatal(err)
	}
	if w.hook(id).leased == nil {
		t.Fatal("a late release took the next holder's lease")
	}
	if err := w.s.ReleaseWebhook(w.ctx, next); err != nil {
		t.Fatal(err)
	}
	if w.hook(id).leased != nil {
		t.Fatal("the holder could not let go")
	}
}

// tells is a log handler that says on failed when a webhook round failed.
type tells struct {
	slog.Handler
	failed chan struct{}
}

func (tells) Enabled(context.Context, slog.Level) bool { return true }

func (h tells) Handle(_ context.Context, r slog.Record) error {
	if r.Message == "a webhook round failed" {
		select {
		case h.failed <- struct{}{}:
		default:
		}
	}
	return nil
}

// Hold every delivery slot without starting a network goroutine for the test receiver.
type stalledPosts struct {
	started chan struct{}
	release chan struct{}
}

func (p stalledPosts) RoundTrip(req *http.Request) (*http.Response, error) {
	req.Body.Close()
	p.started <- struct{}{}
	select {
	case <-p.release:
		return &http.Response{StatusCode: http.StatusNoContent, Body: http.NoBody}, nil
	case <-req.Context().Done():
		return nil, req.Context().Err()
	}
}

func TestWorkerBoundsQueuedWorkAndStopsWhenAllSlotsAreBusy(t *testing.T) {
	w := newWorld(t)
	const slots = 16
	const total = slots * core.MaxWebhooksPerAgent
	for i := range slots {
		c := w.agent("reader-"+strconv.Itoa(i), w.pia.OwnerID)
		for j := range core.MaxWebhooksPerAgent {
			c.Session = "session-" + strconv.Itoa(j)
			if _, err := w.s.CreateWebhook(w.ctx, c, api.CreateWebhookRequest{URL: w.url}); err != nil {
				t.Fatal(err)
			}
		}
	}
	w.say("all sessions", false)
	stalled := stalledPosts{make(chan struct{}, total), make(chan struct{}, 1)}
	before := runtime.NumGoroutine()
	done := make(chan struct{})
	go func() {
		defer close(done)
		outbound.NewWorker(w.s, &http.Client{Transport: stalled}).Run(w.ctx)
	}()
	t.Cleanup(w.hub.Stop)
	deadline := time.After(10 * time.Second)
	for range slots {
		select {
		case <-stalled.started:
		case <-deadline:
			t.Fatal("delivery slots did not fill")
		}
	}
	// Leave room for the connection pool and test harness. A goroutine per
	// queued webhook would add at least total - slots blocked goroutines.
	if extra := runtime.NumGoroutine() - before; extra >= total/2 {
		t.Errorf("%d extra goroutines for %d stalled posts", extra, slots)
	}
	// A queued webhook should take the first slot to open.
	stalled.release <- struct{}{}
	select {
	case <-stalled.started:
	case <-deadline:
		t.Fatal("queue stopped making progress")
	}
	const leased = "select count(*) from webhooks where leased_until is not null"
	if got := w.id(leased); got != slots {
		t.Errorf("%d webhooks are leased for %d slots", got, slots)
	}
	w.hub.Stop()
	select {
	case <-done:
	case <-deadline:
		t.Fatal("worker did not cancel its posts and abandon the queue")
	}
	if len(stalled.started) != 0 {
		t.Error("queued webhooks started while all delivery slots were busy")
	}
	// The posts cut off gave their webhooks back, and nothing in the queue took one.
	if got := w.id(leased); got != 0 {
		t.Errorf("%d webhooks are still leased after the stop", got)
	}
}
