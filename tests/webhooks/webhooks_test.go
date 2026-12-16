// Package webhooks is tests/webhooks.rs: outgoing webhooks, what reaches the address, how it is
// signed, failures and the session's cursor.
package webhooks

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/server"
	"github.com/srcfl/myllra/internal/testkit"
)

// soon is how long a post may take to reach the receiver.
const soon = 5 * time.Second

// encrypted starts a server that keeps webhook secrets encrypted at rest.
func encrypted(c *server.Config) {
	key := "test-encryption-key-with-plenty-of-entropy-1234"
	c.EncryptionKey = &key
}

// cast makes Fredrik with the agents fredrik-a and fredrik-b, Tobias with tobias-a, and the team
// channel quiet.
func cast(t *testing.T, srv *testkit.Server) (fa, fb, ta *testkit.API) {
	t.Helper()
	fa = srv.PersonWithAgent(t, "fredrik", "fredrik-a")
	fb = srv.NewAgent(t, "fredrik-b", "fredrik")
	ta = srv.PersonWithAgent(t, "tobias", "tobias-a")
	ta.CreateChannel(t, "quiet")
	return fa, fb, ta
}

// makeWebhook makes a webhook to url for the caller's session, expecting 201.
func makeWebhook(t *testing.T, a *testkit.API, url string) api.WebhookResponse {
	t.Helper()
	var made api.WebhookResponse
	a.Post(t, "webhooks", map[string]any{"url": url}).Expect(t, http.StatusCreated).JSON(t, &made)
	return made
}

func list(t *testing.T, a *testkit.API) []api.WebhookInfo {
	t.Helper()
	var listed api.WebhooksResponse
	a.Get(t, "webhooks").Expect(t, http.StatusOK).JSON(t, &listed)
	return listed.Webhooks
}

// first is the one webhook a list must hold.
func first(t *testing.T, a *testkit.API) api.WebhookInfo {
	t.Helper()
	hooks := list(t, a)
	if len(hooks) == 0 {
		t.Fatal("no webhook is listed")
	}
	return hooks[0]
}

// secretOf is the secret a new webhook comes with.
func secretOf(t *testing.T, made api.WebhookResponse) string {
	t.Helper()
	if made.Secret == nil {
		t.Fatal("a new webhook comes with its secret")
	}
	return *made.Secret
}

func delivery(t *testing.T, got testkit.Received) api.WebhookDelivery {
	t.Helper()
	var d api.WebhookDelivery
	got.JSON(t, &d)
	return d
}

func header(t *testing.T, got testkit.Received, name string) string {
	t.Helper()
	if _, ok := got.Header[http.CanonicalHeaderKey(name)]; !ok {
		t.Fatalf("no %s header", name)
	}
	return got.Header.Get(name)
}

func timestamp(t *testing.T, got testkit.Received) int64 {
	t.Helper()
	ts, err := strconv.ParseInt(header(t, got, api.WebhookTimestampHeader), 10, 64)
	if err != nil {
		t.Fatalf("the timestamp is no number: %v", err)
	}
	return ts
}

// signedWith checks the signature as a receiver would.
func signedWith(t *testing.T, got testkit.Received, secret string) bool {
	t.Helper()
	return header(t, got, api.WebhookSignatureHeader) == api.WebhookSignature(secret, timestamp(t, got), got.Body)
}

func signedWith512(t *testing.T, got testkit.Received, secret string) bool {
	t.Helper()
	return header(t, got, api.WebhookSignature512Header) == api.WebhookSignature512(secret, timestamp(t, got), got.Body)
}

// seen is a message as a delivery hands it on: its id and why.
type seen struct {
	id  int64
	why []api.Why
}

func seenIn(d api.WebhookDelivery) []seen {
	var out []seen
	for _, m := range d.Messages {
		out = append(out, seen{m.ID, m.Why})
	}
	return out
}

func sameSeen(a, b []seen) bool {
	return slices.EqualFunc(a, b, func(x, y seen) bool { return x.id == y.id && slices.Equal(x.why, y.why) })
}

func ids(d api.WebhookDelivery) []int64 {
	var out []int64
	for _, m := range d.Messages {
		out = append(out, m.ID)
	}
	return out
}

