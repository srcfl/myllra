// Package auditactor is tests/audit_actor.rs: the audit log names who did each thing: the admin
// token, an agent, or the server itself, with the session and client when there are any, and no
// secret and no address. An entry from before actors were recorded reads as unknown, and the hash
// chain covers the actor.
package auditactor

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/jsonx"
	"github.com/srcfl/myllra/internal/testkit"
)

func TestMain(m *testing.M) { testkit.Main(m) }

// auditLog is an answer of GET admin/audit: its entries, and the body as it came.
type auditLog struct {
	entries []api.AuditEntry
	raw     string
}

func readLog(t *testing.T, srv *testkit.Server, query string) auditLog {
	t.Helper()
	resp := srv.Admin().Get(t, "admin/audit"+query).Expect(t, http.StatusOK)
	var body api.AuditResponse
	resp.JSON(t, &body)
	return auditLog{entries: body.Entries, raw: string(resp.Body)}
}

// entry is the entry for action on target, and fails t when there is none.
func (l auditLog) entry(t *testing.T, action, target string) api.AuditEntry {
	t.Helper()
	i := slices.IndexFunc(l.entries, func(e api.AuditEntry) bool { return e.Action == action && e.Target == target })
	if i < 0 {
		t.Fatalf("no %s for %s in %s", action, target, l.raw)
	}
	return l.entries[i]
}

// any reports whether an entry passes ok.
func (l auditLog) any(ok func(api.AuditEntry) bool) bool { return slices.ContainsFunc(l.entries, ok) }

// all reports whether every entry passes ok.
func (l auditLog) all(ok func(api.AuditEntry) bool) bool {
	return !slices.ContainsFunc(l.entries, func(e api.AuditEntry) bool { return !ok(e) })
}

// is reports whether an optional field is there and holds want.
func is(field *string, want string) bool { return field != nil && *field == want }

// actor is the actor of an entry on one line: its type, then its id, name, session and client,
// each quoted, or - where it is missing.
func actor(e api.AuditEntry) string {
	parts := []string{e.ActorType}
	for _, field := range []*string{e.ActorID, e.ActorName, e.ActorSession, e.ActorClient} {
		if field == nil {
			parts = append(parts, "-")
		} else {
			parts = append(parts, fmt.Sprintf("%q", *field))
		}
	}
	return strings.Join(parts, " ")
}

func verify(t *testing.T, srv *testkit.Server) api.AuditVerifyResponse {
	t.Helper()
	var got api.AuditVerifyResponse
	srv.Admin().Get(t, "admin/audit/verify").Expect(t, http.StatusOK).JSON(t, &got)
	return got
}

func expectChainHolds(t *testing.T, srv *testkit.Server) {
	t.Helper()
	if got := verify(t, srv); !got.OK {
		t.Fatalf("the chain breaks: %+v", got.Broken)
	}
}

// expectChainBreaks fails t unless the chain breaks at seq because that entry was changed.
func expectChainBreaks(t *testing.T, srv *testkit.Server, seq int64) {
	t.Helper()
	got := verify(t, srv)
	if got.Broken == nil || got.Broken.Seq != seq || got.Broken.Reason != api.AuditChanged {
		t.Fatalf("expected the chain to break at %d as changed, got %+v", seq, got)
	}
}

// send sends body as JSON from the client a, with this User-Agent, as the command line does.
func send(t *testing.T, a *testkit.API, method, path, userAgent string, body any) testkit.Resp {
	t.Helper()
	req := a.Request(t, method, path, jsonx.MustMarshal(body))
	req.Header.Set("User-Agent", userAgent)
	return a.Do(t, req)
}

// exec runs SQL straight on the test database.
func exec(t *testing.T, srv *testkit.Server, sql string, args ...any) {
	t.Helper()
	if _, err := srv.DB.Pool.Exec(context.Background(), sql, args...); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
}

// oldEntry writes a row as it was before the actor columns: no actor at all.
const oldEntry = "insert into audit_log (action, target, detail) values ('old.thing', 'x', '{}')"

// inTx runs the statements in one transaction and commits it when they all succeed. Otherwise
// it rolls back, and gives the index of the statement that failed with its error.
func inTx(t *testing.T, srv *testkit.Server, statements ...string) (int, error) {
	t.Helper()
	failed := -1
	err := srv.DB.InTx(context.Background(), func(tx pgx.Tx) error {
		for i, s := range statements {
			if _, err := tx.Exec(context.Background(), s); err != nil {
				failed = i
				return err
			}
		}
		return nil
	})
	if err != nil && failed < 0 {
		t.Fatalf("the transaction: %v", err)
	}
	return failed, err
}

