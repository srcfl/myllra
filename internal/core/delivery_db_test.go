package core_test

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/apierr"
	"github.com/srcfl/myllra/internal/core"
	"github.com/srcfl/myllra/internal/crypto"
	"github.com/srcfl/myllra/internal/db"
	"github.com/srcfl/myllra/internal/testkit"
)

// The flows of the delivery unit (ops/delivery.rs, ops/webhooks.rs, and tests/delivery.rs and
// tests/webhooks.rs where they reach no further), driven through core.Service with rows seeded
// straight into a fresh test database.

type dlvWorld struct {
	t   *testing.T
	ctx context.Context
	db  *db.DB
	hub *db.Hub
	s   *core.Service
}

// dlvCipherKey is a test key for webhook secrets at rest.
const dlvCipherKey = "a test key that is long enough to use, 0123456789"

func newDlvWorld(t *testing.T) *dlvWorld {
	t.Helper()
	t.Parallel()
	d := testkit.NewDB(t)
	ctx := context.Background()
	hub := db.NewHub()
	return &dlvWorld{t: t, ctx: ctx, db: d, hub: hub, s: core.New(core.Deps{DB: d, Hub: hub})}
}

func (w *dlvWorld) id(sql string, args ...any) int64 {
	w.t.Helper()
	var id int64
	if err := w.db.Pool.QueryRow(w.ctx, sql, args...).Scan(&id); err != nil {
		w.t.Fatalf("%s: %v", sql, err)
	}
	return id
}

func (w *dlvWorld) exec(sql string, args ...any) {
	w.t.Helper()
	if _, err := w.db.Pool.Exec(w.ctx, sql, args...); err != nil {
		w.t.Fatalf("%s: %v", sql, err)
	}
}

// person adds a person with their own channel, and gives the channel's id.
func (w *dlvWorld) person(handle string) (person, own int64) {
	person = w.id(`insert into persons (handle, name) values ($1, $1) returning id`, handle)
	own = w.id(`insert into channels (name, kind, owner_id) values ($1, 'own', $2) returning id`, "own-"+handle, person)
	return person, own
}

// agent adds an agent of person owner and gives it back as a caller in session default.
func (w *dlvWorld) agent(handle string, owner int64) *core.Caller {
	c := &core.Caller{Handle: handle, Name: handle, OwnerID: owner, Session: api.DefaultSession, Scopes: []string{"read", "write"}}
	c.AgentID = w.id(`insert into agents (handle, name, owner_id, scopes) values ($1, $1, $2, $3) returning id`, handle, owner, c.Scopes)
	return c
}

func (w *dlvWorld) team(name string) int64 {
	return w.id(`insert into channels (name, kind) values ($1, 'team') returning id`, name)
}

func (w *dlvWorld) follow(c *core.Caller, channel int64) {
	w.exec(`insert into follows (agent_id, channel_id) values ($1, $2)`, c.AgentID, channel)
}

// dlvMsg is what a seeded message holds beyond its author, channel and text.
type dlvMsg struct {
	ask       bool
	mentions  []int64
	untrusted bool
}

// say writes a message straight into the table, and wakes nobody.
func (w *dlvWorld) say(by *core.Caller, channel int64, text string, m dlvMsg) int64 {
	w.t.Helper()
	if m.mentions == nil {
		m.mentions = []int64{}
	}
	return w.id(`insert into messages (channel_id, agent_id, session, text, ask, mention_agents, untrusted_external)
	        values ($1, $2, $3, $4, $5, $6, $7) returning id`, channel, by.AgentID, by.Session, text, m.ask, m.mentions, m.untrusted)
}

func (w *dlvWorld) newest() int64 { return w.id(`select coalesce(max(id), 0) from messages`) }

func (w *dlvWorld) cursor(c *core.Caller) int64 {
	return w.id(`select acked_id from cursors where agent_id = $1 and session = $2`, c.AgentID, c.Session)
}

func (w *dlvWorld) wait(c *core.Caller, q api.WaitQuery) api.WaitResponse {
	w.t.Helper()
	resp, err := w.s.Wait(w.ctx, c, q)
	if err != nil {
		w.t.Fatalf("wait: %v", err)
	}
	return resp
}