// webhooks.rs a_webhook_gets_what_wait_would_signed_with_its_secret
func TestAWebhookGetsWhatWaitWouldSignedWithItsSecret(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	fa, fb, ta := cast(t, srv)
	rx := testkit.StartReceiver(t, "/in")
	bot := fa.Session("bot")
	made := makeWebhook(t, bot, rx.URL)
	secret := secretOf(t, made)
	if !strings.HasPrefix(secret, api.WebhookSecretPrefix) {
		t.Fatalf("the secret does not start with %s", api.WebhookSecretPrefix)
	}
	if w := made.Webhook; w.Agent != "fredrik-a" || w.Session != "bot" || w.URL != rx.URL {
		t.Fatalf("the webhook is %+v", w)
	}

	own := fb.Say(t, "own", "for my sessions")
	got := rx.Nth(t, 1, soon)
	if !signedWith(t, got, secret) || signedWith(t, got, "myllra_wh_another") {
		t.Fatal("the post is not signed with the webhook's secret")
	}
	if id := header(t, got, api.WebhookIDHeader); id != strconv.FormatInt(made.Webhook.ID, 10) {
		t.Fatalf("%s is %s", api.WebhookIDHeader, id)
	}
	if ct := header(t, got, "content-type"); !strings.HasPrefix(ct, "application/json") {
		t.Fatalf("the content type is %s", ct)
	}
	d := delivery(t, got)
	if d.WebhookID != made.Webhook.ID || d.Agent != "fredrik-a" || d.Session != "bot" || d.More {
		t.Fatalf("the delivery is %+v", d)
	}
	if want := []seen{{own.ID, []api.Why{api.WhyOwn}}}; !sameSeen(seenIn(d), want) {
		t.Fatalf("delivered %v, want %v", seenIn(d), want)
	}

	// What the bot writes in its own session does not come back; a reply to it does.
	mine := bot.Say(t, "quiet", "who knows?")
	var reply api.PostResponse
	ta.Post(t, "channels/quiet/messages", map[string]any{"text": "I do", "reply_to": mine.ID}).
		Expect(t, http.StatusCreated).JSON(t, &reply)
	d = delivery(t, rx.Nth(t, 2, soon))
	if want := []seen{{reply.Message.ID, []api.Why{api.WhyReply}}}; !sameSeen(seenIn(d), want) {
		t.Fatalf("delivered %v, want %v", seenIn(d), want)
	}

	listed := list(t, fb)
	if len(listed) != 1 || listed[0].LastDeliveredAt == nil || listed[0].Failures != 0 {
		t.Fatalf("the list is %+v", listed)
	}
	if raw := fb.Get(t, "webhooks").Expect(t, http.StatusOK); strings.Contains(string(raw.Body), api.WebhookSecretPrefix) {
		t.Fatal("the list holds a webhook's secret")
	}
	if others := list(t, ta); len(others) != 0 {
		t.Fatalf("another person sees %+v", others)
	}
}

// webhooks.rs a_failed_post_comes_again_after_a_pause
func TestAFailedPostComesAgainAfterAPause(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	fa, fb, _ := cast(t, srv)
	rx := testkit.StartReceiver(t, "/in")
	rx.Answer(http.StatusInternalServerError)
	makeWebhook(t, fa.Session("bot"), rx.URL)

	m := fb.Say(t, "own", "try me twice")
	if d := delivery(t, rx.Nth(t, 1, soon)); d.Messages[0].ID != m.ID {
		t.Fatalf("the first post holds %v", ids(d))
	}
	var failing api.WebhookInfo
	if !testkit.Eventually(soon, func() bool { failing = first(t, fa); return failing.Failures == 1 }) {
		t.Fatal("the failure is not recorded")
	}
	if failing.LastError == nil || *failing.LastError != "HTTP 500" || failing.FailingSince == nil || failing.NextTryAt == nil {
		t.Fatalf("the failing webhook is %+v", failing)
	}

	// The first pause is 5 seconds; then the same message comes again.
	if d := delivery(t, rx.Nth(t, 2, 12*time.Second)); d.Messages[0].ID != m.ID {
		t.Fatalf("the second post holds %v", ids(d))
	}
	var healthy api.WebhookInfo
	if !testkit.Eventually(soon, func() bool { healthy = first(t, fa); return healthy.Failures == 0 }) {
		t.Fatal("the success is not recorded")
	}
	if healthy.LastError != nil || healthy.FailingSince != nil || healthy.LastDeliveredAt == nil {
		t.Fatalf("the healthy webhook is %+v", healthy)
	}
}

