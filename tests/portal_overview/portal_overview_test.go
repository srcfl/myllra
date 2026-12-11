// Package portaloverview holds the tests of the portal's read-only pages over the traffic
// (SPEC.md, "The portal's overview"), end to end: a person sees the channels, messages, numbers
// and audit entries their live agents may read, and nothing of the rest, and reading changes
// nothing.
package portaloverview

import (
	"bytes"
	"context"
	"fmt"
	"math/rand/v2"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/server"
	"github.com/srcfl/myllra/internal/testkit"
	"github.com/srcfl/myllra/internal/tokens"
)

func TestMain(m *testing.M) { testkit.Main(m) }

// pages are the read-only pages, and a channel's page.
var pages = []string{"/portal/overview", "/portal/channels", "/portal/channels/general", "/portal/activity",
	"/portal/ledger", "/portal/ledger?verify=1"}

// start is a server that keeps files, so an upload can write an audit entry about a channel.
func start(t *testing.T) *testkit.Server {
	t.Helper()
	t.Parallel()
	key := strings.Repeat("portal-overview-", 2)
	return testkit.Start(t, func(c *server.Config) { c.EncryptionKey = &key })
}

// browser is a person signed in to /portal.
type browser struct {
	srv    *testkit.Server
	cookie string
}

// signIn signs person in to /portal straight through the database.
func signIn(t *testing.T, srv *testkit.Server, person string) browser {
	t.Helper()
	token := fmt.Sprintf("test-session-%s-%d", person, rand.Uint64())
	hash := tokens.Hash(token)
	if _, err := srv.DB.Pool.Exec(context.Background(),
		`insert into web_sessions (token_hash, person_id, csrf_token, expires_at)
		 select $1, id, 'csrf', now() + interval '1 hour' from persons where handle = $2`, hash[:], person); err != nil {
		t.Fatal(err)
	}
	return browser{srv: srv, cookie: "myllra_session=" + token}
}

func (b browser) do(t *testing.T, path string) testkit.Resp {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, b.srv.URL+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	if b.cookie != "" {
		req.Header.Set("Cookie", b.cookie)
	}
	return b.srv.Anon().NoRedirects().Do(t, req)
}

// get is a page that answers 200, as HTML with the portal's policy.
func (b browser) get(t *testing.T, path string) string {
	t.Helper()
	r := b.do(t, path).Expect(t, http.StatusOK)
	if ct := r.Header.Get("Content-Type"); ct != "text/html; charset=utf-8" {
		t.Fatalf("%s: Content-Type %q", path, ct)
	}
	if csp := r.Header.Get("Content-Security-Policy"); !strings.HasPrefix(csp, "default-src 'none';") {
		t.Fatalf("%s: CSP %q", path, csp)
	}
	return string(r.Body)
}

func has(t *testing.T, what, body string, wants ...string) {
	t.Helper()
	for _, want := range wants {
		if !strings.Contains(body, want) {
			t.Errorf("%s lacks %q", what, want)
		}
	}
}

func lacks(t *testing.T, what, body string, unwanted ...string) {
	t.Helper()
	for _, u := range unwanted {
		if strings.Contains(body, u) {
			t.Errorf("%s has %q", what, u)
		}
	}
}

// team is a server with alice and bob, #general that both read, alice's own channel, #ops that
// only bob's agent is a member of, a partner channel bob's agent is a member of, carol whose
// only agent was removed, and dana of the partner organisation, whose agent is a member of the
// partner channel.
type team struct {
	srv        *testkit.Server
	alice, bob *testkit.API
	guest      *testkit.API
}