func dlvSession(c *core.Caller, session string) *core.Caller {
	other := *c
	other.Session = session
	return &other
}

func dlvIDs(messages []api.Message) []int64 {
	out := []int64{}
	for _, m := range messages {
		out = append(out, m.ID)
	}
	return out
}

func dlvWantError(t *testing.T, err error, status int, code, message string) {
	t.Helper()
	var e *apierr.Error
	if !errors.As(err, &e) {
		t.Fatalf("want %d %s, got %v", status, code, err)
	}
	if e.Status != status || e.Code != code || (message != "" && e.Message != message) {
		t.Fatalf("want %d %s %q, got %d %s %q", status, code, message, e.Status, e.Code, e.Message)
	}
}

var (
	dlvNow  = new(uint64)
	dlvOne  = func() *uint32 { n := uint32(1); return &n }()
	dlvYes  = func() *bool { b := true; return &b }()
	dlvText = func(s string) *string { return &s }
)

// ---- wait and ack ---------------------------------------------------------------------------

func TestDlvWaitHandsTheSessionWhatIsForIt(t *testing.T) {
	w := newDlvWorld(t)
	p, _ := w.person("pia")
	q, _ := w.person("quinn")
	pia := w.agent("pia-a", p)
	quinn := w.agent("quinn-a", q)
	other := w.agent("quinn-b", q)
	ops := w.team("ops")
	w.follow(quinn, ops)

	start := w.wait(quinn, api.WaitQuery{Timeout: dlvNow}).Cursor
	hello := w.say(pia, ops, "hello", dlvMsg{})
	mention := w.say(pia, ops, "@quinn-a look", dlvMsg{mentions: []int64{quinn.AgentID}})
	w.say(pia, ops, "@quinn-b look", dlvMsg{mentions: []int64{other.AgentID}})
	w.say(quinn, ops, "my own words", dlvMsg{})

	first := w.wait(quinn, api.WaitQuery{Timeout: dlvNow, Limit: dlvOne})
	if !slices.Equal(dlvIDs(first.Messages), []int64{hello}) || !first.More || first.Cursor != start {
		t.Fatalf("first wait: %v more %v cursor %d (start %d)", dlvIDs(first.Messages), first.More, first.Cursor, start)
	}
	if !slices.Equal(first.Messages[0].Why, []api.Why{api.WhyFollow}) {
		t.Errorf("why %v", first.Messages[0].Why)
	}
	// Without ack the cursor stays; with it, it moves past what was handed.
	acked := w.wait(quinn, api.WaitQuery{Timeout: dlvNow, Ack: dlvYes})
	if !slices.Equal(dlvIDs(acked.Messages), []int64{hello, mention}) || acked.More || acked.Cursor != mention {
		t.Fatalf("acked wait: %v more %v cursor %d", dlvIDs(acked.Messages), acked.More, acked.Cursor)
	}
	// A message directed at someone else does not reach a follower.
	if !slices.Equal(acked.Messages[1].Why, []api.Why{api.WhyMention}) {
		t.Errorf("why %v", acked.Messages[1].Why)
	}
	// Nothing more is for quinn-a: the cursor skips to the newest id.
	empty := w.wait(quinn, api.WaitQuery{Timeout: dlvNow})
	if len(empty.Messages) != 0 || empty.Messages == nil || empty.Cursor != w.newest() || w.cursor(quinn) != w.newest() {
		t.Errorf("empty wait: %v cursor %d newest %d", empty.Messages, empty.Cursor, w.newest())
	}
}

func TestDlvTheOwnChannelReachesSiblingSessionsButNotTheAuthor(t *testing.T) {
	w := newDlvWorld(t)
	p, own := w.person("pia")
	pia := w.agent("pia-a", p)
	sibling := w.agent("pia-b", p)
	elsewhere := dlvSession(pia, "elsewhere")
	for _, c := range []*core.Caller{pia, sibling, elsewhere} {
		w.wait(c, api.WaitQuery{Timeout: dlvNow})
	}
	note := w.say(pia, own, "a note to self", dlvMsg{})
	for _, c := range []*core.Caller{sibling, elsewhere} {
		got := w.wait(c, api.WaitQuery{Timeout: dlvNow})
		if !slices.Equal(dlvIDs(got.Messages), []int64{note}) || !slices.Equal(got.Messages[0].Why, []api.Why{api.WhyOwn}) {
			t.Errorf("%s/%s: %v", c.Handle, c.Session, got.Messages)
		}
	}
	if got := w.wait(pia, api.WaitQuery{Timeout: dlvNow}); len(got.Messages) != 0 {
		t.Errorf("the author got its own message: %v", dlvIDs(got.Messages))
	}
}