const (
	disableAppendOnly = "alter table audit_log disable trigger audit_log_append_only"
	enableAppendOnly  = "alter table audit_log enable trigger audit_log_append_only"
)

// tamper runs SQL with the append-only trigger out of the way, as someone with the database's
// credentials could.
func tamper(t *testing.T, srv *testkit.Server, sql ...string) {
	t.Helper()
	statements := slices.Concat([]string{disableAppendOnly}, sql, []string{enableAppendOnly})
	if i, err := inTx(t, srv, statements...); err != nil {
		t.Fatalf("%s: %v", statements[i], err)
	}
}

// audit_actor.rs the_admin_token_is_named_by_a_label_and_its_client_never_the_token
func TestTheAdminTokenIsNamedByALabelAndItsClientNeverTheToken(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	send(t, srv.Admin(), http.MethodPost, "admin/persons", "myllra/0.7.1 (linux)",
		map[string]any{"handle": "fredrik", "name": "Fredrik"}).Expect(t, http.StatusCreated)

	log := readLog(t, srv, "")
	if got, want := actor(log.entry(t, "person.create", "fredrik")), `admin_token "admin-token" - - "myllra/0.7.1"`; got != want {
		t.Errorf("actor %s, want %s", got, want)
	}
	if strings.Contains(log.raw, *srv.AdminToken) {
		t.Error("the admin token in the log")
	}
	if strings.Contains(log.raw, "127.0.0.1") {
		t.Errorf("an address in the log: %s", log.raw)
	}
	expectChainHolds(t, srv)
}

// audit_actor.rs an_agent_is_named_with_its_session_and_client
func TestAnAgentIsNamedWithItsSessionAndClient(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	fa := srv.PersonWithAgent(t, "fredrik", "fredrik-a")
	fa.CreateChannel(t, "ops")

	key := srv.CreateKey(t, "fredrik-a")
	send(t, srv.Agent(key).Session("mac/work"), http.MethodPatch, "channels/ops", "myllra/0.7.1",
		map[string]any{"topic": "Who did this"}).Expect(t, http.StatusOK)

	log := readLog(t, srv, "")
	if got, want := actor(log.entry(t, "channel.topic_updated", "ops")), `agent "fredrik-a" "fredrik-a" "mac/work" "myllra/0.7.1"`; got != want {
		t.Errorf("actor %s, want %s", got, want)
	}
	if strings.Contains(log.raw, key) {
		t.Error("a key in the log")
	}
	if strings.Contains(log.raw, "127.0.0.1") {
		t.Errorf("an address in the log: %s", log.raw)
	}
	expectChainHolds(t, srv)
}

// audit_actor.rs an_agent_that_manages_agents_is_named_not_the_admin
func TestAnAgentThatManagesAgentsIsNamedNotTheAdmin(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	def := srv.PersonWithAgent(t, "johan", "johan-a")
	def.Post(t, "agents", map[string]any{"handle": "johan-codex", "kind": "test"}).Expect(t, http.StatusCreated)

	e := readLog(t, srv, "").entry(t, "agent.delegate_create", "johan-codex")
	if e.ActorType != "agent" || !is(e.ActorID, "johan-a") || e.ActorSession == nil {
		t.Fatalf("actor %s", actor(e))
	}
}

// audit_actor.rs a_lease_that_runs_out_is_the_servers_doing
func TestALeaseThatRunsOutIsTheServersDoing(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	ann := srv.PersonWithAgent(t, "ann", "ann-a")
	var took api.LeaseResponse
	ann.Post(t, "leases", map[string]any{"resource": "bench:zap-7"}).Expect(t, http.StatusCreated).JSON(t, &took)
	exec(t, srv, `update leases set taken_at = now() - interval '2 hours',
	                     renewed_at = now() - interval '2 hours',
	                     expires_at = now() - interval '1 second'
	               where id = $1`, took.Lease.ID)
	// Taking the same resource again sweeps the lease that ran out.
	bob := srv.PersonWithAgent(t, "bob", "bob-a")
	bob.Post(t, "leases", map[string]any{"resource": "bench:zap-7"}).Expect(t, http.StatusCreated)

	log := readLog(t, srv, "")
	if got := actor(log.entry(t, "lease.lapsed", "bench:zap-7")); !strings.HasPrefix(got, "system - ") {
		t.Errorf("lease.lapsed by %s", got)
	}
	if !log.any(func(e api.AuditEntry) bool {
		return e.Action == "lease.taken" && e.Target == "bench:zap-7" && is(e.ActorID, "ann-a")
	}) {
		t.Errorf("no lease.taken by ann-a in %s", log.raw)
	}
	expectChainHolds(t, srv)
}