func newTeam(t *testing.T) team {
	t.Helper()
	srv := start(t)
	tm := team{srv: srv}
	tm.alice = srv.PersonWithAgent(t, "alice", "alice-claude")
	tm.bob = srv.PersonWithAgent(t, "bob", "bob-claude")
	srv.PersonWithAgent(t, "carol", "carol-claude")
	srv.Admin().Delete(t, "admin/agents/carol-claude").Expect(t, http.StatusNoContent)

	tm.alice.CreateChannel(t, "general")
	tm.bob.Post(t, "channels", map[string]any{"name": "ops", "restricted": true, "topic": "x"}).Expect(t, http.StatusCreated)
	srv.Admin().Post(t, "admin/partners", map[string]any{"org": "acme", "name": "Acme", "owner": "bob"}).Expect(t, http.StatusCreated)
	srv.Admin().Post(t, "admin/persons", map[string]any{"handle": "dana", "name": "Partner dana", "partner_org": "acme"}).
		Expect(t, http.StatusCreated)
	in30 := time.Now().UTC().Add(30 * 24 * time.Hour).Format(time.RFC3339)
	srv.Admin().Post(t, "admin/agents", map[string]any{"handle": "acme-agent", "owner": "dana", "expires_at": in30}).
		Expect(t, http.StatusCreated)
	var key api.KeyResponse
	srv.Admin().Post(t, "admin/agents/acme-agent/keys", map[string]any{"expires_at": in30}).Expect(t, http.StatusCreated).JSON(t, &key)
	tm.guest = srv.Agent(*key.Secret)
	for _, agent := range []string{"acme-agent", "bob-claude"} {
		srv.Admin().Put(t, "admin/channels/partner:acme/members/"+agent).Expect(t, http.StatusNoContent)
	}
	tm.alice.Say(t, "general", "Hello from general.")
	tm.alice.Say(t, "own", "Alice's private note.")
	tm.bob.Say(t, "ops", "Ops only talk.")
	tm.guest.Say(t, "partner:acme", "A word from the partner.")
	return tm
}

// The pages need a person signed in; without one they are the sign-in page, as /portal is, and
// show nothing of the traffic.
func TestThePagesNeedASession(t *testing.T) {
	tm := newTeam(t)
	anon := browser{srv: tm.srv}
	login := anon.get(t, "/portal")
	for _, path := range pages {
		body := anon.get(t, path)
		if body != login {
			t.Errorf("%s without a session is not the sign-in page:\n%s", path, body)
		}
		lacks(t, path, body, "Hello from general", "general")
	}
}

