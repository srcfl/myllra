package core

import (
	"testing"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/jsonx"
)

func TestAnEmptyChainHoldsAndHasNoHead(t *testing.T) {
	got := jsonx.MustMarshal(auditWalk{}.response())
	if string(got) != `{"ok":true,"entries":0,"head":null}` {
		t.Fatalf("got %s", got)
	}
}

func TestTheFirstBreakIsNamedWithItsReason(t *testing.T) {
	seq, id, hash := int64(5), int64(9), "ab"
	for reason, want := range map[string]api.AuditBreakReason{
		"gap":      api.AuditGap,
		"changed":  api.AuditChanged,
		"unlinked": api.AuditUnlinked,
	} {
		badSeq, badID, why := int64(3), int64(4), reason
		w := auditWalk{entries: 5, headSeq: &seq, headID: &id, headHash: &hash,
			badSeq: &badSeq, badID: &badID, badReason: &why}
		r := w.response()
		if r.OK || r.Broken == nil || r.Broken.Reason != want || r.Broken.Seq != 3 || r.Broken.ID != 4 {
			t.Fatalf("%s: got %+v", reason, r)
		}
	}
	w := auditWalk{entries: 5, headSeq: &seq, headID: &id, headHash: &hash}
	got := jsonx.MustMarshal(w.response())
	if string(got) != `{"ok":true,"entries":5,"head":{"seq":5,"id":9,"hash":"ab"}}` {
		t.Fatalf("got %s", got)
	}
}
