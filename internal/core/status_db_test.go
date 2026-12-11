package core_test

import (
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/core"
	"github.com/srcfl/myllra/internal/jsonx"
	"github.com/srcfl/myllra/internal/limits"
)

// What a session says it is doing (SPEC.md, "Status"), driven through core.Service.

func (w *msgWorld) setStatus(c *core.Caller, text string, ttl *uint32) api.StatusResponse {
	w.t.Helper()
	got, err := w.s.SetStatus(w.ctx, c, api.SetStatusRequest{Text: text, TTLSeconds: ttl})
	if err != nil {
		w.t.Fatalf("set the status %q: %v", text, err)
	}
	return got
}

// sessionOf is the session who lists for agent, and whether it lists it at all.
func sessionOf(who api.Who, agent, session string) (api.SessionInfo, bool) {
	for _, p := range who.Persons {
		for _, a := range p.Agents {
			if a.Handle != agent {
				continue
			}
			for _, s := range a.Sessions {
				if s.Session == session {
					return s, true
				}
			}
		}
	}
	return api.SessionInfo{}, false
}

func (w *msgWorld) who(c *core.Caller) api.Who {
	w.t.Helper()
	who, err := w.s.WhoScoped(w.ctx, c, api.WhoQuery{})
	if err != nil {
		w.t.Fatal(err)
	}
	return who
}

func near(t *testing.T, what string, got, want time.Time) {
	t.Helper()
	if d := got.Sub(want); d < -time.Minute || d > time.Minute {
		t.Fatalf("%s is %s, want about %s", what, got, want)
	}
}

// A session sets what it is doing, reads it back and clears it. The same text again renews it and
// keeps its since; another text starts anew. Each session has its own.
func TestASessionSaysWhatItIsDoing(t *testing.T) {
	w := newMsgWorld(t)
	fa := w.personWithAgent("fredrik", "fredrik-a")
	ftw := inSession(fa, "mac/ftw")
	audits := w.id(`select count(*) from audit_log`)

	got := w.setStatus(ftw, "  in the FTW worktree on the energy-plan import \t", nil)
	if got.Agent != "fredrik-a" || got.Session != "mac/ftw" || got.Text != "in the FTW worktree on the energy-plan import" {
		t.Fatalf("%+v", got)
	}
	near(t, "since", got.Since, time.Now())
	if d := got.ExpiresAt.Sub(got.Since); d < 4*time.Hour-time.Second || d > 4*time.Hour+time.Second {
		t.Fatalf("it lasts %s, want 4 hours", d)
	}
	if raw := string(jsonx.MustMarshal(got)); !strings.HasPrefix(raw, `{"agent":"fredrik-a","session":"mac/ftw","text":"in the FTW`) ||
		!strings.Contains(raw, `"since":"`) || !strings.Contains(raw, `"expires_at":"`) {
		t.Fatal(raw)
	}
	read, err := w.s.Status(w.ctx, ftw)
	if err != nil || read.Text != got.Text || !read.Since.Equal(got.Since) || !read.ExpiresAt.Equal(got.ExpiresAt) {
		t.Fatalf("%+v %v", read, err)
	}

	// The same text again renews it and keeps since; another text starts anew.
	w.exec(`update session_statuses set since = since - interval '2 hours', updated_at = updated_at - interval '2 hours'`)
	minute := uint32(60)
	again := w.setStatus(ftw, "in the FTW worktree on the energy-plan import", &minute)
	near(t, "since", again.Since, got.Since.Add(-2*time.Hour))
	near(t, "expires_at", again.ExpiresAt, time.Now().Add(time.Minute))
	other := w.setStatus(ftw, "reviewing the import", nil)
	near(t, "since of a new text", other.Since, time.Now())

	// Another session of the same agent says nothing until it says something of its own.
	laptop := inSession(fa, "laptop")
	_, err = w.s.Status(w.ctx, laptop)
	wantError(t, err, http.StatusNotFound, api.CodeNotFound, `The session "laptop" has no status now.`)
	wantError(t, w.s.ClearStatus(w.ctx, laptop), http.StatusNotFound, api.CodeNotFound, "")
	w.setStatus(laptop, "answering asks", nil)

	if err := w.s.ClearStatus(w.ctx, ftw); err != nil {
		t.Fatal(err)
	}
	_, err = w.s.Status(w.ctx, ftw)
	wantError(t, err, http.StatusNotFound, api.CodeNotFound, "")
	wantError(t, w.s.ClearStatus(w.ctx, ftw), http.StatusNotFound, api.CodeNotFound, "")
	if read, err := w.s.Status(w.ctx, laptop); err != nil || read.Text != "answering asks" {
		t.Fatalf("%+v %v", read, err)
	}

	// A status is presence, not an action: no audit entry, and no cursor that makes the session
	// seen.
	if n := w.id(`select count(*) from audit_log`); n != audits {
		t.Fatalf("%d audit entries, want %d", n, audits)
	}
	if n := w.id(`select count(*) from cursors`); n != 0 {
		t.Fatalf("%d cursors", n)
	}
}

