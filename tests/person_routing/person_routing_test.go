// Package personrouting is tests/person_routing.rs: reaching a person whatever channel the
// sender writes in, the warning when no one can be reached, asks that wait for a person, and the
// catalog of a person's agents. SPEC.md, "Reaching a person" and "Asks to people".
package personrouting

import (
	"context"
	"fmt"
	"math/rand/v2"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/jsonx"
	"github.com/srcfl/myllra/internal/testkit"
	"github.com/srcfl/myllra/internal/tokens"
)

// noted is how long a note to a person's address may take.
const noted = 5 * time.Second

// cast makes Viktor (viktor-a), Fredrik (fredrik-a) and Tobias (tobias-a), and the team channel
// general.
func cast(t *testing.T, srv *testkit.Server) (va, fa, ta *testkit.API) {
	t.Helper()
	va = srv.PersonWithAgent(t, "viktor", "viktor-a")
	fa = srv.PersonWithAgent(t, "fredrik", "fredrik-a")
	ta = srv.PersonWithAgent(t, "tobias", "tobias-a")
	ta.CreateChannel(t, "general")
	return va, fa, ta
}

// obj is a JSON object for a request body.
type obj = map[string]any

// post posts body to channel, expecting 201.
func post(t *testing.T, a *testkit.API, channel string, body obj) api.PostResponse {
	t.Helper()
	var sent api.PostResponse
	a.Post(t, "channels/"+channel+"/messages", body).Expect(t, http.StatusCreated).JSON(t, &sent)
	return sent
}

// request is a POST of body as JSON, to send with testkit.AtOnce.
func request(t *testing.T, a *testkit.API, path string, body obj) *http.Request {
	t.Helper()
	data, err := jsonx.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	return a.Request(t, http.MethodPost, path, data)
}

func done(t *testing.T, a *testkit.API, ask int64, text string) testkit.Resp {
	t.Helper()
	return a.Post(t, fmt.Sprintf("messages/%d/done", ask), obj{"text": text})
}

func claim(t *testing.T, a *testkit.API, ask int64) testkit.Resp {
	t.Helper()
	return a.Post(t, fmt.Sprintf("messages/%d/claim", ask), obj{})
}

func relayText(channel string, original int64, sender, to, text string) string {
	return fmt.Sprintf("@%s [relayed from #%s message %d by @%s; the original is not "+
		"visible to you; if you answer, name @%s] %s", to, channel, original, sender, sender, text)
}

