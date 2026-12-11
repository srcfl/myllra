package portal

import (
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/core"
	"github.com/srcfl/myllra/internal/jsonx"
	"github.com/srcfl/myllra/internal/oauthbroker"
)

func int64v(i int64) *int64 { return &i }

// An ask says where it stands, with the message that closed or answered it.
func TestAnAskSaysWhereItStands(t *testing.T) {
	claim := func(state api.ClaimState) *api.Claim {
		return &api.Claim{Agent: "bob-claude", Owner: "bob", State: state}
	}
	done := claim(api.ClaimDone)
	done.OutcomeID = int64v(42)
	byHook := claim(api.ClaimDone)
	byHook.Hook, byHook.Agent, byHook.OutcomeID = strp("grafana"), "", int64v(43)
	answered := claim(api.ClaimAwaitingPerson)
	answered.AnswerID = int64v(44)
	for _, c := range []struct {
		m       api.Message
		state   string
		outcome int64
	}{
		{api.Message{}, "", 0},
		{api.Message{Ask: true}, "open", 0},
		{api.Message{Ask: true, AwaitingPerson: []string{"pat", "quinn"}}, "open, waits for @pat, @quinn", 0},
		{api.Message{Ask: true, Claim: claim(api.ClaimHeld)}, "claimed by bob-claude (bob)", 0},
		{api.Message{Ask: true, Claim: claim(api.ClaimExpired)}, "open, the claim of bob-claude (bob) ran out", 0},
		{api.Message{Ask: true, Claim: done}, "done by bob-claude (bob)", 42},
		{api.Message{Ask: true, Claim: byHook}, "done by hook:grafana (bob)", 43},
		{api.Message{Ask: true, Claim: answered, AwaitingPerson: []string{"pat"}}, "answered by bob-claude (bob), waits for @pat", 44},
		{api.Message{Ask: true, Claim: done, AckedBy: strp("pat")}, "done, acked by @pat", 42},
		{api.Message{Ask: true, AckedBy: strp("pat")}, "done, acked by @pat", 0},
		{api.Message{Ask: true, Redacted: true}, "redacted", 0},
	} {
		if state, outcome := askState(c.m); state != c.state || outcome != c.outcome {
			t.Errorf("%+v: %q %d, want %q %d", c.m, state, outcome, c.state, c.outcome)
		}
	}
}

func TestActorsAndAuthorsAreNamedPlainly(t *testing.T) {
	for _, c := range []struct {
		e    api.AuditEntry
		want string
	}{
		{api.AuditEntry{ActorType: core.ActorAgent, ActorID: strp("bob-claude"), ActorSession: strp("mac/x")}, "bob-claude, session mac/x"},
		{api.AuditEntry{ActorType: core.ActorAgent, ActorID: strp("bob-claude")}, "bob-claude"},
		{api.AuditEntry{ActorType: core.ActorPerson, ActorID: strp("bob")}, "@bob"},
		{api.AuditEntry{ActorType: core.ActorAdminToken, ActorID: strp(core.AdminTokenLabel)}, "admin token"},
		{api.AuditEntry{ActorType: core.ActorSystem}, "the server"},
		{api.AuditEntry{ActorType: core.ActorUnknown}, "unknown"},
	} {
		if got := actorText(c.e); got != c.want {
			t.Errorf("%+v: %q", c.e, got)
		}
	}
	if got := authorText(api.AuthorAgent, "x-agent", "dana", strp("acme")); got != "x-agent (dana, partner acme)" {
		t.Error(got)
	}
	if got := authorText(api.AuthorHook, "grafana", "alice", nil); got != "hook:grafana (alice)" {
		t.Error(got)
	}
}

