package core

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/apierr"
	"github.com/srcfl/myllra/internal/jsonx"
	"github.com/srcfl/myllra/internal/rules"
)

// partnerTestPorted runs f, which calls into another unit of the port, and reports false while
// that unit is still a stub, so that a test can skip until it is merged.
func partnerTestPorted(f func()) (ok bool) {
	defer func() {
		if r := recover(); r != nil {
			if s, isString := r.(string); !isString || !strings.HasPrefix(s, "not ported") {
				panic(r)
			}
			ok = false
		}
	}()
	f()
	return true
}

// wantAPIError fails t unless err is an *apierr.Error with that status and message.
func wantAPIError(t *testing.T, err error, status int, message string) {
	t.Helper()
	var e *apierr.Error
	if !errors.As(err, &e) || e.Status != status || e.Message != message {
		t.Errorf("got %v, want %d %q", err, status, message)
	}
}

func TestGateStatusFilter(t *testing.T) {
	str := func(s string) *string { return &s }
	for _, c := range []struct {
		in   *string
		want *string
	}{
		{nil, str("pending")},
		{str(""), str("pending")},
		{str("  pending\t"), str("pending")},
		{str("all"), nil},
		{str(" all "), nil},
		{str("released"), str("released")},
		{str("masked"), str("masked")},
		{str("stopped"), str("stopped")},
		{str("blocked"), str("blocked")},
	} {
		got, err := gateStatusFilter(c.in)
		if err != nil || (got == nil) != (c.want == nil) || (got != nil && *got != *c.want) {
			t.Errorf("gateStatusFilter(%v) = %v, %v", c.in, got, err)
		}
	}
	_, err := gateStatusFilter(str(" Pending\n"))
	wantAPIError(t, err, 400, `status must be pending, all, released, masked, stopped, or blocked, not "Pending".`)
	_, err = gateStatusFilter(str(`a"b`))
	wantAPIError(t, err, 400, `status must be pending, all, released, masked, stopped, or blocked, not "a\"b".`)
}

func TestGatePartnerFilter(t *testing.T) {
	if !partnerTestPorted(func() { _ = rules.NoNul("", "x") }) {
		t.Skip("needs internal/rules (unit leaves)")
	}
	str := func(s string) *string { return &s }
	for in, want := range map[string]string{"acme": "acme", " partner:acme ": "acme", "partner:": "", "partner:partner:x": "partner:x"} {
		got, err := gatePartnerFilter(str(in))
		if err != nil || got == nil || *got != want {
			t.Errorf("gatePartnerFilter(%q) = %v, %v", in, got, err)
		}
	}
	for _, in := range []*string{nil, str(""), str(" \t ")} {
		if got, err := gatePartnerFilter(in); got != nil || err != nil {
			t.Errorf("gatePartnerFilter(%v) = %v, %v", in, got, err)
		}
	}
	_, err := gatePartnerFilter(str("partner:a\x00"))
	wantAPIError(t, err, 400, "partner holds a NUL character (U+0000); take it out and send again.")
}

func TestApprover(t *testing.T) {
	host := &Caller{AgentID: 7, Handle: "fredrik-a", OwnerID: 3, OwnerHandle: "fredrik", Scopes: []string{"read", "write"}}
	org := int64(1)
	partner := &Caller{AgentID: 9, Handle: "acme-bot", OwnerID: 5, OwnerHandle: "acme-ops", Scopes: []string{"read", "write"}, PartnerOrgID: &org}
	reader := &Caller{AgentID: 8, Handle: "viktor-a", OwnerID: 4, Scopes: []string{"read"}}

	if err := AgentApprover(host).check("write"); err != nil {
		t.Error(err)
	}
	wantAPIError(t, AgentApprover(reader).check("write"), 403, `This agent or token lacks the "write" scope.`)
	wantAPIError(t, AgentApprover(partner).check("read"), 403, "Partner organisation agents cannot access the host outbound gate approval queue.")
	// The scope is checked before the side.
	wantAPIError(t, AgentApprover(&Caller{PartnerOrgID: &org}).check("read"), 403, `This agent or token lacks the "read" scope.`)
	if err := AdminApprover(NewAdmin(nil)).check("write"); err != nil {
		t.Error(err)
	}
	var e *apierr.Error
	if err := (Approver{}).check("read"); err == nil || errors.As(err, &e) {
		t.Errorf("an empty approver: %v", err)
	}

	if id, handle, owner := AgentApprover(host).decider(); id == nil || *id != 7 || handle != "fredrik-a" || owner != "fredrik" {
		t.Error(id, handle, owner)
	}
	if id, handle, owner := AdminApprover(NewAdmin(nil)).decider(); id != nil || handle != "admin" || owner != "admin" {
		t.Error(id, handle, owner)
	}
	wantAPIError(t, AgentApprover(host).notFound(12), 404, "No gate queue item 12 that you own.")
	wantAPIError(t, AdminApprover(NewAdmin(nil)).notFound(12), 404, "No gate queue item 12.")
}

