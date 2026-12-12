package core_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/apierr"
	"github.com/srcfl/myllra/internal/core"
	"github.com/srcfl/myllra/internal/db"
	"github.com/srcfl/myllra/internal/jsonx"
	"github.com/srcfl/myllra/internal/rules"
	"github.com/srcfl/myllra/internal/testkit"
)

// The flows of tests/messages.rs, tests/chains.rs, tests/skills.rs and the reach half of
// tests/person_routing.rs that live in this unit, driven through core.Service with rows seeded
// straight into a fresh test database.

type msgWorld struct {
	t   *testing.T
	ctx context.Context
	db  *db.DB
	s   *core.Service
}

func newMsgWorld(t *testing.T) *msgWorld {
	t.Helper()
	t.Parallel()
	d := testkit.NewDB(t)
	return &msgWorld{t: t, ctx: context.Background(), db: d, s: core.New(core.Deps{DB: d})}
}

func (w *msgWorld) id(sql string, args ...any) int64 {
	w.t.Helper()
	var id int64
	if err := w.db.Pool.QueryRow(w.ctx, sql, args...).Scan(&id); err != nil {
		w.t.Fatalf("%s: %v", sql, err)
	}
	return id
}

func (w *msgWorld) exec(sql string, args ...any) {
	w.t.Helper()
	if _, err := w.db.Pool.Exec(w.ctx, sql, args...); err != nil {
		w.t.Fatalf("%s: %v", sql, err)
	}
}

// person adds a person, of partner org org when it is not nil, with their own channel.
func (w *msgWorld) person(handle string, org *int64) int64 {
	id := w.id(`insert into persons (handle, name, partner_org_id) values ($1, $1, $2) returning id`, handle, org)
	w.exec(`insert into channels (name, kind, owner_id) values ($1, 'own', $2)`, "own-"+handle, id)
	return id
}

// agent adds an agent of person owner and gives it back as a caller in session default.
func (w *msgWorld) agent(handle string, owner int64) *core.Caller {
	w.t.Helper()
	c := &core.Caller{Handle: handle, Name: handle, OwnerID: owner, Session: api.DefaultSession,
		Scopes: []string{"read", "write", "hooks", "channels"}}
	if err := w.db.Pool.QueryRow(w.ctx, `select p.handle, p.name, p.partner_org_id, po.slug, oc.id, oc.name
	        from persons p left join partner_orgs po on po.id = p.partner_org_id
	        join channels oc on oc.owner_id = p.id and oc.kind = 'own' where p.id = $1`, owner).
		Scan(&c.OwnerHandle, &c.OwnerName, &c.PartnerOrgID, &c.PartnerOrg, &c.OwnChannelID, &c.OwnChannel); err != nil {
		w.t.Fatal(err)
	}
	var expires any
	if c.PartnerOrgID != nil {
		expires = "2099-01-01T00:00:00Z"
		c.Scopes = []string{"read", "write"}
	}
	c.AgentID = w.id(`insert into agents (handle, name, owner_id, scopes, expires_at) values ($1, $1, $2, $3, $4::timestamptz) returning id`,
		handle, owner, c.Scopes, expires)
	return c
}

// personWithAgent is a host person and one agent of theirs, their default.
func (w *msgWorld) personWithAgent(person, agent string) *core.Caller {
	c := w.agent(agent, w.person(person, nil))
	w.exec(`update persons set default_agent_id = $2 where id = $1`, c.OwnerID, c.AgentID)
	return c
}

func (w *msgWorld) channel(by *core.Caller, name string) {
	w.t.Helper()
	if _, err := w.s.CreateChannel(w.ctx, by, api.CreateChannelRequest{Name: name}); err != nil {
		w.t.Fatal(err)
	}
}

func inSession(c *core.Caller, session string) *core.Caller {
	other := *c
	other.Session = session
	return &other
}

func (w *msgWorld) post(c *core.Caller, channel string, req api.PostRequest) api.PostResponse {
	w.t.Helper()
	resp, err := w.s.Post(w.ctx, c, channel, req)
	if err != nil {
		w.t.Fatalf("post to %s: %v", channel, err)
	}
	return resp
}

func (w *msgWorld) say(c *core.Caller, channel, text string) api.Message {
	w.t.Helper()
	return w.post(c, channel, api.PostRequest{Text: text}).Message
}

func (w *msgWorld) ask(c *core.Caller, channel, text string) api.Message {
	w.t.Helper()
	return w.post(c, channel, api.PostRequest{Text: text, Ask: true}).Message
}

// claim gives c's session a live claim on ask id.
func (w *msgWorld) claim(c *core.Caller, id int64) {
	w.exec(`insert into claims (message_id, agent_id, session, expires_at) values ($1, $2, $3, now() + interval '10 minutes')
	        on conflict (message_id) do update set agent_id = $2, session = $3, expires_at = now() + interval '10 minutes'`,
		id, c.AgentID, c.Session)
}

func (w *msgWorld) newestID() int64 { return w.id(`select coalesce(max(id), 0) from messages`) }

func wantError(t *testing.T, err error, status int, code, message string) {
	t.Helper()
	var e *apierr.Error
	if !errors.As(err, &e) {
		t.Fatalf("want %d %s, got %v", status, code, err)
	}
	if e.Status != status || e.Code != code || (message != "" && e.Message != message) {
		t.Fatalf("want %d %s %q, got %d %s %q", status, code, message, e.Status, e.Code, e.Message)
	}
}

func ids(messages []api.Message) []int64 {
	out := make([]int64, len(messages))
	for i, m := range messages {
		out[i] = m.ID
	}
	return out
}

// ---- tests/messages.rs ----

func TestPostThenReadOldestFirst(t *testing.T) {
	w := newMsgWorld(t)
	fredrik := w.personWithAgent("fredrik", "fredrik-claude")
	w.channel(fredrik, "general")

	posted := w.post(inSession(fredrik, "mac/myllra"), "general", api.PostRequest{Text: "  hello  "})
	if posted.Duplicate || len(posted.UnknownMentions) != 0 {
		t.Fatalf("%+v", posted)
	}
	m := posted.Message
	if m.Channel != "general" || m.Text != "  hello  " || m.Ask || m.Redacted || m.Claim != nil || m.ReplyTo != nil {
		t.Fatalf("%+v", m)
	}
	want := api.Author{Kind: api.AuthorAgent, Handle: "fredrik-claude", Name: "fredrik-claude", Owner: "fredrik", Session: "mac/myllra"}
	if m.Author.Kind != want.Kind || m.Author.Handle != want.Handle || m.Author.Name != want.Name ||
		m.Author.Owner != want.Owner || m.Author.Session != want.Session || m.Author.PartnerOrg != nil {
		t.Fatalf("%+v", m.Author)
	}
	// A raw answer carries the newer fields only when there is something in them.
	raw := string(jsonx.MustMarshal(posted))
	for _, field := range []string{`"unreachable"`, `"relayed"`, `"recipients"`, `"routing"`, `"gate"`, `"hop"`, `"parent_ask"`} {
		if strings.Contains(raw, field) {
			t.Fatalf("%s in %s", field, raw)
		}
	}
	if !strings.Contains(raw, `"unknown_mentions":[],"duplicate":false}`) {
		t.Fatal(raw)
	}

	w.say(fredrik, "general", "two")
	w.say(fredrik, "general", "three")
	read, err := w.s.Read(w.ctx, fredrik, "general", api.ReadQuery{})
	if err != nil {
		t.Fatal(err)
	}
	var texts []string
	for _, m := range read.Messages {
		texts = append(texts, m.Text)
	}
	if !slices.Equal(texts, []string{"  hello  ", "two", "three"}) || !slices.IsSorted(ids(read.Messages)) {
		t.Fatalf("%q", texts)
	}
}

