package core_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/apierr"
	"github.com/srcfl/myllra/internal/core"
	"github.com/srcfl/myllra/internal/db"
	"github.com/srcfl/myllra/internal/testkit"
)

// The flows of tests/partner_gate.rs that live in this unit, driven through core.Service with
// rows seeded straight into a fresh test database.

type partnerWorld struct {
	t       *testing.T
	ctx     context.Context
	db      *db.DB
	s       *core.Service
	admin   core.Admin
	channel core.ChannelRef
}

func newPartnerWorld(t *testing.T) *partnerWorld {
	t.Helper()
	t.Parallel()
	d := testkit.NewDB(t)
	return &partnerWorld{t: t, ctx: context.Background(), db: d, s: core.New(core.Deps{DB: d}), admin: core.NewAdmin(nil)}
}

func (w *partnerWorld) exec(sql string, args ...any) {
	w.t.Helper()
	if _, err := w.db.Pool.Exec(w.ctx, sql, args...); err != nil {
		w.t.Fatalf("%s: %v", sql, err)
	}
}

func (w *partnerWorld) id(sql string, args ...any) int64 {
	w.t.Helper()
	var id int64
	if err := w.db.Pool.QueryRow(w.ctx, sql, args...).Scan(&id); err != nil {
		w.t.Fatalf("%s: %v", sql, err)
	}
	return id
}

// person adds a host person, or a person of the partner org.
func (w *partnerWorld) person(handle string, partnerOrg *int64) int64 {
	return w.id(`insert into persons (handle, name, partner_org_id) values ($1, $1, $2) returning id`, handle, partnerOrg)
}

// agent adds an agent for the person and gives it back as a caller.
func (w *partnerWorld) agent(handle string, owner int64, scopes ...string) *core.Caller {
	w.t.Helper()
	if len(scopes) == 0 {
		scopes = []string{"read", "write"}
	}
	c := &core.Caller{Handle: handle, Name: handle, OwnerID: owner, Session: "default", Scopes: scopes}
	var expires any
	if err := w.db.Pool.QueryRow(w.ctx, `select p.handle, p.name, p.partner_org_id, po.slug from persons p
	        left join partner_orgs po on po.id = p.partner_org_id where p.id = $1`, owner).
		Scan(&c.OwnerHandle, &c.OwnerName, &c.PartnerOrgID, &c.PartnerOrg); err != nil {
		w.t.Fatal(err)
	}
	if c.PartnerOrgID != nil {
		expires = "2099-01-01T00:00:00Z"
	}
	c.AgentID = w.id(`insert into agents (handle, name, owner_id, scopes, expires_at) values ($1, $1, $2, $3, $4::timestamptz) returning id`,
		handle, owner, scopes, expires)
	return c
}

// partner makes partner org acme, owned by owner when given, with its channel partner:acme.
func (w *partnerWorld) partner(owner *string) int64 {
	w.t.Helper()
	got, err := w.s.AdminCreatePartner(w.ctx, w.admin, api.CreatePartnerRequest{Org: "acme", Name: "Acme Energy", Owner: owner, Restricted: true})
	if err != nil {
		w.t.Fatal(err)
	}
	if got.Channel == nil || got.Channel.Name != "partner:acme" || got.Channel.Kind != api.ChannelPartner || got.Partner.Org != "acme" {
		w.t.Fatalf("%+v", got)
	}
	org := w.id(`select id from partner_orgs where slug = 'acme'`)
	w.channel = core.ChannelRef{ID: w.id(`select id from channels where name = 'partner:acme'`), Name: "partner:acme", Kind: api.ChannelPartner, PartnerOrgID: &org}
	return org
}

func (w *partnerWorld) post(c *core.Caller, text string, clientID *string) (api.PostResponse, bool, error) {
	return w.s.PostPartnerMessage(w.ctx, c, w.channel, api.PostRequest{Text: text, ClientID: clientID})
}

func (w *partnerWorld) auditActions() []string {
	w.t.Helper()
	rows, err := w.db.Pool.Query(w.ctx, `select action || ' ' || detail::text from audit_log order by id`)
	if err != nil {
		w.t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			w.t.Fatal(err)
		}
		out = append(out, s)
	}
	return out
}