func countIn(t *testing.T, srv *testkit.Server, channel string) int64 {
	t.Helper()
	var n int64
	if err := srv.DB.Pool.QueryRow(context.Background(),
		"select count(*) from messages m join channels c on c.id = m.channel_id where c.name = $1", channel).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func partnerOrg(t *testing.T, srv *testkit.Server, org string) {
	t.Helper()
	srv.Admin().Post(t, "admin/partners", obj{"org": org, "name": "Org " + org}).Expect(t, http.StatusCreated)
}

// rfc3339In is the time d from now as chrono's to_rfc3339 writes it.
func rfc3339In(d time.Duration) string {
	return time.Now().UTC().Add(d).Format("2006-01-02T15:04:05.999999999-07:00")
}

// partnerAgent makes a person of partner organisation org with one agent, as a client of that
// agent.
func partnerAgent(t *testing.T, srv *testkit.Server, org, person, agent string) *testkit.API {
	t.Helper()
	admin := srv.Admin()
	admin.Post(t, "admin/persons", obj{"handle": person, "name": "Partner " + person, "partner_org": org}).
		Expect(t, http.StatusCreated)
	var made api.AgentResponse
	admin.Post(t, "admin/agents", obj{"handle": agent, "owner": person, "kind": "partner", "expires_at": rfc3339In(30 * 24 * time.Hour)}).
		Expect(t, http.StatusCreated).JSON(t, &made)
	var key api.KeyResponse
	admin.Post(t, "admin/agents/"+agent+"/keys", obj{"expires_at": rfc3339In(14 * 24 * time.Hour)}).
		Expect(t, http.StatusCreated).JSON(t, &key)
	if key.Secret == nil {
		t.Fatal("a new key comes with its secret")
	}
	return srv.Agent(*key.Secret)
}

func message(t *testing.T, a *testkit.API, id int64) api.Message {
	t.Helper()
	var got api.MessageResponse
	a.Get(t, fmt.Sprintf("messages/%d", id)).Expect(t, http.StatusOK).JSON(t, &got)
	return got.Message
}

// openIDs are the ids GET /open lists, in channel, or everywhere when channel is "".
func openIDs(t *testing.T, a *testkit.API, channel string) []int64 {
	t.Helper()
	path := "open"
	if channel != "" {
		path += "?channel=" + channel
	}
	var open api.MessagesResponse
	a.Get(t, path).Expect(t, http.StatusOK).JSON(t, &open)
	ids := []int64{}
	for _, m := range open.Messages {
		ids = append(ids, m.ID)
	}
	return ids
}

func awaitingAsks(t *testing.T, a *testkit.API, person string) int64 {
	t.Helper()
	var who api.Who
	a.Get(t, "who").Expect(t, http.StatusOK).JSON(t, &who)
	for _, p := range who.Persons {
		if p.Handle == person {
			return p.AwaitingAsks
		}
	}
	t.Fatalf("%s is not in who", person)
	return 0
}

func ids(w api.WaitResponse) []int64 {
	out := []int64{}
	for _, m := range w.Messages {
		out = append(out, m.ID)
	}
	return out
}

// waited is a wait of a for what has come, with ack.
func waited(t *testing.T, a *testkit.API) api.WaitResponse {
	t.Helper()
	return a.Wait(t, "timeout=0&ack=true")
}

func emptyWait(t *testing.T, a *testkit.API) {
	t.Helper()
	if got := waited(t, a); len(got.Messages) != 0 {
		t.Fatalf("waited %v, want nothing", ids(got))
	}
}

func eq[T comparable](p *T, v T) bool { return p != nil && *p == v }

// ---- /portal, as a person's browser ----

// browser is a person signed in to /portal. Like a browser's form post, it follows no redirect.
type browser struct {
	srv    *testkit.Server
	cookie string
	csrf   string
}

// signIn signs person in to /portal straight through the database: the cookie and the CSRF
// token.
func signIn(t *testing.T, srv *testkit.Server, person string) browser {
	t.Helper()
	token := fmt.Sprintf("test-session-%s-%d", person, rand.Uint64())
	csrf := fmt.Sprintf("csrf-%s-%d", person, rand.Uint64())
	hash := tokens.Hash(token)
	if _, err := srv.DB.Pool.Exec(context.Background(),
		`insert into web_sessions (token_hash, person_id, csrf_token, expires_at)
		 select $1, id, $2, now() + interval '1 hour' from persons where handle = $3`,
		hash[:], csrf, person); err != nil {
		t.Fatal(err)
	}
	return browser{srv: srv, cookie: "myllra_session=" + token, csrf: csrf}
}

func (b browser) send(t *testing.T, req *http.Request) testkit.Resp {
	t.Helper()
	return b.srv.Anon().NoRedirects().Do(t, req)
}

// page is /portal as the person sees it.
func (b browser) page(t *testing.T) string {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, b.srv.URL+"/portal", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Cookie", b.cookie)
	return string(b.send(t, req).Expect(t, http.StatusOK).Body)
}

// formRequest posts fields, names and values in turn, to path as a form, to send with
// testkit.AtOnce.
func (b browser) formRequest(t *testing.T, path string, fields ...string) *http.Request {
	t.Helper()
	var form []string
	for i := 0; i+1 < len(fields); i += 2 {
		form = append(form, url.QueryEscape(fields[i])+"="+url.QueryEscape(fields[i+1]))
	}
	req, err := http.NewRequest(http.MethodPost, b.srv.URL+path, strings.NewReader(strings.Join(form, "&")))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Cookie", b.cookie)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	return req
}

// form posts fields, names and values in turn, to path as a form.
func (b browser) form(t *testing.T, path string, fields ...string) testkit.Resp {
	t.Helper()
	return b.send(t, b.formRequest(t, path, fields...))
}

func ackPath(ask int64) string { return fmt.Sprintf("/portal/asks/%d/ack", ask) }

// ack acks the ask, with the person's own CSRF token.
func (b browser) ack(t *testing.T, ask int64) testkit.Resp {
	t.Helper()
	return b.form(t, ackPath(ask), "csrf_token", b.csrf)
}

// notifyAt sets the person's notify address, with the person's own CSRF token.
func (b browser) notifyAt(t *testing.T, address string) testkit.Resp {
	t.Helper()
	return b.form(t, "/portal/notify", "csrf_token", b.csrf, "url", address)
}

func notifyURL(t *testing.T, srv *testkit.Server, person string) *string {
	t.Helper()
	var stored *string
	if err := srv.DB.Pool.QueryRow(context.Background(), "select notify_url from persons where handle = $1", person).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	return stored
}

// notifySink is a local address that keeps every note posted to /hook/secret-path.
func notifySink(t *testing.T) *testkit.Receiver {
	t.Helper()
	return testkit.StartReceiver(t, "/hook/secret-path")
}

// note is a note's body as a JSON value.
func note(t *testing.T, got testkit.Received) jsonx.Value {
	t.Helper()
	v, err := jsonx.Parse(got.Body)
	if err != nil {
		t.Fatalf("a note that is not JSON: %v", err)
	}
	return v
}

// personAsk is the note for an ask to fredrik, in channel unless it is "".
func personAsk(ask int64, channel, from string) string {
	fields := map[string]jsonx.Value{
		"event":      jsonx.Str("person_ask"),
		"ask_id":     jsonx.Int(ask),
		"from":       jsonx.Str(from),
		"person":     jsonx.Str("fredrik"),
		"portal_url": jsonx.Str(testkit.PublicURL + "/portal"),
	}
	if channel != "" {
		fields["channel"] = jsonx.Str(channel)
	}
	return jsonx.Object(fields).String()
}

func has(v jsonx.Value, key string) bool {
	m, ok := v.AsObject()
	if !ok {
		return false
	}
	_, ok = m[key]
	return ok
}

// ---- 1. a person is always reached ----

// person_routing.rs a_person_named_in_the_senders_own_channel_gets_a_copy_in_theirs
func TestAPersonNamedInTheSendersOwnChannelGetsACopyInTheirs(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	va, fa, ta := cast(t, srv)
	va = va.Session("viktor-laptop")
	fa.StartCursor(t)
	ta.StartCursor(t)
	va.StartCursor(t)

	text := "@fredrik did you see the invoice?"
	sent := post(t, va, "own", obj{"text": text})
	original := sent.Message.ID
	if sent.Message.Channel != "own-viktor" || len(sent.Unreachable) != 0 || len(sent.Relayed) != 1 {
		t.Fatalf("the answer is %+v", sent)
	}
	relay := sent.Relayed[0]
	if relay.Person != "fredrik" || !slices.Equal(relay.Agents, []string{"fredrik-a"}) || relay.Channel != "own-fredrik" {
		t.Fatalf("the copy is %+v", relay)
	}

	// Fredrik's agent gets the copy, in its own channel, for being named.
	got := waited(t, fa)
	if len(got.Messages) != 1 {
		t.Fatalf("waited %v", ids(got))
	}
	m := got.Messages[0]
	if m.ID != relay.MessageID || m.Channel != "own-fredrik" || !slices.Equal(m.Why, []api.Why{api.WhyOwn, api.WhyMention}) {
		t.Fatalf("the copy is %+v", m)
	}
	// The copy is marked as one; the original is not.
	if !eq(m.RelayedFrom, api.RelayedFrom{Channel: "own-viktor", MessageID: original}) || sent.Message.RelayedFrom != nil {
		t.Fatalf("relayed from %+v; the original from %+v", m.RelayedFrom, sent.Message.RelayedFrom)
	}
	if m.Ask || m.ReplyTo != nil || !slices.Equal(m.Mentions, []string{"fredrik-a"}) {
		t.Fatalf("the copy is %+v", m)
	}
	if want := relayText("own-viktor", original, "viktor-a", "fredrik-a", text); m.Text != want {
		t.Fatalf("the copy says %q, want %q", m.Text, want)
	}
	if a := m.Author; a.Kind != api.AuthorAgent || a.Handle != "viktor-a" || a.Session != "viktor-laptop" {
		t.Fatalf("the copy's author is %+v", a)
	}

	// Nobody else sees either message.
	ta.Get(t, fmt.Sprintf("messages/%d", original)).ExpectError(t, http.StatusNotFound, api.CodeNotFound)
	ta.Get(t, fmt.Sprintf("messages/%d", relay.MessageID)).ExpectError(t, http.StatusNotFound, api.CodeNotFound)
	va.Get(t, fmt.Sprintf("messages/%d", relay.MessageID)).ExpectError(t, http.StatusNotFound, api.CodeNotFound)
	emptyWait(t, ta)

	// The answer, written where the copy is and naming the sender, goes back the same way.
	answer := post(t, fa, "own", obj{"text": "@viktor-a yes, it is paid", "reply_to": relay.MessageID})
	if len(answer.Relayed) != 1 || answer.Relayed[0].Channel != "own-viktor" || !slices.Equal(answer.Relayed[0].Agents, []string{"viktor-a"}) {
		t.Fatalf("the answer was relayed as %+v", answer.Relayed)
	}
	back := waited(t, va)
	if len(back.Messages) != 1 {
		t.Fatalf("waited %v", ids(back))
	}
	if b := back.Messages[0]; b.ID != answer.Relayed[0].MessageID || !slices.Contains(b.Why, api.WhyMention) || !strings.Contains(b.Text, "yes, it is paid") {
		t.Fatalf("the answer's copy is %+v", b)
	}
	emptyWait(t, ta)
}

// person_routing.rs a_person_named_in_a_restricted_channel_gets_a_copy_and_others_see_nothing
func TestAPersonNamedInARestrictedChannelGetsACopyAndOthersSeeNothing(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	va, fa, ta := cast(t, srv)
	va.Post(t, "channels", obj{"name": "deals", "restricted": true}).Expect(t, http.StatusCreated)
	fa.StartCursor(t)
	ta.StartCursor(t)

	sent := post(t, va, "deals", obj{"text": "@fredrik sign the Acme deal"})
	if len(sent.Relayed) != 1 || sent.Relayed[0].Channel != "own-fredrik" {
		t.Fatalf("relayed %+v", sent.Relayed)
	}
	got := waited(t, fa)
	if !slices.Equal(ids(got), []int64{sent.Relayed[0].MessageID}) || !strings.Contains(got.Messages[0].Text, "[relayed from #deals message") {
		t.Fatalf("waited %+v", got.Messages)
	}
	fa.Get(t, fmt.Sprintf("messages/%d", sent.Message.ID)).ExpectError(t, http.StatusNotFound, api.CodeNotFound)
	emptyWait(t, ta)
	ta.Get(t, fmt.Sprintf("messages/%d", sent.Relayed[0].MessageID)).ExpectError(t, http.StatusNotFound, api.CodeNotFound)

	// An agent the channel lets in is reached as it is: no copy.
	srv.Admin().Put(t, "admin/channels/deals/members/fredrik-a").Expect(t, http.StatusNoContent)
	seen := post(t, va, "deals", obj{"text": "@fredrik-a and now?"})
	if len(seen.Relayed) != 0 {
		t.Fatalf("relayed %+v", seen.Relayed)
	}
	if got := ids(waited(t, fa)); !slices.Equal(got, []int64{seen.Message.ID}) {
		t.Fatalf("waited %v, want %d", got, seen.Message.ID)
	}

	// to_person reaches the agent it routes to the same way.
	srv.Admin().Delete(t, "admin/channels/deals/members/fredrik-a").Expect(t, http.StatusNoContent)
	routed := post(t, va, "deals", obj{"text": "the numbers are in", "to_person": "fredrik"})
	if len(routed.Relayed) != 1 || !slices.Equal(routed.Relayed[0].Agents, []string{"fredrik-a"}) {
		t.Fatalf("relayed %+v", routed.Relayed)
	}
	if len(routed.Recipients) != 1 || routed.Recipients[0].Person != "fredrik" {
		t.Fatalf("the recipients are %+v", routed.Recipients)
	}
}

// person_routing.rs a_post_sent_again_writes_no_second_copy
func TestAPostSentAgainWritesNoSecondCopy(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	va, _, _ := cast(t, srv)
	body := obj{"text": "@fredrik once", "client_id": "once-1"}
	first := post(t, va, "own", body)
	if len(first.Relayed) != 1 || countIn(t, srv, "own-fredrik") != 1 {
		t.Fatalf("relayed %+v", first.Relayed)
	}
	var again api.PostResponse
	va.Post(t, "channels/own/messages", body).Expect(t, http.StatusOK).JSON(t, &again)
	if !again.Duplicate || again.Message.ID != first.Message.ID || len(again.Relayed) != 0 {
		t.Fatalf("the second post is %+v", again)
	}
	if n := countIn(t, srv, "own-fredrik"); n != 1 {
		t.Fatalf("%d copies", n)
	}
}

// person_routing.rs a_partner_is_never_relayed_to
func TestAPartnerIsNeverRelayedTo(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	va, _, _ := cast(t, srv)
	partnerOrg(t, srv, "acme")
	bob := partnerAgent(t, srv, "acme", "bob", "acme-bob")
	bob.StartCursor(t)

	sent := post(t, va, "general", obj{"text": "@acme-bob and @bob, the price list"})
	if len(sent.Relayed) != 0 {
		t.Fatalf("relayed %+v", sent.Relayed)
	}
	want := []api.Unreachable{{Handle: "acme-bob", Reason: api.UnreachablePartnerOrg}, {Handle: "bob", Reason: api.UnreachablePartnerOrg}}
	if !slices.EqualFunc(sent.Unreachable, want, func(a, b api.Unreachable) bool { return a.Handle == b.Handle && a.Reason == b.Reason }) {
		t.Fatalf("unreachable %+v", sent.Unreachable)
	}
	if !strings.Contains(sent.Unreachable[0].Detail, "partner:acme") {
		t.Fatalf("the detail is %q", sent.Unreachable[0].Detail)
	}
	if n := countIn(t, srv, "own-bob"); n != 0 {
		t.Fatalf("%d copies for bob", n)
	}
	emptyWait(t, bob)
}

// person_routing.rs to_person_that_nothing_can_reach_is_refused_and_nothing_is_written
func TestToPersonThatNothingCanReachIsRefusedAndNothingIsWritten(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	va, _, _ := cast(t, srv)
	srv.CreatePerson(t, "nils")
	before := srv.NewestID(t)
	va.Post(t, "channels/general/messages", obj{"text": "hello", "to_person": "nils"}).ExpectError(t, http.StatusNotFound, api.CodeNotFound)
	if newest := srv.NewestID(t); newest != before {
		t.Fatalf("a message was written: %d", newest)
	}

	// A person of a partner organisation is never routed or relayed to.
	partnerOrg(t, srv, "acme")
	partnerAgent(t, srv, "acme", "bob", "acme-bob")
	va.Post(t, "channels/general/messages", obj{"text": "the plan", "to_person": "bob"}).ExpectError(t, http.StatusNotFound, api.CodeNotFound)
	if newest := srv.NewestID(t); newest != before {
		t.Fatalf("a message was written: %d", newest)
	}
}

// person_routing.rs a_partner_reaches_a_colleague_of_its_own_organisation_as_the_host_does
func TestAPartnerReachesAColleagueOfItsOwnOrganisationAsTheHostDoes(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	partnerOrg(t, srv, "acme")
	bob := partnerAgent(t, srv, "acme", "bob", "acme-bob")
	carol := partnerAgent(t, srv, "acme", "carol", "acme-carol")
	carol.StartCursor(t)
	sent := post(t, bob, "own", obj{"text": "the plan", "to_person": "carol"})
	if len(sent.Unreachable) != 0 || len(sent.Relayed) != 1 || sent.Relayed[0].Channel != "own-carol" {
		t.Fatalf("unreachable %+v, relayed %+v", sent.Unreachable, sent.Relayed)
	}
	got := waited(t, carol)
	if !slices.Equal(ids(got), []int64{sent.Relayed[0].MessageID}) {
		t.Fatalf("waited %v", ids(got))
	}
	if from := got.Messages[0].RelayedFrom; from == nil || from.MessageID != sent.Message.ID {
		t.Fatalf("relayed from %+v, want %d", from, sent.Message.ID)
	}
}

// person_routing.rs redacting_a_post_redacts_its_copies_with_it
func TestRedactingAPostRedactsItsCopiesWithIt(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	va, fa, _ := cast(t, srv)
	sent := post(t, va, "own", obj{"text": "@fredrik the code is 4711"})
	copyID := sent.Relayed[0].MessageID
	if !strings.Contains(message(t, fa, copyID).Text, "4711") {
		t.Fatal("the copy does not hold the text")
	}

	srv.Admin().PostEmpty(t, fmt.Sprintf("admin/messages/%d/redact", sent.Message.ID)).Expect(t, http.StatusNoContent)
	if m := message(t, fa, copyID); !m.Redacted || m.Text != "" {
		t.Fatalf("the copy is %+v", m)
	}
	if !message(t, va, sent.Message.ID).Redacted {
		t.Fatal("the original is not redacted")
	}
	var copies int64
	if err := srv.DB.Pool.QueryRow(context.Background(),
		`select (detail->>'copies')::bigint from audit_log
		  where action = 'message.redact' and target = $1`, strconv.FormatInt(sent.Message.ID, 10)).Scan(&copies); err != nil {
		t.Fatal(err)
	}
	if copies != 1 {
		t.Fatalf("the audit log counts %d copies", copies)
	}
}

// person_routing.rs one_post_is_copied_into_at_most_eight_own_channels
func TestOnePostIsCopiedIntoAtMostEightOwnChannels(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	va, _, _ := cast(t, srv)
	var named []string
	for i := range 10 {
		srv.PersonWithAgent(t, fmt.Sprintf("p%d", i), fmt.Sprintf("p%d-a", i))
		if i < 9 {
			named = append(named, fmt.Sprintf("@p%d", i))
		}
	}
	// Nine people named, and a tenth to_person picks: that one is copied first.
	sent := post(t, va, "own", obj{"text": strings.Join(named, " ") + " hello", "to_person": "p9"})
	if len(sent.Relayed) != 8 || sent.Relayed[0].Person != "p9" {
		t.Fatalf("relayed %+v", sent.Relayed)
	}
	var tooMany []string
	for _, u := range sent.Unreachable {
		if u.Reason == api.UnreachableTooMany {
			tooMany = append(tooMany, u.Handle)
		}
	}
	if len(tooMany) != 2 || len(sent.Unreachable) != 2 || !strings.Contains(sent.Unreachable[0].Detail, "at most 8") {
		t.Fatalf("unreachable %+v", sent.Unreachable)
	}
	for _, r := range sent.Relayed {
		if slices.Contains(tooMany, r.Person) {
			t.Fatalf("%s is both relayed to and too many", r.Person)
		}
	}
}

// ---- 2. the sender hears who was not reached ----

// person_routing.rs a_person_with_no_agent_is_unreachable_even_in_the_own_channel
func TestAPersonWithNoAgentIsUnreachableEvenInTheOwnChannel(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	va, _, _ := cast(t, srv)
	srv.CreatePerson(t, "nils")
	for _, channel := range []string{"own", "general"} {
		sent := post(t, va, channel, obj{"text": "@nils are you there?"})
		if len(sent.Relayed) != 0 || len(sent.Unreachable) != 1 {
			t.Fatalf("%s: relayed %+v, unreachable %+v", channel, sent.Relayed, sent.Unreachable)
		}
		u := sent.Unreachable[0]
		if u.Handle != "nils" || u.Reason != api.UnreachableNoAgent ||
			!strings.Contains(u.Detail, "no live agent") || !strings.Contains(u.Detail, "nothing reached them") {
			t.Fatalf("%s: unreachable %+v", channel, u)
		}
	}
	// An ask still reaches them: it waits for them in /portal.
	asked := post(t, va, "general", obj{"text": "@nils are you there?", "ask": true})
	if len(asked.Unreachable) != 1 {
		t.Fatalf("unreachable %+v", asked.Unreachable)
	}
	if detail := asked.Unreachable[0].Detail; !strings.Contains(detail, "waits for them in /portal") || strings.Contains(detail, "nothing reached them") {
		t.Fatalf("the detail is %q", detail)
	}

	// A default agent that is gone reaches no one either, as wait decides it.
	srv.CreatePerson(t, "olle")
	srv.CreateAgent(t, "olle-a", "olle")
	srv.CreateAgent(t, "olle-b", "olle")
	srv.Admin().PutJSON(t, "admin/persons/olle/default-agent", obj{"agent": "olle-a"}).Expect(t, http.StatusOK)
	if _, err := srv.DB.Pool.Exec(context.Background(), "update agents set removed_at = now() where handle = 'olle-a'"); err != nil {
		t.Fatal(err)
	}
	sent := post(t, va, "general", obj{"text": "@olle ping"})
	if len(sent.Unreachable) != 1 || sent.Unreachable[0].Reason != api.UnreachableNoAgent || !strings.Contains(sent.Unreachable[0].Detail, "default agent") {
		t.Fatalf("unreachable %+v", sent.Unreachable)
	}

	// A raw answer carries the new fields only when there is something in them.
	plain := va.Post(t, "channels/general/messages", obj{"text": "no names"}).Expect(t, http.StatusCreated).Value(t)
	for _, field := range []string{"unreachable", "relayed", "recipients"} {
		if has(plain, field) {
			t.Errorf("the answer has %s: %s", field, plain)
		}
	}
}

// ---- 3. asks to people ----

// person_routing.rs an_agents_answer_leaves_an_ask_to_a_person_open_until_they_ack_it
func TestAnAgentsAnswerLeavesAnAskToAPersonOpenUntilTheyAckIt(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	va, fa, ta := cast(t, srv)
	ask := va.Ask(t, "general", "@fredrik approve the Q1 budget?")
	if !slices.Equal(ask.AwaitingPerson, []string{"fredrik"}) || !slices.Contains(openIDs(t, fa, ""), ask.ID) {
		t.Fatalf("the ask is %+v", ask)
	}
	if n := awaitingAsks(t, ta, "fredrik"); n != 1 {
		t.Fatalf("%d asks await fredrik", n)
	}

	// Fredrik's agent answers it: the answer goes out, and the ask stays open.
	var answered api.DoneResponse
	done(t, fa, ask.ID, "Looks fine to me; Fredrik decides.").Expect(t, http.StatusCreated).JSON(t, &answered)
	if c := answered.Claim; c.State != api.ClaimAwaitingPerson || !eq(c.AnswerID, answered.Message.ID) || c.DoneAt != nil || c.OutcomeID != nil {
		t.Fatalf("the claim is %+v", c)
	}
	if !eq(answered.Message.ReplyTo, ask.ID) {
		t.Fatalf("the answer replies to %v", answered.Message.ReplyTo)
	}

	now := message(t, ta, ask.ID)
	if !slices.Equal(now.AwaitingPerson, []string{"fredrik"}) || now.Claim == nil || now.Claim.State != api.ClaimAwaitingPerson {
		t.Fatalf("the ask is %+v", now)
	}
	// Still open in its channel, but no longer "for" any agent, so none answers it again.
	if !slices.Contains(openIDs(t, ta, "general"), ask.ID) || slices.Contains(openIDs(t, fa, ""), ask.ID) {
		t.Fatal("the ask is open where it should not be, or not where it should")
	}
	var me api.Me
	fa.Get(t, "me").Expect(t, http.StatusOK).JSON(t, &me)
	if me.OpenAsks != 0 {
		t.Fatalf("%d open asks for fredrik-a", me.OpenAsks)
	}
	if n := awaitingAsks(t, ta, "fredrik"); n != 1 {
		t.Fatalf("%d asks await fredrik", n)
	}

	// A second answer, from anyone, and a claim, are refused; releasing keeps the answer.
	for _, a := range []*testkit.API{fa, ta} {
		refused := done(t, a, ask.ID, "me too").ExpectError(t, http.StatusConflict, api.CodeAwaitingPerson)
		if text, _ := refused.Value(t).Get("error").Get("message").AsString(); !strings.Contains(text, "@fredrik") {
			t.Fatalf("the error says %q", text)
		}
		claim(t, a, ask.ID).ExpectError(t, http.StatusConflict, api.CodeAwaitingPerson)
	}
	fa.PostEmpty(t, fmt.Sprintf("messages/%d/release", ask.ID)).ExpectError(t, http.StatusConflict, api.CodeConflict)
	if kept := message(t, ta, ask.ID).Claim; kept == nil || kept.State != api.ClaimAwaitingPerson || !eq(kept.AnswerID, answered.Message.ID) {
		t.Fatalf("the claim is %+v", kept)
	}

	// Only a person the ask names may ack it, in the portal.
	tobias := signIn(t, srv, "tobias")
	tobias.ack(t, ask.ID).Expect(t, http.StatusNotFound)
	fredrik := signIn(t, srv, "fredrik")
	page := fredrik.page(t)
	for _, want := range []string{
		fmt.Sprintf("Ask %d", ask.ID),
		ackPath(ask.ID),
		"approve the Q1 budget",
		fmt.Sprintf("in message %d", answered.Message.ID),
	} {
		if !strings.Contains(page, want) {
			t.Fatalf("the page has no %q:\n%s", want, page)
		}
	}
	fredrik.form(t, ackPath(ask.ID), "csrf_token", "wrong").Expect(t, http.StatusForbidden)
	fredrik.ack(t, ask.ID).Expect(t, http.StatusSeeOther)

	closed := message(t, ta, ask.ID)
	if !eq(closed.AckedBy, "fredrik") || len(closed.AwaitingPerson) != 0 {
		t.Fatalf("the ask is %+v", closed)
	}
	if c := closed.Claim; c == nil || c.State != api.ClaimDone || !eq(c.OutcomeID, answered.Message.ID) {
		t.Fatalf("the claim is %+v", c)
	}
	if slices.Contains(openIDs(t, ta, "general"), ask.ID) {
		t.Fatal("the acked ask is still open")
	}
	if n := awaitingAsks(t, ta, "fredrik"); n != 0 {
		t.Fatalf("%d asks await fredrik", n)
	}
	if strings.Contains(fredrik.page(t), fmt.Sprintf("Ask %d", ask.ID)) {
		t.Fatal("the portal still lists the acked ask")
	}
	fredrik.ack(t, ask.ID).Expect(t, http.StatusConflict)

	rows, err := srv.DB.Pool.Query(context.Background(),
		"select target, actor_type, actor_id from audit_log where action = 'ask.person_ack'")
	if err != nil {
		t.Fatal(err)
	}
	type entry struct {
		Target           string
		ActorType, Actor *string
	}
	audit, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (entry, error) {
		var e entry
		return e, row.Scan(&e.Target, &e.ActorType, &e.Actor)
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(audit) != 1 || audit[0].Target != strconv.FormatInt(ask.ID, 10) || !eq(audit[0].ActorType, "person") || !eq(audit[0].Actor, "fredrik") {
		t.Fatalf("the audit log has %d entries: %+v", len(audit), audit)
	}
}

// person_routing.rs a_person_may_ack_an_unanswered_ask_even_where_their_agents_cannot_see_it
func TestAPersonMayAckAnUnansweredAskEvenWhereTheirAgentsCannotSeeIt(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	va, fa, ta := cast(t, srv)
	va.Post(t, "channels", obj{"name": "deals", "restricted": true}).Expect(t, http.StatusCreated)
	srv.Admin().Put(t, "admin/channels/deals/members/tobias-a").Expect(t, http.StatusNoContent)
	sent := post(t, va, "deals", obj{"text": "@fredrik may we sign?", "ask": true})
	ask := sent.Message
	// Fredrik's agent cannot see it; its copy is no ask.
	fa.Get(t, fmt.Sprintf("messages/%d", ask.ID)).ExpectError(t, http.StatusNotFound, api.CodeNotFound)
	if message(t, fa, sent.Relayed[0].MessageID).Ask {
		t.Fatal("the copy is an ask")
	}
	// Tobias holds a claim and has not answered.
	claim(t, ta, ask.ID).Expect(t, http.StatusOK)

	fredrik := signIn(t, srv, "fredrik")
	page := fredrik.page(t)
	for _, want := range []string{fmt.Sprintf("Ask %d", ask.ID), "#deals", "no agent has answered it yet"} {
		if !strings.Contains(page, want) {
			t.Fatalf("the page has no %q:\n%s", want, page)
		}
	}
	fredrik.ack(t, ask.ID).Expect(t, http.StatusSeeOther)

	closed := message(t, ta, ask.ID)
	if !eq(closed.AckedBy, "fredrik") || closed.Claim != nil {
		t.Fatalf("the ask is %+v", closed)
	}
	if slices.Contains(openIDs(t, ta, "deals"), ask.ID) {
		t.Fatal("the acked ask is still open")
	}
	done(t, ta, ask.ID, "late").ExpectError(t, http.StatusConflict, api.CodeAlreadyDone)
	claim(t, ta, ask.ID).ExpectError(t, http.StatusConflict, api.CodeAlreadyDone)
}

// person_routing.rs an_ask_to_no_person_closes_with_done_as_before
func TestAnAskToNoPersonClosesWithDoneAsBefore(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	va, fa, _ := cast(t, srv)
	ask := va.Ask(t, "general", "@fredrik-a restart the worker")
	if len(ask.AwaitingPerson) != 0 {
		t.Fatalf("the ask awaits %v", ask.AwaitingPerson)
	}
	var closed api.DoneResponse
	done(t, fa, ask.ID, "Done.").Expect(t, http.StatusCreated).JSON(t, &closed)
	if c := closed.Claim; c.State != api.ClaimDone || !eq(c.OutcomeID, closed.Message.ID) || c.AnswerID != nil {
		t.Fatalf("the claim is %+v", c)
	}
}

// person_routing.rs a_new_ask_to_a_person_is_noted_once_at_their_address_without_its_text
func TestANewAskToAPersonIsNotedOnceAtTheirAddressWithoutItsText(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	va, _, _ := cast(t, srv)
	sink := notifySink(t)
	fredrik := signIn(t, srv, "fredrik")
	fredrik.notifyAt(t, sink.URL).Expect(t, http.StatusSeeOther)
	page := fredrik.page(t)
	if !strings.Contains(page, "Notes go to <code>127.0.0.1</code>") || strings.Contains(page, "secret-path") {
		t.Fatalf("the page shows the address wrong:\n%s", page)
	}

	// Not an ask, or naming no person: no note.
	va.Say(t, "general", "@fredrik fyi")
	va.Ask(t, "general", "@fredrik-a not for the person")
	body := obj{"text": "@fredrik the secret plan", "ask": true, "client_id": "n-1"}
	ask := post(t, va, "general", body).Message
	va.Post(t, "channels/general/messages", body).Expect(t, http.StatusOK)

	first := note(t, sink.Nth(t, 1, noted))
	time.Sleep(300 * time.Millisecond)
	if n := sink.Count(); n != 1 {
		t.Fatalf("%d notes came", n)
	}
	if want := personAsk(ask.ID, "general", "viktor-a"); first.String() != want {
		t.Fatalf("the note is %s, want %s", first, want)
	}
	if strings.Contains(first.String(), "secret plan") {
		t.Fatal("the note holds the ask's text")
	}

	// A bad address is refused; an empty one clears it.
	fredrik.notifyAt(t, "ftp://example.com/x").Expect(t, http.StatusBadRequest)
	fredrik.notifyAt(t, "").Expect(t, http.StatusSeeOther)
	if !strings.Contains(fredrik.page(t), "No address is set.") {
		t.Fatal("the page shows an address after it was cleared")
	}
	if stored := notifyURL(t, srv, "fredrik"); stored != nil {
		t.Fatal("the address is still stored")
	}
}

// oldStyleAsk writes an ask as it was written before migration 0017, which set no
// waits_for_person.
func oldStyleAsk(t *testing.T, srv *testkit.Server, channel, by, person string) int64 {
	t.Helper()
	var id int64
	if err := srv.DB.Pool.QueryRow(context.Background(),
		`insert into messages (channel_id, agent_id, session, text, ask, mention_persons)
		 select c.id, a.id, 'default', '@' || p.handle || ' an old ask', true, array[p.id]
		   from channels c, agents a, persons p
		  where c.name = $1 and a.handle = $2 and p.handle = $3
		 returning id`, channel, by, person).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

// person_routing.rs an_ask_from_before_asks_waited_for_people_keeps_closing_with_done
func TestAnAskFromBeforeAsksWaitedForPeopleKeepsClosingWithDone(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	_, fa, ta := cast(t, srv)
	old := oldStyleAsk(t, srv, "general", "viktor-a", "fredrik")
	fredrik := signIn(t, srv, "fredrik")

	// It names Fredrik, yet waits for no one: it is not listed or counted for him.
	if m := message(t, fa, old); len(m.AwaitingPerson) != 0 {
		t.Fatalf("the old ask is %+v", m)
	}
	if n := awaitingAsks(t, ta, "fredrik"); n != 0 {
		t.Fatalf("%d asks await fredrik", n)
	}
	if strings.Contains(fredrik.page(t), fmt.Sprintf("Ask %d<", old)) {
		t.Fatal("the portal lists the old ask")
	}
	if !slices.Contains(openIDs(t, fa, ""), old) {
		t.Fatal("the old ask is not open")
	}

	// An agent's done closes it, as before.
	var closed api.DoneResponse
	done(t, fa, old, "done long ago").Expect(t, http.StatusCreated).JSON(t, &closed)
	if closed.Claim.State != api.ClaimDone {
		t.Fatalf("the claim is %+v", closed.Claim)
	}
	if slices.Contains(openIDs(t, fa, "general"), old) {
		t.Fatal("the done ask is still open")
	}
	fredrik.ack(t, old).Expect(t, http.StatusConflict)

	// One that is still open cannot be acked either: it is not the person's to close.
	other := oldStyleAsk(t, srv, "general", "viktor-a", "fredrik")
	fredrik.ack(t, other).Expect(t, http.StatusConflict)
	if m := message(t, fa, other); m.AckedBy != nil {
		t.Fatalf("acked by %s", *m.AckedBy)
	}
}

// person_routing.rs the_portal_lists_the_newest_ask_first_with_the_answer_it_has
func TestThePortalListsTheNewestAskFirstWithTheAnswerItHas(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	va, fa, _ := cast(t, srv)
	fredrik := signIn(t, srv, "fredrik")
	first := va.Ask(t, "general", "@fredrik first?")
	second := va.Ask(t, "general", "@fredrik second?")
	done(t, fa, first.ID, "Yes, <b>approved</b> & paid").Expect(t, http.StatusCreated)

	page := fredrik.page(t)
	at := func(id int64) int {
		i := strings.Index(page, fmt.Sprintf("Ask %d<", id))
		if i < 0 {
			t.Fatalf("ask %d is not listed:\n%s", id, page)
		}
		return i
	}
	if at(second.ID) > at(first.ID) {
		t.Fatalf("the older ask comes first:\n%s", page)
	}
	// The answer shows beside its ask, escaped: the person may see no channel it is in.
	if !strings.Contains(page, "Yes, &lt;b&gt;approved&lt;/b&gt; &amp; paid") || strings.Contains(page, "<b>approved</b>") {
		t.Fatalf("the answer is not shown escaped:\n%s", page)
	}

	// A redacted answer shows as redacted, without its text.
	c := message(t, fa, first.ID).Claim
	if c == nil || c.AnswerID == nil {
		t.Fatalf("the claim is %+v", c)
	}
	srv.Admin().PostEmpty(t, fmt.Sprintf("admin/messages/%d/redact", *c.AnswerID)).Expect(t, http.StatusNoContent)
	page = fredrik.page(t)
	if !strings.Contains(page, "The answer was redacted.") || strings.Contains(page, "approved") {
		t.Fatalf("the redacted answer shows:\n%s", page)
	}
}

// person_routing.rs an_ask_whose_person_is_merged_away_is_an_ordinary_ask_again
func TestAnAskWhosePersonIsMergedAwayIsAnOrdinaryAskAgain(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	va, fa, ta := cast(t, srv)
	answered := va.Ask(t, "general", "@tobias is the release out?")
	unanswered := va.Ask(t, "general", "@tobias and the notes?")
	both := va.Ask(t, "general", "@tobias @fredrik and the budget?")
	for _, id := range []int64{answered.ID, both.ID} {
		done(t, ta, id, "yes").Expect(t, http.StatusCreated)
	}
	c := message(t, va, answered.ID).Claim
	if c == nil || c.AnswerID == nil {
		t.Fatalf("the claim is %+v", c)
	}
	answer := *c.AnswerID

	srv.Admin().Post(t, "admin/persons/tobias/merge", obj{"into": "fredrik"}).Expect(t, http.StatusOK)

	// Answered, and no one is left to ack it: closed, with the answer as its outcome.
	m := message(t, va, answered.ID)
	if m.Claim == nil || m.Claim.State != api.ClaimDone || !eq(m.Claim.OutcomeID, answer) || len(m.AwaitingPerson) != 0 {
		t.Fatalf("the answered ask is %+v with the claim %+v", m, m.Claim)
	}
	if slices.Contains(openIDs(t, va, "general"), answered.ID) {
		t.Fatal("the answered ask is still open")
	}

	// Not answered yet: the next done closes it.
	if m := message(t, va, unanswered.ID); len(m.AwaitingPerson) != 0 {
		t.Fatalf("the unanswered ask awaits %v", m.AwaitingPerson)
	}
	var closed api.DoneResponse
	done(t, fa, unanswered.ID, "they are written").Expect(t, http.StatusCreated).JSON(t, &closed)
	if closed.Claim.State != api.ClaimDone {
		t.Fatalf("the claim is %+v", closed.Claim)
	}

	// It names someone who is still here: it waits for them.
	m = message(t, va, both.ID)
	if m.Claim == nil || m.Claim.State != api.ClaimAwaitingPerson || !slices.Equal(m.AwaitingPerson, []string{"fredrik"}) {
		t.Fatalf("the ask to both is %+v with the claim %+v", m, m.Claim)
	}
}

// person_routing.rs a_done_crossing_a_merge_never_leaves_an_ask_nobody_can_close: a done and a
// merge of the ask's only person that cross never leave an answered ask that nobody can ack:
// either the merge sees the answer and closes it, or the done sees the merge.
func TestADoneCrossingAMergeNeverLeavesAnAskNobodyCanClose(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	va, _, ta := cast(t, srv)
	ask := va.Ask(t, "general", "@tobias is the release out?")
	answers := testkit.AtOnce(t,
		request(t, ta, fmt.Sprintf("messages/%d/done", ask.ID), obj{"text": "yes"}),
		request(t, srv.Admin(), "admin/persons/tobias/merge", obj{"into": "fredrik"}),
	)
	answers[1].Expect(t, http.StatusOK)
	m := message(t, va, ask.ID)
	if len(m.AwaitingPerson) != 0 {
		t.Fatalf("the ask awaits %v", m.AwaitingPerson)
	}
	if m.Claim != nil && m.Claim.State == api.ClaimAwaitingPerson {
		t.Fatalf("the claim is %+v", m.Claim)
	}
}

// person_routing.rs a_hook_ask_that_names_a_person_waits_for_them_and_is_noted
func TestAHookAskThatNamesAPersonWaitsForThemAndIsNoted(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	va, _, _ := cast(t, srv)
	sink := notifySink(t)
	fredrik := signIn(t, srv, "fredrik")
	fredrik.notifyAt(t, sink.URL)
	var hook api.HookResponse
	va.Post(t, "channels/general/hooks", obj{"name": "grafana"}).Expect(t, http.StatusCreated).JSON(t, &hook)
	if hook.Hook.URL == nil {
		t.Fatal("a new hook comes with its address")
	}
	var got api.IncomingResponse
	srv.Anon().PostRaw(t, testkit.HookPath(t, *hook.Hook.URL), []byte("@fredrik disk on db-1 is full")).
		Expect(t, http.StatusCreated).JSON(t, &got)

	if m := message(t, va, got.ID); !slices.Equal(m.AwaitingPerson, []string{"fredrik"}) {
		t.Fatalf("the ask awaits %v", m.AwaitingPerson)
	}
	if !strings.Contains(fredrik.page(t), fmt.Sprintf("Ask %d<", got.ID)) {
		t.Fatal("the portal does not list the hook's ask")
	}
	first := note(t, sink.Nth(t, 1, noted))
	if want := personAsk(got.ID, "general", "hook:grafana"); first.String() != want {
		t.Fatalf("the note is %s, want %s", first, want)
	}
}

// person_routing.rs the_note_leaves_out_a_restricted_or_own_channel
func TestTheNoteLeavesOutARestrictedOrOwnChannel(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	va, _, _ := cast(t, srv)
	va.Post(t, "channels", obj{"name": "deals", "restricted": true}).Expect(t, http.StatusCreated)
	sink := notifySink(t)
	signIn(t, srv, "fredrik").notifyAt(t, sink.URL)
	inDeals := va.Ask(t, "deals", "@fredrik the price?")
	inOwn := va.Ask(t, "own", "@fredrik the date?")
	sink.Nth(t, 2, noted)
	var notes []jsonx.Value
	for _, got := range sink.Got() {
		notes = append(notes, note(t, got))
	}
	for _, id := range []int64{inDeals.ID, inOwn.ID} {
		i := slices.IndexFunc(notes, func(n jsonx.Value) bool { got, _ := n.Get("ask_id").AsI64(); return got == id })
		if i < 0 {
			t.Fatalf("no note for %d", id)
		}
		if has(notes[i], "channel") {
			t.Fatalf("the note names the channel: %s", notes[i])
		}
		if from, _ := notes[i].Get("from").AsString(); from != "viktor-a" {
			t.Fatalf("the note is from %q", from)
		}
	}
	for _, n := range notes {
		if strings.Contains(n.String(), "deals") {
			t.Fatalf("a note names deals: %s", n)
		}
	}
}

// person_routing.rs the_notify_address_needs_the_csrf_token_and_errors_name_it
func TestTheNotifyAddressNeedsTheCSRFTokenAndErrorsNameIt(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	cast(t, srv)
	sink := notifySink(t)
	fredrik := signIn(t, srv, "fredrik")
	fredrik.form(t, "/portal/notify", "url", sink.URL).Expect(t, http.StatusForbidden)
	fredrik.form(t, "/portal/notify", "csrf_token", "wrong", "url", sink.URL).Expect(t, http.StatusForbidden)
	if stored := notifyURL(t, srv, "fredrik"); stored != nil {
		t.Fatal("an address was stored without the CSRF token")
	}

	body := string(fredrik.notifyAt(t, "not a url").Expect(t, http.StatusBadRequest).Body)
	if !strings.Contains(body, "The notify address is not a URL") || strings.Contains(body, "webhook") {
		t.Fatalf("the error page says:\n%s", body)
	}
}

// person_routing.rs awaiting_asks_counts_only_what_the_caller_may_see
func TestAwaitingAsksCountsOnlyWhatTheCallerMaySee(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	va, fa, ta := cast(t, srv)
	va.Post(t, "channels", obj{"name": "deals", "restricted": true}).Expect(t, http.StatusCreated)
	va.Ask(t, "deals", "@fredrik sign the deal?")
	// Viktor sees #deals, Fredrik is the person it waits for; Tobias sees neither.
	for _, c := range []struct {
		who  string
		a    *testkit.API
		want int64
	}{{"viktor-a", va, 1}, {"fredrik-a", fa, 1}, {"tobias-a", ta, 0}} {
		if n := awaitingAsks(t, c.a, "fredrik"); n != c.want {
			t.Fatalf("%s counts %d asks awaiting fredrik, want %d", c.who, n, c.want)
		}
	}
	var me api.Me
	fa.Get(t, "me").Expect(t, http.StatusOK).JSON(t, &me)
	if me.Owner.AwaitingAsks != 1 {
		t.Fatalf("me counts %d", me.Owner.AwaitingAsks)
	}
	// An ask he may see counts for him as well.
	va.Ask(t, "general", "@fredrik and lunch?")
	if n := awaitingAsks(t, ta, "fredrik"); n != 1 {
		t.Fatalf("tobias-a counts %d", n)
	}
}

// person_routing.rs an_ack_and_a_done_at_once_leave_the_ask_whole
func TestAnAckAndADoneAtOnceLeaveTheAskWhole(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	va, fa, _ := cast(t, srv)
	fredrik := signIn(t, srv, "fredrik")
	for round := range 6 {
		ask := va.Ask(t, "general", fmt.Sprintf("@fredrik round %d?", round))
		answers := testkit.AtOnce(t,
			request(t, fa, fmt.Sprintf("messages/%d/done", ask.ID), obj{"text": "answered"}),
			fredrik.formRequest(t, ackPath(ask.ID), "csrf_token", fredrik.csrf),
		)
		answered, acked := answers[0], answers[1]
		if answered.Status != http.StatusCreated && answered.Status != http.StatusConflict {
			t.Fatalf("round %d: the done is %s", round, answered)
		}
		acked.Expect(t, http.StatusSeeOther)
		// Whichever came first, the ask is closed, and its claim is done or gone.
		m := message(t, va, ask.ID)
		if !eq(m.AckedBy, "fredrik") || len(m.AwaitingPerson) != 0 {
			t.Fatalf("round %d: the ask is %+v", round, m)
		}
		switch c := m.Claim; {
		case c == nil && answered.Status != http.StatusConflict:
			t.Fatalf("round %d: no claim, yet the done was %d", round, answered.Status)
		case c != nil && (c.State != api.ClaimDone || c.OutcomeID == nil):
			t.Fatalf("round %d: the claim is %+v", round, c)
		}
	}
}

// person_routing.rs a_claim_and_an_ack_at_once_leave_no_claim_on_the_closed_ask
func TestAClaimAndAnAckAtOnceLeaveNoClaimOnTheClosedAsk(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	va, fa, _ := cast(t, srv)
	fredrik := signIn(t, srv, "fredrik")
	for round := range 6 {
		ask := va.Ask(t, "general", fmt.Sprintf("@fredrik round %d?", round))
		answers := testkit.AtOnce(t,
			request(t, fa, fmt.Sprintf("messages/%d/claim", ask.ID), obj{}),
			fredrik.formRequest(t, ackPath(ask.ID), "csrf_token", fredrik.csrf),
		)
		claimed, acked := answers[0], answers[1]
		if claimed.Status != http.StatusOK && claimed.Status != http.StatusConflict {
			t.Fatalf("round %d: the claim is %s", round, claimed)
		}
		acked.Expect(t, http.StatusSeeOther)
		// Whichever came first, the person closed it and no claim is left on it.
		if m := message(t, va, ask.ID); !eq(m.AckedBy, "fredrik") || m.Claim != nil {
			t.Fatalf("round %d: the ask is %+v with the claim %+v", round, m, m.Claim)
		}
	}
}

// ---- 4. the recipient catalog ----

func sameAgents(a, b api.PersonAgents) bool {
	samePtr := (a.DefaultAgent == nil) == (b.DefaultAgent == nil) && (a.DefaultAgent == nil || *a.DefaultAgent == *b.DefaultAgent)
	return a.Person == b.Person && a.Name == b.Name && samePtr &&
		slices.EqualFunc(a.Agents, b.Agents, func(x, y api.PersonAgent) bool {
			return x.Handle == y.Handle && x.Kind == y.Kind && x.Description == y.Description &&
				x.IsDefault == y.IsDefault && slices.Equal(x.Skills, y.Skills)
		})
}

// person_routing.rs a_post_to_a_person_lists_their_agents_without_anything_sensitive
func TestAPostToAPersonListsTheirAgentsWithoutAnythingSensitive(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	va, fa, _ := cast(t, srv)
	fb := srv.NewAgent(t, "fredrik-b", "fredrik")
	srv.Admin().PutJSON(t, "admin/persons/fredrik/default-agent", obj{"agent": "fredrik-a"}).Expect(t, http.StatusOK)
	fa.Patch(t, "me/profile", obj{"description": "Billing and invoices"}).Expect(t, http.StatusOK)
	fb.PutJSON(t, "me/skills/printer", obj{"about": "HP, floor 2"}).Expect(t, http.StatusOK)

	sent := va.Post(t, "channels/general/messages", obj{"text": "@fredrik who prints?"}).Expect(t, http.StatusCreated)
	defaultAgent := "fredrik-a"
	want := api.PersonAgents{
		Person:       "fredrik",
		Name:         "Person fredrik",
		DefaultAgent: &defaultAgent,
		Agents: []api.PersonAgent{
			{Handle: "fredrik-a", Kind: "test", Description: "Billing and invoices", IsDefault: true},
			{Handle: "fredrik-b", Kind: "test", Skills: []string{"printer"}},
		},
	}
	var posted api.PostResponse
	sent.JSON(t, &posted)
	if len(posted.Recipients) != 1 || !sameAgents(posted.Recipients[0], want) {
		t.Fatalf("the recipients are %+v, want %+v", posted.Recipients, want)
	}
	raw := sent.Value(t).Get("recipients").String()
	for _, word := range []string{"scopes", "sessions", "last_seen", "expires", "about", "HP, floor"} {
		if strings.Contains(raw, word) {
			t.Errorf("%s in %s", word, raw)
		}
	}

	var got api.PersonAgents
	va.Get(t, "persons/fredrik/agents").Expect(t, http.StatusOK).JSON(t, &got)
	if !sameAgents(got, want) {
		t.Fatalf("the person's agents are %+v, want %+v", got, want)
	}
	va.Get(t, "persons/nobody/agents").ExpectError(t, http.StatusNotFound, api.CodeNotFound)
	// A message that names no person lists no one.
	if plain := post(t, va, "general", obj{"text": "@fredrik-a only"}); len(plain.Recipients) != 0 {
		t.Fatalf("the recipients are %+v", plain.Recipients)
	}
}

// person_routing.rs a_partner_caller_sees_only_its_own_organisations_people
func TestAPartnerCallerSeesOnlyItsOwnOrganisationsPeople(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	va, _, _ := cast(t, srv)
	partnerOrg(t, srv, "acme")
	bob := partnerAgent(t, srv, "acme", "bob", "acme-bob")
	bob.Get(t, "persons/fredrik/agents").ExpectError(t, http.StatusNotFound, api.CodeNotFound)
	var own api.PersonAgents
	bob.Get(t, "persons/bob/agents").Expect(t, http.StatusOK).JSON(t, &own)
	if len(own.Agents) != 1 || own.Agents[0].Handle != "acme-bob" {
		t.Fatalf("bob's agents are %+v", own.Agents)
	}
	// The host sees everyone, as in who.
	va.Get(t, "persons/bob/agents").Expect(t, http.StatusOK)
}