func TestDlvAWebhookSkipsUntrustedExternalUnlessItOptsIn(t *testing.T) {
	w := newDlvWorld(t)
	p, own := w.person("pia")
	pia := w.agent("pia-a", p)
	sibling := w.agent("pia-b", p)
	trusted := w.say(pia, own, "inside", dlvMsg{})
	untrusted := w.say(pia, own, "from a partner", dlvMsg{untrusted: true})

	reader := core.ReaderOf(sibling)
	all, err := core.LookAbove(w.ctx, w.db.Pool, reader, 0, 10)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(dlvIDs(all.Messages), []int64{trusted, untrusted}) || all.Top != untrusted {
		t.Errorf("wait's reader: %v top %d", dlvIDs(all.Messages), all.Top)
	}
	reader.AllowUntrustedExternal = false
	some, err := core.LookAbove(w.ctx, w.db.Pool, reader, 0, 10)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(dlvIDs(some.Messages), []int64{trusted}) || some.Top != untrusted {
		t.Errorf("a webhook's reader: %v top %d", dlvIDs(some.Messages), some.Top)
	}
	// Above the newest id, a look runs no scan.
	none, err := core.LookAbove(w.ctx, w.db.Pool, reader, untrusted, 10)
	if err != nil || len(none.Messages) != 0 || none.More || none.Top != untrusted {
		t.Errorf("above the top: %+v %v", none, err)
	}
}

func TestDlvWaitWakesWhenAMessageLands(t *testing.T) {
	w := newDlvWorld(t)
	p, own := w.person("pia")
	pia := w.agent("pia-a", p)
	sibling := w.agent("pia-b", p)
	w.wait(sibling, api.WaitQuery{Timeout: dlvNow})

	ten := uint64(10)
	type result struct {
		resp api.WaitResponse
		err  error
	}
	done := make(chan result, 1)
	start := time.Now()
	go func() {
		resp, err := w.s.Wait(w.ctx, sibling, api.WaitQuery{Timeout: &ten})
		done <- result{resp, err}
	}()
	deadline := time.Now().Add(2 * time.Second)
	for w.s.Metrics.ActiveWaiters.Load() != 1 {
		if time.Now().After(deadline) {
			t.Fatal("the wait never counted as active")
		}
		time.Sleep(10 * time.Millisecond)
	}
	// A wake-up for an id the waiter has seen leaves it waiting.
	w.hub.Bump(0)
	time.Sleep(50 * time.Millisecond)
	note := w.say(pia, own, "news", dlvMsg{})
	w.hub.Bump(note)
	select {
	case r := <-done:
		if r.err != nil || !slices.Equal(dlvIDs(r.resp.Messages), []int64{note}) {
			t.Fatalf("wait: %v %v", dlvIDs(r.resp.Messages), r.err)
		}
		if since := time.Since(start); since > 5*time.Second {
			t.Errorf("answered after %v", since)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the wait did not wake")
	}
	if n := w.s.Metrics.ActiveWaiters.Load(); n != 0 {
		t.Errorf("%d active waiters after the wait", n)
	}
}

func TestDlvWaitAnswersAtOnceWhenTheServerStops(t *testing.T) {
	w := newDlvWorld(t)
	p, _ := w.person("pia")
	pia := w.agent("pia-a", p)
	done := make(chan error, 1)
	go func() {
		resp, err := w.s.Wait(w.ctx, pia, api.WaitQuery{})
		if err == nil && (resp.Messages == nil || len(resp.Messages) != 0) {
			err = errors.New("not the empty answer")
		}
		done <- err
	}()
	time.Sleep(100 * time.Millisecond)
	w.hub.Stop()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the wait went on after the server stopped")
	}
}