func (w *partnerWorld) hasAudit(action string) bool {
	for _, a := range w.auditActions() {
		if strings.HasPrefix(a, action+" ") {
			return true
		}
	}
	return false
}

func (w *partnerWorld) messagesIn(channel int64) int64 {
	return w.id(`select count(*) from messages where channel_id = $1`, channel)
}

func errorIs(t *testing.T, err error, status int, code, contains string) {
	t.Helper()
	var e *apierr.Error
	if !errors.As(err, &e) || e.Status != status || e.Code != code || !strings.Contains(e.Message, contains) {
		t.Errorf("got %v, want %d %s with %q", err, status, code, contains)
	}
}

func str(s string) *string { return &s }

func TestPartnerOutboundPendingUntilRelease(t *testing.T) {
	w := newPartnerWorld(t)
	fredrik := w.agent("fredrik-a", w.person("fredrik", nil))
	tobias := w.agent("tobias-a", w.person("tobias", nil))
	viktor := w.agent("viktor-a", w.person("viktor", nil))
	org := w.partner(str("fredrik"))
	acmeBot := w.agent("acme-bot", w.person("acme-ops", &org))

	// An empty allowlist denies by default: the post waits in the queue.
	posted, pending, err := w.post(tobias, "Site SE-01 schedule update", str("req-pending-1"))
	if err != nil || !pending || posted.Duplicate || posted.Gate == nil || posted.Gate.Verdict != api.GateYellow ||
		posted.Gate.Status != api.GatePending || *posted.Message.GateStatus != api.GatePending || posted.Message.ID != 0 {
		t.Fatalf("%+v %v %v", posted, pending, err)
	}
	gateID := posted.Gate.ID
	if w.messagesIn(w.channel.ID) != 0 {
		t.Fatal("a pending post reached the channel")
	}

	// The same client_id again is the same item.
	dup, pending, err := w.post(tobias, "Site SE-01 schedule update", str("req-pending-1"))
	if err != nil || !pending || !dup.Duplicate || dup.Gate == nil || dup.Gate.ID != gateID {
		t.Fatalf("%+v %v %v", dup, pending, err)
	}

	_, err = w.s.GateQueue(w.ctx, core.AgentApprover(acmeBot), api.GateQueueQuery{})
	errorIs(t, err, 403, api.CodeForbidden, "Partner organisation agents cannot access")
	q, err := w.s.GateQueue(w.ctx, core.AgentApprover(viktor), api.GateQueueQuery{})
	if err != nil || len(q.Items) != 0 {
		t.Fatalf("viktor sees %+v %v", q, err)
	}
	_, err = w.s.Decide(w.ctx, core.AgentApprover(viktor), gateID, core.GateAction{Kind: core.GateActionRelease})
	errorIs(t, err, 404, api.CodeNotFound, "that you own.")

	q, err = w.s.GateQueue(w.ctx, core.AgentApprover(fredrik), api.GateQueueQuery{})
	if err != nil || len(q.Items) != 1 || q.Items[0].ID != gateID {
		t.Fatalf("fredrik sees %+v %v", q, err)
	}
	released, err := w.s.Decide(w.ctx, core.AgentApprover(fredrik), gateID, core.GateAction{Kind: core.GateActionRelease, Note: str("  approved for partner ")})
	if err != nil || released.Item.Status != api.GateReleased || released.Item.DecisionNote != "approved for partner" ||
		released.Message == nil || released.Message.ID == 0 || released.Message.Text != "Site SE-01 schedule update" ||
		released.Message.UntrustedExternal || *released.Item.MessageID != released.Message.ID || *released.Item.DecidedBy != "fredrik-a" ||
		*released.Item.ReleasedText != "Site SE-01 schedule update" || released.Item.DecidedAt == nil {
		t.Fatalf("%+v %v", released, err)
	}
	_, err = w.s.Decide(w.ctx, core.AgentApprover(fredrik), gateID, core.GateAction{Kind: core.GateActionRelease})
	errorIs(t, err, 409, api.CodeConflict, "is already released; only pending items can be decided.")
	if w.messagesIn(w.channel.ID) != 1 {
		t.Fatal("the release did not reach the channel")
	}

	// A repeat after the release answers with the published message.
	dup, pending, err = w.post(tobias, "Site SE-01 schedule update", str("req-pending-1"))
	if err != nil || pending || !dup.Duplicate || dup.Message.ID != released.Message.ID || *dup.Message.GateStatus != api.GateReleased {
		t.Fatalf("%+v %v %v", dup, pending, err)
	}

	all, err := w.s.GateQueue(w.ctx, core.AdminApprover(w.admin), api.GateQueueQuery{Status: str("all"), Partner: str("partner:acme")})
	if err != nil || len(all.Items) != 1 {
		t.Fatalf("%+v %v", all, err)
	}
	if !w.hasAudit("gate.pending") || !w.hasAudit("gate.released") {
		t.Error(w.auditActions())
	}
	for _, a := range w.auditActions() {
		if strings.Contains(a, "Site SE-01") {
			t.Errorf("the audit log holds the text: %s", a)
		}
	}
}