// Each person sees the channels a live agent of theirs may read: every team channel, a
// restricted one only through a member agent, their own channel, and a partner channel they are a
// member of. Another person's own channel is not there at all, and its page is 404 as for one
// that does not exist. A removed agent grants nothing, and a partner organisation's person sees
// nothing.
func TestAPersonSeesWhatTheirAgentsMayRead(t *testing.T) {
	tm := newTeam(t)
	alice, bob := signIn(t, tm.srv, "alice"), signIn(t, tm.srv, "bob")

	page := alice.get(t, "/portal/channels")
	has(t, "alice's channels", page, `<a href="/portal/channels/general">#general</a>`, `<a href="/portal/channels/own-alice">#own-alice</a>`)
	lacks(t, "alice's channels", page, "#ops", "own-bob", "partner:acme")
	page = bob.get(t, "/portal/channels")
	has(t, "bob's channels", page, "#general", "#own-bob", `<a href="/portal/channels/ops">#ops</a>`, "team, restricted",
		`<a href="/portal/channels/partner:acme">#partner:acme</a>`, "partner (acme), restricted")
	lacks(t, "bob's channels", page, "own-alice")

	page = bob.get(t, "/portal/activity")
	has(t, "bob's activity", page, "Hello from general.", "Ops only talk.", "A word from the partner.", "untrusted_external")
	lacks(t, "bob's activity", page, "private note", "own-alice")
	page = alice.get(t, "/portal/activity")
	has(t, "alice's activity", page, "Hello from general.", "Alice&#39;s private note.")
	lacks(t, "alice's activity", page, "Ops only talk", "partner")

	page = bob.get(t, "/portal/overview")
	has(t, "bob's overview", page, "#general", "#ops", "<dd>3</dd>", "alice-claude (alice)", "acme-agent (dana, partner acme)")
	lacks(t, "bob's overview", page, "own-alice")
	page = alice.get(t, "/portal/overview")
	has(t, "alice's overview", page, "#own-alice", "<dd>2</dd>")
	lacks(t, "alice's overview", page, "#ops", "own-bob", "bob-claude (bob)")

	page = bob.get(t, "/portal/channels/ops")
	has(t, "#ops", page, "<h1>#ops</h1>", "Ops only talk.")
	lacks(t, "#ops", page, "Hello from general")

	// What is not theirs to see answers as what does not exist.
	for _, c := range []struct {
		b       browser
		channel string
	}{{bob, "own-alice"}, {alice, "ops"}, {alice, "partner:acme"}, {bob, "nope"}} {
		r := c.b.do(t, "/portal/channels/"+c.channel).ExpectError(t, http.StatusNotFound, api.CodeNotFound)
		if want := fmt.Sprintf(`No channel named \"%s\" that your agents can read.`, c.channel); !strings.Contains(string(r.Body), want) {
			t.Errorf("%s: %s", c.channel, r)
		}
		lacks(t, c.channel, string(r.Body), "private", "Ops only")
	}

	// A removed agent grants nothing; a partner organisation's person sees nothing, though their
	// agent reads the partner channel.
	for _, who := range []string{"carol", "dana"} {
		b := signIn(t, tm.srv, who)
		for _, path := range []string{"/portal/overview", "/portal/channels", "/portal/activity", "/portal/ledger", "/portal/ledger?verify=1"} {
			body := b.get(t, path)
			has(t, who+" "+path, body, "No live agent of yours can read a channel, so there is nothing to show here.")
			lacks(t, who+" "+path, body, "#general", "Hello from general", "partner", "alice-claude", "chain")
		}
		for _, channel := range []string{"general", "partner:acme", "own-" + who} {
			b.do(t, "/portal/channels/"+channel).ExpectError(t, http.StatusNotFound, api.CodeNotFound)
		}
	}
}

// The charts count only what the person's agents may read. Another person's own channel, a
// restricted channel and a partner channel they are not in add nothing to any day, ask, author,
// hour or channel of theirs, however busy; a removed agent and a partner organisation's person get
// no chart at all.
func TestTheChartsCountOnlyWhatOneMayRead(t *testing.T) {
	tm := newTeam(t)
	for i := range 5 {
		tm.bob.Say(t, "own", fmt.Sprintf("Bob's own %d.", i))
	}
	ask := tm.bob.Ask(t, "own", "Bob asks himself.")
	tm.bob.Post(t, fmt.Sprintf("messages/%d/claim", ask.ID), map[string]any{}).Expect(t, http.StatusOK)
	tm.bob.Post(t, fmt.Sprintf("messages/%d/done", ask.ID), map[string]any{"text": "Done."}).Expect(t, http.StatusCreated)
	tm.bob.Say(t, "ops", "More ops.")
	tm.bob.Say(t, "ops", "Still ops.")
	alice, bob := signIn(t, tm.srv, "alice"), signIn(t, tm.srv, "bob")

	// alice reads #general and her own channel: one message in each, both hers.
	page := alice.get(t, "/portal/overview")
	has(t, "alice's charts", page,
		`: 2 in all; the most, 2 messages, on `,
		`over the last 28 days: 2 in all; the busiest hour, `,
		`: the most, 1 author, on `,
		`aria-label="Asks per day, asked and done, `, `: none."`,
		`aria-label="#general, messages a day from `, `aria-label="#own-alice, messages a day from `)
	lacks(t, "alice's charts", page, "own-bob", "#ops", "partner", ": 3 in all", ": 12 in all")
	if n := strings.Count(page, `<svg class="viz-svg"`); n != 4 {
		t.Errorf("alice's overview has %d charts", n)
	}
	page = alice.get(t, "/portal/channels")
	has(t, "alice's channels", page, `aria-label="#general, messages a day from `, `aria-label="#own-alice, messages a day from `)
	lacks(t, "alice's channels", page, "own-bob", "#ops")

	// bob reads #general, #ops, his own channel and the partner channel.
	page = bob.get(t, "/portal/overview")
	has(t, "bob's charts", page, `: 12 in all; the most, 12 messages, on `, `over the last 28 days: 12 in all;`,
		`: 1 asked and 1 done in all;`, `: the most, 3 authors, on `, `aria-label="#own-bob, messages a day from `,
		`aria-label="#partner:acme, messages a day from `)
	lacks(t, "bob's charts", page, "own-alice")

	for _, who := range []string{"carol", "dana"} {
		for _, path := range []string{"/portal/overview", "/portal/channels"} {
			lacks(t, who+" "+path, signIn(t, tm.srv, who).get(t, path), `<svg class="viz-svg"`, `<svg class="spark"`, "messages a day")
		}
	}
}