// A status runs out on its own: then it shows nowhere, clearing it is 404, and the next status
// starts a new since even with the same text. Setting one clears away the agent's that ran out.
func TestAStatusRunsOut(t *testing.T) {
	w := newMsgWorld(t)
	fa := w.personWithAgent("fredrik", "fredrik-a")
	lab, pi := inSession(fa, "lab"), inSession(fa, "pi")
	first := w.setStatus(lab, "testing the meter", nil)
	w.setStatus(pi, "flashing firmware", nil)
	w.exec(`update session_statuses set since = now() - interval '5 hours', updated_at = now() - interval '5 hours',
	        expires_at = now() - interval '1 hour'`)

	_, err := w.s.Status(w.ctx, lab)
	wantError(t, err, http.StatusNotFound, api.CodeNotFound, "")
	if me, err := w.s.Me(w.ctx, lab); err != nil || me.Status != nil {
		t.Fatalf("%+v %v", me.Status, err)
	}
	if _, listed := sessionOf(w.who(fa), "fredrik-a", "lab"); listed {
		t.Fatal("who lists a session whose status ran out")
	}
	wantError(t, w.s.ClearStatus(w.ctx, pi), http.StatusNotFound, api.CodeNotFound, "")

	again := w.setStatus(lab, "testing the meter", nil)
	if again.Since.Before(first.Since) || again.Since.Equal(first.Since) {
		t.Fatalf("since %s, first %s", again.Since, first.Since)
	}
	if n := w.id(`select count(*) from session_statuses`); n != 1 {
		t.Fatalf("%d rows, want the live one", n)
	}
}

// The text is one line of 1 to 140 characters once trimmed, with nothing that looks like a
// secret; the life is 60 to 86400 seconds; setting and clearing need the write scope.
func TestStatusTextLifeAndScopeAreChecked(t *testing.T) {
	w := newMsgWorld(t)
	fa := w.personWithAgent("fredrik", "fredrik-a")
	set := func(text string, ttl *uint32) error {
		_, err := w.s.SetStatus(w.ctx, fa, api.SetStatusRequest{Text: text, TTLSeconds: ttl})
		return err
	}
	for _, text := range []string{"", " \t ", strings.Repeat("é", 141), "two\nlines", "a\ttab", "nul\x00", "bell\a"} {
		wantError(t, set(text, nil), http.StatusBadRequest, api.CodeInvalid, "")
	}
	wantError(t, set("", nil), http.StatusBadRequest, api.CodeInvalid,
		"The status is empty; say what this session is doing in 1 to 140 characters on one line.")
	wantError(t, set("two\nlines", nil), http.StatusBadRequest, api.CodeInvalid,
		"The status must be one line of at most 140 characters, with no control characters.")
	if err := set(" "+strings.Repeat("é", 140)+"\n", nil); err != nil {
		t.Fatal(err)
	}
	wantError(t, set("deploying with myllra_sk_"+strings.Repeat("a", 32), nil), http.StatusUnprocessableEntity, api.CodeSecretInText, "")
	for _, ttl := range []uint32{0, 59, 86401} {
		wantError(t, set("x", &ttl), http.StatusBadRequest, api.CodeInvalid, "ttl_seconds must be 60 to 86400.")
	}
	for _, ttl := range []uint32{60, 86400} {
		if err := set("x", &ttl); err != nil {
			t.Fatal(ttl, err)
		}
	}

	reader := *fa
	reader.Scopes = []string{"read"}
	wantError(t, set2(w, &reader, "x"), http.StatusForbidden, api.CodeForbidden, "")
	wantError(t, w.s.ClearStatus(w.ctx, &reader), http.StatusForbidden, api.CodeForbidden, "")
	if got, err := w.s.Status(w.ctx, &reader); err != nil || got.Text != "x" {
		t.Fatalf("%+v %v", got, err)
	}
}

func set2(w *msgWorld, c *core.Caller, text string) error {
	_, err := w.s.SetStatus(w.ctx, c, api.SetStatusRequest{Text: text})
	return err
}

// One agent sets at most 60 statuses a minute; reading and clearing do not count.
func TestStatusesAreRateLimited(t *testing.T) {
	w := newMsgWorld(t)
	w.s.Limits = &core.Limits{StatusSets: limits.PerMinute[int64](limits.StatusSetsPerMinute)}
	fa := w.personWithAgent("fredrik", "fredrik-a")
	for range limits.StatusSetsPerMinute {
		w.setStatus(fa, "busy", nil)
	}
	wantError(t, set2(w, fa, "busy"), http.StatusTooManyRequests, api.CodeRateLimited, "")
	if _, err := w.s.Status(w.ctx, fa); err != nil {
		t.Fatal(err)
	}
	if err := w.s.ClearStatus(w.ctx, fa); err != nil {
		t.Fatal(err)
	}
	// Another agent has a budget of its own.
	w.setStatus(w.personWithAgent("tobias", "tobias-a"), "busy", nil)
}