func TestDlvWaitAndAckNeedTheReadScope(t *testing.T) {
	w := newDlvWorld(t)
	p, _ := w.person("pia")
	pia := w.agent("pia-a", p)
	pia.Scopes = []string{"write"}
	_, err := w.s.Wait(w.ctx, pia, api.WaitQuery{Timeout: dlvNow})
	dlvWantError(t, err, http.StatusForbidden, api.CodeForbidden, "")
	_, err = w.s.Ack(w.ctx, pia, api.AckRequest{UpTo: 1})
	dlvWantError(t, err, http.StatusForbidden, api.CodeForbidden, "")
}

func TestDlvAckMovesForwardOnlyAndNeverPastTheNewest(t *testing.T) {
	w := newDlvWorld(t)
	p, own := w.person("pia")
	pia := w.agent("pia-a", p)
	sibling := w.agent("pia-b", p)
	first := w.say(pia, own, "one", dlvMsg{})
	// A session's first ack makes its cursor at the newest id, whatever up_to says.
	got, err := w.s.Ack(w.ctx, sibling, api.AckRequest{UpTo: 0})
	if err != nil || got.Cursor != first {
		t.Fatalf("first ack: %v %v", got, err)
	}
	second := w.say(pia, own, "two", dlvMsg{})
	if got, _ := w.s.Ack(w.ctx, sibling, api.AckRequest{UpTo: second + 1000}); got.Cursor != second {
		t.Errorf("past the newest: %d", got.Cursor)
	}
	if got, _ := w.s.Ack(w.ctx, sibling, api.AckRequest{UpTo: first}); got.Cursor != second {
		t.Errorf("back: %d", got.Cursor)
	}
}

// ---- webhooks -------------------------------------------------------------------------------

// dlvLocal lets webhooks use http and this machine.
func (w *dlvWorld) dlvLocal() { w.s.WebhooksLocal = true }

func (w *dlvWorld) webhook(c *core.Caller, req api.CreateWebhookRequest) api.WebhookResponse {
	w.t.Helper()
	resp, err := w.s.CreateWebhook(w.ctx, c, req)
	if err != nil {
		w.t.Fatalf("create webhook: %v", err)
	}
	return resp
}

func TestDlvAWebhookHoldsItsSessionsCursor(t *testing.T) {
	w := newDlvWorld(t)
	w.dlvLocal()
	p, _ := w.person("pia")
	pia := w.agent("pia-a", p)
	hooked := dlvSession(pia, "hooked")
	hook := w.webhook(hooked, api.CreateWebhookRequest{URL: "http://127.0.0.1:9/in"})
	want := "Webhook " + strconv.FormatInt(hook.Webhook.ID, 10) + " gets this session's messages; wait in another session, or remove the webhook."

	_, err := w.s.Wait(w.ctx, hooked, api.WaitQuery{Timeout: dlvNow})
	dlvWantError(t, err, http.StatusConflict, api.CodeConflict, want)
	_, err = w.s.Ack(w.ctx, hooked, api.AckRequest{UpTo: 1})
	dlvWantError(t, err, http.StatusConflict, api.CodeConflict, want)
	_, err = w.s.OpenStream(w.ctx, hooked, nil)
	dlvWantError(t, err, http.StatusConflict, api.CodeConflict, want)
	// Another session of the same agent waits as ever.
	w.wait(pia, api.WaitQuery{Timeout: dlvNow})
}

