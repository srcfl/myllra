// Package leases holds the tests of tests/leases.rs. Work leases: an agent's advisory word that
// it has taken a resource for a while. A lease refuses only another agent's lease on an
// overlapping resource, and runs out on its own.
package leases

import (
	"context"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/testkit"
)

// take asks for a lease on resource, with whatever else the body should hold.
func take(t *testing.T, a *testkit.API, resource string, extra map[string]any) testkit.Resp {
	t.Helper()
	body := map[string]any{"resource": resource}
	maps.Copy(body, extra)
	return a.Post(t, "leases", body)
}

// took takes a lease on resource and expects it new.
func took(t *testing.T, a *testkit.API, resource string) api.LeaseResponse {
	t.Helper()
	var r api.LeaseResponse
	take(t, a, resource, nil).Expect(t, http.StatusCreated).JSON(t, &r)
	return r
}

// held is a lease as a list shows it, cut down to what the tests compare.
type held struct {
	id       int64
	resource string
	agent    string
}

// listed is what GET path lists.
func listed(t *testing.T, a *testkit.API, path string) []held {
	t.Helper()
	var r api.LeasesResponse
	a.Get(t, path).Expect(t, http.StatusOK).JSON(t, &r)
	var out []held
	for _, l := range r.Leases {
		out = append(out, held{l.ID, l.Resource, l.Agent})
	}
	return out
}

// message is the text of an error answer.
func message(t *testing.T, r testkit.Resp) string {
	t.Helper()
	var body api.ErrorBody
	r.JSON(t, &body)
	return body.Error.Message
}

func TestALeaseRefusesAnOverlappingLeaseOfAnotherAgentOnly(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	ann := srv.PersonWithAgent(t, "ann", "ann-a").Session("work")
	bob := srv.PersonWithAgent(t, "bob", "bob-a")

	var first api.LeaseResponse
	take(t, ann, "myllra:src/server/*", map[string]any{"note": "chains of asks"}).
		Expect(t, http.StatusCreated).JSON(t, &first)
	lease := first.Lease
	if first.Renewed || lease.Resource != "myllra:src/server/*" || lease.Note != "chains of asks" ||
		lease.Agent != "ann-a" || lease.Owner != "ann" || lease.Session != "work" {
		t.Fatalf("%+v", first)
	}
	if hour := int64(lease.ExpiresAt.Sub(lease.TakenAt) / time.Second); hour < 3595 || hour > 3605 {
		t.Fatalf("a lease of %d seconds", hour)
	}

	// A file under the prefix, and a wider prefix over it, both overlap.
	for _, resource := range []string{"myllra:src/server/api.rs", "myllra:*", "myllra:src/server/*"} {
		said := message(t, take(t, bob, resource, map[string]any{"note": "mine"}).ExpectError(t, http.StatusConflict, api.CodeLeased))
		if !strings.Contains(said, "ann-a (work)") || !strings.Contains(said, fmt.Sprintf("lease %d", lease.ID)) ||
			strings.Contains(said, "chains of asks") {
			t.Fatalf("%s: %s", resource, said)
		}
	}
	// A sibling does not.
	took(t, bob, "myllra:src/cli/*")
	took(t, bob, "myllra:src/server")

	// The holder may take something inside its own lease, and taking the same resource again
	// renews it: same id, new note and length, from the session that asked.
	took(t, ann, "myllra:src/server/api.rs")
	var again api.LeaseResponse
	take(t, ann.Session("other"), "myllra:src/server/*", map[string]any{"note": "still at it", "ttl_seconds": 120}).
		Expect(t, http.StatusOK).JSON(t, &again)
	if !again.Renewed || again.Lease.ID != lease.ID || again.Lease.Note != "still at it" || again.Lease.Session != "other" ||
		!again.Lease.TakenAt.Equal(lease.TakenAt) || !again.Lease.ExpiresAt.Before(lease.ExpiresAt) {
		t.Fatalf("%+v after %+v", again, lease)
	}

	var resources []string
	for _, l := range listed(t, bob, "leases") {
		resources = append(resources, l.resource)
	}
	if want := []string{"myllra:src/server/*", "myllra:src/cli/*", "myllra:src/server", "myllra:src/server/api.rs"}; !slices.Equal(resources, want) {
		t.Fatal(resources)
	}
	if near := listed(t, bob, "leases?resource=myllra:src/server/http.rs"); !slices.Equal(near, []held{{lease.ID, "myllra:src/server/*", "ann-a"}}) {
		t.Fatalf("%+v", near)
	}
}