// A relayed copy links to its original only when the person may read the original's channel;
// a reply and an outcome link to the page of the channel that starts at them.
func TestMessageRowsLinkWhatThePersonMayRead(t *testing.T) {
	at := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	page := core.PersonMessages{
		Channels: []core.PersonChannel{{Name: "own-alice"}, {Name: "general"}},
		Messages: []api.Message{
			{ID: 9, Channel: "own-alice", CreatedAt: at, Author: api.Author{Kind: api.AuthorAgent, Handle: "bob-claude", Owner: "bob"},
				RelayedFrom: &api.RelayedFrom{Channel: "ops", MessageID: 8}},
			{ID: 7, Channel: "own-alice", CreatedAt: at, Author: api.Author{Kind: api.AuthorHook, Name: "grafana", Owner: "alice"},
				RelayedFrom: &api.RelayedFrom{Channel: "general", MessageID: 6}, ReplyTo: int64v(5),
				Attachments: []api.AttachmentRef{{ID: 1}, {ID: 2}}, UntrustedExternal: true},
		},
	}
	rows := messageRows(page, true)
	if rows[0].Relayed != "#ops message 8" || rows[0].RelayedHref != "" || rows[0].Channel != "own-alice" ||
		rows[0].Href != "/portal/channels/own-alice?before=10#m9" || rows[0].Author != "bob-claude (bob)" {
		t.Errorf("%+v", rows[0])
	}
	if rows[1].RelayedHref != "/portal/channels/general?before=7#m6" || rows[1].ReplyHref != "/portal/channels/own-alice?before=6#m5" ||
		rows[1].Files != 2 || !rows[1].Untrusted || rows[1].Author != "hook:grafana (alice)" || rows[1].Time != "2026-12-01 10:00:00 UTC" {
		t.Errorf("%+v", rows[1])
	}
	if rows := messageRows(page, false); rows[0].Channel != "" {
		t.Errorf("a channel's page names the channel on each message: %+v", rows[0])
	}
}

// A hidden ledger entry shows when, who and what, and nothing of its target or detail; a shown
// one's detail is compact JSON, escaped.
func TestTheLedgerPageHidesAndEscapes(t *testing.T) {
	detail, err := jsonx.Parse([]byte(`{"topic": "<script>alert(1)</script>", "n": 1}`))
	if err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	l := core.PersonLedger{Readable: true, More: true, Entries: []core.LedgerEntry{
		{AuditEntry: api.AuditEntry{ID: 12, Seq: 11, Action: "channel.topic_updated", Target: "general", Detail: detail, CreatedAt: at,
			ActorType: core.ActorAgent, ActorID: strp("bob-claude")}},
		{AuditEntry: api.AuditEntry{ID: 10, Seq: 10, Action: "attachment.upload", CreatedAt: at, ActorType: core.ActorPerson,
			ActorID: strp("alice")}, Hidden: true},
	}}
	rec := httptest.NewRecorder()
	if err := writePage(rec, "ledger.html", ledgerOf(l, int64v(20))); err != nil {
		t.Fatal(err)
	}
	body := rec.Body.String()
	for _, want := range []string{
		`<td class="detail">{&quot;n&quot;:1,&quot;topic&quot;:&quot;&lt;script&gt;alert(1)&lt;/script&gt;&quot;}</td>`,
		`<tr class="hidden-entry"><td class="num">10</td><td class="when">2026-12-01 10:00:00 UTC</td><td><code>@alice</code></td>` +
			`<td><code>attachment.upload</code></td><td colspan="2">a channel you cannot see</td></tr>`,
		`<a class="btn" href="/portal/ledger">Newest</a><a class="btn" href="/portal/ledger?before=10">Older</a>`,
		`<a href="/portal/ledger?verify=1">Check the hash chain</a>`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("the page lacks %s", want)
		}
	}
	if strings.Contains(body, "<script") || strings.Contains(body, "<form") {
		t.Error("the page holds a script or a form")
	}

	l.Verify = &api.AuditVerifyResponse{Entries: 12, Broken: &api.AuditBreak{Seq: 4, ID: 5, Reason: api.AuditGap}}
	v := ledgerOf(l, nil)
	if v.Verify == nil || v.Verify.OK || v.Verify.Text != "The chain breaks at seq 4 (id 5): entries before it are missing." ||
		v.VerifyHref != "" || v.Newest != "" {
		t.Errorf("%+v %+v", v, v.Verify)
	}
	if v := ledgerOf(core.PersonLedger{}, nil); !v.Empty || v.Head.Lead != nothingToShow {
		t.Errorf("%+v", v)
	}
}

// The overview's channels come busiest first, and its bars never divide by nothing.
func TestTheOverviewView(t *testing.T) {
	s := sessionFor("alice")
	o := core.PersonOverview{
		Channels: []core.PersonChannel{{Name: "a", Week: 1}, {Name: "b", Week: 5}, {Name: "c", Week: 1}},
		Days:     []core.DayCount{{Day: time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)}},
	}
	v := overviewOf(s, o)
	if v.Channels[0].Name != "b" || v.Channels[1].Name != "a" || v.Channels[2].Name != "c" || v.DayMax != 1 ||
		v.Days[0].Day != "2026-12-10 Thu" || v.Empty {
		t.Errorf("%+v", v)
	}
	rec := httptest.NewRecorder()
	if err := writePage(rec, "overview.html", v); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(rec.Body.String(), `<meter min="0" max="1" value="0">0</meter>`) {
		t.Error(rec.Body.String())
	}
	if v := overviewOf(s, core.PersonOverview{}); !v.Empty || v.Head.Lead != nothingToShow {
		t.Errorf("%+v", v)
	}
}