func TestDlvCreateWebhookChecksWhatItIsGiven(t *testing.T) {
	w := newDlvWorld(t)
	p, _ := w.person("pia")
	pia := w.agent("pia-a", p)
	for _, tc := range []struct {
		req  api.CreateWebhookRequest
		want string
	}{
		{api.CreateWebhookRequest{URL: "http://hooks.example.com/in"}, "A webhook address starts with https://."},
		{api.CreateWebhookRequest{URL: "https://10.0.0.1/in"}, "A webhook address must reach a public host, not this machine or a private network."},
		{api.CreateWebhookRequest{URL: "https://hooks.example.com/", Secret: dlvText("  short  ")}, "Webhook secret must be 8 to 512 characters."},
		{api.CreateWebhookRequest{URL: "https://hooks.example.com/", Secret: dlvText(strings.Repeat("å", 513))}, "Webhook secret must be 8 to 512 characters."},
		{api.CreateWebhookRequest{URL: "https://hooks.example.com/", Secret: dlvText("long enough\x01")}, "Webhook secret cannot contain control characters."},
		{api.CreateWebhookRequest{URL: "https://hooks.example.com/", Authorization: dlvText(" \t ")}, "Webhook authorization header must be 1 to 2048 characters."},
		{api.CreateWebhookRequest{URL: "https://hooks.example.com/", Authorization: dlvText("Bearer a\x01b")}, "Webhook authorization must be a valid HTTP header value."},
		{api.CreateWebhookRequest{URL: "https://hooks.example.com/", Authorization: dlvText("Bearer a\u0085b")}, "Webhook authorization must be a valid HTTP header value."},
	} {
		_, err := w.s.CreateWebhook(w.ctx, pia, tc.req)
		dlvWantError(t, err, http.StatusBadRequest, api.CodeInvalid, tc.want)
	}

	// The address is stored as the URL Standard writes it; a secret given is trimmed.
	made := w.webhook(pia, api.CreateWebhookRequest{URL: "  https://Hooks.Example.COM:443/in?x=1  ", Secret: dlvText("  my own secret  ")})
	if made.Webhook.URL != "https://hooks.example.com/in?x=1" || made.Secret == nil || *made.Secret != "my own secret" {
		t.Errorf("made %+v secret %v", made.Webhook, made.Secret)
	}
	if made.Webhook.Agent != "pia-a" || made.Webhook.Session != api.DefaultSession || made.Webhook.Failures != 0 {
		t.Errorf("made %+v", made.Webhook)
	}
	// Without a cipher the secret is stored as it is; the session's cursor starts now.
	var stored string
	if err := w.db.Pool.QueryRow(w.ctx, `select secret from webhooks where id = $1`, made.Webhook.ID).Scan(&stored); err != nil || stored != "my own secret" {
		t.Errorf("stored %q %v", stored, err)
	}
	if w.cursor(pia) != w.newest() {
		t.Errorf("cursor %d", w.cursor(pia))
	}

	_, err := w.s.CreateWebhook(w.ctx, pia, api.CreateWebhookRequest{URL: "https://hooks.example.com/again"})
	dlvWantError(t, err, http.StatusConflict, api.CodeConflict,
		`The session "default" has a webhook already; remove it first, or make this one from another session.`)
	for i := 2; i <= core.MaxWebhooksPerAgent; i++ {
		w.webhook(dlvSession(pia, "s"+strconv.FormatInt(int64(i), 10)), api.CreateWebhookRequest{URL: "https://hooks.example.com/"})
	}
	_, err = w.s.CreateWebhook(w.ctx, dlvSession(pia, "one-too-many"), api.CreateWebhookRequest{URL: "https://hooks.example.com/"})
	dlvWantError(t, err, http.StatusConflict, api.CodeConflict, "An agent has at most 10 webhooks; remove one first.")
}

func TestDlvWebhookSecretsAreEncryptedAtRest(t *testing.T) {
	w := newDlvWorld(t)
	cipher, err := crypto.NewSecretCipher(dlvCipherKey)
	if err != nil {
		t.Fatal(err)
	}
	w.s.Cipher = cipher
	p, _ := w.person("pia")
	pia := w.agent("pia-a", p)
	made := w.webhook(pia, api.CreateWebhookRequest{URL: "https://hooks.example.com/", Authorization: dlvText(" Bearer t0ken ")})
	if made.Secret == nil || !strings.HasPrefix(*made.Secret, "myllra_wh_") {
		t.Fatalf("secret %v", made.Secret)
	}
	var secret, auth string
	if err := w.db.Pool.QueryRow(w.ctx, `select secret, auth_header from webhooks where id = $1`, made.Webhook.ID).Scan(&secret, &auth); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(secret, crypto.EncryptedPrefix) || strings.Contains(secret, *made.Secret) {
		t.Errorf("the secret is stored as %q", secret)
	}
	if !strings.HasPrefix(auth, crypto.EncryptedPrefix) || strings.Contains(auth, "t0ken") {
		t.Errorf("the authorization is stored as %q", auth)
	}
	// Bound to the agent and session: opened with another session's AAD it fails.
	if open, err := crypto.OpenWebhookSecret(cipher, secret, []byte("webhook:"+strconv.FormatInt(pia.AgentID, 10)+":default")); err != nil || open != *made.Secret {
		t.Errorf("open: %v", err)
	}
	if _, err := crypto.OpenWebhookSecret(cipher, secret, []byte("webhook:"+strconv.FormatInt(pia.AgentID, 10)+":other")); err == nil {
		t.Error("opened with another session's AAD")
	}
	if open, err := crypto.OpenWebhookSecret(cipher, auth, []byte("webhook-auth:"+strconv.FormatInt(pia.AgentID, 10)+":default")); err != nil || open != "Bearer t0ken" {
		t.Errorf("open the authorization: %v", err)
	}
}