func TestOnlyTheHolderReleasesItsLeaseAndAnAdminAny(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	ann := srv.PersonWithAgent(t, "ann", "ann-a")
	bob := srv.PersonWithAgent(t, "bob", "bob-a")

	db1 := fmt.Sprintf("leases/%d", took(t, ann, "db-1").Lease.ID)
	bob.Delete(t, db1).ExpectError(t, http.StatusForbidden, api.CodeForbidden)
	// Any session of the holder's agent may release it.
	ann.Session("elsewhere").Delete(t, db1).Expect(t, http.StatusNoContent)
	ann.Delete(t, db1).ExpectError(t, http.StatusNotFound, api.CodeNotFound)
	took(t, bob, "db-1")

	db2 := fmt.Sprintf("admin/leases/%d", took(t, ann, "db-2").Lease.ID)
	bob.Delete(t, "admin/leases/1").ExpectError(t, http.StatusUnauthorized, api.CodeUnauthorized)
	srv.Admin().Delete(t, db2).Expect(t, http.StatusNoContent)
	srv.Admin().Delete(t, db2).ExpectError(t, http.StatusNotFound, api.CodeNotFound)
	took(t, bob, "db-2")

	// Each step is in the audit log, the note's size but never its text, and the chain holds.
	take(t, ann, "db-3", map[string]any{"note": "private plan"}).Expect(t, http.StatusCreated)
	answer := srv.Admin().Get(t, "admin/audit").Expect(t, http.StatusOK)
	var log api.AuditResponse
	answer.JSON(t, &log)
	var actions [][2]string
	for _, e := range log.Entries {
		if strings.HasPrefix(e.Action, "lease.") {
			actions = append(actions, [2]string{e.Action, e.Target})
		}
	}
	for _, want := range [][2]string{
		{"lease.taken", "db-1"},
		{"lease.released", "db-1"},
		{"lease.taken", "db-2"},
		{"lease.released", "db-2"},
		{"lease.taken", "db-3"},
	} {
		if !slices.Contains(actions, want) {
			t.Errorf("%v not in %v", want, actions)
		}
	}
	raw := string(answer.Body)
	if strings.Contains(raw, "private plan") {
		t.Fatal("the audit log holds the text of a lease's note")
	}
	if !strings.Contains(raw, `"note_bytes":12`) {
		t.Fatalf("the audit log does not give the note's size: %s", raw)
	}
	var verify api.AuditVerifyResponse
	srv.Admin().Get(t, "admin/audit/verify").Expect(t, http.StatusOK).JSON(t, &verify)
	if !verify.OK {
		t.Fatalf("%+v", verify)
	}
}

func TestALeaseRunsOutOnItsOwnAndSoDoesARemovedAgents(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	ann := srv.PersonWithAgent(t, "ann", "ann-a")
	bob := srv.PersonWithAgent(t, "bob", "bob-a")
	cid := srv.PersonWithAgent(t, "cid", "cid-a")

	lease := took(t, ann, "bench:zap-7").Lease
	_, err := srv.DB.Pool.Exec(context.Background(),
		`update leases set taken_at = now() - interval '2 hours',
                renewed_at = now() - interval '2 hours',
                expires_at = now() - interval '1 second'
          where id = $1`, lease.ID)
	if err != nil {
		t.Fatal(err)
	}
	if left := listed(t, bob, "leases"); len(left) != 0 {
		t.Fatalf("%+v", left)
	}
	ann.Delete(t, fmt.Sprintf("leases/%d", lease.ID)).ExpectError(t, http.StatusNotFound, api.CodeNotFound)
	took(t, bob, "bench:zap-7")
	var log api.AuditResponse
	srv.Admin().Get(t, "admin/audit").Expect(t, http.StatusOK).JSON(t, &log)
	if !slices.ContainsFunc(log.Entries, func(e api.AuditEntry) bool { return e.Action == "lease.lapsed" && e.Target == "bench:zap-7" }) {
		t.Fatalf("no lease.lapsed in %+v", log.Entries)
	}

	// A removed agent holds nothing.
	srv.Admin().Delete(t, "admin/agents/bob-a").Expect(t, http.StatusNoContent)
	if left := listed(t, cid, "leases"); len(left) != 0 {
		t.Fatalf("%+v", left)
	}
	took(t, cid, "bench:zap-7")
}

func TestResourceNoteAndLengthAreChecked(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	ann := srv.PersonWithAgent(t, "ann", "ann-a")
	long := strings.Repeat("x", 121)
	for _, c := range []struct {
		body map[string]any
		says string
	}{
		{map[string]any{"resource": ""}, "resource is empty"},
		{map[string]any{"resource": "  "}, "resource is empty"},
		{map[string]any{"resource": "*"}, "name what you take"},
		{map[string]any{"resource": "a\nb"}, "one line"},
		{map[string]any{"resource": long}, "at most 120"},
		{map[string]any{"resource": "a", "note": long}, "at most 120"},
		{map[string]any{"resource": "a", "note": "x\ty"}, "one line"},
		{map[string]any{"resource": "a", "ttl_seconds": 59}, "60 to 86400"},
		{map[string]any{"resource": "a", "ttl_seconds": 86401}, "60 to 86400"},
	} {
		said := message(t, ann.Post(t, "leases", c.body).ExpectError(t, http.StatusBadRequest, api.CodeInvalid))
		if !strings.Contains(said, c.says) {
			t.Errorf("%v: %s", c.body, said)
		}
	}
	take(t, ann, "AKIAIOSFODNN7EXAMPLE", nil).ExpectError(t, http.StatusUnprocessableEntity, api.CodeSecretInText)
	take(t, ann, "db-1", map[string]any{"note": "sk-ant-api03-abcdefghijklmnopqrstuvwxyz0123456789"}).
		ExpectError(t, http.StatusUnprocessableEntity, api.CodeSecretInText)
	ann.Get(t, "leases?resource="+long).ExpectError(t, http.StatusBadRequest, api.CodeInvalid)
	if left := listed(t, ann, "leases"); len(left) != 0 {
		t.Fatalf("%+v", left)
	}

	var edge api.LeaseResponse
	take(t, ann, "a", map[string]any{"ttl_seconds": 86400}).Expect(t, http.StatusCreated).JSON(t, &edge)
	if length := int64(edge.Lease.ExpiresAt.Sub(edge.Lease.TakenAt) / time.Second); length != 86400 {
		t.Fatalf("a lease of %d seconds", length)
	}
}