func TestPartnerMaskAndStop(t *testing.T) {
	w := newPartnerWorld(t)
	fredrik := w.agent("fredrik-a", w.person("fredrik", nil))
	tobias := w.agent("tobias-a", w.person("tobias", nil))
	w.partner(str("fredrik"))

	one, _, err := w.post(tobias, "Battery at 18 kW for Customer 19121212-1212", nil)
	if err == nil {
		t.Fatalf("PII went out: %+v", one)
	}
	errorIs(t, err, 422, api.CodeGateBlocked, "pii detected: Swedish personal identity number")
	if !w.hasAudit("gate.blocked") {
		t.Error(w.auditActions())
	}
	blocked, err := w.s.GateQueue(w.ctx, core.AgentApprover(fredrik), api.GateQueueQuery{Status: str("blocked")})
	if err != nil || len(blocked.Items) != 1 || blocked.Items[0].Text != "Battery at 18 kW for Customer [pii removed]" {
		t.Fatalf("a blocked item keeps only its masked preview: %+v %v", blocked, err)
	}

	toMask, _, err := w.post(tobias, "Battery output 18 kW, margin 12%", nil)
	if err != nil {
		t.Fatal(err)
	}
	toStop, _, err := w.post(tobias, "Internal pricing notes", nil)
	if err != nil {
		t.Fatal(err)
	}

	// A mask text that still leaks is refused and the item stays pending.
	_, err = w.s.Decide(w.ctx, core.AgentApprover(fredrik), toMask.Gate.ID, core.GateAction{Kind: core.GateActionMask, Text: str("mail bob@example.com")})
	errorIs(t, err, 422, api.CodeGateBlocked, "masked text still contains email address")
	// The admin is no agent: the item names no decider, the audit entry names "admin".
	masked, err := w.s.Decide(w.ctx, core.AdminApprover(w.admin), toMask.Gate.ID, core.GateAction{Kind: core.GateActionMask, Text: str("Battery output 18 kW")})
	if err != nil || masked.Item.Status != api.GateMasked || *masked.Item.ReleasedText != "Battery output 18 kW" ||
		masked.Message == nil || masked.Message.Text != "Battery output 18 kW" || masked.Item.DecidedBy != nil {
		t.Fatalf("%+v %v", masked, err)
	}
	stopped, err := w.s.Decide(w.ctx, core.AgentApprover(fredrik), toStop.Gate.ID, core.GateAction{Kind: core.GateActionStop, Note: str("not for partners")})
	if err != nil || stopped.Item.Status != api.GateStopped || stopped.Message != nil || stopped.Item.DecisionNote != "not for partners" {
		t.Fatalf("%+v %v", stopped, err)
	}
	if w.messagesIn(w.channel.ID) != 1 {
		t.Error("only the masked text reaches the channel")
	}
	if !w.hasAudit("gate.masked") || !w.hasAudit("gate.stopped") {
		t.Error(w.auditActions())
	}
}