// Decide checks what it can before it reads anything; a Service with no database shows that.
func TestDecideChecksFirst(t *testing.T) {
	s := New(Deps{})
	ctx := context.Background()
	reader := &Caller{AgentID: 8, Scopes: []string{"read"}}
	host := &Caller{AgentID: 7, Scopes: []string{"read", "write"}}

	_, err := s.Decide(ctx, AgentApprover(host), 1, GateAction{Kind: "approve"})
	var e *apierr.Error
	if err == nil || errors.As(err, &e) {
		t.Errorf("an unknown action: %v", err)
	}
	_, err = s.Decide(ctx, AgentApprover(reader), 1, GateAction{Kind: GateActionStop})
	wantAPIError(t, err, 403, `This agent or token lacks the "write" scope.`)
	_, err = s.GateQueue(ctx, AgentApprover(&Caller{}), api.GateQueueQuery{})
	wantAPIError(t, err, 403, `This agent or token lacks the "read" scope.`)

	if !partnerTestPorted(func() { _ = rules.NoNul("", "x") }) {
		t.Skip("needs internal/rules (unit leaves)")
	}
	long := strings.Repeat("ä", rules.MaxGateNoteChars+1)
	_, err = s.Decide(ctx, AdminApprover(NewAdmin(nil)), 1, GateAction{Kind: GateActionRelease, Note: &long})
	wantAPIError(t, err, 400, "note must be at most 500 characters.")
	// The note is trimmed before it is measured.
	padded := "  " + strings.Repeat("ä", rules.MaxGateNoteChars) + "  "
	if partnerTestPorted(func() { _ = RefuseSecrets("") }) {
		defer func() {
			// With the checks passed, the next step needs the database, which this Service has
			// not got.
			if r := recover(); r == nil {
				t.Error("a note of 500 characters did not pass the checks")
			}
		}()
		_, _ = s.Decide(ctx, AdminApprover(NewAdmin(nil)), 1, GateAction{Kind: GateActionRelease, Note: &padded})
	}
}

func testGateRow() *gateRow {
	owner, reply, created := int64(3), int64(40), time.Date(2026, 12, 8, 10, 0, 0, 123456000, time.UTC)
	return &gateRow{
		id: 7, partnerOrgID: 1, partnerOrg: "acme", partnerOwnerID: &owner,
		channelID: 2, channel: "partner:acme",
		authorAgentID: 11, authorAgent: "tobias-a", authorAgentName: "Tobias A",
		authorOwnerID: 4, authorOwner: "tobias", session: "default",
		replyTo: &reply, text: "Site SE-01 schedule update",
		verdict: "yellow", status: "pending", classifier: "layer1+stub",
		reasons:   []byte(`["partner allowlist is empty (default-deny)"]`),
		createdAt: created,
	}
}

func TestGateRowView(t *testing.T) {
	r := testGateRow()
	if !r.canView(&Caller{OwnerID: 3}) || r.canView(&Caller{OwnerID: 4}) || r.canView(&Caller{OwnerID: 5}) {
		t.Error("an owned partner: only its owner sees the item")
	}
	r.partnerOwnerID = nil
	if !r.canView(&Caller{OwnerID: 3}) || r.canView(&Caller{OwnerID: 4}) || !r.canView(&Caller{OwnerID: 5}) {
		t.Error("no owner: any host person but the author's sees the item")
	}

	// The wire bytes, as serde wrote them.
	item, err := jsonx.Marshal(testGateRow().item())
	if err != nil {
		t.Fatal(err)
	}
	want := `{"id":7,"partner_org":"acme","channel":"partner:acme","author_agent":"tobias-a","author_owner":"tobias",` +
		`"session":"default","reply_to":40,"ask":false,"text":"Site SE-01 schedule update","verdict":"yellow","status":"pending",` +
		`"classifier":"layer1+stub","reasons":["partner allowlist is empty (default-deny)"],"decision_note":"",` +
		`"created_at":"2026-12-08T10:00:00.123456Z"}`
	if string(item) != want {
		t.Errorf("item\n got %s\nwant %s", item, want)
	}
	preview, err := jsonx.Marshal(testGateRow().previewMessage())
	if err != nil {
		t.Fatal(err)
	}
	want = `{"id":0,"channel":"partner:acme","author":{"kind":"agent","handle":"tobias-a","name":"Tobias A","owner":"tobias","session":"default"},` +
		`"text":"Site SE-01 schedule update","reply_to":40,"ask":false,"mentions":[],"created_at":"2026-12-08T10:00:00.123456Z",` +
		`"redacted":false,"claim":null,"gate_status":"pending","gate_id":7}`
	if string(preview) != want {
		t.Errorf("preview\n got %s\nwant %s", preview, want)
	}

	// A decided item shows what was released, and words this build does not know read as unknown.
	r = testGateRow()
	released, mid, by := "Battery output 18 kW", int64(99), "fredrik-a"
	r.releasedText, r.messageID, r.decidedBy, r.status, r.verdict = &released, &mid, &by, "masked", "purple"
	r.reasons = []byte(`{"not":"a list"}`)
	got := r.item()
	if got.Status != api.GateMasked || got.Verdict != api.GateVerdictUnknown || got.Reasons != nil || *got.DecidedBy != by {
		t.Errorf("%+v", got)
	}
	if m := r.previewMessage(); m.ID != 99 || m.Text != released || *m.GateStatus != api.GateMasked {
		t.Errorf("%+v", m)
	}
	if strings.Contains(r.String(), "Site") {
		t.Error("the row's String shows its text")
	}
}