// A page holds 100 messages, newest first, and links to the older ones with before; the text is
// escaped and keeps its lines; an ask says where it stands and links its outcome.
func TestMessagesPageAndAreEscaped(t *testing.T) {
	tm := newTeam(t)
	alice := signIn(t, tm.srv, "alice")
	first := tm.alice.Say(t, "general", "The first of many.")
	var last api.Message
	for i := range 104 {
		last = tm.alice.Say(t, "general", fmt.Sprintf("Message %d.", i))
	}
	script := tm.alice.Say(t, "general", "<script>alert(1)</script>\nline two & \"three\"")
	ask := tm.bob.Ask(t, "general", "Who takes this?")
	tm.bob.Post(t, "channels/general/messages", map[string]any{"text": "A reply.", "reply_to": script.ID}).Expect(t, http.StatusCreated)
	tm.alice.Post(t, fmt.Sprintf("messages/%d/claim", ask.ID), map[string]any{}).Expect(t, http.StatusOK)
	var done api.DoneResponse
	tm.alice.Post(t, fmt.Sprintf("messages/%d/done", ask.ID), map[string]any{"text": "Taken and done."}).
		Expect(t, http.StatusCreated).JSON(t, &done)
	outcome := done.Message.ID

	for _, path := range []string{"/portal/channels/general", "/portal/activity"} {
		page := alice.get(t, path)
		has(t, path, page,
			"&lt;script&gt;alert(1)&lt;/script&gt;\nline two &amp; &quot;three&quot;",
			fmt.Sprintf(`id="m%d"`, last.ID),
			fmt.Sprintf(`reply to <a href="/portal/channels/general?before=%d#m%d">#%d</a>`, script.ID+1, script.ID, script.ID),
			fmt.Sprintf(`done by alice-claude (alice): <a href="/portal/channels/general?before=%d#m%d">#%d</a>`, outcome+1, outcome, outcome),
			"bob-claude (bob)", "session default")
		lacks(t, path, page, "<script", "The first of many.")
		older := regexp.MustCompile(`<a class="btn" href="([^"]+)">Older</a>`).FindStringSubmatch(page)
		if older == nil {
			t.Fatalf("%s links to no older page", path)
		}
		if strings.Count(page, `<article class="msg"`) != 100 {
			t.Errorf("%s shows %d messages", path, strings.Count(page, `<article class="msg"`))
		}
		next := alice.get(t, strings.ReplaceAll(older[1], "&amp;", "&"))
		has(t, path+" older", next, "The first of many.", `>Newest</a>`, fmt.Sprintf(`id="m%d"`, first.ID))
		lacks(t, path+" older", next, "Taken and done.")
	}
	// The activity page names each message's channel; a channel's page does not need to.
	has(t, "activity", alice.get(t, "/portal/activity"), `<a href="/portal/channels/general">#general</a>`)

	for _, bad := range []string{"0", "-1", "x", "1.5"} {
		alice.do(t, "/portal/activity?before="+url.QueryEscape(bad)).ExpectError(t, http.StatusBadRequest, api.CodeInvalid)
		alice.do(t, "/portal/channels/general?before="+url.QueryEscape(bad)).ExpectError(t, http.StatusBadRequest, api.CodeInvalid)
		alice.do(t, "/portal/ledger?before="+url.QueryEscape(bad)).ExpectError(t, http.StatusBadRequest, api.CodeInvalid)
	}
}