// A decision needs one database connection, the one its transaction holds: with a pool of one, a
// decision that asked for another would wait for itself.
func TestPartnerADecisionTakesOneConnection(t *testing.T) {
	w := newPartnerWorld(t)
	tobias := w.agent("tobias-a", w.person("tobias", nil))
	viktor := w.agent("viktor-a", w.person("viktor", nil))
	org := w.partner(nil)
	acmeBot := w.agent("acme-bot", w.person("acme-ops", &org))

	one, err := db.Open(w.ctx, w.db.Pool.Config().ConnString(), 1)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(one.Close)
	s := core.New(core.Deps{DB: one})
	for _, kind := range []string{core.GateActionRelease, core.GateActionMask} {
		posted, _, err := w.post(tobias, "@acme-bot Site SE-01 schedule update", nil)
		if err != nil || posted.Gate == nil || posted.Gate.Status != api.GatePending {
			t.Fatalf("%+v %v", posted, err)
		}
		ctx, cancel := context.WithTimeout(w.ctx, 5*time.Second)
		decided, err := s.Decide(ctx, core.AgentApprover(viktor), posted.Gate.ID, core.GateAction{Kind: kind})
		cancel()
		if err != nil {
			t.Errorf("%v: %v", kind, err)
			continue
		}
		if n := w.id(`select count(*) from messages where id = $1 and $2 = any(mention_agents)`, decided.Message.ID, acmeBot.AgentID); n != 1 {
			t.Errorf("%v: the message does not mention @acme-bot", kind)
		}
	}
}

func TestPartnerAllowlistGreenAndSecretRed(t *testing.T) {
	w := newPartnerWorld(t)
	w.person("fredrik", nil)
	tobias := w.agent("tobias-a", w.person("tobias", nil))
	w.partner(str("fredrik"))
	if _, err := w.s.AdminUpdateAllowlist(w.ctx, w.admin, "acme", api.PartnerAllowlist{
		AllowedTopics: []string{"grid-flex"}, AllowedFields: []string{"power_kw"}, AllowedObjects: []string{"site:se-*"},
	}); err != nil {
		t.Fatal(err)
	}
	green, pending, err := w.post(tobias, `{"topic":"grid-flex","object":"site:se-01","power_kw":42}`, str("g1"))
	if err != nil || pending || green.Gate == nil || green.Gate.Verdict != api.GateGreen || green.Gate.Status != api.GateReleased ||
		green.Message.ID == 0 || *green.Message.GateStatus != api.GateReleased || *green.Gate.MessageID != green.Message.ID {
		t.Fatalf("%+v %v %v", green, pending, err)
	}
	if !w.hasAudit("gate.auto_released") {
		t.Error(w.auditActions())
	}

	_, _, err = w.post(tobias, `{"topic":"grid-flex","object":"site:se-01","state":"sk-ant-api03-abcdefghijklmnopqrstuvwxyz0123456789"}`, str("r1"))
	errorIs(t, err, 422, api.CodeGateBlocked, "secret detected: sk-ant-")
	// Sent again, the blocked post is refused again with the reasons it was blocked for.
	_, _, err = w.post(tobias, "anything", str("r1"))
	errorIs(t, err, 422, api.CodeGateBlocked, "secret detected: sk-ant-")
	for _, a := range w.auditActions() {
		if strings.Contains(a, "abcdefghijklmnop") {
			t.Errorf("the audit log holds the secret: %s", a)
		}
	}
}

func TestPartnerNoSelfApproval(t *testing.T) {
	w := newPartnerWorld(t)
	tobiasID := w.person("tobias", nil)
	tobias := w.agent("tobias-a", tobiasID)
	tobias2 := w.agent("tobias-b", tobiasID)
	viktor := w.agent("viktor-a", w.person("viktor", nil))
	org := w.partner(nil)
	acmeBot := w.agent("acme-bot", w.person("acme-ops", &org))

	posted, _, err := w.post(tobias, "Site SE-01 schedule update", nil)
	if err != nil {
		t.Fatal(err)
	}
	id := posted.Gate.ID
	_, err = w.s.Decide(w.ctx, core.AgentApprover(tobias), id, core.GateAction{Kind: core.GateActionRelease})
	errorIs(t, err, 403, api.CodeForbidden, "the authoring agent cannot release")
	_, err = w.s.Decide(w.ctx, core.AgentApprover(tobias2), id, core.GateAction{Kind: core.GateActionStop})
	errorIs(t, err, 403, api.CodeForbidden, "none of the author's own agents")
	_, err = w.s.Decide(w.ctx, core.AgentApprover(acmeBot), id, core.GateAction{Kind: core.GateActionRelease})
	errorIs(t, err, 403, api.CodeForbidden, "Partner organisation agents cannot access")
	// With no owner, any other host person's agent decides.
	if _, err := w.s.GateItem(w.ctx, tobias, id); err == nil {
		t.Error("the author sees its item in the approval view")
	}
	item, err := w.s.GateItem(w.ctx, viktor, id)
	if err != nil || item.Item.ID != id {
		t.Fatalf("%+v %v", item, err)
	}
	if _, err := w.s.Decide(w.ctx, core.AgentApprover(viktor), id, core.GateAction{Kind: core.GateActionRelease}); err != nil {
		t.Fatal(err)
	}
}