// who shows a live status on its session, also of a session not seen in the last day or never
// seen at all; such a session shows no skills, since @skill does not reach it. me shows the
// caller's session's. AgentInfoByID renders the agent as who does.
func TestWhoAndMeShowAStatus(t *testing.T) {
	w := newMsgWorld(t)
	fa := w.personWithAgent("fredrik", "fredrik-a")
	ta := w.personWithAgent("tobias", "tobias-a")
	ftw, old, laptop := inSession(fa, "mac/ftw"), inSession(fa, "old"), inSession(fa, "laptop")
	w.exec(`insert into cursors (agent_id, session, acked_id, last_seen_at) values
	        ($1, 'old', 0, now() - interval '3 days'), ($1, 'laptop', 0, now() - interval '1 minute')`, fa.AgentID)
	if _, err := w.s.SetSkill(w.ctx, old, "printer", api.SetSkillRequest{}); err != nil {
		t.Fatal(err)
	}
	w.exec(`update cursors set last_seen_at = now() - interval '3 days' where session = 'old'`)
	set := w.setStatus(ftw, "in the FTW worktree on the energy-plan import", nil)
	w.setStatus(old, "waiting for a review", nil)

	who := w.who(ta)
	s, listed := sessionOf(who, "fredrik-a", "mac/ftw")
	if !listed || s.Status == nil || s.Status.Text != set.Text || !s.Status.Since.Equal(set.Since) ||
		!s.Status.ExpiresAt.Equal(set.ExpiresAt) || len(s.Skills) != 0 {
		t.Fatalf("mac/ftw: %+v %+v", s, s.Status)
	}
	near(t, "last_seen_at of a session listed for its status", s.LastSeenAt, time.Now())
	s, listed = sessionOf(who, "fredrik-a", "old")
	if !listed || s.Status == nil || s.Status.Text != "waiting for a review" || len(s.Skills) != 0 {
		t.Fatalf("old: %+v", s)
	}
	if s, _ := sessionOf(who, "fredrik-a", "laptop"); s.Status != nil {
		t.Fatalf("laptop: %+v", s.Status)
	}
	// The JSON leaves status out of a session without one.
	if raw := string(jsonx.MustMarshal(who)); strings.Count(raw, `"status":{`) != 2 {
		t.Fatal(raw)
	}

	if me, err := w.s.Me(w.ctx, ftw); err != nil || me.Status == nil || me.Status.Text != set.Text {
		t.Fatalf("%+v %v", me.Status, err)
	}
	// A session without a status has none in me, while its agent's other sessions show theirs.
	me, err := w.s.Me(w.ctx, laptop)
	if err != nil || me.Status != nil {
		t.Fatalf("%+v %v", me.Status, err)
	}
	if s, _ := sessionOf(api.Who{Persons: []api.PersonInfo{me.Owner}}, "fredrik-a", "mac/ftw"); s.Status == nil {
		t.Fatalf("me's owner lists no status: %+v", me.Owner)
	}

	a, err := core.AgentInfoByID(w.ctx, w.db.Pool, fa.AgentID)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range who.Persons {
		for _, agent := range p.Agents {
			if agent.Handle == "fredrik-a" {
				agent.SharedByClients = nil
				if got, want := string(jsonx.MustMarshal(a)), string(jsonx.MustMarshal(agent)); got != want {
					t.Fatalf("AgentInfoByID says\n%s\nwho says\n%s", got, want)
				}
			}
		}
	}

	// who?skill= keeps the seen sessions that have the skill, never one listed for its status.
	printer := "printer"
	if who, err := w.s.WhoScoped(w.ctx, ta, api.WhoQuery{Skill: &printer}); err != nil || len(who.Persons) != 0 {
		t.Fatalf("%+v %v", who, err)
	}
}