// state is what reading could change, were it not read-only: cursors, sessions, claims, leases,
// when agents and keys were last seen and used, and the audit log.
func state(t *testing.T, srv *testkit.Server) string {
	t.Helper()
	var out bytes.Buffer
	for _, sql := range []string{
		"select coalesce(string_agg(concat_ws(',', agent_id, session, acked_id, last_seen_at), ';' order by agent_id, session), '') from cursors",
		"select coalesce(string_agg(concat_ws(',', id, last_seen_at, removed_at), ';' order by id), '') from agents",
		"select coalesce(string_agg(concat_ws(',', id, last_used_at), ';' order by id), '') from agent_keys",
		"select coalesce(string_agg(concat_ws(',', agent_id, session, last_seen_at), ';' order by agent_id, session), '') from client_sessions",
		"select coalesce(string_agg(concat_ws(',', message_id, agent_id, expires_at, done_at), ';' order by message_id), '') from claims",
		"select coalesce(string_agg(concat_ws(',', id, expires_at), ';' order by id), '') from leases",
		"select count(*)::text from audit_log",
		"select coalesce(string_agg(concat_ws(',', agent_id, session, since, updated_at, expires_at), ';' order by agent_id, session), '') from session_statuses",
		"select coalesce(string_agg(concat_ws(',', person_id, expires_at), ';' order by person_id), '') from web_sessions",
	} {
		var s string
		if err := srv.DB.Pool.QueryRow(context.Background(), sql).Scan(&s); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
		out.WriteString(s + "\n")
	}
	return out.String()
}

// Reading the pages moves no cursor, claim, lease or session, and no agent looks seen.
func TestReadingChangesNothing(t *testing.T) {
	tm := newTeam(t)
	tm.alice.Session("mac/x").StartCursor(t)
	tm.bob.StartCursor(t)
	ask := tm.alice.Ask(t, "general", "An open ask.")
	tm.bob.Post(t, fmt.Sprintf("messages/%d/claim", ask.ID), map[string]any{}).Expect(t, http.StatusOK)
	tm.bob.Post(t, "leases", map[string]any{"resource": "repo:myllra", "ttl_seconds": 600}).Expect(t, http.StatusCreated)
	tm.bob.PutJSON(t, "me/status", map[string]any{"text": "on the import"}).Expect(t, http.StatusOK)
	before := state(t, tm.srv)
	for _, person := range []string{"alice", "bob", "carol", "dana"} {
		b := signIn(t, tm.srv, person)
		before = state(t, tm.srv) // signing in wrote a session
		for _, path := range append(pages, "/portal/channels/own-"+person, fmt.Sprintf("/portal/activity?before=%d", ask.ID+1)) {
			b.do(t, path)
		}
		if after := state(t, tm.srv); after != before {
			t.Fatalf("reading as %s changed\n%s\ninto\n%s", person, before, after)
		}
	}
}