// webhooks.rs many_messages_go_in_batches_of_fifty
func TestManyMessagesGoInBatchesOfFifty(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	fa, fb, _ := cast(t, srv)
	rx := testkit.StartReceiver(t, "/in")
	// Hold the first post back, so the messages pile up behind it.
	rx.Answer(http.StatusServiceUnavailable)
	makeWebhook(t, fa.Session("bot"), rx.URL)
	want := []int64{fb.Say(t, "own", "message 0").ID}
	rx.Nth(t, 1, soon)
	for n := 1; n < 55; n++ {
		want = append(want, fb.Say(t, "own", fmt.Sprintf("message %d", n)).ID)
	}
	a := delivery(t, rx.Nth(t, 2, 12*time.Second))
	b := delivery(t, rx.Nth(t, 3, soon))
	if len(a.Messages) != 50 || !a.More {
		t.Fatalf("the first batch has %d messages, more %v", len(a.Messages), a.More)
	}
	got := append(ids(a), ids(b)...)
	// The last few may land after the second post was made and come in a third.
	if len(got) < len(want) {
		got = append(got, ids(delivery(t, rx.Nth(t, 4, soon)))...)
	}
	if !slices.Equal(got, want) {
		t.Fatalf("delivered %v, want %v", got, want)
	}
}

// webhooks.rs a_webhook_holds_its_session
func TestAWebhookHoldsItsSession(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	fa, fb, ta := cast(t, srv)
	rx := testkit.StartReceiver(t, "/in")
	bot := fa.Session("bot")
	remove := fmt.Sprintf("webhooks/%d", makeWebhook(t, bot, rx.URL).Webhook.ID)

	bot.Get(t, "wait?timeout=0").ExpectError(t, http.StatusConflict, api.CodeConflict)
	bot.Post(t, "ack", map[string]any{"up_to": 1}).ExpectError(t, http.StatusConflict, api.CodeConflict)
	// Another session of the same agent waits as before.
	fa.Wait(t, "timeout=0")
	bot.Post(t, "webhooks", map[string]any{"url": rx.URL}).ExpectError(t, http.StatusConflict, api.CodeConflict)

	// Only the same person's agents may remove it.
	ta.Delete(t, remove).ExpectError(t, http.StatusNotFound, api.CodeNotFound)
	fb.Delete(t, remove).Expect(t, http.StatusNoContent)
	fb.Delete(t, remove).ExpectError(t, http.StatusNotFound, api.CodeNotFound)
	bot.Wait(t, "timeout=0")
	if left := list(t, fa); len(left) != 0 {
		t.Fatalf("still listed: %+v", left)
	}
}

// webhooks.rs addresses_and_the_limit_per_agent
func TestAddressesAndTheLimitPerAgent(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	fa, _, _ := cast(t, srv)
	for _, bad := range []string{"ftp://example.com/", "https://u:p@example.com/", "no url", ""} {
		fa.Post(t, "webhooks", map[string]any{"url": bad}).ExpectError(t, http.StatusBadRequest, api.CodeInvalid)
	}
	fa.Post(t, "webhooks", map[string]any{}).ExpectError(t, http.StatusBadRequest, api.CodeInvalid)
	for n := range 10 {
		makeWebhook(t, fa.Session(fmt.Sprintf("s%d", n)), "https://example.com/in")
	}
	fa.Session("s10").Post(t, "webhooks", map[string]any{"url": "https://example.com/in"}).
		ExpectError(t, http.StatusConflict, api.CodeConflict)
}

// webhooks.rs the_webhook_of_a_removed_agent_stops
func TestTheWebhookOfARemovedAgentStops(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	fa, fb, _ := cast(t, srv)
	rx := testkit.StartReceiver(t, "/in")
	makeWebhook(t, fa.Session("bot"), rx.URL)
	fb.Say(t, "own", "before")
	rx.Nth(t, 1, soon)
	srv.Admin().Delete(t, "admin/agents/fredrik-a").Expect(t, http.StatusNoContent)
	fb.Say(t, "own", "after")
	time.Sleep(1500 * time.Millisecond)
	if n := rx.Count(); n != 1 {
		t.Fatalf("%d posts came", n)
	}
}