func TestAnAgentHoldsAtMostThirtyTwoLeases(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	ann := srv.PersonWithAgent(t, "ann", "ann-a")
	for i := range 32 {
		took(t, ann, fmt.Sprintf("file-%d", i))
	}
	take(t, ann, "file-32", nil).ExpectError(t, http.StatusConflict, api.CodeConflict)
	// Renewing one it holds is still fine.
	take(t, ann, "file-0", nil).Expect(t, http.StatusOK)
}

func TestAReadOnlyKeyListsAndAPartnerFindsNothing(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	ann := srv.PersonWithAgent(t, "ann", "ann-a")
	took(t, ann, "db-1")

	srv.Admin().PutJSON(t, "admin/agents/ann-a/scopes", map[string]any{"scopes": []string{"read"}}).
		Expect(t, http.StatusNoContent)
	if n := len(listed(t, ann, "leases")); n != 1 {
		t.Fatalf("%d leases listed", n)
	}
	take(t, ann, "db-2", nil).ExpectError(t, http.StatusForbidden, api.CodeForbidden)
	ann.Delete(t, "leases/1").ExpectError(t, http.StatusForbidden, api.CodeForbidden)

	srv.Admin().Post(t, "admin/partners", map[string]any{
		"org":   "acme",
		"name":  "Acme Corp",
		"owner": "ann",
		"allowlist": map[string]any{
			"allowed_topics":  []string{"support"},
			"allowed_fields":  []string{"status"},
			"allowed_objects": []string{"ticket"},
		},
	}).Expect(t, http.StatusCreated)
	srv.Admin().Post(t, "admin/persons", map[string]any{"handle": "acme-bob", "name": "Bob", "partner_org": "acme"}).
		Expect(t, http.StatusCreated)
	// The key must not outlive the agent. One time for both can fail: the database keeps
	// microseconds, so the agent's stored time can land just before the key's.
	agentExpires := time.Now().UTC().Add(48 * time.Hour).Format(time.RFC3339Nano)
	keyExpires := time.Now().UTC().Add(24 * time.Hour).Format(time.RFC3339Nano)
	srv.Admin().Post(t, "admin/agents", map[string]any{
		"handle":     "acme-bot",
		"owner":      "acme-bob",
		"scopes":     []string{"read", "write"},
		"expires_at": agentExpires,
	}).Expect(t, http.StatusCreated)
	var key api.KeyResponse
	srv.Admin().Post(t, "admin/agents/acme-bot/keys", map[string]any{"expires_at": keyExpires}).
		Expect(t, http.StatusCreated).JSON(t, &key)
	if key.Secret == nil {
		t.Fatal("a new key comes without its secret")
	}
	partner := srv.Agent(*key.Secret)
	partner.Get(t, "leases").ExpectError(t, http.StatusForbidden, api.CodeForbidden)
	take(t, partner, "db-9", nil).ExpectError(t, http.StatusForbidden, api.CodeForbidden)
}

func TestOfAgentsThatTakeOneResourceAtOnceExactlyOneWins(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	var racing []*testkit.Pending
	crew := make([]*testkit.API, 8)
	for i := range crew {
		crew[i] = srv.PersonWithAgent(t, fmt.Sprintf("p%d", i), fmt.Sprintf("p%d-a", i))
	}
	for i, a := range crew {
		resource := "repo:main"
		if i%2 == 0 {
			resource = "repo:*"
		}
		racing = append(racing, a.Begin(t, http.MethodPost, "leases", map[string]any{"resource": resource}))
	}
	won, lost := 0, 0
	for _, p := range racing {
		answer := p.Await(t)
		switch {
		case answer.Status == http.StatusCreated:
			won++
		case answer.Status == http.StatusConflict && answer.Code(t) == api.CodeLeased:
			lost++
		}
	}
	if won != 1 || lost != 7 {
		t.Fatalf("%d won and %d lost", won, lost)
	}
}