// The overview opens with what the host organisation's sessions say they are doing, the newest
// first, with their agents' leases, and then the other agents seen in the last day. A partner's
// and a removed agent's statuses show nowhere. The Agents page shows each of the person's own
// agents' sessions' statuses.
func TestTheOverviewSaysWhatTheTeamIsDoingNow(t *testing.T) {
	tm := newTeam(t)
	alice, bob := signIn(t, tm.srv, "alice"), signIn(t, tm.srv, "bob")
	page := alice.get(t, "/portal/overview")
	has(t, "alice's overview", page, "<h2>Now</h2>", "No session says what it is doing now.", "<code>bob-claude</code></td><td>@bob</td>")

	ftw := tm.bob.Session("mac/ftw")
	ftw.PutJSON(t, "me/status", map[string]any{"text": "in the FTW worktree on the <energy-plan> import"}).Expect(t, http.StatusOK)
	ftw.Post(t, "leases", map[string]any{"resource": "ftw:import/*", "note": "import & export"}).Expect(t, http.StatusCreated)
	tm.guest.PutJSON(t, "me/status", map[string]any{"text": "partner work"}).Expect(t, http.StatusOK)

	page = alice.get(t, "/portal/overview")
	has(t, "alice's overview", page,
		"<li><code>bob-claude</code> (bob) · <code>mac/ftw</code> · in the FTW worktree on the &lt;energy-plan&gt; import · for under a minute"+
			"<ul><li>lease on <code>ftw:import/*</code>: import &amp; export</li></ul></li>",
		"<code>alice-claude</code></td><td>@alice</td>")
	lacks(t, "alice's overview", page, "partner work", "<code>bob-claude</code></td><td>@bob</td>", "No session says")
	if strings.Index(page, "<h2>Now</h2>") > strings.Index(page, "<h2>Messages</h2>") {
		t.Error("the Now panel is not at the top")
	}
	has(t, "bob's agents", bob.get(t, "/portal"), "now in <code>mac/ftw</code>: in the FTW worktree on the &lt;energy-plan&gt; import")
	lacks(t, "alice's agents", alice.get(t, "/portal"), "now in <code>")

	tm.srv.Admin().Delete(t, "admin/agents/bob-claude").Expect(t, http.StatusNoContent)
	lacks(t, "alice's overview", alice.get(t, "/portal/overview"), "in the FTW worktree", "ftw:import")
}