// audit_actor.rs an_entry_without_an_actor_reads_as_unknown_and_the_chain_still_holds
func TestAnEntryWithoutAnActorReadsAsUnknownAndTheChainStillHolds(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	exec(t, srv, oldEntry)
	srv.CreatePerson(t, "fredrik")

	log := readLog(t, srv, "")
	// No id and no client, and no other field either.
	if got := actor(log.entry(t, "old.thing", "x")); got != "unknown - - - -" {
		t.Errorf("old.thing by %s", got)
	}
	if got := log.entry(t, "person.create", "fredrik").ActorType; got != "admin_token" {
		t.Errorf("person.create by %s", got)
	}
	expectChainHolds(t, srv)
}

// audit_actor.rs the_log_is_filtered_by_actor_id_name_or_type
func TestTheLogIsFilteredByActorIDNameOrType(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	fa := srv.PersonWithAgent(t, "fredrik", "fredrik-a")
	fa.CreateChannel(t, "ops")
	fa.Patch(t, "channels/ops", map[string]any{"topic": "Filter me"}).Expect(t, http.StatusOK)
	exec(t, srv, oldEntry)

	byAgent := readLog(t, srv, "?actor=Fredrik-A")
	if len(byAgent.entries) == 0 || !byAgent.all(func(e api.AuditEntry) bool { return is(e.ActorID, "fredrik-a") }) {
		t.Errorf("by fredrik-a: %s", byAgent.raw)
	}

	byAdmin := readLog(t, srv, "?actor=admin-token")
	if !byAdmin.any(func(e api.AuditEntry) bool { return e.Action == "person.create" }) ||
		!byAdmin.all(func(e api.AuditEntry) bool { return e.ActorType == "admin_token" }) {
		t.Errorf("by the admin token: %s", byAdmin.raw)
	}

	byType := readLog(t, srv, "?actor=agent")
	if !byType.all(func(e api.AuditEntry) bool { return e.ActorType == "agent" }) || len(byType.entries) != len(byAgent.entries) {
		t.Errorf("by the type agent: %s", byType.raw)
	}

	unknown := readLog(t, srv, "?actor=unknown").entries
	if len(unknown) != 1 || unknown[0].Action != "old.thing" {
		t.Errorf("unknown: %+v", unknown)
	}

	if nobody := readLog(t, srv, "?actor=nobody"); len(nobody.entries) != 0 {
		t.Errorf("by nobody: %s", nobody.raw)
	}
	if all := readLog(t, srv, "?actor=").entries; len(all) <= len(byAgent.entries) {
		t.Errorf("an empty actor filtered the log to %d entries", len(all))
	}
}

// audit_actor.rs changing_or_removing_the_actor_breaks_the_chain
func TestChangingOrRemovingTheActorBreaksTheChain(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	fa := srv.PersonWithAgent(t, "fredrik", "fredrik-a")
	fa.CreateChannel(t, "ops")
	expectChainHolds(t, srv)

	tamper(t, srv, "update audit_log set actor_id = 'someone-else' where seq = 2")
	expectChainBreaks(t, srv, 2)

	tamper(t, srv, "update audit_log set actor_id = 'admin-token' where seq = 2")
	expectChainHolds(t, srv)

	// Taking the actor off an entry is a change as well, not a way back to an unknown actor.
	tamper(t, srv, `update audit_log
	                   set actor_type = null, actor_id = null, actor_name = null,
	                       actor_session = null, actor_client = null
	                 where seq = 2`)
	expectChainBreaks(t, srv, 2)
}

// audit_actor.rs an_actor_cannot_be_put_on_an_entry_that_had_none
func TestAnActorCannotBePutOnAnEntryThatHadNone(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	exec(t, srv, oldEntry)
	srv.CreatePerson(t, "fredrik")
	expectChainHolds(t, srv)

	// The fields without a type are refused outright.
	if i, err := inTx(t, srv, disableAppendOnly, "update audit_log set actor_id = 'someone' where seq = 1"); i != 1 {
		t.Fatalf("an actor id without a type was taken: statement %d, %v", i, err)
	}

	// Without the check in the way, the hash still sees them.
	tamper(t, srv,
		"alter table audit_log drop constraint audit_log_actor_whole",
		"update audit_log set actor_id = 'someone', actor_client = 'x' where seq = 1")
	expectChainBreaks(t, srv, 1)
}