// A merge moves the author's agent to another person after its item was queued. That person's
// agents may not decide it either: not in Go, not in the list, not in the trigger.
func TestPartnerNoSelfApprovalAfterAMerge(t *testing.T) {
	w := newPartnerWorld(t)
	alice := w.agent("alice-a", w.person("alice", nil))
	bob := w.agent("bob-bot", w.person("bob", nil))
	carol := w.agent("carol-a", w.person("carol", nil))
	w.partner(nil)

	posted, _, err := w.post(alice, "Plain prose for Acme from Alice", nil)
	if err != nil || posted.Gate == nil || posted.Gate.Status != api.GatePending {
		t.Fatalf("%+v %v", posted, err)
	}
	id := posted.Gate.ID
	queued := func(c *core.Caller) bool {
		t.Helper()
		got, err := w.s.GateQueue(w.ctx, core.AgentApprover(c), api.GateQueueQuery{})
		if err != nil {
			t.Fatal(err)
		}
		for _, item := range got.Items {
			if item.ID == id {
				return true
			}
		}
		return false
	}
	if !queued(bob) {
		t.Fatal("before the merge bob may decide alice's item")
	}

	if _, err := w.s.AdminMergePerson(w.ctx, w.admin, "alice", api.MergePersonRequest{Into: "bob"}); err != nil {
		t.Fatal(err)
	}
	if queued(bob) {
		t.Error("after the merge bob's queue offers him his own agent's item")
	}
	if _, err := w.s.GateItem(w.ctx, bob, id); err == nil {
		t.Error("after the merge bob sees the item in the approval view")
	}
	for _, kind := range []string{core.GateActionRelease, core.GateActionMask, core.GateActionStop} {
		_, err := w.s.Decide(w.ctx, core.AgentApprover(bob), id, core.GateAction{Kind: kind})
		errorIs(t, err, 403, api.CodeForbidden, "none of the author's own agents")
	}
	// The trigger refuses it too, for SQL that skips the server.
	if _, err := w.db.Pool.Exec(w.ctx, `update partner_gate_queue
	        set status = 'released', decided_by_agent_id = $2, decided_at = now() where id = $1`,
		id, bob.AgentID); err == nil || !strings.Contains(err.Error(), "self-approval by author owner agents is forbidden") {
		t.Fatalf("the trigger let bob release it: %v", err)
	}

	// Another host person still decides it.
	if !queued(carol) {
		t.Fatal("carol's queue lost the item")
	}
	got, err := w.s.Decide(w.ctx, core.AgentApprover(carol), id, core.GateAction{Kind: core.GateActionRelease})
	if err != nil || got.Item.Status != api.GateReleased {
		t.Fatalf("%+v %v", got.Item, err)
	}
}