func TestPartnerRowView(t *testing.T) {
	owner := "fredrik"
	created := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)
	p := partnerRow{
		id: 1, slug: "acme", name: "Acme Energy", ownerHandle: &owner,
		localEnabled: true, partnerEnabled: true,
		allowlist: []byte(`{"allowed_topics":["grid-flex"],"allowed_fields":[],"allowed_objects":["site:*"],"extra":1}`),
		createdAt: created, updatedAt: created,
	}
	full, _ := jsonx.Marshal(p.info(false))
	want := `{"org":"acme","name":"Acme Energy","channel":"partner:acme","owner":"fredrik","local_enabled":true,"partner_enabled":true,` +
		`"allowlist":{"allowed_topics":["grid-flex"],"allowed_fields":[],"allowed_objects":["site:*"]},` +
		`"created_at":"2026-12-08T10:00:00Z","updated_at":"2026-12-08T10:00:00Z"}`
	if string(full) != want {
		t.Errorf("host view\n got %s\nwant %s", full, want)
	}
	redacted, _ := jsonx.Marshal(p.info(true))
	want = `{"org":"acme","name":"Acme Energy","channel":"partner:acme","local_enabled":true,"partner_enabled":true,` +
		`"created_at":"2026-12-08T10:00:00Z","updated_at":"2026-12-08T10:00:00Z"}`
	if string(redacted) != want {
		t.Errorf("partner view\n got %s\nwant %s", redacted, want)
	}
	p.allowlist = []byte(`{"allowed_topics":"nope"}`)
	if al := p.parsedAllowlist(); al.AllowedTopics != nil || al.AllowedFields != nil || al.AllowedObjects != nil {
		t.Errorf("an allowlist that does not read is empty: %+v", al)
	}

	if err := p.postable("partner:acme"); err != nil {
		t.Error(err)
	}
	p.partnerEnabled = false
	wantAPIError(t, p.postable("partner:acme"), 403, `Partner channel "partner:acme" is currently disabled by the partner side.`)
	wantAPIError(t, p.releasable("partner:acme"), 403, `Partner channel "partner:acme" is disabled by the partner side; cannot release.`)
	p.localEnabled = false
	wantAPIError(t, p.postable("partner:acme"), 403, `Partner channel "partner:acme" is currently disabled by the local side.`)
	wantAPIError(t, p.releasable("partner:acme"), 403, `Partner channel "partner:acme" is disabled by the local side; re-enable it before releasing.`)
}

func TestPartnerPostResponseRelaysNothing(t *testing.T) {
	created := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)
	m := api.Message{ID: 5, Channel: "partner:acme", Author: api.Author{Kind: api.AuthorAgent, Handle: "a", Name: "A", Owner: "o", Session: "default"},
		Text: "hi", CreatedAt: created, Mentions: []string{}}
	b, _ := jsonx.Marshal(partnerPostResponse(m, nil, false, nil))
	want := `{"message":{"id":5,"channel":"partner:acme","author":{"kind":"agent","handle":"a","name":"A","owner":"o","session":"default"},` +
		`"text":"hi","reply_to":null,"ask":false,"mentions":[],"created_at":"2026-12-08T10:00:00Z","redacted":false,"claim":null},` +
		`"unknown_mentions":[],"duplicate":false}`
	if string(b) != want {
		t.Errorf("\n got %s\nwant %s", b, want)
	}
	if s := (&partnerPost{channel: ChannelRef{Name: "partner:acme"}, text: "the secret text"}).String(); strings.Contains(s, "secret") {
		t.Error(s)
	}
}