// The ledger shows every entry, newest first; one about a channel the person may not read shows
// its time, actor and action, and "a channel you cannot see" for its target and detail: one
// that names the channel, and one that names a message in it.
func TestTheLedgerHidesWhatConcernsAChannelOneCannotSee(t *testing.T) {
	tm := newTeam(t)
	alice, bob := signIn(t, tm.srv, "alice"), signIn(t, tm.srv, "bob")
	upload := tm.alice.Request(t, http.MethodPost, "channels/own/files?name=alice-plan.txt", []byte("Plan."))
	tm.alice.Do(t, upload).Expect(t, http.StatusCreated)
	secret := tm.alice.Say(t, "own", "Redact me.")
	tm.srv.Admin().PostEmpty(t, fmt.Sprintf("admin/messages/%d/redact", secret.ID)).Expect(t, http.StatusNoContent)
	tm.bob.Patch(t, "channels/ops", map[string]any{"topic": "Ops topic words"}).Expect(t, http.StatusOK)
	shown := tm.alice.Say(t, "general", "Redact me too.")
	tm.srv.Admin().PostEmpty(t, fmt.Sprintf("admin/messages/%d/redact", shown.ID)).Expect(t, http.StatusNoContent)

	row := func(page, action string) []string {
		t.Helper()
		var rows []string
		for _, r := range strings.Split(page, "<tr") {
			if strings.Contains(r, "<code>"+action+"</code>") {
				rows = append(rows, r)
			}
		}
		return rows
	}
	hidden := `<td colspan="2">a channel you cannot see</td>`

	page := bob.get(t, "/portal/ledger")
	upl := row(page, "attachment.upload")
	if len(upl) != 1 || !strings.Contains(upl[0], hidden) || !strings.Contains(upl[0], "<code>alice-claude, session default</code>") ||
		!strings.Contains(upl[0], `class="hidden-entry"`) {
		t.Errorf("bob's attachment.upload: %q", upl)
	}
	redactions := row(page, "message.redact")
	if len(redactions) != 2 || !strings.Contains(redactions[1], hidden) || !strings.Contains(redactions[1], "<code>admin token</code>") ||
		!strings.Contains(redactions[0], "<td>"+strconv.FormatInt(shown.ID, 10)+"</td>") {
		t.Errorf("bob's message.redact: %q", redactions)
	}
	topic := row(page, "channel.topic_updated")
	if len(topic) != 1 || !strings.Contains(topic[0], "<td>ops</td>") || !strings.Contains(topic[0], "Ops topic words") {
		t.Errorf("bob's channel.topic_updated: %q", topic)
	}
	lacks(t, "bob's ledger", page, "alice-plan.txt", "own-alice", "<td>"+strconv.FormatInt(secret.ID, 10)+"</td>")
	has(t, "bob's ledger", page, "<code>agent.remove</code>", "<td>carol-claude</td>", "<code>partner.create</code>")

	page = alice.get(t, "/portal/ledger")
	upl = row(page, "attachment.upload")
	if len(upl) != 1 || !strings.Contains(upl[0], "<td>own-alice</td>") || !strings.Contains(upl[0], "alice-plan.txt") {
		t.Errorf("alice's attachment.upload: %q", upl)
	}
	redactions = row(page, "message.redact")
	if len(redactions) != 2 || !strings.Contains(redactions[0], "<td>"+strconv.FormatInt(shown.ID, 10)+"</td>") ||
		!strings.Contains(redactions[1], "<td>"+strconv.FormatInt(secret.ID, 10)+"</td>") {
		t.Errorf("alice's message.redact: %q", redactions)
	}
	topic = row(page, "channel.topic_updated")
	if len(topic) != 1 || !strings.Contains(topic[0], hidden) {
		t.Errorf("alice's channel.topic_updated: %q", topic)
	}
	// The partner channel, made by the admin, is one alice cannot read.
	if created := row(page, "partner.create"); len(created) != 1 || !strings.Contains(created[0], hidden) {
		t.Errorf("alice's partner.create: %q", created)
	}
	lacks(t, "alice's ledger", page, "Ops topic words", "<td>ops</td>", "partner:acme")
}

// The ledger pages by id, 100 entries a page.
func TestTheLedgerPages(t *testing.T) {
	tm := newTeam(t)
	if _, err := tm.srv.DB.Pool.Exec(context.Background(),
		`insert into audit_log (action, target, detail) select 'test.entry', 'entry-' || g, '{}' from generate_series(1, 120) g`); err != nil {
		t.Fatal(err)
	}
	alice := signIn(t, tm.srv, "alice")
	page := alice.get(t, "/portal/ledger")
	has(t, "the first page", page, "<td>entry-120</td>")
	lacks(t, "the first page", page, "<td>entry-1</td>", ">Newest</a>")
	older := regexp.MustCompile(`<a class="btn" href="(/portal/ledger\?before=\d+)">Older</a>`).FindStringSubmatch(page)
	if older == nil || strings.Count(page, "<tr") != 101 {
		t.Fatalf("%d rows, older %v", strings.Count(page, "<tr"), older)
	}
	next := alice.get(t, older[1])
	has(t, "the next page", next, "<td>entry-1</td>", "<code>person.create</code>", ">Newest</a>")
	lacks(t, "the next page", next, "<td>entry-120</td>")
}