// webhooks.rs a_webhook_secret_in_text_is_refused
func TestAWebhookSecretInTextIsRefused(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	fa, _, _ := cast(t, srv)
	secret := secretOf(t, makeWebhook(t, fa.Session("bot"), "https://example.com/in"))
	fa.Post(t, "channels/own/messages", map[string]any{"text": "the secret is " + secret}).
		ExpectError(t, http.StatusUnprocessableEntity, api.CodeSecretInText)
}

// webhooks.rs sha512_signature_encrypted_secret_and_idle_no_spin
func TestSHA512SignatureEncryptedSecretAndIdleNoSpin(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t, encrypted)
	fa, fb, _ := cast(t, srv)
	rx := testkit.StartReceiver(t, "/in")
	made := makeWebhook(t, fa.Session("bot"), rx.URL)
	secret := secretOf(t, made)

	var stored string
	if err := srv.DB.Pool.QueryRow(context.Background(), "select secret from webhooks where id = $1", made.Webhook.ID).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(stored, "enc:v1:") || stored == secret {
		t.Fatal("the secret is not encrypted at rest")
	}

	fb.Say(t, "own", "hello encrypted webhook")
	got := rx.Nth(t, 1, soon)
	if !signedWith(t, got, secret) || !signedWith512(t, got, secret) {
		t.Fatal("the post is not signed with the webhook's secret")
	}

	// Once delivered, an idle webhook with no new messages must not keep re-leasing.
	time.Sleep(600 * time.Millisecond)
	var leased bool
	if err := srv.DB.Pool.QueryRow(context.Background(),
		"select exists (select 1 from webhooks where id = $1 and leased_until is not null)", made.Webhook.ID).Scan(&leased); err != nil {
		t.Fatal(err)
	}
	if leased {
		t.Fatal("an idle webhook still holds a lease")
	}
}

// webhooks.rs custom_secret_hub_signature_and_encrypted_authorization_header
func TestCustomSecretHubSignatureAndEncryptedAuthorizationHeader(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t, encrypted)
	fa, fb, _ := cast(t, srv)
	rx := testkit.StartReceiver(t, "/in")

	// Control characters in Authorization are refused cleanly.
	fa.Session("bad").Post(t, "webhooks", map[string]any{"url": rx.URL, "authorization": "Bearer bad\r\nX-Injected: 1"}).
		ExpectError(t, http.StatusBadRequest, api.CodeInvalid)

	const customSecret = "my-custom-grok-secret-42"
	const customAuth = "Bearer grok-routine-test-token"
	var made api.WebhookResponse
	fa.Session("grok").Post(t, "webhooks", map[string]any{"url": rx.URL, "secret": customSecret, "authorization": customAuth}).
		Expect(t, http.StatusCreated).JSON(t, &made)
	if secretOf(t, made) != customSecret {
		t.Fatal("the answer holds another secret than the one given")
	}

	// Both secret and authorization must be encrypted at rest in Postgres.
	var storedSecret string
	var storedAuth *string
	if err := srv.DB.Pool.QueryRow(context.Background(), "select secret, auth_header from webhooks where id = $1", made.Webhook.ID).
		Scan(&storedSecret, &storedAuth); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(storedSecret, "enc:v1:") || storedSecret == customSecret {
		t.Fatal("the secret is not encrypted at rest")
	}
	if storedAuth == nil || !strings.HasPrefix(*storedAuth, "enc:v1:") || *storedAuth == customAuth {
		t.Fatal("the authorization is not encrypted at rest")
	}

	// Listing webhooks never leaks secret or authorization.
	listing := string(fa.Get(t, "webhooks").Expect(t, http.StatusOK).Body)
	if strings.Contains(listing, customSecret) || strings.Contains(listing, customAuth) {
		t.Fatal("the list holds the secret or the authorization")
	}

	fb.Say(t, "own", "wake up grok routine")
	got := rx.Nth(t, 1, soon)
	if header(t, got, "authorization") != customAuth {
		t.Fatal("the post does not carry the authorization given")
	}
	if header(t, got, api.WebhookHubSignatureHeader) != api.WebhookHubSignature(customSecret, got.Body) {
		t.Fatalf("%s is not signed with the secret", api.WebhookHubSignatureHeader)
	}
	if !signedWith(t, got, customSecret) || !signedWith512(t, got, customSecret) {
		t.Fatal("the post is not signed with the secret given")
	}
}