func TestPartnerSidesInboundAndDone(t *testing.T) {
	w := newPartnerWorld(t)
	fredrik := w.agent("fredrik-a", w.person("fredrik", nil))
	tobias := w.agent("tobias-a", w.person("tobias", nil))
	org := w.partner(str("fredrik"))
	acmeBot := w.agent("acme-bot", w.person("acme-ops", &org))

	// Inbound from the partner goes straight in, marked untrusted.
	in, pending, err := w.post(acmeBot, "Hello from Acme", str("in-1"))
	if err != nil || pending || in.Gate != nil || in.Message.ID == 0 || !in.Message.UntrustedExternal {
		t.Fatalf("%+v %v %v", in, pending, err)
	}
	again, _, err := w.post(acmeBot, "Hello from Acme", str("in-1"))
	if err != nil || !again.Duplicate || again.Message.ID != in.Message.ID {
		t.Fatalf("%+v %v", again, err)
	}
	if !w.hasAudit("partner.inbound_message") {
		t.Error(w.auditActions())
	}

	// A done reply: the partner's own is inbound, a host one must pass the gate.
	if r, err := w.s.CheckPartnerDoneReply(w.ctx, acmeBot, w.channel.ID, "done"); err != nil || r == nil || !r.Inbound || r.PartnerOrg != "acme" {
		t.Fatalf("%+v %v", r, err)
	}
	_, err = w.s.CheckPartnerDoneReply(w.ctx, tobias, w.channel.ID, "free text reply")
	errorIs(t, err, 422, api.CodeGateReviewRequired, `post a reply to "partner:acme" for owner gate approval instead.`)
	_, err = w.s.CheckPartnerDoneReply(w.ctx, tobias, w.channel.ID, "AKIAIOSFODNN7EXAMPLE")
	errorIs(t, err, 422, api.CodeGateBlocked, "AWS access key id")

	// Partners: the partner sees its own org without the internals.
	mine, err := w.s.Partners(w.ctx, acmeBot)
	if err != nil || len(mine.Partners) != 1 || mine.Partners[0].Owner != nil || mine.Partners[0].Allowlist != nil {
		t.Fatalf("%+v %v", mine, err)
	}

	// Each side's switch stops posts and releases.
	pendingPost, _, err := w.post(tobias, "Site SE-01 schedule update", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.s.SetOwnSide(w.ctx, acmeBot, "acme", api.UpdatePartnerSideRequest{Enabled: false}); err != nil {
		t.Fatal(err)
	}
	_, _, err = w.post(tobias, "more", nil)
	errorIs(t, err, 403, api.CodeForbidden, `Partner channel "partner:acme" is currently disabled by the partner side.`)
	_, err = w.s.Decide(w.ctx, core.AgentApprover(fredrik), pendingPost.Gate.ID, core.GateAction{Kind: core.GateActionRelease})
	errorIs(t, err, 403, api.CodeForbidden, "disabled by the partner side; cannot release.")
	if _, err := w.s.SetOwnSide(w.ctx, acmeBot, "acme", api.UpdatePartnerSideRequest{Enabled: true}); err != nil {
		t.Fatal(err)
	}
	_, err = w.s.SetOwnSide(w.ctx, tobias, "acme", api.UpdatePartnerSideRequest{Enabled: false})
	errorIs(t, err, 403, api.CodeForbidden, "Only the partner channel's owner")
	if _, err := w.s.SetOwnSide(w.ctx, fredrik, "acme", api.UpdatePartnerSideRequest{Enabled: false}); err != nil {
		t.Fatal(err)
	}
	_, err = w.s.Decide(w.ctx, core.AgentApprover(fredrik), pendingPost.Gate.ID, core.GateAction{Kind: core.GateActionRelease})
	errorIs(t, err, 403, api.CodeForbidden, "disabled by the local side; re-enable it before releasing.")
	// A stop needs no open channel.
	if _, err := w.s.Decide(w.ctx, core.AgentApprover(fredrik), pendingPost.Gate.ID, core.GateAction{Kind: core.GateActionStop}); err != nil {
		t.Fatal(err)
	}
	if !w.hasAudit("partner.post_rejected_disabled") || !w.hasAudit("partner.side_updated") {
		t.Error(w.auditActions())
	}

	_, err = w.s.AdminCreatePartner(w.ctx, w.admin, api.CreatePartnerRequest{Org: "acme", Name: "Again", Restricted: true})
	errorIs(t, err, 409, api.CodeConflict, `A partner organisation named "acme" already exists.`)
	_, err = w.s.AdminSetLocalEnabled(w.ctx, w.admin, "nope", api.UpdatePartnerSideRequest{Enabled: true})
	errorIs(t, err, 404, api.CodeNotFound, `No partner organisation named "nope".`)
}
