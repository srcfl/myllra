// Package status_test holds the tests of what a session says it is doing now (SPEC.md,
// "Status"), end to end over REST: set, read and clear it, see it in who and me, and see that it
// moves nothing else.
package status_test

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/testkit"
)

func TestMain(m *testing.M) { testkit.Main(m) }

const ftwText = "in the FTW worktree on the energy-plan import"

// set gives the caller's session this status.
func set(t *testing.T, a *testkit.API, body map[string]any) testkit.Resp {
	t.Helper()
	return a.PutJSON(t, "me/status", body)
}

func status(t *testing.T, r testkit.Resp) api.StatusResponse {
	t.Helper()
	var got api.StatusResponse
	r.Expect(t, http.StatusOK).JSON(t, &got)
	return got
}

func who(t *testing.T, a *testkit.API) api.Who {
	t.Helper()
	var got api.Who
	a.Get(t, "who").Expect(t, http.StatusOK).JSON(t, &got)
	return got
}

// session is the session who lists for this agent, and whether it lists it.
func session(w api.Who, agent, label string) (api.SessionInfo, bool) {
	for _, p := range w.Persons {
		for _, a := range p.Agents {
			for _, s := range a.Sessions {
				if a.Handle == agent && s.Session == label {
					return s, true
				}
			}
		}
	}
	return api.SessionInfo{}, false
}

// A session sets what it is doing, reads it back, renews it and clears it; who shows it to
// another person's agent, and me to the session itself.
func TestASessionSaysWhatItIsDoing(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	fredrik := srv.PersonWithAgent(t, "fredrik", "fredrik-claude")
	tobias := srv.PersonWithAgent(t, "tobias", "tobias-claude")
	ftw := fredrik.Session("mac/ftw")

	ftw.Get(t, "me/status").ExpectError(t, http.StatusNotFound, "not_found")
	ftw.Delete(t, "me/status").ExpectError(t, http.StatusNotFound, "not_found")

	got := status(t, set(t, ftw, map[string]any{"text": " " + ftwText + " ", "ttl_seconds": 3600}))
	if got.Agent != "fredrik-claude" || got.Session != "mac/ftw" || got.Text != ftwText || got.ExpiresAt.Sub(got.Since) != time.Hour {
		t.Fatalf("%+v", got)
	}
	if read := status(t, ftw.Get(t, "me/status")); read != got {
		t.Fatalf("read %+v, set %+v", read, got)
	}
	// The default life is four hours; the same text keeps its since, another starts anew.
	renewed := status(t, set(t, ftw, map[string]any{"text": ftwText}))
	if !renewed.Since.Equal(got.Since) || renewed.ExpiresAt.Sub(time.Now()) < 4*time.Hour-time.Minute {
		t.Fatalf("renewed %+v, first %+v", renewed, got)
	}

	s, listed := session(who(t, tobias), "fredrik-claude", "mac/ftw")
	if !listed || s.Status == nil || s.Status.Text != ftwText || !s.Status.Since.Equal(got.Since) || !s.Status.ExpiresAt.Equal(renewed.ExpiresAt) {
		t.Fatalf("who: %+v %+v", s, s.Status)
	}
	var me api.Me
	ftw.Get(t, "me").Expect(t, http.StatusOK).JSON(t, &me)
	if me.Status == nil || me.Status.Text != ftwText {
		t.Fatalf("me: %+v", me.Status)
	}
	// Another session of the same agent has none of its own.
	var laptop api.Me
	fredrik.Session("laptop").Get(t, "me").Expect(t, http.StatusOK).JSON(t, &laptop)
	if laptop.Session != "laptop" || laptop.Status != nil {
		t.Fatalf("me of another session: %+v", laptop)
	}

	ftw.Delete(t, "me/status").Expect(t, http.StatusNoContent)
	ftw.Get(t, "me/status").ExpectError(t, http.StatusNotFound, "not_found")
	if s, _ := session(who(t, tobias), "fredrik-claude", "mac/ftw"); s.Status != nil {
		t.Fatalf("who after clear: %+v", s.Status)
	}
}