func sessionFor(handle string) *oauthbroker.Session {
	return &oauthbroker.Session{PersonHandle: handle, PersonName: handle, OwnChannel: "own-" + handle, CSRF: "c"}
}

// The Now panel says what each session is doing, the newest first, with its agent's leases under
// the agent's newest status; the other agents seen come after with theirs. Everything is
// escaped.
func TestTheNowPanel(t *testing.T) {
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	status := func(agent, owner, session, text string, ago time.Duration) core.AgentStatus {
		return core.AgentStatus{Agent: agent, Owner: owner, Session: session,
			SessionStatus: api.SessionStatus{Text: text, Since: now.Add(-ago), ExpiresAt: now.Add(time.Hour)}}
	}
	o := core.PersonOverview{
		Channels: []core.PersonChannel{{Name: "general"}},
		Now:      now,
		Statuses: []core.AgentStatus{
			status("bob-claude", "bob", "mac/ftw", "in the FTW worktree on <the> energy-plan import", 80*time.Minute),
			status("bob-claude", "bob", "laptop", "answering asks", 3*time.Hour),
		},
		Leases: []api.Lease{
			{Resource: "ftw:import/*", Note: "the import & more", Agent: "bob-claude"},
			{Resource: "db-1", Agent: "carol-claude"},
			{Resource: "db-2", Note: "restore", Agent: "carol-claude"},
		},
		Seen: []core.SeenAgent{
			{Handle: "bob-claude", Owner: "bob", LastSeenAt: now},
			{Handle: "carol-claude", Owner: "carol", LastSeenAt: now.Add(-time.Hour)},
			{Handle: "alice-claude", Owner: "alice", LastSeenAt: now.Add(-2 * time.Hour)},
		},
	}
	v := overviewOf(sessionFor("alice"), o)
	if len(v.Doing) != 2 || v.Doing[0].For != "1 h 20 min" || len(v.Doing[0].Leases) != 1 || len(v.Doing[1].Leases) != 0 ||
		len(v.Seen) != 2 || v.Seen[0].Handle != "carol-claude" || len(v.Seen[0].Leases) != 2 {
		t.Fatalf("%+v %+v", v.Doing, v.Seen)
	}
	rec := httptest.NewRecorder()
	if err := writePage(rec, "overview.html", v); err != nil {
		t.Fatal(err)
	}
	body := rec.Body.String()
	for _, want := range []string{
		"<h2>Now</h2>",
		"<li><code>bob-claude</code> (bob) · <code>mac/ftw</code> · in the FTW worktree on &lt;the&gt; energy-plan import · for 1 h 20 min" +
			"<ul><li>lease on <code>ftw:import/*</code>: the import &amp; more</li></ul></li>",
		"<li><code>bob-claude</code> (bob) · <code>laptop</code> · answering asks · for 3 h</li>",
		`<tr><td><code>carol-claude</code></td><td>@carol</td><td class="when">2026-12-11 11:00 UTC</td><td><code>db-1</code><br><code>db-2</code>: restore</td></tr>`,
		`<tr><td><code>alice-claude</code></td><td>@alice</td><td class="when">2026-12-11 10:00 UTC</td><td>-</td></tr>`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("the page lacks %s", want)
		}
	}
	if strings.Index(body, "<h2>Now</h2>") > strings.Index(body, "<h2>Messages</h2>") || strings.Contains(body, "<script") {
		t.Error("the Now panel is not at the top, or the page holds a script")
	}

	quiet := overviewOf(sessionFor("alice"), core.PersonOverview{Channels: []core.PersonChannel{{Name: "general"}}})
	rec = httptest.NewRecorder()
	if err := writePage(rec, "overview.html", quiet); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"No session says what it is doing now.", "No other agent called in during the last 24 hours."} {
		if !strings.Contains(rec.Body.String(), want) {
			t.Errorf("the quiet page lacks %s", want)
		}
	}
}

func TestHowLongAStatusHasStood(t *testing.T) {
	for d, want := range map[time.Duration]string{
		-time.Second: "under a minute", 59 * time.Second: "under a minute", time.Minute: "1 min", 59 * time.Minute: "59 min",
		time.Hour: "1 h", 80 * time.Minute: "1 h 20 min", 24*time.Hour - time.Minute: "23 h 59 min",
		24 * time.Hour: "1 d", 51 * time.Hour: "2 d 3 h",
	} {
		if got := standing(d); got != want {
			t.Errorf("%s: %q, want %q", d, got, want)
		}
	}
}