// A status changes nothing that decides delivery, routing, @skill mentions or webhooks: no
// cursor is made or stamped, and a skill of a session that only has a status reaches no one.
func TestAStatusDecidesNothing(t *testing.T) {
	w := newMsgWorld(t)
	fa := w.personWithAgent("fredrik", "fredrik-a")
	anna := w.personWithAgent("anna", "anna-a")
	w.channel(anna, "general")
	lab := inSession(fa, "lab")
	if _, err := w.s.SetSkill(w.ctx, lab, "printer", api.SetSkillRequest{}); err != nil {
		t.Fatal(err)
	}
	w.exec(`update cursors set last_seen_at = now() - interval '2 days'`)
	before := w.id(`select extract(epoch from last_seen_at)::bigint from cursors where session = 'lab'`)
	w.setStatus(lab, "printing the labels", nil)
	w.setStatus(inSession(fa, "new"), "starting up", nil)
	if after := w.id(`select extract(epoch from last_seen_at)::bigint from cursors where session = 'lab'`); after != before {
		t.Fatal("setting a status stamped the cursor")
	}
	if n := w.id(`select count(*) from cursors`); n != 1 {
		t.Fatalf("%d cursors, want the lab's", n)
	}
	posted := w.post(anna, "general", api.PostRequest{Text: "@printer are you there?"})
	if len(posted.Message.Mentions) != 0 || !slices.Equal(posted.UnknownMentions, []string{"printer"}) {
		t.Fatalf("%+v %+v", posted.Message.Mentions, posted.UnknownMentions)
	}
}

// Whoever may see a session in who sees its status: a partner caller sees only its own
// organisation's, and a removed agent's shows nowhere. LiveStatuses gives the host
// organisation's live agents' statuses, the newest first.
func TestWhoSeesWhichStatuses(t *testing.T) {
	w := newMsgWorld(t)
	fa := w.personWithAgent("fredrik", "fredrik-a")
	gone := w.personWithAgent("carol", "carol-a")
	org := w.id(`insert into partner_orgs (slug, name, owner_id) values ('acme', 'Acme', $1) returning id`, fa.OwnerID)
	guest := w.agent("acme-a", w.person("dana", &org))
	w.setStatus(fa, "host work", nil)
	w.exec(`update session_statuses set since = since - interval '1 hour', updated_at = updated_at - interval '1 hour'`)
	w.setStatus(guest, "partner work", nil)
	w.setStatus(gone, "gone work", nil)
	w.exec(`update agents set removed_at = now() where id = $1`, gone.AgentID)

	if _, listed := sessionOf(w.who(guest), "fredrik-a", "default"); listed {
		t.Fatal("a partner sees a host session")
	}
	if s, listed := sessionOf(w.who(guest), "acme-a", "default"); !listed || s.Status == nil || s.Status.Text != "partner work" {
		t.Fatalf("the partner's own: %+v", s)
	}
	host := w.who(fa)
	if s, _ := sessionOf(host, "fredrik-a", "default"); s.Status == nil || s.Status.Text != "host work" {
		t.Fatalf("%+v", s)
	}
	if raw := string(jsonx.MustMarshal(host)); strings.Contains(raw, "gone work") {
		t.Fatal(raw)
	}

	statuses, err := core.LiveStatuses(w.ctx, w.db.Pool, nil, true)
	if err != nil || len(statuses) != 1 || statuses[0].Agent != "fredrik-a" || statuses[0].Owner != "fredrik" ||
		statuses[0].Session != "default" || statuses[0].Text != "host work" {
		t.Fatalf("%+v %v", statuses, err)
	}
	statuses, err = core.LiveStatuses(w.ctx, w.db.Pool, []int64{fa.AgentID, guest.AgentID, gone.AgentID}, false)
	if err != nil || len(statuses) != 2 || statuses[0].Text != "partner work" || statuses[1].Text != "host work" {
		t.Fatalf("%+v %v", statuses, err)
	}
	if statuses, err := core.LiveStatuses(w.ctx, w.db.Pool, []int64{}, false); err != nil || len(statuses) != 0 {
		t.Fatalf("%+v %v", statuses, err)
	}
}

// The overview says what the host organisation's sessions are doing and which leases are live,
// to a person with a live agent, and nothing to one without.
func TestTheOverviewSaysWhatTheSessionsAreDoing(t *testing.T) {
	w := newOverviewWorld(t)
	w.setStatus(inSession(w.bob, "mac/ftw"), "on the import", nil)
	note := "the import"
	if _, err := w.s.TakeLease(w.ctx, w.bob, api.TakeLeaseRequest{Resource: "ftw:import/*", Note: &note}); err != nil {
		t.Fatal(err)
	}
	o, err := w.s.PersonOverview(w.ctx, w.alice.OwnerID)
	if err != nil {
		t.Fatal(err)
	}
	if len(o.Statuses) != 1 || o.Statuses[0].Agent != "bob-claude" || o.Statuses[0].Session != "mac/ftw" ||
		len(o.Leases) != 1 || o.Leases[0].Resource != "ftw:import/*" || o.Leases[0].Note != "the import" || o.Now.IsZero() {
		t.Fatalf("%+v %+v", o.Statuses, o.Leases)
	}
	if o, err := w.s.PersonOverview(w.ctx, w.carol.OwnerID); err != nil || o.Statuses != nil || o.Leases != nil {
		t.Fatalf("carol: %+v %v", o, err)
	}
}