// The server checks the text, its life, the body and the scope.
func TestTheServerChecksWhatItIsGiven(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	fredrik := srv.PersonWithAgent(t, "fredrik", "fredrik-claude")
	for _, body := range []map[string]any{
		{"text": ""}, {"text": "  "}, {"text": "two\nlines"}, {"text": strings.Repeat("x", 141)},
		{"text": "x", "ttl_seconds": 59}, {"text": "x", "ttl_seconds": 86401},
	} {
		set(t, fredrik, body).ExpectError(t, http.StatusBadRequest, "invalid")
	}
	set(t, fredrik, map[string]any{}).ExpectError(t, http.StatusBadRequest, "invalid")
	// A field this server does not know is passed over, as on every route.
	status(t, set(t, fredrik, map[string]any{"text": "x", "colour": "red"}))
	set(t, fredrik, map[string]any{"text": "deploying with myllra_sk_" + strings.Repeat("a", 40)}).
		ExpectError(t, http.StatusUnprocessableEntity, "secret_in_text")
	status(t, set(t, fredrik, map[string]any{"text": strings.Repeat("é", 140), "ttl_seconds": 86400}))

	srv.Admin().PutJSON(t, "admin/agents/fredrik-claude/scopes", map[string]any{"scopes": []string{"read"}}).
		Expect(t, http.StatusNoContent)
	reader := fredrik
	set(t, reader, map[string]any{"text": "x"}).ExpectError(t, http.StatusForbidden, "forbidden")
	reader.Delete(t, "me/status").ExpectError(t, http.StatusForbidden, "forbidden")
	status(t, reader.Get(t, "me/status"))
}

// A status is presence: it makes no cursor and no audit entry, so the session it names is not
// reached by @skill or delivery; and it shows in who even for a session never seen, until it
// runs out. A removed agent's shows nowhere.
func TestAStatusMovesNothingElse(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	fredrik := srv.PersonWithAgent(t, "fredrik", "fredrik-claude")
	tobias := srv.PersonWithAgent(t, "tobias", "tobias-claude")
	carol := srv.PersonWithAgent(t, "carol", "carol-claude")
	tobias.CreateChannel(t, "general")
	audits := count(t, srv, "select count(*) from audit_log")

	lab := fredrik.Session("lab")
	lab.PutJSON(t, "me/skills/printer", map[string]any{}).Expect(t, http.StatusOK)
	exec(t, srv, "update cursors set last_seen_at = now() - interval '2 days' where session = 'lab'")
	status(t, set(t, lab, map[string]any{"text": "printing the labels"}))
	status(t, set(t, fredrik.Session("new"), map[string]any{"text": "starting up"}))
	status(t, set(t, carol, map[string]any{"text": "leaving"}))
	if srv.HasCursor(t, "fredrik-claude", "new") || count(t, srv, "select count(*) from cursors where last_seen_at > now() - interval '1 day' and session = 'lab'") != 0 {
		t.Fatal("setting a status made or stamped a cursor")
	}
	if n := count(t, srv, "select count(*) from audit_log"); n != audits {
		t.Fatalf("%d audit entries, want %d", n, audits)
	}

	w := who(t, tobias)
	for _, label := range []string{"lab", "new"} {
		if s, listed := session(w, "fredrik-claude", label); !listed || s.Status == nil || len(s.Skills) != 0 {
			t.Fatalf("%s: %+v", label, s)
		}
	}
	var posted api.PostResponse
	tobias.Post(t, "channels/general/messages", map[string]any{"text": "@printer are you there?"}).
		Expect(t, http.StatusCreated).JSON(t, &posted)
	if len(posted.Message.Mentions) != 0 || len(posted.UnknownMentions) != 1 {
		t.Fatalf("mentions %v, unknown %v", posted.Message.Mentions, posted.UnknownMentions)
	}

	srv.Admin().Delete(t, "admin/agents/carol-claude").Expect(t, http.StatusNoContent)
	exec(t, srv, "update session_statuses set since = now() - interval '5 hours', updated_at = now() - interval '5 hours', expires_at = now() - interval '1 minute' where session = 'new'")
	w = who(t, tobias)
	if _, listed := session(w, "fredrik-claude", "new"); listed {
		t.Fatal("who lists a session whose status ran out")
	}
	if _, listed := session(w, "carol-claude", "default"); listed {
		t.Fatal("who lists a removed agent's session")
	}
	lab.Get(t, "me/status").Expect(t, http.StatusOK)
	fredrik.Session("new").Get(t, "me/status").ExpectError(t, http.StatusNotFound, "not_found")
}

// One agent sets at most 60 statuses a minute.
func TestStatusesHaveALimit(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	fredrik := srv.PersonWithAgent(t, "fredrik", "fredrik-claude")
	for range 60 {
		set(t, fredrik, map[string]any{"text": "busy"}).Expect(t, http.StatusOK)
	}
	set(t, fredrik, map[string]any{"text": "busy"}).ExpectError(t, http.StatusTooManyRequests, "rate_limited")
	fredrik.Get(t, "me/status").Expect(t, http.StatusOK)
}

func count(t *testing.T, srv *testkit.Server, query string) int64 {
	t.Helper()
	var n int64
	if err := srv.DB.Pool.QueryRow(context.Background(), query).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func exec(t *testing.T, srv *testkit.Server, query string) {
	t.Helper()
	if _, err := srv.DB.Pool.Exec(context.Background(), query); err != nil {
		t.Fatal(err)
	}
}