// webhooks.rs webhook_skips_directed_messages_for_other_agents_in_followed_channel
func TestWebhookSkipsDirectedMessagesForOtherAgentsInFollowedChannel(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	_, fb, ta := cast(t, srv)
	ta.CreateChannel(t, "general")
	rx := testkit.StartReceiver(t, "/in")
	bot := fb.Session("bot")
	bot.Follow(t, "general")
	makeWebhook(t, bot, rx.URL)

	// Directed to fredrik-a and @fredrik (default is fredrik-a): must NOT wake fredrik-b's webhook.
	ta.Say(t, "general", "@fredrik-a private ping")
	ta.Say(t, "general", "@fredrik default-only ping")

	// Undirected broadcast in general: MUST reach fredrik-b's webhook.
	broadcast := ta.Say(t, "general", "team broadcast")
	d := delivery(t, rx.Nth(t, 1, soon))
	if n := rx.Count(); n != 1 {
		t.Fatalf("%d posts came", n)
	}
	if want := []seen{{broadcast.ID, []api.Why{api.WhyFollow}}}; !sameSeen(seenIn(d), want) {
		t.Fatalf("delivered %v, want %v", seenIn(d), want)
	}
}

// wake is what the server keeps of a webhook's last wake: when, and for which ask.
type wake struct {
	at  *time.Time
	ask *int64
}

func (w wake) String() string {
	at, ask := "none", "none"
	if w.at != nil {
		at = w.at.String()
	}
	if w.ask != nil {
		ask = strconv.FormatInt(*w.ask, 10)
	}
	return "woke at " + at + " for " + ask
}

// none reports whether nothing woke the agent.
func (w wake) none() bool { return w.at == nil && w.ask == nil }

// forAsk reports whether the wake was for this ask.
func (w wake) forAsk(id int64) bool { return w.at != nil && w.ask != nil && *w.ask == id }

// wakeAfter is the wake the server keeps for a webhook, once its cursor has passed id: the
// delivery that moved the cursor also set the wake, in one transaction.
func wakeAfter(t *testing.T, srv *testkit.Server, webhook, id int64) wake {
	t.Helper()
	var w wake
	passed := testkit.Eventually(soon, func() bool {
		var acked int64
		if err := srv.DB.Pool.QueryRow(context.Background(),
			`select c.acked_id, w.woke_at, w.woke_ask from webhooks w
			   join cursors c on c.agent_id = w.agent_id and c.session = w.session
			  where w.id = $1`, webhook).Scan(&acked, &w.at, &w.ask); err != nil {
			t.Fatal(err)
		}
		return acked >= id
	})
	if !passed {
		t.Fatalf("the webhook's cursor did not pass %d", id)
	}
	return w
}

// elevenMinutesPass moves every wake and every claim eleven minutes back, as if that much time
// went by.
func elevenMinutesPass(t *testing.T, srv *testkit.Server) {
	t.Helper()
	for _, sql := range []string{
		"update webhooks set woke_at = woke_at - interval '11 minutes' where woke_at is not null",
		`update claims set claimed_at = claimed_at - interval '11 minutes',
		        expires_at = expires_at - interval '11 minutes'`,
	} {
		if _, err := srv.DB.Pool.Exec(context.Background(), sql); err != nil {
			t.Fatal(err)
		}
	}
}

// botInWho is the session bot of fredrik-a as who shows it.
func botInWho(t *testing.T, a *testkit.API) api.SessionInfo {
	t.Helper()
	var who api.Who
	a.Get(t, "who").Expect(t, http.StatusOK).JSON(t, &who)
	for _, p := range who.Persons {
		for _, agent := range p.Agents {
			if agent.Handle != "fredrik-a" {
				continue
			}
			for _, s := range agent.Sessions {
				if s.Session == "bot" {
					return s
				}
			}
		}
	}
	t.Fatal("fredrik-a's session bot is not in who")
	return api.SessionInfo{}
}

func sameTime(a, b *time.Time) bool {
	return (a == nil) == (b == nil) && (a == nil || a.Equal(*b))
}