// With verify=1 the ledger runs the chain check the admin route runs and says what it found;
// the admin route answers as before.
func TestTheLedgerChecksTheChain(t *testing.T) {
	tm := newTeam(t)
	alice := signIn(t, tm.srv, "alice")
	var v api.AuditVerifyResponse
	tm.srv.Admin().Get(t, "admin/audit/verify").Expect(t, http.StatusOK).JSON(t, &v)
	if !v.OK || v.Head == nil || v.Broken != nil {
		t.Fatalf("%+v", v)
	}
	page := alice.get(t, "/portal/ledger")
	has(t, "the ledger", page, `<a href="/portal/ledger?verify=1">Check the hash chain</a>`)
	lacks(t, "the ledger", page, "The chain holds")
	page = alice.get(t, "/portal/ledger?verify=1")
	has(t, "the checked ledger", page,
		fmt.Sprintf("The chain holds: %d entries, the newest seq %d (id %d), hash %s.", v.Entries, v.Head.Seq, v.Head.ID, v.Head.Hash))
	lacks(t, "the checked ledger", page, "Check the hash chain")

	// Someone with the database's credentials changes an entry.
	ctx := context.Background()
	tx, err := tm.srv.DB.Pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, sql := range []string{
		"alter table audit_log disable trigger audit_log_append_only",
		"update audit_log set target = 'someone-else' where seq = 2",
		"alter table audit_log enable trigger audit_log_append_only",
	} {
		if _, err := tx.Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	tm.srv.Admin().Get(t, "admin/audit/verify").Expect(t, http.StatusOK).JSON(t, &v)
	if v.OK || v.Broken == nil || v.Broken.Seq != 2 || v.Broken.Reason != api.AuditChanged {
		t.Fatalf("%+v", v)
	}
	has(t, "the broken ledger", alice.get(t, "/portal/ledger?verify=1"),
		fmt.Sprintf(`<p class="warn">The chain breaks at seq 2 (id %d): its fields no longer give its hash.</p>`, v.Broken.ID))
}

// Every page has the navigation bar, with the page it is on marked.
func TestEveryPageHasTheNavigation(t *testing.T) {
	tm := newTeam(t)
	alice := signIn(t, tm.srv, "alice")
	for path, here := range map[string]string{
		"/portal":                  "/portal",
		"/portal/overview":         "/portal/overview",
		"/portal/channels":         "/portal/channels",
		"/portal/channels/general": "/portal/channels",
		"/portal/activity":         "/portal/activity",
		"/portal/ledger":           "/portal/ledger",
		"/portal/files":            "/portal/files",
	} {
		page := alice.get(t, path)
		has(t, path, page, `<nav class="portal-nav" aria-label="Portal">`, `<a href="`+here+`" class="here" aria-current="page">`)
		if strings.Count(page, `aria-current="page"`) != 1 {
			t.Errorf("%s marks %d pages", path, strings.Count(page, `aria-current="page"`))
		}
		// The read-only pages hold no form.
		if path != "/portal" && path != "/portal/files" && strings.Contains(page, "<form") {
			t.Errorf("%s holds a form", path)
		}
	}
}

// TestWriteAPreview writes the overview and the channel list of a busy month, as the server
// serves them to p1, to the file MYLLRA_OVERVIEW_PREVIEW names and one beside it, to look at in a
// browser. Without it, it does nothing.
//
//	MYLLRA_OVERVIEW_PREVIEW=$PWD/overview-preview.html go test ./tests/portal_overview -run Preview
func TestWriteAPreview(t *testing.T) {
	out := os.Getenv("MYLLRA_OVERVIEW_PREVIEW")
	if out == "" {
		t.Skip("MYLLRA_OVERVIEW_PREVIEW names no file to write the preview to")
	}
	srv := start(t)
	testkit.SeedTraffic(t, srv.DB, 12, 20_000, 30, time.Now().UTC())
	b := signIn(t, srv, "p1")
	channels := strings.TrimSuffix(out, ".html") + "-channels.html"
	for path, file := range map[string]string{"/portal/overview": out, "/portal/channels": channels} {
		if err := os.WriteFile(file, []byte(b.get(t, path)), 0o644); err != nil {
			t.Fatal(err)
		}
		t.Logf("%s: %s", path, file)
	}
}