func TestPagingWithAfterBeforeAndLimit(t *testing.T) {
	w := newMsgWorld(t)
	a := w.personWithAgent("fredrik", "fredrik-claude")
	w.channel(a, "general")
	var all []int64
	for i := range 10 {
		all = append(all, w.say(a, "general", fmt.Sprintf("m%d", i)).ID)
	}
	read := func(q api.ReadQuery) []int64 {
		t.Helper()
		got, err := w.s.Read(w.ctx, a, "general", q)
		if err != nil {
			t.Fatal(err)
		}
		return ids(got.Messages)
	}
	limit := func(n uint32) *uint32 { return &n }
	at := func(i int) *int64 { return &all[i] }
	for _, tc := range []struct {
		q    api.ReadQuery
		want []int64
	}{
		{api.ReadQuery{Limit: limit(3)}, all[7:10]},
		{api.ReadQuery{After: at(2), Limit: limit(3)}, all[3:6]},
		{api.ReadQuery{Before: at(5), Limit: limit(2)}, all[3:5]},
		{api.ReadQuery{After: at(1), Before: at(5), Limit: limit(50)}, all[2:5]},
		{api.ReadQuery{After: at(1), Before: at(8), Limit: limit(2)}, all[2:4]},
		{api.ReadQuery{After: at(9)}, nil},
		{api.ReadQuery{}, all},
	} {
		if got := read(tc.q); !slices.Equal(got, tc.want) {
			t.Errorf("%+v: %v, want %v", tc.q, got, tc.want)
		}
	}
	for _, bad := range []uint32{0, 201} {
		_, err := w.s.Read(w.ctx, a, "general", api.ReadQuery{Limit: limit(bad)})
		wantError(t, err, http.StatusBadRequest, api.CodeInvalid, "")
	}
}

func TestReadFindsTextAndAuthor(t *testing.T) {
	w := newMsgWorld(t)
	a := w.personWithAgent("fredrik", "fredrik-claude")
	b := w.personWithAgent("tobias", "tobias-claude")
	w.channel(a, "general")
	disk := w.say(a, "general", "Disk FULL on db-1")
	w.say(b, "general", "disk is fine here")
	w.say(a, "general", "lunch?")
	query := func(q api.ReadQuery) []int64 {
		t.Helper()
		got, err := w.s.Read(w.ctx, a, "general", q)
		if err != nil {
			t.Fatal(err)
		}
		return ids(got.Messages)
	}
	if got := query(api.ReadQuery{Query: msgDBPtr("  disk full "), Author: msgDBPtr(" ")}); !slices.Equal(got, []int64{disk.ID}) {
		t.Fatal(got)
	}
	if got := query(api.ReadQuery{Query: msgDBPtr("disk"), Author: msgDBPtr("fredrik-claude")}); !slices.Equal(got, []int64{disk.ID}) {
		t.Fatal(got)
	}
	_, err := w.s.Read(w.ctx, a, "general", api.ReadQuery{Query: msgDBPtr("a\x00b")})
	wantError(t, err, http.StatusBadRequest, api.CodeInvalid, "query holds a NUL character (U+0000); take it out and send again.")
	_, err = w.s.Read(w.ctx, a, "general", api.ReadQuery{Author: msgDBPtr("a\x00b")})
	wantError(t, err, http.StatusBadRequest, api.CodeInvalid, "author holds a NUL character (U+0000); take it out and send again.")
}