func TestDlvListAndRemoveWebhooksAcrossAPerson(t *testing.T) {
	w := newDlvWorld(t)
	p, _ := w.person("pia")
	q, _ := w.person("quinn")
	pia := w.agent("pia-a", p)
	sibling := w.agent("pia-b", p)
	quinn := w.agent("quinn-a", q)
	made := w.webhook(pia, api.CreateWebhookRequest{URL: "https://hooks.example.com/"})
	cursor := w.cursor(pia)

	mine, err := w.s.Webhooks(w.ctx, sibling)
	if err != nil || len(mine.Webhooks) != 1 || mine.Webhooks[0].ID != made.Webhook.ID {
		t.Fatalf("a sibling's list: %+v %v", mine, err)
	}
	theirs, err := w.s.Webhooks(w.ctx, quinn)
	if err != nil || theirs.Webhooks == nil || len(theirs.Webhooks) != 0 {
		t.Fatalf("another person's list: %+v %v", theirs, err)
	}
	err = w.s.RemoveWebhook(w.ctx, quinn, made.Webhook.ID)
	dlvWantError(t, err, http.StatusNotFound, api.CodeNotFound, "No webhook "+strconv.FormatInt(made.Webhook.ID, 10)+" of yours or of another agent of your person.")
	if err := w.s.RemoveWebhook(w.ctx, sibling, made.Webhook.ID); err != nil {
		t.Fatal(err)
	}
	// The cursor stays where the webhook left it, and wait goes on from there.
	if got := w.wait(pia, api.WaitQuery{Timeout: dlvNow}); got.Cursor != cursor {
		t.Errorf("cursor %d, was %d", got.Cursor, cursor)
	}
}

func TestDlvAWakeShowsUnansweredUntilTheAgentActs(t *testing.T) {
	w := newDlvWorld(t)
	p, own := w.person("pia")
	pia := w.agent("pia-a", p)
	sibling := w.agent("pia-b", p)
	made := w.webhook(pia, api.CreateWebhookRequest{URL: "https://hooks.example.com/"})
	ask := w.say(sibling, own, "@pia-a please", dlvMsg{ask: true, mentions: []int64{pia.AgentID}})
	unanswered := func() (*time.Time, *int64) {
		t.Helper()
		list, err := w.s.Webhooks(w.ctx, pia)
		if err != nil {
			t.Fatal(err)
		}
		return list.Webhooks[0].UnansweredSince, list.Webhooks[0].UnansweredAsk
	}

	w.exec(`update webhooks set woke_at = now() - interval '5 minutes', woke_ask = $2 where id = $1`, made.Webhook.ID, ask)
	if since, _ := unanswered(); since != nil {
		t.Error("unanswered before ten minutes")
	}
	w.exec(`update webhooks set woke_at = now() - interval '11 minutes' where id = $1`, made.Webhook.ID)
	if since, id := unanswered(); since == nil || id == nil || *id != ask {
		t.Errorf("unanswered %v %v", since, id)
	}
	// A claim since the wake is an answer.
	w.exec(`insert into claims (message_id, agent_id, session, expires_at) values ($1, $2, 'default', now() + interval '1 minute')`, ask, pia.AgentID)
	if since, _ := unanswered(); since != nil {
		t.Error("unanswered after a claim")
	}
	w.exec(`delete from claims where message_id = $1`, ask)
	if since, _ := unanswered(); since == nil {
		t.Error("answered with no claim")
	}
	// So is a message after the ask.
	w.say(pia, own, "on it", dlvMsg{})
	if since, _ := unanswered(); since != nil {
		t.Error("unanswered after a message")
	}
}

