// Package auditchain holds the tests of tests/audit_chain.rs: the audit log's hash chain. Every
// entry names the hash of the one before it, and GET /api/v1/admin/audit/verify finds the first
// entry that was changed or taken out.
package auditchain

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/testkit"
)

// genesis is the prev_hash of the first entry.
var genesis = strings.Repeat("0", 64)

// touchBody is one audit entry's worth of change: a topic change on #ops.
func touchBody(n int) []byte { return fmt.Appendf(nil, `{"topic":"Topic %d"}`, n) }

// touch writes one audit entry.
func touch(t *testing.T, a *testkit.API, n int) {
	t.Helper()
	a.Send(t, http.MethodPatch, "channels/ops", touchBody(n)).Expect(t, http.StatusOK)
}

func verify(t *testing.T, srv *testkit.Server) api.AuditVerifyResponse {
	t.Helper()
	var v api.AuditVerifyResponse
	srv.Admin().Get(t, "admin/audit/verify").Expect(t, http.StatusOK).JSON(t, &v)
	return v
}

// opsWithEntries is a server where fredrik-a made #ops and changed its topic n times.
func opsWithEntries(t *testing.T, n int) (*testkit.Server, *testkit.API) {
	t.Helper()
	srv := testkit.Start(t)
	fa := srv.PersonWithAgent(t, "fredrik", "fredrik-a")
	fa.CreateChannel(t, "ops")
	for i := range n {
		touch(t, fa, i)
	}
	return srv, fa
}

// tamper runs sql, with seq as $1, with the append-only trigger out of the way, as someone with
// the database's credentials could.
func tamper(t *testing.T, srv *testkit.Server, sql string, seq int64) {
	t.Helper()
	err := srv.DB.InTx(context.Background(), func(tx pgx.Tx) error {
		ctx := context.Background()
		if _, err := tx.Exec(ctx, "alter table audit_log disable trigger audit_log_append_only"); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, sql, seq); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, "alter table audit_log enable trigger audit_log_append_only")
		return err
	})
	if err != nil {
		t.Fatalf("tamper with the log: %v", err)
	}
}

func brokenAt(t *testing.T, v api.AuditVerifyResponse, seq int64, reason api.AuditBreakReason) {
	t.Helper()
	if v.OK || v.Broken == nil || v.Broken.Seq != seq || v.Broken.Reason != reason {
		t.Fatalf("expected the chain to break at %d (%s): %+v %+v", seq, reason, v, v.Broken)
	}
}

func TestAnEmptyLogHoldsAndHasNoHead(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	v := verify(t, srv)
	if !v.OK || v.Entries != 0 || v.Head != nil || v.Broken != nil {
		t.Fatalf("%+v", v)
	}
}

func TestEachEntryNamesTheOneBeforeAndVerifyReportsTheHead(t *testing.T) {
	t.Parallel()
	srv, _ := opsWithEntries(t, 5)
	var log api.AuditResponse
	srv.Admin().Get(t, "admin/audit").Expect(t, http.StatusOK).JSON(t, &log)
	newest := log.Entries[0]
	v := verify(t, srv)
	if !v.OK || v.Entries != int64(len(log.Entries)) || v.Head == nil {
		t.Fatalf("%+v", v)
	}
	if h := *v.Head; h.Seq != newest.Seq || h.ID != newest.ID || h.Hash != newest.Hash || len(h.Hash) != 64 {
		t.Fatalf("the head is %+v, the newest entry %+v", h, newest)
	}

	// Newest first, one place apart, each a different hash.
	for i := 1; i < len(log.Entries); i++ {
		newer, older := log.Entries[i-1], log.Entries[i]
		if newer.Seq != older.Seq+1 || newer.Hash == older.Hash {
			t.Errorf("%d (%s) follows %d (%s)", newer.Seq, newer.Hash, older.Seq, older.Hash)
		}
	}
	var firstPrev string
	if err := srv.DB.Pool.QueryRow(context.Background(), "select prev_hash from audit_log where seq = 1").Scan(&firstPrev); err != nil {
		t.Fatal(err)
	}
	if firstPrev != genesis {
		t.Fatalf("the first entry's prev_hash is %s", firstPrev)
	}
}

func TestWhatAWriterSendsForTheChainFieldsIsReplaced(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	ctx := context.Background()
	if _, err := srv.DB.Pool.Exec(ctx, `insert into audit_log (action, target, seq, prev_hash, hash)
	     values ('test.forged', 'x', 99, 'forged', 'forged')`); err != nil {
		t.Fatal(err)
	}
	var seq int64
	var prev, hash string
	if err := srv.DB.Pool.QueryRow(ctx, "select seq, prev_hash, hash from audit_log").Scan(&seq, &prev, &hash); err != nil {
		t.Fatal(err)
	}
	if seq != 1 || prev != genesis || hash == "forged" {
		t.Fatalf("seq %d, prev_hash %s, hash %s", seq, prev, hash)
	}
	if v := verify(t, srv); !v.OK {
		t.Fatalf("%+v", v)
	}
}

func TestAChangedEntryBreaksTheChainWhereItWas(t *testing.T) {
	t.Parallel()
	srv, _ := opsWithEntries(t, 5)
	tamper(t, srv, `update audit_log set detail = '{"topic": "nothing happened"}' where seq = $1`, 3)
	brokenAt(t, verify(t, srv), 3, api.AuditChanged)

	// Writing a fresh hash for the changed entry only moves the break to the next one.
	tamper(t, srv, `update audit_log
	    set hash = audit_log_entry_hash_actor(
	            prev_hash, seq, action, target, detail, created_at,
	            actor_type, actor_id, actor_name, actor_session, actor_client)
	  where seq = $1`, 3)
	brokenAt(t, verify(t, srv), 4, api.AuditUnlinked)
}

func TestAnEntryTakenOutOfTheMiddleLeavesAGap(t *testing.T) {
	t.Parallel()
	srv, _ := opsWithEntries(t, 4)
	tamper(t, srv, "delete from audit_log where seq = $1", 2)
	brokenAt(t, verify(t, srv), 3, api.AuditGap)
}

func TestWritersAtTheSameMomentKeepOneChain(t *testing.T) {
	t.Parallel()
	srv, fa := opsWithEntries(t, 0)
	before := verify(t, srv).Entries
	const writers = 20
	reqs := make([]*http.Request, writers)
	for n := range reqs {
		reqs[n] = fa.Request(t, http.MethodPatch, "channels/ops", touchBody(n))
	}
	answers := make(chan error, writers)
	for _, req := range reqs {
		go func() {
			resp, err := fa.Try(req)
			if err == nil && resp.Status != http.StatusOK {
				err = fmt.Errorf("expected 200, got %s", resp)
			}
			answers <- err
		}()
	}
	for range reqs {
		if err := <-answers; err != nil {
			t.Error(err)
		}
	}
	v := verify(t, srv)
	if !v.OK || v.Entries != before+writers || v.Head == nil || v.Head.Seq != before+writers {
		t.Fatalf("%d entries before, then %+v %+v", before, v, v.Head)
	}
}