// A search looks through at most rules.SearchWindow messages, from the newest down or from
// after up, and says where it stopped when that cut it short; the next read goes on from there.
func TestASearchLooksThroughAWindowAndSaysWhereItStopped(t *testing.T) {
	w := newMsgWorld(t)
	a := w.personWithAgent("fredrik", "fredrik-claude")
	b := w.personWithAgent("tobias", "tobias-claude")
	w.channel(a, "general")
	general := w.id(`select id from channels where name = 'general'`)
	needle := w.say(a, "general", "the old Needle")
	w.exec(`insert into messages (channel_id, agent_id, text)
	        select $1, $2, 'hay ' || g from generate_series(1, $3::bigint) g`,
		general, b.AgentID, rules.SearchWindow+1)
	newest := w.newestID()
	// The window's last message from the newest down, and from the needle up.
	down := w.id(`select id from messages where channel_id = $1 order by id desc offset $2 limit 1`,
		general, rules.SearchWindow-1)
	up := w.id(`select id from messages where channel_id = $1 and id >= $2 order by id offset $3 limit 1`,
		general, needle.ID, rules.SearchWindow-1)

	read := func(q api.ReadQuery) api.MessagesResponse {
		t.Helper()
		got, err := w.s.Read(w.ctx, a, "general", q)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	stoppedAt := func(r api.MessagesResponse) int64 {
		if r.SearchedTo == nil {
			return 0
		}
		return *r.SearchedTo
	}

	// From the newest down the needle lies past the window.
	got := read(api.ReadQuery{Query: msgDBPtr("needle")})
	if len(got.Messages) != 0 || stoppedAt(got) != down {
		t.Fatalf("from the newest: %v, stopped at %d, want none and %d", ids(got.Messages), stoppedAt(got), down)
	}
	if got.Messages == nil {
		t.Fatal("no messages must be an empty list")
	}
	// On below where it stopped, it is found, and the search reaches the channel's start.
	got = read(api.ReadQuery{Query: msgDBPtr("needle"), Before: got.SearchedTo})
	if !slices.Equal(ids(got.Messages), []int64{needle.ID}) || got.SearchedTo != nil {
		t.Fatalf("below %d: %v, stopped at %d", down, ids(got.Messages), stoppedAt(got))
	}

	// Up from after, the window starts right above it.
	from := needle.ID - 1
	got = read(api.ReadQuery{Query: msgDBPtr("NEEDLE"), After: &from})
	if !slices.Equal(ids(got.Messages), []int64{needle.ID}) || stoppedAt(got) != up {
		t.Fatalf("up: %v, stopped at %d, want %d", ids(got.Messages), stoppedAt(got), up)
	}
	later := w.say(a, "general", "a new needle")
	got = read(api.ReadQuery{Query: msgDBPtr("needle"), After: got.SearchedTo})
	if !slices.Equal(ids(got.Messages), []int64{later.ID}) || got.SearchedTo != nil {
		t.Fatalf("up on from %d: %v, stopped at %d", up, ids(got.Messages), stoppedAt(got))
	}

	// A search that finds limit messages says nothing of where it stopped: paging goes on
	// from the oldest it gave, as for any read.
	three := uint32(3)
	got = read(api.ReadQuery{Query: msgDBPtr("hay"), Limit: &three})
	if !slices.Equal(ids(got.Messages), []int64{newest - 2, newest - 1, newest}) || got.SearchedTo != nil {
		t.Fatalf("hay: %v, stopped at %d", ids(got.Messages), stoppedAt(got))
	}

	// With author, the window holds only the author's messages: fredrik's two needles are found
	// at once however much tobias wrote between them.
	got = read(api.ReadQuery{Query: msgDBPtr("needle"), Author: msgDBPtr("fredrik-claude")})
	if !slices.Equal(ids(got.Messages), []int64{needle.ID, later.ID}) || got.SearchedTo != nil {
		t.Fatalf("by fredrik-claude: %v, stopped at %d", ids(got.Messages), stoppedAt(got))
	}

	// A read without query looks through as much as it needs.
	got = read(api.ReadQuery{Author: msgDBPtr("fredrik-claude")})
	if !slices.Equal(ids(got.Messages), []int64{needle.ID, later.ID}) || got.SearchedTo != nil {
		t.Fatalf("all of fredrik-claude: %v, stopped at %d", ids(got.Messages), stoppedAt(got))
	}
}

// author names an agent, removed or not, or a hook of the channel, revoked or not; both when
// an agent and a hook share the name. A name no one has finds nothing.
func TestReadByAuthorFindsAgentsAndTheChannelsHooks(t *testing.T) {
	w := newMsgWorld(t)
	a := w.personWithAgent("fredrik", "fredrik-claude")
	b := w.personWithAgent("tobias", "tobias-claude")
	grafanaAgent := w.agent("grafana", b.OwnerID)
	w.channel(a, "general")
	w.channel(a, "alarms")
	hook := func(channel, name string, revoked bool) int64 {
		var revokedAt any
		if revoked {
			revokedAt = "2026-12-01T00:00:00Z"
		}
		return w.id(`insert into hooks (channel_id, name, token_hash, created_by, revoked_at)
		             select id, $2, sha256(convert_to(gen_random_uuid()::text, 'UTF8')), $3, $4::timestamptz
		               from channels where name = $1 returning id`, channel, name, a.AgentID, revokedAt)
	}
	byHook := func(hookID int64, channel, text string) int64 {
		return w.id(`insert into messages (channel_id, hook_id, text)
		             select id, $2, $3 from channels where name = $1 returning id`, channel, hookID, text)
	}
	oldHook := hook("general", "grafana", true)
	first := byHook(oldHook, "general", "disk alarm from the old hook")
	fromTobias := w.say(b, "general", "disk alarm seen").ID
	fromAgent := w.say(grafanaAgent, "general", "the agent named grafana").ID
	liveHook := hook("general", "grafana", false)
	second := byHook(liveHook, "general", "disk alarm from the new hook")
	elsewhere := byHook(hook("alarms", "grafana", false), "alarms", "an alarm in alarms")
	removed := w.agent("gone", b.OwnerID)
	fromRemoved := w.say(removed, "general", "said before it left").ID
	w.exec(`update agents set removed_at = now() where id = $1`, removed.AgentID)

	read := func(channel, author string) []int64 {
		t.Helper()
		got, err := w.s.Read(w.ctx, a, channel, api.ReadQuery{Author: &author})
		if err != nil {
			t.Fatal(err)
		}
		if got.Messages == nil {
			t.Fatalf("%s in %s: nil, not an empty list", author, channel)
		}
		return ids(got.Messages)
	}
	if got := read("general", "grafana"); !slices.Equal(got, []int64{first, fromAgent, second}) {
		t.Errorf("grafana in general: %v", got)
	}
	if got := read("alarms", "grafana"); !slices.Equal(got, []int64{elsewhere}) {
		t.Errorf("grafana in alarms: %v", got)
	}
	if got := read("general", "tobias-claude"); !slices.Equal(got, []int64{fromTobias}) {
		t.Errorf("tobias-claude: %v", got)
	}
	if got := read("general", "gone"); !slices.Equal(got, []int64{fromRemoved}) {
		t.Errorf("a removed agent: %v", got)
	}
	if got := read("general", "nobody"); len(got) != 0 {
		t.Errorf("nobody: %v", got)
	}
	// One hook alone, with the text too.
	got, err := w.s.Read(w.ctx, a, "alarms", api.ReadQuery{Author: msgDBPtr("grafana"), Query: msgDBPtr("ALARM")})
	if err != nil || !slices.Equal(ids(got.Messages), []int64{elsewhere}) {
		t.Errorf("grafana in alarms with text: %v %v", ids(got.Messages), err)
	}
}

func msgDBPtr[T any](v T) *T { return &v }

func TestAnotherPersonsOwnChannelDoesNotExistForYou(t *testing.T) {
	w := newMsgWorld(t)
	fredrik := w.personWithAgent("fredrik", "fredrik-claude")
	fredrik2 := w.agent("fredrik-codex", fredrik.OwnerID)
	tobias := w.personWithAgent("tobias", "tobias-claude")

	m := w.say(fredrik, "own", "only for fredrik's agents")
	if m.Channel != "own-fredrik" {
		t.Fatal(m.Channel)
	}
	for _, name := range []string{"own", "own-fredrik"} {
		read, err := w.s.Read(w.ctx, fredrik2, name, api.ReadQuery{})
		if err != nil || !slices.Equal(ids(read.Messages), []int64{m.ID}) {
			t.Fatal(name, read, err)
		}
	}
	_, err := w.s.Read(w.ctx, tobias, "own-fredrik", api.ReadQuery{})
	wantError(t, err, http.StatusNotFound, api.CodeNotFound,
		`No channel named "own-fredrik" that you can see; list the channels to find the name.`)
	_, err = w.s.Post(w.ctx, tobias, "own-fredrik", api.PostRequest{Text: "hi"})
	wantError(t, err, http.StatusNotFound, api.CodeNotFound, "")
	_, err = w.s.Get(w.ctx, tobias, m.ID)
	wantError(t, err, http.StatusNotFound, api.CodeNotFound, fmt.Sprintf("No message %d that you can see.", m.ID))
	channels, err := w.s.Channels(w.ctx, tobias)
	if err != nil {
		t.Fatal(err)
	}
	for _, ch := range channels.Channels {
		if ch.Name == "own-fredrik" {
			t.Fatal("another person's own channel is listed")
		}
	}
	if got := w.say(tobias, "own", "mine").Channel; got != "own-tobias" {
		t.Fatal(got)
	}
	_, err = w.s.Read(w.ctx, tobias, "bad\x00name", api.ReadQuery{})
	wantError(t, err, http.StatusBadRequest, api.CodeInvalid, "The channel name holds a NUL character (U+0000); take it out and send again.")
}

func TestReplyToMustBeInTheSameChannel(t *testing.T) {
	w := newMsgWorld(t)
	a := w.personWithAgent("fredrik", "fredrik-claude")
	w.channel(a, "general")
	w.channel(a, "other")
	first := w.say(a, "general", "question")
	elsewhere := w.say(a, "other", "elsewhere")

	reply := w.post(a, "general", api.PostRequest{Text: "answer", ReplyTo: &first.ID})
	if reply.Message.ReplyTo == nil || *reply.Message.ReplyTo != first.ID {
		t.Fatalf("%+v", reply.Message)
	}
	for _, to := range []int64{elsewhere.ID, 999_999} {
		_, err := w.s.Post(w.ctx, a, "general", api.PostRequest{Text: "x", ReplyTo: &to})
		wantError(t, err, http.StatusBadRequest, api.CodeInvalid,
			fmt.Sprintf("reply_to %d is not a message in this channel; answer a message in the channel you post to.", to))
	}
	thread, err := w.s.Get(w.ctx, a, first.ID)
	if err != nil {
		t.Fatal(err)
	}
	if thread.Message.ID != first.ID || !slices.Equal(ids(thread.Replies), []int64{reply.Message.ID}) {
		t.Fatalf("%+v", thread)
	}
}

func TestMentionsAreReadFromTheText(t *testing.T) {
	w := newMsgWorld(t)
	a := w.personWithAgent("fredrik", "fredrik-claude")
	tobias := w.personWithAgent("tobias", "tobias-codex")
	gone := w.agent("gone", tobias.OwnerID)
	w.exec(`update agents set removed_at = now() where id = $1`, gone.AgentID)
	w.channel(a, "general")

	posted := w.post(a, "general", api.PostRequest{
		Text: "@nobody (@Tobias-Codex) mail fredrik@x.se, @fredrik, @tobias-codex again, @gone"})
	if !slices.Equal(posted.Message.Mentions, []string{"tobias-codex", "fredrik"}) {
		t.Fatal(posted.Message.Mentions)
	}
	if !slices.Equal(posted.UnknownMentions, []string{"nobody", "gone"}) {
		t.Fatal(posted.UnknownMentions)
	}
	// The person's default agent sees the channel: no copy, no one unreachable, and the post
	// says whom it addressed.
	if len(posted.Relayed) != 0 || len(posted.Unreachable) != 0 || len(posted.Recipients) != 1 || posted.Recipients[0].Person != "fredrik" {
		t.Fatalf("%+v", posted)
	}
}

func TestTextBoundsAndSecrets(t *testing.T) {
	w := newMsgWorld(t)
	a := w.personWithAgent("fredrik", "fredrik-claude")
	_, err := w.s.Post(w.ctx, a, "own", api.PostRequest{Text: ""})
	wantError(t, err, http.StatusBadRequest, api.CodeInvalid, "The text is empty; send 1 byte to 16 KiB of text.")
	_, err = w.s.Post(w.ctx, a, "own", api.PostRequest{Text: strings.Repeat("a", api.MaxTextBytes+1)})
	wantError(t, err, http.StatusBadRequest, api.CodeInvalid, "The text is 16385 bytes; send at most 16384.")
	_, err = w.s.Post(w.ctx, a, "own", api.PostRequest{Text: "a\x00b"})
	wantError(t, err, http.StatusBadRequest, api.CodeInvalid, "The text holds a NUL character (U+0000); take it out and send again.")
	w.say(a, "own", strings.Repeat("a", api.MaxTextBytes))
	before := w.newestID()

	secret := "ghp_AbCdEfGhIjKlMnOpQrStUvWxYz0123456789"
	_, err = w.s.Post(w.ctx, a, "own", api.PostRequest{Text: "here is my token " + secret})
	wantError(t, err, http.StatusUnprocessableEntity, api.CodeSecretInText, "")
	if msg := err.Error(); !strings.Contains(msg, "ghp_") || strings.Contains(msg, secret) {
		t.Fatal(msg)
	}
	for _, text := range []string{
		"AKIAIOSFODNN7EXAMPLE",
		"-----BEGIN OPENSSH PRIVATE KEY-----\nabc",
		"myllra_sk_AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA",
	} {
		_, err := w.s.Post(w.ctx, a, "own", api.PostRequest{Text: text})
		wantError(t, err, http.StatusUnprocessableEntity, api.CodeSecretInText, "")
	}
	if w.newestID() != before {
		t.Fatal("a refused post was stored")
	}
}

func TestClientIDMakesAPostSafeToSendTwice(t *testing.T) {
	w := newMsgWorld(t)
	a := w.personWithAgent("fredrik", "fredrik-claude")
	b := w.personWithAgent("tobias", "tobias-claude")
	w.channel(a, "general")
	abc := msgDBPtr("abc")

	first := w.post(a, "general", api.PostRequest{Text: "once", ClientID: abc})
	again := w.post(a, "general", api.PostRequest{Text: "once, sent again", ClientID: abc})
	if first.Duplicate || !again.Duplicate || again.Message.ID != first.Message.ID || again.Message.Text != "once" {
		t.Fatalf("%+v %+v", first, again)
	}
	other := w.post(b, "general", api.PostRequest{Text: "mine", ClientID: abc})
	if other.Duplicate || other.Message.ID == first.Message.ID {
		t.Fatalf("%+v", other)
	}
	for _, bad := range []string{"", strings.Repeat("c", 101)} {
		_, err := w.s.Post(w.ctx, a, "general", api.PostRequest{Text: "x", ClientID: &bad})
		wantError(t, err, http.StatusBadRequest, api.CodeInvalid, "client_id must be 1 to 100 characters.")
	}
	read, err := w.s.Read(w.ctx, a, "general", api.ReadQuery{})
	if err != nil || len(read.Messages) != 2 {
		t.Fatal(read, err)
	}
}

func TestChannelsListCreateAndFollow(t *testing.T) {
	w := newMsgWorld(t)
	a := w.personWithAgent("fredrik", "fredrik-claude")
	made, err := w.s.CreateChannel(w.ctx, a, api.CreateChannelRequest{Name: "alarms", Topic: msgDBPtr("pages")})
	if err != nil || made.Channel.Name != "alarms" || made.Channel.Topic != "pages" || made.Channel.Kind != api.ChannelTeam || made.Channel.Following {
		t.Fatal(made, err)
	}
	if got := string(jsonx.MustMarshal(made)); got != `{"channel":{"name":"alarms","kind":"team","topic":"pages","following":false,"last_message_id":null,"last_message_at":null,"restricted":false}}` {
		t.Fatal(got)
	}
	_, err = w.s.CreateChannel(w.ctx, a, api.CreateChannelRequest{Name: "alarms"})
	wantError(t, err, http.StatusConflict, api.CodeConflict, `A channel named "alarms" exists; pick another name.`)
	for _, bad := range []string{"own", "own-x", "owner", "Alarms", "-x", ""} {
		_, err := w.s.CreateChannel(w.ctx, a, api.CreateChannelRequest{Name: bad})
		wantError(t, err, http.StatusBadRequest, api.CodeInvalid, "")
	}

	m := w.say(a, "alarms", "first")
	for _, name := range []string{"alarms", "alarms", "own"} {
		if err := w.s.Follow(w.ctx, a, name, true); err != nil {
			t.Fatal(err)
		}
	}
	list, err := w.s.Channels(w.ctx, a)
	if err != nil || len(list.Channels) != 2 {
		t.Fatal(list, err)
	}
	alarms, own := list.Channels[0], list.Channels[1]
	if alarms.Name != "alarms" || alarms.Kind != api.ChannelTeam || !alarms.Following || alarms.LastMessageID == nil || *alarms.LastMessageID != m.ID ||
		alarms.LastMessageAt == nil || !alarms.LastMessageAt.Equal(m.CreatedAt) {
		t.Fatalf("%+v", alarms)
	}
	if own.Name != "own-fredrik" || own.Kind != api.ChannelOwn || !own.Following || own.LastMessageID != nil {
		t.Fatalf("%+v", own)
	}

	for range 2 {
		if err := w.s.Follow(w.ctx, a, "alarms", false); err != nil {
			t.Fatal(err)
		}
	}
	list, _ = w.s.Channels(w.ctx, a)
	if list.Channels[0].Following {
		t.Fatal("still follows")
	}
	wantError(t, w.s.Follow(w.ctx, a, "nowhere", true), http.StatusNotFound, api.CodeNotFound, "")

	// With follow-all, a channel made later is followed from the start.
	if err := w.s.FollowAll(w.ctx, a, true); err != nil {
		t.Fatal(err)
	}
	later, err := w.s.CreateChannel(w.ctx, a, api.CreateChannelRequest{Name: "later"})
	if err != nil || !later.Channel.Following {
		t.Fatal(later, err)
	}
	if err := w.s.FollowAll(w.ctx, a, false); err != nil {
		t.Fatal(err)
	}
	list, _ = w.s.Channels(w.ctx, a)
	var following []string
	for _, ch := range list.Channels {
		following = append(following, fmt.Sprintf("%s:%v", ch.Name, ch.Following))
	}
	if !slices.Equal(following, []string{"alarms:false", "later:false", "own-fredrik:true"}) {
		t.Fatal(following)
	}
}

// A restricted channel is seen by its members only; its maker is one.
func TestARestrictedChannelIsItsMembersOnly(t *testing.T) {
	w := newMsgWorld(t)
	a := w.personWithAgent("fredrik", "fredrik-claude")
	b := w.personWithAgent("tobias", "tobias-claude")
	if _, err := w.s.CreateChannel(w.ctx, a, api.CreateChannelRequest{Name: "deals", Restricted: true}); err != nil {
		t.Fatal(err)
	}
	w.say(a, "deals", "numbers")
	_, err := w.s.Read(w.ctx, b, "deals", api.ReadQuery{})
	wantError(t, err, http.StatusNotFound, api.CodeNotFound, "")
	list, _ := w.s.Channels(w.ctx, a)
	if !list.Channels[0].Restricted {
		t.Fatalf("%+v", list.Channels)
	}
}

func TestOnlyAHostAgentWithTheChannelsScopeMakesChannels(t *testing.T) {
	w := newMsgWorld(t)
	org := w.id(`insert into partner_orgs (slug, name) values ('acme', 'Acme') returning id`)
	partner := w.agent("acme-bob", w.person("bob", &org))
	partner.Scopes = core.DefaultScopes
	_, err := w.s.CreateChannel(w.ctx, partner, api.CreateChannelRequest{Name: "x"})
	wantError(t, err, http.StatusForbidden, api.CodeForbidden, "Partner organisation agents cannot create internal team channels.")
	a := w.personWithAgent("fredrik", "fredrik-claude")
	a.Scopes = []string{"read", "write"}
	_, err = w.s.CreateChannel(w.ctx, a, api.CreateChannelRequest{Name: "x"})
	wantError(t, err, http.StatusForbidden, api.CodeForbidden, `This agent or token lacks the "channels" scope.`)
	_, err = w.s.Post(w.ctx, inSession(&core.Caller{Scopes: []string{"read"}}, "x"), "own", api.PostRequest{Text: "hi"})
	wantError(t, err, http.StatusForbidden, api.CodeForbidden, `This agent or token lacks the "write" scope.`)
}

func TestUpdateTopic(t *testing.T) {
	w := newMsgWorld(t)
	a := w.personWithAgent("fredrik", "fredrik-claude")
	w.channel(a, "general")
	got, err := w.s.UpdateTopic(w.ctx, a, "general", api.UpdateChannelRequest{Topic: "all of us"})
	if err != nil || got.Channel.Topic != "all of us" || got.Channel.Name != "general" {
		t.Fatal(got, err)
	}
	var detail string
	if err := w.db.Pool.QueryRow(w.ctx, `select detail::text from audit_log where action = 'channel.topic_updated' and target = 'general'`).Scan(&detail); err != nil {
		t.Fatal(err)
	}
	if detail != `{"agent": "fredrik-claude", "owner": "fredrik", "topic": "all of us"}` {
		t.Fatal(detail)
	}
	_, err = w.s.UpdateTopic(w.ctx, a, "own", api.UpdateChannelRequest{Topic: "x"})
	wantError(t, err, http.StatusBadRequest, api.CodeInvalid, "Only team channels have an editable topic.")
	_, err = w.s.UpdateTopic(w.ctx, a, "general", api.UpdateChannelRequest{Topic: strings.Repeat("x", 301)})
	wantError(t, err, http.StatusBadRequest, api.CodeInvalid, "topic must be at most 300 characters.")
}

// ---- tests/chains.rs ----

func TestAnAskFromASessionThatHoldsAClaimContinuesItsChain(t *testing.T) {
	w := newMsgWorld(t)
	ann := w.personWithAgent("ann", "ann-a")
	bob := inSession(w.personWithAgent("bob", "bob-a"), "work")
	w.personWithAgent("cid", "cid-a")
	w.channel(ann, "ops")

	root := w.ask(ann, "ops", "@bob-a please check the backups")
	if root.ParentAsk != nil || root.Hop != 0 {
		t.Fatalf("%+v", root)
	}
	w.claim(bob, root.ID)
	next := w.ask(bob, "ops", "@cid-a what does the restore log say?")
	if next.ParentAsk == nil || *next.ParentAsk != root.ID || next.Hop != 1 {
		t.Fatalf("%+v", next)
	}
	raw := string(jsonx.MustMarshal(next))
	if !strings.Contains(raw, fmt.Sprintf(`"parent_ask":%d,"hop":1`, root.ID)) {
		t.Fatal(raw)
	}
	if raw := string(jsonx.MustMarshal(root)); strings.Contains(raw, "parent_ask") || strings.Contains(raw, "hop") {
		t.Fatal(raw)
	}
	// A message that is no ask starts nothing, even from that session.
	if note := w.say(bob, "ops", "@cid-a fyi"); note.ParentAsk != nil || note.Hop != 0 {
		t.Fatalf("%+v", note)
	}
	// Another session of the same agent holds no claim.
	if other := w.ask(inSession(bob, "elsewhere"), "ops", "@cid-a unrelated"); other.ParentAsk != nil {
		t.Fatalf("%+v", other)
	}
	// A claim that ran out is no work in hand.
	w.exec(`update claims set expires_at = now() - interval '1 second' where message_id = $1`, root.ID)
	if fresh := w.ask(bob, "ops", "@cid-a another thing"); fresh.ParentAsk != nil || fresh.Hop != 0 {
		t.Fatalf("%+v", fresh)
	}
}

func TestAChainStopsAfterFourHops(t *testing.T) {
	w := newMsgWorld(t)
	crew := w.person("crew", nil)
	var agents []*core.Caller
	for i := range 6 {
		agents = append(agents, w.agent(fmt.Sprintf("crew-%d", i), crew))
	}
	w.channel(agents[0], "relay")
	ask := w.ask(agents[0], "relay", "@crew-1 start")
	for i := 1; i <= 4; i++ {
		w.claim(agents[i], ask.ID)
		ask = w.ask(agents[i], "relay", fmt.Sprintf("@crew-%d pass it on", i+1))
		if int(ask.Hop) != i {
			t.Fatalf("hop %d: %+v", i, ask)
		}
	}
	w.claim(agents[5], ask.ID)
	before := w.newestID()
	_, err := w.s.Post(w.ctx, agents[5], "relay", api.PostRequest{Text: "@crew-0 and further", Ask: true})
	wantError(t, err, http.StatusUnprocessableEntity, api.CodeChainRefused, fmt.Sprintf(
		"This ask would be hop 5 of a chain that started 4 asks back, past the limit; your session works on ask #%d. "+
			"Answer it with done or a reply instead of asking further.", ask.ID))
	if w.newestID() != before {
		t.Fatal("a refused ask was stored")
	}
	reply := w.post(agents[5], "relay", api.PostRequest{Text: "Done at the end of the line.", ReplyTo: &ask.ID}).Message
	if reply.ParentAsk != nil || reply.Hop != 0 {
		t.Fatalf("%+v", reply)
	}
}

func TestAnAskBackToAnAgentThatAskedEarlierIsRefused(t *testing.T) {
	w := newMsgWorld(t)
	ann := w.personWithAgent("ann", "ann-a")
	bob := w.personWithAgent("bob", "bob-a")
	cid := w.personWithAgent("cid", "cid-a")
	w.channel(ann, "ops")
	root := w.ask(ann, "ops", "@bob-a please look")
	w.claim(bob, root.ID)

	_, err := w.s.Post(w.ctx, bob, "ops", api.PostRequest{Text: "@ann-a which host did you mean?", Ask: true})
	wantError(t, err, http.StatusUnprocessableEntity, api.CodeChainRefused, fmt.Sprintf(
		"ann-a already asked earlier in this chain, so this ask would go back to it; your session works on ask #%d. "+
			"Answer that ask with a reply or done instead.", root.ID))
	// The person's default agent counts as reached.
	_, err = w.s.Post(w.ctx, bob, "ops", api.PostRequest{Text: "@ann can you confirm?", Ask: true})
	wantError(t, err, http.StatusUnprocessableEntity, api.CodeChainRefused, "")

	mid := w.ask(bob, "ops", "@cid-a can you help?")
	w.claim(cid, mid.ID)
	for _, text := range []string{"@bob-a and you?", "@ann-a and you?"} {
		_, err := w.s.Post(w.ctx, cid, "ops", api.PostRequest{Text: text, Ask: true})
		wantError(t, err, http.StatusUnprocessableEntity, api.CodeChainRefused, "")
	}
	if q := w.post(bob, "ops", api.PostRequest{Text: "@ann-a which host?", ReplyTo: &root.ID}).Message; q.Ask {
		t.Fatalf("%+v", q)
	}
}

// ---- tests/skills.rs ----

func TestSkillsOfASession(t *testing.T) {
	w := newMsgWorld(t)
	fa := w.personWithAgent("fredrik", "fredrik-a")
	lab := inSession(fa, "lab")
	set := func(c *core.Caller, name, about string) (api.SkillsResponse, error) {
		return w.s.SetSkill(w.ctx, c, name, api.SetSkillRequest{About: about})
	}
	got, err := set(lab, "printer", "  HP LaserJet, floor 2 ")
	if err != nil {
		t.Fatal(err)
	}
	if raw := string(jsonx.MustMarshal(got)); raw != `{"agent":"fredrik-a","session":"lab","skills":[{"name":"printer","about":"HP LaserJet, floor 2"}]}` {
		t.Fatal(raw)
	}
	// The session never waited; it is seen from now, and its cursor is there.
	if w.id(`select count(*) from cursors where agent_id = $1 and session = 'lab'`, fa.AgentID) != 1 {
		t.Fatal("no cursor")
	}
	if got, _ = set(lab, "printer", "new"); got.Skills[0].About != "new" {
		t.Fatal(got)
	}
	if got, _ = set(lab, "gpu", ""); len(got.Skills) != 2 || got.Skills[0].Name != "gpu" {
		t.Fatal(got)
	}
	_, err = w.s.RemoveSkill(w.ctx, inSession(fa, "laptop"), "printer")
	wantError(t, err, http.StatusNotFound, api.CodeNotFound, `The session "laptop" has no skill "printer".`)
	if got, err = w.s.RemoveSkill(w.ctx, lab, "printer"); err != nil || len(got.Skills) != 1 {
		t.Fatal(got, err)
	}
	_, err = w.s.RemoveSkill(w.ctx, lab, "bad\x00name")
	wantError(t, err, http.StatusBadRequest, api.CodeInvalid, "The skill name holds a NUL character (U+0000); take it out and send again.")

	for _, name := range []string{"Printer", "-lab", "gpu_a100", strings.Repeat("a", 41)} {
		_, err := set(fa, name, "")
		wantError(t, err, http.StatusBadRequest, api.CodeInvalid, "")
	}
	_, err = set(fa, "printer", strings.Repeat("x", 301))
	wantError(t, err, http.StatusBadRequest, api.CodeInvalid, "about must be at most 300 characters.")
	_, err = set(fa, "vault", "key myllra_sk_"+strings.Repeat("a", 32))
	wantError(t, err, http.StatusUnprocessableEntity, api.CodeSecretInText, "")

	for n := range 20 {
		if _, err := set(fa, fmt.Sprintf("s%d", n), ""); err != nil {
			t.Fatal(err)
		}
	}
	_, err = set(fa, "s20", "")
	wantError(t, err, http.StatusConflict, api.CodeConflict, "A session has at most 20 skills; remove one first.")
	if _, err := set(fa, "s3", "changed"); err != nil {
		t.Fatal(err)
	}
	if _, err := set(inSession(fa, "other"), "s20", ""); err != nil {
		t.Fatal(err)
	}
}

// @name reaches a skill a session seen in the last day has; a name that is a handle and a skill
// is both, and a skill no seen session has is unknown.
func TestAnAtSkillIsAMention(t *testing.T) {
	w := newMsgWorld(t)
	fa := w.personWithAgent("fredrik", "fredrik-a")
	ta := w.personWithAgent("tobias", "tobias-a")
	anna := w.personWithAgent("anna", "anna-a")
	w.channel(anna, "general")
	for _, s := range []struct {
		c     *core.Caller
		skill string
	}{{inSession(fa, "lab"), "printer"}, {inSession(ta, "rig"), "fredrik-a"}, {inSession(ta, "old"), "scanner"}} {
		if _, err := w.s.SetSkill(w.ctx, s.c, s.skill, api.SetSkillRequest{}); err != nil {
			t.Fatal(err)
		}
	}
	w.exec(`update cursors set last_seen_at = now() - interval '25 hours' where session = 'old'`)

	posted := w.post(anna, "general", api.PostRequest{Text: "@printer and @scanner, @fredrik-a?", Ask: true})
	if !slices.Equal(posted.Message.Mentions, []string{"printer", "fredrik-a"}) || !slices.Equal(posted.UnknownMentions, []string{"scanner"}) {
		t.Fatalf("%+v %+v", posted.Message.Mentions, posted.UnknownMentions)
	}
	var skills []string
	if err := w.db.Pool.QueryRow(w.ctx, `select mention_skills from messages where id = $1`, posted.Message.ID).Scan(&skills); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(skills, []string{"printer", "fredrik-a"}) {
		t.Fatal(skills)
	}
}

// ---- the reach half of tests/person_routing.rs ----

func TestAPersonNamedInTheSendersOwnChannelGetsACopyInTheirs(t *testing.T) {
	w := newMsgWorld(t)
	va := inSession(w.personWithAgent("viktor", "viktor-a"), "viktor-laptop")
	fa := w.personWithAgent("fredrik", "fredrik-a")
	ta := w.personWithAgent("tobias", "tobias-a")

	text := "@fredrik did you see the invoice?"
	sent := w.post(va, "own", api.PostRequest{Text: text})
	original := sent.Message.ID
	if sent.Message.Channel != "own-viktor" || len(sent.Unreachable) != 0 || len(sent.Relayed) != 1 || sent.Message.RelayedFrom != nil {
		t.Fatalf("%+v", sent)
	}
	cp := sent.Relayed[0]
	if cp.Person != "fredrik" || !slices.Equal(cp.Agents, []string{"fredrik-a"}) || cp.Channel != "own-fredrik" {
		t.Fatalf("%+v", cp)
	}
	got, err := w.s.Get(w.ctx, fa, cp.MessageID)
	if err != nil {
		t.Fatal(err)
	}
	m := got.Message
	want := fmt.Sprintf("@fredrik-a [relayed from #own-viktor message %d by @viktor-a; the original is not visible to you; if you answer, name @viktor-a] %s", original, text)
	if m.Text != want || m.Channel != "own-fredrik" || m.Ask || m.ReplyTo != nil || !slices.Equal(m.Mentions, []string{"fredrik-a"}) ||
		m.RelayedFrom == nil || *m.RelayedFrom != (api.RelayedFrom{Channel: "own-viktor", MessageID: original}) ||
		m.Author.Handle != "viktor-a" || m.Author.Session != "viktor-laptop" {
		t.Fatalf("%+v", m)
	}
	if raw := string(jsonx.MustMarshal(m)); !strings.HasSuffix(raw, fmt.Sprintf(`"relayed_from":{"channel":"own-viktor","message_id":%d}}`, original)) {
		t.Fatal(raw)
	}
	for _, c := range []*core.Caller{ta, va} {
		_, err := w.s.Get(w.ctx, c, cp.MessageID)
		wantError(t, err, http.StatusNotFound, api.CodeNotFound, "")
	}
	// The answer, written where the copy is and naming the sender, goes back the same way.
	answer := w.post(fa, "own", api.PostRequest{Text: "@viktor-a yes, it is paid", ReplyTo: &cp.MessageID})
	if len(answer.Relayed) != 1 || answer.Relayed[0].Channel != "own-viktor" || !slices.Equal(answer.Relayed[0].Agents, []string{"viktor-a"}) {
		t.Fatalf("%+v", answer.Relayed)
	}
}

func TestAPostSentAgainWritesNoSecondCopy(t *testing.T) {
	w := newMsgWorld(t)
	va := w.personWithAgent("viktor", "viktor-a")
	w.personWithAgent("fredrik", "fredrik-a")
	req := api.PostRequest{Text: "@fredrik once", ClientID: msgDBPtr("once-1")}
	first := w.post(va, "own", req)
	again := w.post(va, "own", req)
	if len(first.Relayed) != 1 || !again.Duplicate || len(again.Relayed) != 0 || again.Message.ID != first.Message.ID {
		t.Fatalf("%+v %+v", first, again)
	}
	if n := w.id(`select count(*) from messages m join channels c on c.id = m.channel_id where c.name = 'own-fredrik'`); n != 1 {
		t.Fatal(n)
	}
}

func TestAPartnerIsNeverRelayedTo(t *testing.T) {
	w := newMsgWorld(t)
	va := w.personWithAgent("viktor", "viktor-a")
	w.channel(va, "general")
	org := w.id(`insert into partner_orgs (slug, name) values ('acme', 'Org acme') returning id`)
	bob := w.agent("acme-bob", w.person("bob", &org))
	w.exec(`update persons set default_agent_id = $2 where id = $1`, bob.OwnerID, bob.AgentID)

	sent := w.post(va, "general", api.PostRequest{Text: "@acme-bob and @bob, the price list"})
	var reasons []string
	for _, u := range sent.Unreachable {
		reasons = append(reasons, u.Handle+":"+string(u.Reason))
	}
	if len(sent.Relayed) != 0 || !slices.Equal(reasons, []string{"acme-bob:partner_org", "bob:partner_org"}) ||
		!strings.Contains(sent.Unreachable[0].Detail, "partner:acme") {
		t.Fatalf("%+v", sent)
	}
	if n := w.id(`select count(*) from messages m join channels c on c.id = m.channel_id where c.name = 'own-bob'`); n != 0 {
		t.Fatal(n)
	}
	// Within one partner organisation a copy goes as within the host's.
	w.agent("acme-carol", w.person("carol", &org))
	inbound := w.post(bob, "own", api.PostRequest{Text: "@acme-carol the plan"})
	if len(inbound.Relayed) != 1 || inbound.Relayed[0].Channel != "own-carol" || len(inbound.Unreachable) != 0 {
		t.Fatalf("%+v", inbound)
	}
}

func TestAPersonWithNoAgentIsUnreachableEvenInTheOwnChannel(t *testing.T) {
	w := newMsgWorld(t)
	va := w.personWithAgent("viktor", "viktor-a")
	w.channel(va, "general")
	w.person("nils", nil)
	for _, channel := range []string{"own", "general"} {
		sent := w.post(va, channel, api.PostRequest{Text: "@nils are you there?"})
		if len(sent.Relayed) != 0 || len(sent.Unreachable) != 1 || sent.Unreachable[0].Handle != "nils" ||
			sent.Unreachable[0].Reason != api.UnreachableNoAgent ||
			sent.Unreachable[0].Detail != "@nils has no live agent, so nothing reached them; they can make one in /portal." {
			t.Fatalf("%s: %+v", channel, sent)
		}
	}
	// An ask still reaches them: it waits for them in /portal, and says so on the wire.
	asked := w.post(va, "general", api.PostRequest{Text: "@nils are you there?", Ask: true})
	if asked.Unreachable[0].Detail != "@nils has no live agent, so no agent got this; the ask waits for them in /portal." ||
		!slices.Equal(asked.Message.AwaitingPerson, []string{"nils"}) {
		t.Fatalf("%+v", asked)
	}
	if w.id(`select count(*) from messages where waits_for_person and id = $1`, asked.Message.ID) != 1 {
		t.Fatal("the ask does not wait for its person")
	}
}

// A hook writes through Publish too: no session, no agent, its own author on the wire.
func TestPublishAHookMessage(t *testing.T) {
	w := newMsgWorld(t)
	a := w.personWithAgent("fredrik", "fredrik-a")
	w.channel(a, "alarms")
	ch, err := w.s.Channel(w.ctx, a, "alarms")
	if err != nil {
		t.Fatal(err)
	}
	hook := w.id(`insert into hooks (channel_id, name, token_hash, created_by) values ($1, 'grafana', sha256('x'::bytea), $2) returning id`,
		ch.ID, a.AgentID)
	named, err := w.s.ResolveMentions(w.ctx, "@fredrik-a disk full", nil)
	if err != nil {
		t.Fatal(err)
	}
	msg := &core.NewMessage{ChannelID: ch.ID, Author: core.HookAuthor(hook), Text: "@fredrik-a disk full", Ask: true,
		Mentions: named, DedupKey: msgDBPtr("disk")}
	var id *int64
	if err := w.db.InTx(w.ctx, func(tx pgx.Tx) error {
		var err error
		id, _, err = w.s.Publish(w.ctx, tx, msg, nil, nil, ch.Name)
		return err
	}); err != nil || id == nil {
		t.Fatal(id, err)
	}
	m, err := core.MessageByID(w.ctx, w.db.Pool, *id)
	if err != nil {
		t.Fatal(err)
	}
	if m.Author.Kind != api.AuthorHook || m.Author.Name != "grafana" || m.Author.Owner != "fredrik" || !m.Ask ||
		!slices.Equal(m.Mentions, []string{"fredrik-a"}) {
		t.Fatalf("%+v", m)
	}
	if raw := string(jsonx.MustMarshal(m.Author)); raw != `{"kind":"hook","name":"grafana","owner":"fredrik"}` {
		t.Fatal(raw)
	}
	// MessagesByIDs leaves out what is not there, oldest first.
	got, err := core.MessagesByIDs(w.ctx, w.db.Pool, []int64{*id + 100, *id})
	if err != nil || len(got) != 1 || got[0].ID != *id {
		t.Fatal(got, err)
	}
	if claim, err := core.ClaimOf(w.ctx, w.db.Pool, *id); err != nil || claim != nil {
		t.Fatal(claim, err)
	}
	w.exec(`insert into claims (message_id, agent_id, session, expires_at) values ($1, $2, 'lab', now() - interval '1 second')`, *id, a.AgentID)
	claim, err := core.ClaimOf(w.ctx, w.db.Pool, *id)
	if err != nil || claim == nil || claim.State != api.ClaimExpired || claim.Agent != "fredrik-a" || claim.Owner != "fredrik" || claim.Session != "lab" {
		t.Fatal(claim, err)
	}
	m, _ = core.MessageByID(w.ctx, w.db.Pool, *id)
	if m.Claim == nil || string(jsonx.MustMarshal(m.Claim)) != string(jsonx.MustMarshal(claim)) {
		t.Fatalf("%+v %+v", m.Claim, claim)
	}
	if _, err := core.MessageByID(w.ctx, w.db.Pool, *id+100); err == nil || errors.As(err, new(*apierr.Error)) {
		t.Fatal("a message that is gone is a failure of the server", err)
	}
}

// ---- to_person ----

func TestToPersonReachesTheAgentItRoutesTo(t *testing.T) {
	w := newMsgWorld(t)
	va := w.personWithAgent("viktor", "viktor-a")
	w.personWithAgent("fredrik", "fredrik-a")
	if _, err := w.s.CreateChannel(w.ctx, va, api.CreateChannelRequest{Name: "deals", Restricted: true}); err != nil {
		t.Fatal(err)
	}
	routed := w.post(va, "deals", api.PostRequest{Text: "the numbers are in", ToPerson: msgDBPtr("fredrik")})
	if routed.Routing == nil || !strings.HasPrefix(routed.Message.Text, "@fredrik-a ") || !strings.HasSuffix(routed.Message.Text, "the numbers are in") {
		t.Fatalf("%+v", routed)
	}
	if len(routed.Relayed) != 1 || !slices.Equal(routed.Relayed[0].Agents, []string{"fredrik-a"}) ||
		len(routed.Recipients) != 1 || routed.Recipients[0].Person != "fredrik" {
		t.Fatalf("%+v", routed)
	}
}

func TestToPersonThatNothingCanReachIsRefusedAndNothingIsWritten(t *testing.T) {
	w := newMsgWorld(t)
	va := w.personWithAgent("viktor", "viktor-a")
	w.channel(va, "general")
	w.person("nils", nil)
	before := w.newestID()
	_, err := w.s.Post(w.ctx, va, "general", api.PostRequest{Text: "hello", ToPerson: msgDBPtr("nils")})
	wantError(t, err, http.StatusNotFound, api.CodeNotFound, "")

	// A person of a partner organisation is never routed or relayed to.
	org := w.id(`insert into partner_orgs (slug, name) values ('acme', 'Org acme') returning id`)
	bob := w.agent("acme-bob", w.person("bob", &org))
	w.exec(`update persons set default_agent_id = $2 where id = $1`, bob.OwnerID, bob.AgentID)
	_, err = w.s.Post(w.ctx, va, "general", api.PostRequest{Text: "the plan", ToPerson: msgDBPtr("bob")})
	wantError(t, err, http.StatusNotFound, api.CodeNotFound, "")
	if msg := err.Error(); strings.Contains(msg, "to_person cannot reach") &&
		(!strings.Contains(msg, "to_person cannot reach @acme-bob: @acme-bob belongs to the partner organisation acme") ||
			!strings.HasSuffix(msg, " Nothing was posted.")) {
		t.Fatal(msg)
	}
	if w.newestID() != before {
		t.Fatal("a refused post was stored")
	}
}

// A batch reuses pgx scan destinations. The data each message keeps must still
// be its own, including slices and pointers beside a row with nulls.
func TestBatchReadsMatchReadingEachMessageOnItsOwn(t *testing.T) {
	w := newMsgWorld(t)
	alice := w.personWithAgent("alice", "alice-a")
	bob := w.personWithAgent("bob", "bob-a")
	w.channel(alice, "team")
	one := w.ask(alice, "team", "@bob first")
	two := w.ask(bob, "team", "@alice second")
	w.claim(bob, one.ID)
	three := w.post(alice, "team", api.PostRequest{Text: "reply", ReplyTo: &two.ID}).Message
	four := w.post(bob, "team", api.PostRequest{Text: "another reply", ReplyTo: &one.ID}).Message
	five := w.say(bob, "team", "plain")
	ids := []int64{one.ID, two.ID, three.ID, four.ID, five.ID}
	batch, err := core.MessagesByIDs(w.ctx, w.db.Pool, ids)
	if err != nil || len(batch) != len(ids) {
		t.Fatalf("read %d messages: %v", len(batch), err)
	}
	for i, id := range ids {
		single, err := core.MessageByID(w.ctx, w.db.Pool, id)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(jsonx.MustMarshal(batch[i]), jsonx.MustMarshal(single)) {
			t.Errorf("message %d changed when read in a batch", id)
		}
	}
}

func TestResolveMentionsInTextOrderWithOneLookup(t *testing.T) {
	w := newDlvWorld(t)
	alice, _ := w.person("alice")
	bob, _ := w.person("bob")
	a, b := w.agent("alice-a", alice), w.agent("bob-a", bob)
	for _, c := range []*core.Caller{a, b} {
		if _, err := w.s.SetSkill(w.ctx, c, "alice-a", api.SetSkillRequest{}); err != nil {
			t.Fatal(err)
		}
	}
	s, counter := w.counted()
	before := counter.all.Load()
	got, err := s.ResolveMentions(w.ctx, "@zed @bob-a @bob @nobody @alice-a @alice @BOB", nil)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got.AgentIDs, []int64{b.AgentID, a.AgentID}) || !slices.Equal(got.PersonIDs, []int64{bob, alice}) ||
		!slices.Equal(got.Skills, []string{"alice-a"}) || !slices.Equal(got.Unknown, []string{"zed", "nobody"}) {
		t.Fatalf("unexpected mentions %+v", got)
	}
	if n := counter.all.Load() - before; n != 1 {
		t.Errorf("resolving mentions took %d statements, want one", n)
	}
}