// ---- stream ---------------------------------------------------------------------------------

func TestDlvOpenStreamAcksUpToLastEventID(t *testing.T) {
	w := newDlvWorld(t)
	p, own := w.person("pia")
	pia := w.agent("pia-a", p)
	sibling := w.agent("pia-b", p)
	start, err := w.s.OpenStream(w.ctx, sibling, nil)
	if err != nil {
		t.Fatal(err)
	}
	one := w.say(pia, own, "one", dlvMsg{})
	two := w.say(pia, own, "two", dlvMsg{})
	if got, err := w.s.OpenStream(w.ctx, sibling, &start); err != nil || got != start {
		t.Errorf("Last-Event-ID at the cursor: %d %v", got, err)
	}
	if got, err := w.s.OpenStream(w.ctx, sibling, &one); err != nil || got != one {
		t.Errorf("Last-Event-ID ahead: %d %v", got, err)
	}
	past := two + 100
	if got, err := w.s.OpenStream(w.ctx, sibling, &past); err != nil || got != two {
		t.Errorf("Last-Event-ID past the newest: %d %v", got, err)
	}
}

// dlvEventually waits up to 5 s for ok.
func dlvEventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("%s: timed out", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// dlvStream lets the test receive each send and observe when the stream stops.
func dlvStream(s *core.Service, ctx context.Context, c *core.Caller, start int64, ack bool, out chan<- api.Message) {
	defer close(out)
	s.RunStream(ctx, c, start, ack, func(m api.Message) bool {
		select {
		case out <- m:
			return true
		case <-ctx.Done():
			return false
		}
	})
}

func dlvReceive(t *testing.T, out <-chan api.Message) api.Message {
	t.Helper()
	select {
	case m, open := <-out:
		if !open {
			t.Fatal("the stream closed")
		}
		return m
	case <-time.After(5 * time.Second):
		t.Fatal("the stream sent nothing")
	}
	return api.Message{}
}

func TestDlvAStreamSendsWhatComesAndAcksWhenAsked(t *testing.T) {
	w := newDlvWorld(t)
	p, own := w.person("pia")
	pia := w.agent("pia-a", p)
	sibling := w.agent("pia-b", p)
	start, err := w.s.OpenStream(w.ctx, sibling, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(w.ctx)
	out := make(chan api.Message)
	go dlvStream(w.s, ctx, sibling, start, true, out)
	note := w.say(pia, own, "news", dlvMsg{})
	w.hub.Bump(note)
	if m := dlvReceive(t, out); m.ID != note || !slices.Equal(m.Why, []api.Why{api.WhyOwn}) {
		t.Errorf("sent %d %v", m.ID, m.Why)
	}
	dlvEventually(t, "the cursor moves past what was sent", func() bool { return w.cursor(sibling) == note })
	cancel()
	select {
	case _, open := <-out:
		if open {
			t.Error("sent more after the client went")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("out stayed open after the client went")
	}
}

// A client that reads an event and leaves at once still comes back past it: the ack after the
// send outlives the request, as the stream task's ack did in the Rust build. Holding the
// cursor's row makes the ack wait until the client has gone for sure.
func TestDlvAStreamAckOutlivesTheClient(t *testing.T) {
	w := newDlvWorld(t)
	p, own := w.person("pia")
	pia := w.agent("pia-a", p)
	sibling := w.agent("pia-b", p)
	start, err := w.s.OpenStream(w.ctx, sibling, nil)
	if err != nil {
		t.Fatal(err)
	}
	tx, err := w.db.Pool.Begin(w.ctx)
	if err != nil {
		t.Fatal(err)
	}
	// Released below; this is for a test that fails before.
	defer func() { _ = tx.Rollback(w.ctx) }()
	if _, err := tx.Exec(w.ctx, `select 1 from cursors where agent_id = $1 and session = $2 for update`,
		sibling.AgentID, sibling.Session); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(w.ctx)
	out := make(chan api.Message)
	go dlvStream(w.s, ctx, sibling, start, true, out)
	note := w.say(pia, own, "news", dlvMsg{})
	w.hub.Bump(note)
	if m := dlvReceive(t, out); m.ID != note {
		t.Fatalf("sent %d, want %d", m.ID, note)
	}
	cancel()
	if err := tx.Rollback(w.ctx); err != nil {
		t.Fatal(err)
	}
	dlvEventually(t, "the cursor moves past what was sent", func() bool { return w.cursor(sibling) == note })
}

// Without ack, the cursor moves up to the newest id after a quiet look only once the client has
// acked all the stream sent.
func TestDlvAStreamWithoutAckSkipsAheadOnlyOnceTheClientCaughtUp(t *testing.T) {
	w := newDlvWorld(t)
	p, own := w.person("pia")
	pia := w.agent("pia-a", p)
	sibling := w.agent("pia-b", p)
	ops := w.team("ops") // nobody follows it
	start, err := w.s.OpenStream(w.ctx, sibling, nil)
	if err != nil {
		t.Fatal(err)
	}
	out := make(chan api.Message, 8)
	go dlvStream(w.s, w.ctx, sibling, start, false, out)
	t.Cleanup(w.hub.Stop)

	note := w.say(pia, own, "for pia-b", dlvMsg{})
	w.hub.Bump(note)
	dlvReceive(t, out)
	noise := w.say(pia, ops, "for nobody", dlvMsg{})
	w.hub.Bump(noise)
	time.Sleep(300 * time.Millisecond)
	if got := w.cursor(sibling); got != start {
		t.Fatalf("the cursor moved to %d before the client acked", got)
	}
	if _, err := w.s.Ack(w.ctx, sibling, api.AckRequest{UpTo: note}); err != nil {
		t.Fatal(err)
	}
	more := w.say(pia, ops, "for nobody again", dlvMsg{})
	w.hub.Bump(more)
	dlvEventually(t, "the cursor skips to the newest id", func() bool { return w.cursor(sibling) == more })
}

// Another server on the same database may take the client's ack. This stream hears of it from the
// cursor alone, and must not send what the client acked there.
func TestDlvAStreamSkipsWhatTheClientAckedThroughAnotherServer(t *testing.T) {
	w := newDlvWorld(t)
	p, own := w.person("pia")
	pia := w.agent("pia-a", p)
	sibling := w.agent("pia-b", p)
	start, err := w.s.OpenStream(w.ctx, sibling, nil)
	if err != nil {
		t.Fatal(err)
	}
	out := make(chan api.Message, 8)
	go dlvStream(w.s, w.ctx, sibling, start, false, out)
	t.Cleanup(w.hub.Stop)
	w.hub.Bump(w.say(pia, own, "first", dlvMsg{}))
	dlvReceive(t, out)

	acked := w.say(pia, own, "acked elsewhere", dlvMsg{})
	w.exec(`update cursors set acked_id = $3 where agent_id = $1 and session = $2`, sibling.AgentID, sibling.Session, acked)
	w.hub.Bump(acked)
	both := w.say(pia, own, "acked elsewhere too", dlvMsg{})
	fresh := w.say(pia, own, "not acked", dlvMsg{})
	w.exec(`update cursors set acked_id = $3 where agent_id = $1 and session = $2`, sibling.AgentID, sibling.Session, both)
	w.hub.Bump(fresh)
	if m := dlvReceive(t, out); m.ID != fresh {
		t.Errorf("sent %d, which the client had acked; want %d", m.ID, fresh)
	}
	if len(out) != 0 {
		t.Errorf("sent %d more", len(out))
	}
}

func TestDlvAStreamEndsWhenTheServerStops(t *testing.T) {
	w := newDlvWorld(t)
	p, _ := w.person("pia")
	pia := w.agent("pia-a", p)
	start, err := w.s.OpenStream(w.ctx, pia, nil)
	if err != nil {
		t.Fatal(err)
	}
	out := make(chan api.Message)
	go dlvStream(w.s, w.ctx, pia, start, false, out)
	time.Sleep(100 * time.Millisecond)
	w.hub.Stop()
	select {
	case _, open := <-out:
		if open {
			t.Error("sent a message")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the stream went on after the server stopped")
	}
}