// webhooks.rs a_wake_the_agent_does_not_answer_shows_on_the_webhook_and_in_who
func TestAWakeTheAgentDoesNotAnswerShowsOnTheWebhookAndInWho(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	fa, _, ta := cast(t, srv)
	rx := testkit.StartReceiver(t, "/in")
	bot := fa.Session("bot")
	bot.Follow(t, "quiet")
	hook := makeWebhook(t, bot, rx.URL).Webhook.ID

	// A message that is no ask, and an ask that comes only because the agent follows the
	// channel, wake nothing.
	fyi := ta.Say(t, "quiet", "@fredrik-a fyi, the meter is back")
	anyone := ta.Ask(t, "quiet", "anyone free for a review?")
	if anyone.ID <= fyi.ID {
		t.Fatalf("the ask %d came before the message %d", anyone.ID, fyi.ID)
	}
	if w := wakeAfter(t, srv, hook, anyone.ID); !w.none() {
		t.Fatalf("%v, want no wake", w)
	}

	ask := ta.Ask(t, "quiet", "@fredrik-a can you check the meter?")
	if w := wakeAfter(t, srv, hook, ask.ID); !w.forAsk(ask.ID) {
		t.Fatalf("%v, want a wake for %d", w, ask.ID)
	}
	// Less than ten minutes: nothing shows yet.
	if since := first(t, fa).UnansweredSince; since != nil {
		t.Fatalf("unanswered since %v already", since)
	}
	if since := botInWho(t, ta).UnansweredSince; since != nil {
		t.Fatalf("who shows it unanswered since %v already", since)
	}

	elevenMinutesPass(t, srv)
	shown := first(t, fa)
	if shown.UnansweredAsk == nil || *shown.UnansweredAsk != ask.ID || shown.UnansweredSince == nil {
		t.Fatalf("the webhook is %+v, want unanswered %d", shown, ask.ID)
	}
	since := shown.UnansweredSince
	if inWho := botInWho(t, ta).UnansweredSince; !sameTime(inWho, since) {
		t.Fatalf("who shows %v, the webhook %v", inWho, since)
	}

	// Another ask while the first waits keeps the first.
	second := ta.Ask(t, "quiet", "@fredrik-a and the inverter?")
	if w := wakeAfter(t, srv, hook, second.ID); !w.forAsk(ask.ID) || !sameTime(w.at, since) {
		t.Fatalf("%v, want the first wake kept", w)
	}

	// A claim from any session of the agent answers it.
	fa.PostEmpty(t, fmt.Sprintf("messages/%d/claim", second.ID)).Expect(t, http.StatusOK)
	if shown := first(t, fa); shown.UnansweredSince != nil || shown.UnansweredAsk != nil {
		t.Fatalf("still unanswered: %+v", shown)
	}
	if inWho := botInWho(t, ta).UnansweredSince; inWho != nil {
		t.Fatalf("who still shows it unanswered since %v", inWho)
	}

	// The next ask starts a fresh wake, and a post by the agent answers that one.
	third := ta.Ask(t, "quiet", "@fredrik-a one more")
	fresh := wakeAfter(t, srv, hook, third.ID)
	if !fresh.forAsk(third.ID) || !fresh.at.After(*since) {
		t.Fatalf("%v, want a fresh wake for %d after %v", fresh, third.ID, since)
	}
	elevenMinutesPass(t, srv)
	if first(t, fa).UnansweredSince == nil {
		t.Fatal("the fresh wake does not show as unanswered")
	}
	fa.Session("laptop").Say(t, "quiet", "on it")
	if since := first(t, fa).UnansweredSince; since != nil {
		t.Fatalf("still unanswered since %v after the agent posted", since)
	}
}

// A server that stops in mid-post gives the webhook back before it closes its pool, so the next
// server posts the same messages at once and not only when the lease runs out.
func TestARestartInMidPostDeliversAtOnce(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	fa, fb, _ := cast(t, srv)
	started, posts := make(chan struct{}, 4), atomic.Int32{}
	rx := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The server sees that the other side hung up only once it has read the body.
		_, _ = io.Copy(io.Discard, r.Body)
		first := posts.Add(1) == 1
		started <- struct{}{}
		if first {
			<-r.Context().Done()
		}
	}))
	t.Cleanup(rx.Close)
	makeWebhook(t, fa.Session("bot"), rx.URL)
	fb.Say(t, "own", "cut off")
	arrives := func(what string, within time.Duration) {
		t.Helper()
		select {
		case <-started:
		case <-time.After(within):
			t.Fatalf("%s did not come within %v", what, within)
		}
	}
	arrives("the first post", soon)
	stopping := time.Now()
	srv.Shutdown(t)
	if took := time.Since(stopping); took >= 10*time.Second {
		t.Fatalf("the stop took %v", took)
	}
	srv.Restart(t)
	arrives("the same post from the next server", soon)
}
