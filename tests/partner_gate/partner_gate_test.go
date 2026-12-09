// Package partnergate holds the tests of tests/partner_gate.rs: partner channels
// (partner:<org>), outbound gate enforcement, the owner's approval queue (REST and MCP), inbound
// untrusted_external marking, webhook opt-in, the independent kill switches of each side, the
// append-only audit log, and the security invariants S1–S4.
package partnergate

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/jsonx"
	"github.com/srcfl/myllra/internal/testkit"
)

// toAcme is where a post to the partner channel of acme goes.
const toAcme = "channels/partner:acme/messages"

// fakeKey is a secret the gate and the secret scanner know.
const fakeKey = "sk-ant-api03-abcdefghijklmnopqrstuvwxyz0123456789"

// createPartner makes the partner organisation org, owned by the host person owner, with an
// allowlist when one is given.
func createPartner(t *testing.T, srv *testkit.Server, org, name, owner string, allowlist map[string]any) api.PartnerResponse {
	t.Helper()
	body := map[string]any{"org": org, "name": name, "owner": owner}
	if allowlist != nil {
		body["allowlist"] = allowlist
	}
	var made api.PartnerResponse
	srv.Admin().Post(t, "admin/partners", body).Expect(t, http.StatusCreated).JSON(t, &made)
	return made
}

// addMember makes agent a member of a restricted channel.
func addMember(t *testing.T, srv *testkit.Server, channel, agent string) {
	t.Helper()
	srv.Admin().Put(t, "admin/channels/"+channel+"/members/"+agent).Expect(t, http.StatusNoContent)
}

// partnerAgent makes person a person of the partner organisation org, with the agent, which
// joins partner:<org>.
func partnerAgent(t *testing.T, srv *testkit.Server, org, person, agent string) *testkit.API {
	t.Helper()
	srv.Admin().Post(t, "admin/persons", map[string]any{
		"handle":      person,
		"name":        "Partner " + person,
		"partner_org": org,
	}).Expect(t, http.StatusCreated)
	return partnerAgentFor(t, srv, org, person, agent, true)
}

// partnerAgentFor makes an agent for a person of a partner organisation, the way a partner's
// agent must be made: with an end for the agent and one for its key. It checks the agent got a
// partner's scopes, and joins it to partner:<org> when join is set.
func partnerAgentFor(t *testing.T, srv *testkit.Server, org, person, agent string, join bool) *testkit.API {
	t.Helper()
	var created api.AgentResponse
	srv.Admin().Post(t, "admin/agents", map[string]any{
		"handle":     agent,
		"owner":      person,
		"kind":       "partner-test",
		"expires_at": inDays(30),
	}).Expect(t, http.StatusCreated).JSON(t, &created)
	if !slices.Equal(created.Agent.Scopes, []string{"read", "write"}) || created.Agent.ExpiresAt == nil {
		t.Fatalf("a partner agent: %+v", created.Agent)
	}

	var key api.KeyResponse
	srv.Admin().Post(t, "admin/agents/"+agent+"/keys", map[string]any{"expires_at": inDays(14)}).
		Expect(t, http.StatusCreated).JSON(t, &key)
	if key.Key.ExpiresAt == nil || key.Secret == nil {
		t.Fatalf("a partner agent's key: %+v", key.Key)
	}

	if join {
		addMember(t, srv, "partner:"+org, agent)
	}
	return srv.Agent(*key.Secret)
}

// inDays is the time n days from now, as RFC 3339.
func inDays(n int) string {
	return time.Now().UTC().Add(time.Duration(n) * 24 * time.Hour).Format(time.RFC3339Nano)
}

// post posts body to partner:acme, expects status and reads the answer.
func post(t *testing.T, a *testkit.API, status int, body map[string]any) api.PostResponse {
	t.Helper()
	var posted api.PostResponse
	a.Post(t, toAcme, body).Expect(t, status).JSON(t, &posted)
	return posted
}

// held posts text to partner:acme, expects the gate to hold it (202), and gives its gate item's
// id.
func held(t *testing.T, a *testkit.API, text string) int64 {
	t.Helper()
	posted := post(t, a, http.StatusAccepted, map[string]any{"text": text})
	if posted.Gate == nil {
		t.Fatalf("a held post without its gate item: %+v", posted)
	}
	return posted.Gate.ID
}

// decide takes a gate action on item id, expects 200 and reads the answer.
func decide(t *testing.T, a *testkit.API, id int64, action string, body map[string]any) api.GateActionResponse {
	t.Helper()
	var got api.GateActionResponse
	a.Post(t, fmt.Sprintf("gate/queue/%d/%s", id, action), body).Expect(t, http.StatusOK).JSON(t, &got)
	return got
}

// read is the messages a channel shows a.
func read(t *testing.T, a *testkit.API, channel string) []api.Message {
	t.Helper()
	var got api.MessagesResponse
	a.Get(t, "channels/"+channel+"/messages").Expect(t, http.StatusOK).JSON(t, &got)
	return got.Messages
}

// channelNames are the names of the channels a sees.
func channelNames(t *testing.T, a *testkit.API) []string {
	t.Helper()
	var got api.ChannelsResponse
	a.Get(t, "channels").Expect(t, http.StatusOK).JSON(t, &got)
	var names []string
	for _, c := range got.Channels {
		names = append(names, c.Name)
	}
	return names
}

// expectJSON fails t unless v is the JSON text want, as serde_json writes it.
func expectJSON(t *testing.T, v jsonx.Value, want string) {
	t.Helper()
	if got := v.String(); got != want {
		t.Fatalf("got %s, want %s", got, want)
	}
}

// mustFail fails t unless the SQL is refused, as the database's triggers and checks refuse it.
func mustFail(t *testing.T, srv *testkit.Server, why, sql string, args ...any) {
	t.Helper()
	if _, err := srv.DB.Pool.Exec(context.Background(), sql, args...); err == nil {
		t.Fatalf("the database let this through: %s", why)
	}
}

func TestPartnerChannelIsolationAndKillSwitches(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	fredrik := srv.PersonWithAgent(t, "fredrik", "fredrik-a")
	fredrik.CreateChannel(t, "internal")

	acme := createPartner(t, srv, "acme", "Acme Energy", "fredrik", nil)
	if p := acme.Partner; p.Org != "acme" || p.Channel != "partner:acme" || !p.LocalEnabled || !p.PartnerEnabled {
		t.Fatalf("%+v", p)
	}
	ch := acme.Channel
	if ch == nil {
		t.Fatal("no channel returned on create")
	}
	if ch.Kind != api.ChannelPartner || ch.PartnerOrg == nil || *ch.PartnerOrg != "acme" {
		t.Fatalf("%+v", ch)
	}
	if !ch.Restricted {
		t.Fatal("partner channels must default to restricted=true")
	}

	createPartner(t, srv, "beta", "Beta Grid", "fredrik", nil)
	addMember(t, srv, "partner:acme", "fredrik-a")

	acmeBot := partnerAgent(t, srv, "acme", "acme-ops", "acme-bot")
	betaBot := partnerAgent(t, srv, "beta", "beta-ops", "beta-bot")

	// Partner agents see only their own channel and their own partner:<org> channel.
	if names := channelNames(t, acmeBot); !slices.Equal(names, []string{"own-acme-ops", "partner:acme"}) {
		t.Fatal(names)
	}

	// Partner agents cannot see internal team channels or other partners' channels.
	acmeBot.Get(t, "channels/internal/messages").ExpectError(t, http.StatusNotFound, api.CodeNotFound)
	acmeBot.Get(t, "channels/partner:beta/messages").ExpectError(t, http.StatusNotFound, api.CodeNotFound)
	betaBot.Get(t, toAcme).ExpectError(t, http.StatusNotFound, api.CodeNotFound)

	// Partner agents cannot create internal team channels or incoming hooks.
	acmeBot.Post(t, "channels", map[string]any{"name": "sneaky"}).ExpectError(t, http.StatusForbidden, api.CodeForbidden)
	acmeBot.Post(t, "channels/partner:acme/hooks", map[string]any{"name": "alert"}).
		ExpectError(t, http.StatusForbidden, api.CodeForbidden)
	fredrik.Post(t, "channels/partner:acme/hooks", map[string]any{"name": "alert"}).
		ExpectError(t, http.StatusForbidden, api.CodeForbidden)

	// Partner `who` directory is scoped strictly to its own org.
	var who api.Who
	acmeBot.Get(t, "who").Expect(t, http.StatusOK).JSON(t, &who)
	if len(who.Persons) != 1 || who.Persons[0].Handle != "acme-ops" {
		t.Fatalf("%+v", who.Persons)
	}

	// Partner `GET /partners` only lists its own org and redacts host owner & allowlist.
	var partners api.PartnersResponse
	acmeBot.Get(t, "partners").Expect(t, http.StatusOK).JSON(t, &partners)
	if len(partners.Partners) != 1 {
		t.Fatalf("%+v", partners.Partners)
	}
	if p := partners.Partners[0]; p.Org != "acme" || p.Owner != nil || p.Allowlist != nil {
		t.Fatalf("%+v", p)
	}

	// side switches one side of the gate as a, and gives the partner as a sees it.
	side := func(a *testkit.API, enabled bool) api.PartnerInfo {
		t.Helper()
		var got api.PartnerResponse
		a.PutJSON(t, "partners/acme/side", map[string]any{"enabled": enabled}).Expect(t, http.StatusOK).JSON(t, &got)
		return got.Partner
	}

	// Partner disables its own side (requires only minimal `write` scope).
	if p := side(acmeBot, false); !p.LocalEnabled || p.PartnerEnabled || p.Owner != nil || p.Allowlist != nil {
		t.Fatalf("%+v", p)
	}

	// Neither side can post while partner side is disabled.
	acmeBot.Post(t, toAcme, map[string]any{"text": "hi"}).ExpectError(t, http.StatusForbidden, api.CodeForbidden)
	fredrik.Post(t, toAcme, map[string]any{"text": "hi"}).ExpectError(t, http.StatusForbidden, api.CodeForbidden)

	// Partner re-enables its own side.
	side(acmeBot, true)

	// Host disables local side; partner CANNOT re-enable local side.
	if p := side(fredrik, false); p.LocalEnabled || !p.PartnerEnabled {
		t.Fatalf("%+v", p)
	}
	if p := side(acmeBot, true); p.LocalEnabled || !p.PartnerEnabled {
		t.Fatalf("%+v", p)
	}
	acmeBot.Post(t, toAcme, map[string]any{"text": "blocked"}).ExpectError(t, http.StatusForbidden, api.CodeForbidden)

	// Host re-enables local side; partner can post inbound now.
	side(fredrik, true)
	acmeBot.Post(t, toAcme, map[string]any{"text": "back online"}).Expect(t, http.StatusCreated)
}

func TestOutboundDefaultDenyPendingInvisibleUntilRelease(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	fredrik := srv.PersonWithAgent(t, "fredrik", "fredrik-a")
	tobias := srv.PersonWithAgent(t, "tobias", "tobias-a")
	viktor := srv.PersonWithAgent(t, "viktor", "viktor-a")
	createPartner(t, srv, "acme", "Acme Energy", "fredrik", nil)
	addMember(t, srv, "partner:acme", "tobias-a")
	acmeBot := partnerAgent(t, srv, "acme", "acme-ops", "acme-bot")

	acmeBot.Follow(t, "partner:acme")
	acmeBot.StartCursor(t)

	// Outbound host post by Tobias with empty allowlist -> 202 Pending (Yellow).
	const text = "Site SE-01 schedule update"
	posted := post(t, tobias, http.StatusAccepted, map[string]any{"text": text, "client_id": "req-pending-1"})
	if posted.Duplicate || posted.Message.GateStatus == nil || *posted.Message.GateStatus != api.GatePending {
		t.Fatalf("%+v", posted)
	}
	gate := posted.Gate
	if gate == nil {
		t.Fatal("no gate item returned")
	}
	if gate.Verdict != api.GateYellow || gate.Status != api.GatePending {
		t.Fatalf("%+v", gate)
	}

	// Retrying with same client_id is idempotent (200 duplicate, same gate_id).
	dup := post(t, tobias, http.StatusOK, map[string]any{"text": text, "client_id": "req-pending-1"})
	if !dup.Duplicate || dup.Gate == nil || dup.Gate.ID != gate.ID {
		t.Fatalf("%+v", dup)
	}

	// Pending message is completely invisible to the partner (read AND wait).
	if got := read(t, acmeBot, "partner:acme"); len(got) != 0 {
		t.Fatalf("%+v", got)
	}
	if got := acmeBot.Wait(t, "timeout=0"); len(got.Messages) != 0 {
		t.Fatalf("%+v", got.Messages)
	}

	// Partner cannot access the host approval queue; unrelated host person cannot see/release it.
	acmeBot.Get(t, "gate/queue").ExpectError(t, http.StatusForbidden, api.CodeForbidden)
	var viktorQueue api.GateQueueResponse
	viktor.Get(t, "gate/queue").Expect(t, http.StatusOK).JSON(t, &viktorQueue)
	if len(viktorQueue.Items) != 0 {
		t.Fatalf("%+v", viktorQueue.Items)
	}
	release := fmt.Sprintf("gate/queue/%d/release", gate.ID)
	viktor.PostEmpty(t, release).ExpectError(t, http.StatusNotFound, api.CodeNotFound)

	// Owner (Fredrik, distinct from author Tobias) sees it in the approval queue and releases it.
	var queue api.GateQueueResponse
	fredrik.Get(t, "gate/queue").Expect(t, http.StatusOK).JSON(t, &queue)
	if len(queue.Items) != 1 || queue.Items[0].ID != gate.ID {
		t.Fatalf("%+v", queue.Items)
	}

	released := decide(t, fredrik, gate.ID, "release", map[string]any{"note": "approved for partner"})
	if released.Item.Status != api.GateReleased || released.Item.DecisionNote != "approved for partner" {
		t.Fatalf("%+v", released.Item)
	}
	published := released.Message
	if published == nil {
		t.Fatal("no published message returned")
	}
	if published.ID <= 0 || published.Text != text || published.UntrustedExternal {
		t.Fatalf("%+v", published)
	}

	// Second release attempt conflicts.
	fredrik.PostEmpty(t, release).ExpectError(t, http.StatusConflict, api.CodeConflict)

	// Now the partner receives it via BOTH `wait` (cursor did NOT skip it!) and `read`.
	waited := acmeBot.Wait(t, "timeout=0&ack=true")
	if len(waited.Messages) != 1 || waited.Messages[0].ID != published.ID || waited.Messages[0].Text != text {
		t.Fatalf("%+v", waited.Messages)
	}
	if got := read(t, acmeBot, "partner:acme"); len(got) != 1 {
		t.Fatalf("%+v", got)
	}

	// Audit log recorded gate.pending and gate.released without raw text.
	answer := srv.Admin().Get(t, "admin/audit").Expect(t, http.StatusOK)
	var audit api.AuditResponse
	answer.JSON(t, &audit)
	var actions []string
	for _, e := range audit.Entries {
		actions = append(actions, e.Action)
	}
	if !slices.Contains(actions, "gate.pending") || !slices.Contains(actions, "gate.released") {
		t.Fatal(actions)
	}
	if strings.Contains(string(answer.Body), text) {
		t.Fatal("the audit log holds the text of a gated message")
	}
}

func TestOutboundMaskAndStopViaRESTAndMCPTool(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	fredrik := srv.PersonWithAgent(t, "fredrik", "fredrik-a")
	tobias := srv.PersonWithAgent(t, "tobias", "tobias-a")
	createPartner(t, srv, "acme", "Acme Energy", "fredrik", nil)
	addMember(t, srv, "partner:acme", "tobias-a")
	acmeBot := partnerAgent(t, srv, "acme", "acme-ops", "acme-bot")

	// 1. REST mask action (authored by Tobias, decided by owner Fredrik).
	g1 := held(t, tobias, "Internal ticket #991: battery output 18 kW")

	// Masking with text containing a secret is blocked.
	fredrik.Post(t, fmt.Sprintf("gate/queue/%d/mask", g1), map[string]any{"text": "leak " + fakeKey}).
		ExpectError(t, http.StatusUnprocessableEntity, api.CodeGateBlocked)

	// Masking with clean replacement succeeds and delivers only masked text.
	masked := decide(t, fredrik, g1, "mask", map[string]any{"text": "Battery output 18 kW", "note": "removed internal ref"})
	if masked.Item.Status != api.GateMasked || masked.Message == nil || masked.Message.Text != "Battery output 18 kW" {
		t.Fatalf("%+v", masked)
	}

	// 2. REST stop action.
	g2 := held(t, tobias, "Confidential internal pricing")
	stopped := decide(t, fredrik, g2, "stop", map[string]any{"note": "never share pricing"})
	if stopped.Item.Status != api.GateStopped || stopped.Message != nil {
		t.Fatalf("%+v", stopped)
	}

	// 3. MCP `gate` tool: list, release, mask, stop.
	g3 := held(t, tobias, "MCP release payload")
	g4 := held(t, tobias, "MCP mask payload with secret-note")
	g5 := held(t, tobias, "MCP stop payload")

	listed := fredrik.CallTool(t, "gate", map[string]any{"action": "list", "partner": "acme"})
	expectJSON(t, listed.Get("isError"), "false")
	items, ok := listed.Get("structuredContent").Get("items").AsArray()
	if !ok {
		t.Fatalf("no items in %s", listed)
	}
	var ids []int64
	for _, item := range items {
		id, _ := item.Get("id").AsI64()
		ids = append(ids, id)
	}
	if !slices.Equal(ids, []int64{g3, g4, g5}) {
		t.Fatal(ids)
	}

	rel := fredrik.CallTool(t, "gate", map[string]any{"action": "release", "gate_id": g3, "note": "released via mcp"})
	expectJSON(t, rel.Get("isError"), "false")
	expectJSON(t, rel.Get("structuredContent").Get("item").Get("status"), `"released"`)

	msk := fredrik.CallTool(t, "gate", map[string]any{"action": "mask", "gate_id": g4, "text": "MCP sanitized payload"})
	expectJSON(t, msk.Get("isError"), "false")
	expectJSON(t, msk.Get("structuredContent").Get("item").Get("status"), `"masked"`)

	stp := fredrik.CallTool(t, "gate", map[string]any{"action": "stop", "gate_id": g5, "note": "stopped via mcp"})
	expectJSON(t, stp.Get("isError"), "false")
	expectJSON(t, stp.Get("structuredContent").Get("item").Get("status"), `"stopped"`)

	// Verify exactly what the partner can see in partner:acme.
	var texts []string
	for _, m := range read(t, acmeBot, "partner:acme") {
		texts = append(texts, m.Text)
	}
	if want := []string{"Battery output 18 kW", "MCP release payload", "MCP sanitized payload"}; !slices.Equal(texts, want) {
		t.Fatal(texts)
	}
}

func TestGateLayer1AllowlistGreenAndRedSecretPIIBlocking(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	fredrik := srv.PersonWithAgent(t, "fredrik", "fredrik-a")
	tobias := srv.PersonWithAgent(t, "tobias", "tobias-a")
	createPartner(t, srv, "acme", "Acme Energy", "fredrik", nil)
	addMember(t, srv, "partner:acme", "tobias-a")
	acmeBot := partnerAgent(t, srv, "acme", "acme-ops", "acme-bot")

	// Configure per-partner deterministic Layer 1 allowlist.
	srv.Admin().PutJSON(t, "admin/partners/acme/allowlist", map[string]any{
		"allowed_topics":  []string{"grid-flex"},
		"allowed_fields":  []string{"power_kw", "state"},
		"allowed_objects": []string{"site:se-*"},
	}).Expect(t, http.StatusOK)

	// 1. Allowlisted JSON -> Green -> 201 auto-released immediately.
	greenJSON := post(t, tobias, http.StatusCreated, map[string]any{
		"text": `{"topic":"grid-flex","object":"site:se-01","power_kw":42,"state":"ok"}`,
	})
	if s := greenJSON.Message.GateStatus; s == nil || *s != api.GateReleased {
		t.Fatalf("%+v", greenJSON.Message)
	}
	if g := greenJSON.Gate; g == nil || g.Verdict != api.GateGreen {
		t.Fatalf("%+v", g)
	}

	// 2. Allowlisted key: value lines -> Green -> 201 auto-released immediately.
	greenKV := post(t, tobias, http.StatusCreated, map[string]any{
		"text": "topic: grid-flex\nobject: site:se-02\npower_kw: 15\nstate: ok",
	})
	if g := greenKV.Gate; g == nil || g.Verdict != api.GateGreen {
		t.Fatalf("%+v", g)
	}

	// 3. Unallowlisted field -> Yellow -> 202 Pending (default-deny).
	yellow := post(t, tobias, http.StatusAccepted, map[string]any{
		"text": `{"topic":"grid-flex","object":"site:se-01","power_kw":42,"secret_margin":99}`,
	})
	if g := yellow.Gate; g == nil || g.Verdict != api.GateYellow || g.Status != api.GatePending {
		t.Fatalf("%+v", g)
	}

	// 4. Secret inside an otherwise allowlisted JSON -> Red -> 422 gate_blocked & logged.
	tobias.Post(t, toAcme, map[string]any{
		"text": `{"topic":"grid-flex","object":"site:se-01","state":"` + fakeKey + `"}`,
	}).ExpectError(t, http.StatusUnprocessableEntity, api.CodeGateBlocked)

	// 5. PII (email & Swedish personnummer) inside an allowlisted JSON -> Red -> 422
	// gate_blocked & logged.
	tobias.Post(t, toAcme, map[string]any{
		"text": `{"topic":"grid-flex","object":"site:se-01","state":"contact alice@sourceful.energy"}`,
	}).ExpectError(t, http.StatusUnprocessableEntity, api.CodeGateBlocked)
	tobias.Post(t, toAcme, map[string]any{
		"text": `{"topic":"grid-flex","object":"site:se-01","state":"pnr 19121212-1212"}`,
	}).ExpectError(t, http.StatusUnprocessableEntity, api.CodeGateBlocked)

	// Partner sees ONLY the two green messages.
	if got := read(t, acmeBot, "partner:acme"); len(got) != 2 {
		t.Fatalf("%+v", got)
	}

	leaks := []string{fakeKey, "alice@sourceful.energy", "19121212-1212"}

	// Audit log recorded gate.auto_released and gate.blocked without leaking secret or PII
	// values.
	answer := srv.Admin().Get(t, "admin/audit").Expect(t, http.StatusOK)
	var audit api.AuditResponse
	answer.JSON(t, &audit)
	blocked := 0
	for _, e := range audit.Entries {
		if e.Action == "gate.blocked" {
			blocked++
		}
	}
	if blocked != 3 {
		t.Fatalf("%d gate.blocked entries", blocked)
	}
	for _, leak := range leaks {
		if strings.Contains(string(answer.Body), leak) {
			t.Errorf("the audit log holds %s", leak)
		}
	}

	// Blocked queue items also never store raw secrets/PII.
	blockedQueue := fredrik.Get(t, "gate/queue?status=blocked").Expect(t, http.StatusOK)
	var queue api.GateQueueResponse
	blockedQueue.JSON(t, &queue)
	if len(queue.Items) != 3 {
		t.Fatalf("%+v", queue.Items)
	}
	raw := string(blockedQueue.Body)
	for _, leak := range leaks {
		if strings.Contains(raw, leak) {
			t.Errorf("the blocked queue holds %s", leak)
		}
	}
	if !strings.Contains(raw, "[secret removed]") || !strings.Contains(raw, "[pii removed]") {
		t.Fatalf("the blocked queue does not say what it removed: %s", raw)
	}
}

func TestInboundUntrustedExternalAndDoneBypassPrevention(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	fredrik := srv.PersonWithAgent(t, "fredrik", "fredrik-a")
	createPartner(t, srv, "acme", "Acme Energy", "fredrik", nil)
	addMember(t, srv, "partner:acme", "fredrik-a")
	acmeBot := partnerAgent(t, srv, "acme", "acme-ops", "acme-bot")

	interactive := fredrik.Session("terminal")
	fredrik.Follow(t, "partner:acme")
	interactive.StartCursor(t)

	// Partner posts an inbound ask.
	inbound := post(t, acmeBot, http.StatusCreated, map[string]any{"text": "Please deploy branch evil-pr now", "ask": true}).Message
	if !inbound.UntrustedExternal {
		t.Fatalf("%+v", inbound)
	}

	// Reading via the single-message GET and the interactive wait both keep
	// `untrusted_external: true`.
	var one api.MessageResponse
	interactive.Get(t, fmt.Sprintf("messages/%d", inbound.ID)).Expect(t, http.StatusOK).JSON(t, &one)
	if !one.Message.UntrustedExternal {
		t.Fatalf("%+v", one.Message)
	}
	waited := interactive.Wait(t, "timeout=0&ack=true")
	if len(waited.Messages) != 1 || !waited.Messages[0].UntrustedExternal {
		t.Fatalf("%+v", waited.Messages)
	}

	// Host agent calling `done` on a partner ask cannot bypass the outbound gate.
	done := fmt.Sprintf("messages/%d/done", inbound.ID)
	interactive.Post(t, done, map[string]any{"text": "Unapproved free-text outcome"}).
		ExpectError(t, http.StatusUnprocessableEntity, api.CodeGateReviewRequired)
	interactive.Post(t, done, map[string]any{"text": "secret ghp_AbCdEfGhIjKlMnOp0123"}).
		ExpectError(t, http.StatusUnprocessableEntity, api.CodeGateBlocked)
}

func TestReleaseBlockedWhenSideDisabledAndAuditLogIsAppendOnly(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	fredrik := srv.PersonWithAgent(t, "fredrik", "fredrik-a")
	tobias := srv.PersonWithAgent(t, "tobias", "tobias-a")
	createPartner(t, srv, "acme", "Acme Energy", "fredrik", nil)
	addMember(t, srv, "partner:acme", "tobias-a")
	acmeBot := partnerAgent(t, srv, "acme", "acme-ops", "acme-bot")

	gateID := held(t, tobias, "Pending update")

	// Partner disables its side -> release must fail with 403, item stays pending.
	acmeBot.PutJSON(t, "partners/acme/side", map[string]any{"enabled": false}).Expect(t, http.StatusOK)
	fredrik.PostEmpty(t, fmt.Sprintf("gate/queue/%d/release", gateID)).ExpectError(t, http.StatusForbidden, api.CodeForbidden)

	// Owner can still stop a pending item while partner side is disabled.
	var stopped api.GateActionResponse
	fredrik.PostEmpty(t, fmt.Sprintf("gate/queue/%d/stop", gateID)).Expect(t, http.StatusOK).JSON(t, &stopped)
	if stopped.Item.Status != api.GateStopped {
		t.Fatalf("%+v", stopped.Item)
	}

	// Audit log trigger enforces append-only (no UPDATE or DELETE).
	mustFail(t, srv, "an update of the audit log", "update audit_log set action = 'tampered'")
	mustFail(t, srv, "a delete from the audit log", "delete from audit_log")
}

// ---- Security Points S1–S4 ------------------------------------------------------------------

func TestS1PartnerRestrictedByDefaultAndIsolatesWhoMentionsAndRouting(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	fredrik := srv.PersonWithAgent(t, "fredrik", "fredrik-a")
	viktor := srv.PersonWithAgent(t, "viktor", "viktor-a")
	fredrik.Patch(t, "me/profile", map[string]any{"description": "Internal grid controller and secret deployment ops"}).
		Expect(t, http.StatusOK)
	fredrik.PutJSON(t, "me/skills/internal-printer", map[string]any{"about": "HQ printer"}).Expect(t, http.StatusOK)
	fredrik.StartCursor(t)

	// Record an internal routing event that must stay invisible to partner callers.
	viktor.Get(t, "route?to=fredrik&intent=grid+controller").Expect(t, http.StatusOK)
	viktor.Get(t, "route?to=nonexistent-internal-person&intent=secret+project").Expect(t, http.StatusOK)

	// S1: partner:<slug> defaults to restricted = true.
	created := createPartner(t, srv, "acme", "Acme Energy", "fredrik", nil)
	if created.Channel == nil || !created.Channel.Restricted {
		t.Fatalf("%+v", created.Channel)
	}
	addMember(t, srv, "partner:acme", "fredrik-a")

	// Non-member internal agent cannot see or read partner:acme.
	viktor.Get(t, toAcme).ExpectError(t, http.StatusNotFound, api.CodeNotFound)
	if slices.Contains(channelNames(t, viktor), "partner:acme") {
		t.Fatal("viktor sees partner:acme")
	}

	// Create two partner agents: acme-bot IS a channel member, acme-uninvited is NOT.
	acmeBot := partnerAgent(t, srv, "acme", "acme-ops", "acme-bot")
	uninvited := partnerAgentFor(t, srv, "acme", "acme-ops", "acme-uninvited", false)

	uninvited.Get(t, toAcme).ExpectError(t, http.StatusNotFound, api.CodeNotFound)
	if slices.Contains(channelNames(t, uninvited), "partner:acme") {
		t.Fatal("acme-uninvited sees partner:acme")
	}

	// S1: `who` (REST + MCP) hides all internal persons, agents, and skills.
	var who api.Who
	acmeBot.Get(t, "who").Expect(t, http.StatusOK).JSON(t, &who)
	if len(who.Persons) != 1 || who.Persons[0].Handle != "acme-ops" {
		t.Fatalf("%+v", who.Persons)
	}
	var whoSkill api.Who
	acmeBot.Get(t, "who?skill=internal-printer").Expect(t, http.StatusOK).JSON(t, &whoSkill)
	if len(whoSkill.Persons) != 0 {
		t.Fatalf("%+v", whoSkill.Persons)
	}

	mcpWho := acmeBot.CallTool(t, "who", map[string]any{})
	expectJSON(t, mcpWho.Get("isError"), "false")
	for _, internal := range []string{"fredrik", "viktor", "internal-printer"} {
		if strings.Contains(mcpWho.Get("structuredContent").String(), internal) {
			t.Errorf("MCP who shows a partner %s", internal)
		}
	}

	// S1: Mentions from a partner caller NEVER resolve internal persons, agents, or skills
	// (both in partner:acme and in own-acme-ops), while same-org partner handles resolve.
	for _, channel := range []string{"partner:acme", "own"} {
		var posted api.PostResponse
		acmeBot.Post(t, "channels/"+channel+"/messages", map[string]any{
			"text": "Probe @fredrik @fredrik-a @internal-printer @acme-uninvited",
		}).Expect(t, http.StatusCreated).JSON(t, &posted)
		if !slices.Equal(posted.Message.Mentions, []string{"acme-uninvited"}) ||
			!slices.Equal(posted.UnknownMentions, []string{"fredrik", "fredrik-a", "internal-printer"}) {
			t.Fatalf("%s: mentions %v, unknown %v", channel, posted.Message.Mentions, posted.UnknownMentions)
		}
	}

	// Internal Fredrik (who does NOT follow partner:acme) must NOT be woken by @fredrik,
	// @fredrik-a, or @internal-printer from the partner caller.
	if woken := fredrik.Wait(t, "timeout=0"); len(woken.Messages) != 0 {
		t.Fatalf("partner mention must never wake internal agents: %+v", woken.Messages)
	}

	// S1: Smart routing (REST + MCP + post to_person) and routing feedback are isolated.
	var route api.RouteResponse
	acmeBot.Get(t, "route?to=fredrik&intent=grid+controller").Expect(t, http.StatusOK).JSON(t, &route)
	if route.Outcome != api.RouteUnroutable || route.Person != nil || route.TargetAgent != nil || len(route.Candidates) != 0 {
		t.Fatalf("%+v", route)
	}

	mcpRoute := acmeBot.CallTool(t, "route", map[string]any{"to": "fredrik", "intent": "grid"})
	expectJSON(t, mcpRoute.Get("isError"), "false")
	expectJSON(t, mcpRoute.Get("structuredContent").Get("outcome"), `"unroutable"`)

	acmeBot.Post(t, "channels/own/messages", map[string]any{"text": "ping", "to_person": "fredrik"}).
		ExpectError(t, http.StatusNotFound, api.CodeNotFound)

	// Partner routing feedback must NEVER expose internal host routing events.
	feedback := acmeBot.Get(t, "routing/feedback?outcome=all").Expect(t, http.StatusOK)
	var events api.RoutingFeedbackResponse
	feedback.JSON(t, &events)
	for _, internal := range []string{"nonexistent-internal-person", "secret project", "viktor-a"} {
		if strings.Contains(string(feedback.Body), internal) {
			t.Errorf("routing feedback shows a partner %s", internal)
		}
	}

	// Partner can still route within its own partner org.
	var own api.RouteResponse
	acmeBot.Get(t, "route?to=acme-ops").Expect(t, http.StatusOK).JSON(t, &own)
	if own.Person == nil || *own.Person != "acme-ops" {
		t.Fatalf("%+v", own)
	}
}

func TestS2NoSelfApprovalByAuthorOrSamePersonAgentsOrPartner(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	fredrik := srv.PersonWithAgent(t, "fredrik", "fredrik-a")
	fredrikB := srv.NewAgent(t, "fredrik-b", "fredrik")
	tobias := srv.PersonWithAgent(t, "tobias", "tobias-a")
	tobiasB := srv.NewAgent(t, "tobias-b", "tobias")
	viktor := srv.PersonWithAgent(t, "viktor", "viktor-a")

	createPartner(t, srv, "acme", "Acme Energy", "fredrik", nil)
	addMember(t, srv, "partner:acme", "tobias-a")
	addMember(t, srv, "partner:acme", "fredrik-a")
	acmeBot := partnerAgent(t, srv, "acme", "acme-ops", "acme-bot")

	// 1. Tobias posts a pending outbound message (g1).
	g1 := held(t, tobias, "Unapproved note from Tobias")

	// Neither Tobias's authoring agent nor Tobias's other agent nor the partner can
	// release/mask/stop.
	for _, action := range []string{"release", "mask", "stop"} {
		path := fmt.Sprintf("gate/queue/%d/%s", g1, action)
		for _, a := range []*testkit.API{tobias, tobiasB, acmeBot} {
			a.PostEmpty(t, path).ExpectError(t, http.StatusForbidden, api.CodeForbidden)
		}
	}

	// MCP `gate` also enforces no self-approval.
	mcpSelf := tobias.CallTool(t, "gate", map[string]any{"action": "release", "gate_id": g1})
	expectJSON(t, mcpSelf.Get("isError"), "true")
	expectJSON(t, mcpSelf.Get("structuredContent").Get("error").Get("code"), `"forbidden"`)

	// Unrelated host person (Viktor) does not own partner:acme's approval queue.
	viktor.PostEmpty(t, fmt.Sprintf("gate/queue/%d/release", g1)).ExpectError(t, http.StatusNotFound, api.CodeNotFound)

	// Partner owner Fredrik (distinct from author Tobias) approves g1.
	var approved api.GateActionResponse
	fredrik.PostEmpty(t, fmt.Sprintf("gate/queue/%d/release", g1)).Expect(t, http.StatusOK).JSON(t, &approved)
	if approved.Item.Status != api.GateReleased {
		t.Fatalf("%+v", approved.Item)
	}

	// 2. Even if partner owner Fredrik's own agent posts a pending message (g2), NEITHER
	// fredrik-a NOR fredrik-b (another agent of Fredrik) can self-approve it.
	g2 := held(t, fredrik, "Unapproved note from Fredrik")
	for _, action := range []string{"release", "mask", "stop"} {
		path := fmt.Sprintf("gate/queue/%d/%s", g2, action)
		for _, a := range []*testkit.API{fredrik, fredrikB} {
			a.PostEmpty(t, path).ExpectError(t, http.StatusForbidden, api.CodeForbidden)
		}
	}

	// DB trigger also rejects raw SQL self-approval, double-transitions, and deletes.
	var fredrikBID int64
	if err := srv.DB.Pool.QueryRow(context.Background(), "select id from agents where handle = 'fredrik-b'").Scan(&fredrikBID); err != nil {
		t.Fatal(err)
	}
	mustFail(t, srv, "a self-approval in SQL",
		`update partner_gate_queue
            set status = 'released', decided_by_agent_id = $2, decided_at = now()
          where id = $1`, g2, fredrikBID)
	mustFail(t, srv, "a delete from the gate queue", "delete from partner_gate_queue where id = $1", g2)

	// Break-glass admin endpoint can decide g2.
	var adminQueue api.GateQueueResponse
	srv.Admin().Get(t, "admin/gate/queue?partner=acme").Expect(t, http.StatusOK).JSON(t, &adminQueue)
	if len(adminQueue.Items) != 1 || adminQueue.Items[0].ID != g2 {
		t.Fatalf("%+v", adminQueue.Items)
	}
	var adminReleased api.GateActionResponse
	srv.Admin().Post(t, fmt.Sprintf("admin/gate/queue/%d/release", g2), map[string]any{"note": "break-glass admin approval"}).
		Expect(t, http.StatusOK).JSON(t, &adminReleased)
	if adminReleased.Item.Status != api.GateReleased {
		t.Fatalf("%+v", adminReleased.Item)
	}

	// Double-transition via SQL also fails after release.
	mustFail(t, srv, "a second decision in SQL", "update partner_gate_queue set status = 'stopped' where id = $1", g2)
}

// A person merge moves the author's agent to the person merged into after its item was queued.
// That person's agents may not decide the item either, and their queue no longer offers it.
func TestS2NoSelfApprovalAfterAPersonMerge(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	alice := srv.PersonWithAgent(t, "alice", "alice-a")
	bob := srv.PersonWithAgent(t, "bob", "bob-bot")
	carol := srv.PersonWithAgent(t, "carol", "carol-a")
	// No owner: any host person but the author's decides.
	srv.Admin().Post(t, "admin/partners", map[string]any{"org": "acme", "name": "Acme Energy"}).
		Expect(t, http.StatusCreated)
	addMember(t, srv, "partner:acme", "alice-a")

	id := held(t, alice, "Plain prose for Acme from Alice")
	queue := func(a *testkit.API) []int64 {
		t.Helper()
		var got api.GateQueueResponse
		a.Get(t, "gate/queue").Expect(t, http.StatusOK).JSON(t, &got)
		ids := []int64{}
		for _, item := range got.Items {
			ids = append(ids, item.ID)
		}
		return ids
	}
	if got := queue(bob); !slices.Equal(got, []int64{id}) {
		t.Fatalf("before the merge bob's queue: %v", got)
	}

	srv.Admin().Post(t, "admin/persons/alice/merge", map[string]any{"into": "bob"}).Expect(t, http.StatusOK)

	// alice-a is bob's now, so bob-bot would approve his own agent's message.
	if got := queue(bob); len(got) != 0 {
		t.Errorf("after the merge bob's queue offers him his own agent's item: %v", got)
	}
	bob.Get(t, fmt.Sprintf("gate/queue/%d", id)).ExpectError(t, http.StatusNotFound, api.CodeNotFound)
	for _, action := range []string{"release", "mask", "stop"} {
		bob.PostEmpty(t, fmt.Sprintf("gate/queue/%d/%s", id, action)).ExpectError(t, http.StatusForbidden, api.CodeForbidden)
	}
	mcp := bob.CallTool(t, "gate", map[string]any{"action": "release", "gate_id": id})
	expectJSON(t, mcp.Get("structuredContent").Get("error").Get("code"), `"forbidden"`)
	var bobBotID int64
	if err := srv.DB.Pool.QueryRow(context.Background(), "select id from agents where handle = 'bob-bot'").Scan(&bobBotID); err != nil {
		t.Fatal(err)
	}
	mustFail(t, srv, "a release in SQL by the merged author's new person",
		`update partner_gate_queue
            set status = 'released', decided_by_agent_id = $2, decided_at = now()
          where id = $1`, id, bobBotID)

	// The item still waits, and carol releases it.
	if got := queue(carol); !slices.Equal(got, []int64{id}) {
		t.Fatalf("carol's queue: %v", got)
	}
	if released := decide(t, carol, id, "release", nil); released.Item.Status != api.GateReleased {
		t.Fatalf("%+v", released.Item)
	}
}

func TestS3PartnerAgentRequiresExpiresAtMinimalScopesAndStampsPartnerOrg(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	fredrik := srv.PersonWithAgent(t, "fredrik", "fredrik-a")
	createPartner(t, srv, "acme", "Acme Energy", "fredrik", nil)
	addMember(t, srv, "partner:acme", "fredrik-a")
	admin := srv.Admin()

	admin.Post(t, "admin/persons", map[string]any{"handle": "acme-ops", "name": "Acme Ops", "partner_org": "acme"}).
		Expect(t, http.StatusCreated)

	// Missing expires_at -> 400 invalid.
	admin.Post(t, "admin/agents", map[string]any{"handle": "acme-no-exp", "owner": "acme-ops"}).
		ExpectError(t, http.StatusBadRequest, api.CodeInvalid)

	// Past expires_at -> 400 invalid.
	admin.Post(t, "admin/agents", map[string]any{
		"handle":     "acme-past-exp",
		"owner":      "acme-ops",
		"expires_at": "2020-01-01T00:00:00Z",
	}).ExpectError(t, http.StatusBadRequest, api.CodeInvalid)

	// Excess scopes -> 400 invalid.
	future := inDays(7)
	for _, scopes := range [][]string{
		{"read", "write", "hooks"},
		{"read", "channels"},
		{"read", "agents"},
		{},
	} {
		admin.Post(t, "admin/agents", map[string]any{
			"handle":     "acme-bad-scope",
			"owner":      "acme-ops",
			"expires_at": future,
			"scopes":     scopes,
		}).ExpectError(t, http.StatusBadRequest, api.CodeInvalid)
	}

	// Valid partner agent defaults to minimal scopes ["read", "write"] and stores expires_at.
	acmeBot := partnerAgentFor(t, srv, "acme", "acme-ops", "acme-bot", true)

	// Attempting to escalate partner agent scopes via admin PUT is rejected; narrowing to
	// ["read"] works.
	admin.PutJSON(t, "admin/agents/acme-bot/scopes", map[string]any{"scopes": []string{"read", "write", "channels"}}).
		ExpectError(t, http.StatusBadRequest, api.CodeInvalid)
	admin.PutJSON(t, "admin/agents/acme-bot/scopes", map[string]any{"scopes": []string{"read"}}).
		Expect(t, http.StatusNoContent)
	admin.PutJSON(t, "admin/agents/acme-bot/scopes", map[string]any{"scopes": []string{"read", "write"}}).
		Expect(t, http.StatusNoContent)

	// Partner agent cannot mint delegated agents/keys for itself even as default agent.
	acmeBot.Post(t, "agents", map[string]any{"handle": "acme-rogue"}).ExpectError(t, http.StatusForbidden, api.CodeForbidden)

	// Cross-org person merge is rejected.
	admin.Post(t, "admin/persons/acme-ops/merge", map[string]any{"into": "fredrik"}).
		ExpectError(t, http.StatusBadRequest, api.CodeInvalid)

	// Partner agent cannot be added to an internal team channel.
	fredrik.CreateChannel(t, "internal")
	admin.Put(t, "admin/channels/internal/members/acme-bot").ExpectError(t, http.StatusBadRequest, api.CodeInvalid)

	// Caller (`GET /me`) and Message `Author::Agent` both stamp `partner_org: Some("acme")`.
	var me api.Me
	acmeBot.Get(t, "me").Expect(t, http.StatusOK).JSON(t, &me)
	if me.Owner.PartnerOrg == nil || *me.Owner.PartnerOrg != "acme" || me.Agent.ExpiresAt == nil {
		t.Fatalf("%+v", me)
	}

	inbound := post(t, acmeBot, http.StatusCreated, map[string]any{"text": "Hello from Acme"}).Message
	if a := inbound.Author; a.Kind != api.AuthorAgent || a.Handle != "acme-bot" || a.Owner != "acme-ops" ||
		a.PartnerOrg == nil || *a.PartnerOrg != "acme" {
		t.Fatalf("expected the agent acme-bot of acme, got %+v", a)
	}

	hostMsg := fredrik.Say(t, "internal", "Host message")
	if a := hostMsg.Author; a.Kind != api.AuthorAgent || a.PartnerOrg != nil {
		t.Fatalf("expected a host agent, got %+v", a)
	}

	// Direct DB guard blocks raw SQL insertion of partner agent without expires_at or with
	// extra scope.
	var acmePersonID int64
	if err := srv.DB.Pool.QueryRow(context.Background(), "select id from persons where handle = 'acme-ops'").Scan(&acmePersonID); err != nil {
		t.Fatal(err)
	}
	mustFail(t, srv, "a partner agent without an end",
		`insert into agents (handle, name, owner_id, scopes)
         values ('sql-no-exp', 'sql-no-exp', $1, array['read','write'])`, acmePersonID)
	mustFail(t, srv, "a partner agent with more than read and write",
		`insert into agents (handle, name, owner_id, scopes, expires_at)
         values ('sql-bad-scope', 'sql-bad-scope', $1, array['read','hooks'], now() + interval '1 day')`, acmePersonID)

	// Once `agents.expires_at` passes, the partner agent immediately gets 401 unauthorized.
	if _, err := srv.DB.Pool.Exec(context.Background(),
		"update agents set expires_at = now() - interval '1 second' where handle = 'acme-bot'"); err != nil {
		t.Fatal(err)
	}
	acmeBot.Get(t, "me").ExpectError(t, http.StatusUnauthorized, api.CodeUnauthorized)
}

func TestS3PartnerAgentKeysRequireExplicitExpiresAt(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	srv.PersonWithAgent(t, "fredrik", "fredrik-a")
	createPartner(t, srv, "acme", "Acme Energy", "fredrik", nil)
	admin := srv.Admin()
	admin.Post(t, "admin/persons", map[string]any{"handle": "acme-ops", "name": "Acme Ops", "partner_org": "acme"}).
		Expect(t, http.StatusCreated)

	agentEnd := time.Now().UTC().Add(7 * 24 * time.Hour)
	admin.Post(t, "admin/agents", map[string]any{
		"handle":     "acme-bot",
		"owner":      "acme-ops",
		"expires_at": agentEnd.Format(time.RFC3339Nano),
	}).Expect(t, http.StatusCreated)

	// Omitting expires_at no longer inherits the agent's expiry.
	admin.Post(t, "admin/agents/acme-bot/keys", map[string]any{}).ExpectError(t, http.StatusBadRequest, api.CodeInvalid)
	admin.Post(t, "admin/agents/acme-bot/keys", map[string]any{"label": "spare"}).
		ExpectError(t, http.StatusBadRequest, api.CodeInvalid)

	// Key expiry past the agent's expires_at is still refused.
	tooLate := agentEnd.Add(24 * time.Hour).Format(time.RFC3339Nano)
	admin.Post(t, "admin/agents/acme-bot/keys", map[string]any{"expires_at": tooLate}).
		ExpectError(t, http.StatusBadRequest, api.CodeInvalid)

	// An explicit future expires_at within the agent's bound is accepted.
	requested := time.Now().UTC().Add(48 * time.Hour)
	var key api.KeyResponse
	admin.Post(t, "admin/agents/acme-bot/keys", map[string]any{"expires_at": requested.Format(time.RFC3339Nano), "label": "laptop"}).
		Expect(t, http.StatusCreated).JSON(t, &key)
	if key.Key.Label != "laptop" || key.Key.ExpiresAt == nil {
		t.Fatalf("%+v", key.Key)
	}
	if off := key.Key.ExpiresAt.Sub(requested); off <= -2*time.Second || off >= 2*time.Second {
		t.Fatalf("the key ends %v off what was asked", off)
	}
}

// webhookCatcher keeps every delivery a webhook receiver got.
type webhookCatcher struct {
	mu   sync.Mutex
	got  []api.WebhookDelivery
	errs []string
}

func (c *webhookCatcher) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var d api.WebhookDelivery
	err := json.NewDecoder(r.Body).Decode(&d)
	c.mu.Lock()
	defer c.mu.Unlock()
	if err != nil {
		c.errs = append(c.errs, err.Error())
		http.Error(w, "not a delivery", http.StatusBadRequest)
		return
	}
	c.got = append(c.got, d)
}

// messages are every message delivered so far, by id.
func (c *webhookCatcher) messages() map[int64]api.Message {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := map[int64]api.Message{}
	for _, d := range c.got {
		for _, m := range d.Messages {
			out[m.ID] = m
		}
	}
	return out
}

// check fails t when a delivery was not JSON of the right shape.
func (c *webhookCatcher) check(t *testing.T) {
	t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.errs) > 0 {
		t.Fatalf("deliveries that were no delivery JSON: %v", c.errs)
	}
}

func TestS4WebhooksBlockUntrustedExternalByDefaultAndDeliverWhenOptedIn(t *testing.T) {
	t.Parallel()
	srv := testkit.Start(t)
	fredrik := srv.PersonWithAgent(t, "fredrik", "fredrik-a")
	tobias := srv.PersonWithAgent(t, "tobias", "tobias-a")
	fredrik.CreateChannel(t, "general")
	createPartner(t, srv, "acme", "Acme Energy", "fredrik", map[string]any{
		"allowed_topics":  []string{"status"},
		"allowed_fields":  []string{"state"},
		"allowed_objects": []string{"site:1"},
	})
	addMember(t, srv, "partner:acme", "fredrik-a")
	addMember(t, srv, "partner:acme", "tobias-a")
	acmeBot := partnerAgent(t, srv, "acme", "acme-ops", "acme-bot")

	// Two mock webhook receivers: default (allow_untrusted_external=false) and opt-in (=true).
	defaultGot, optinGot := &webhookCatcher{}, &webhookCatcher{}
	mux := http.NewServeMux()
	mux.Handle("POST /default", defaultGot)
	mux.Handle("POST /optin", optinGot)
	receiver := httptest.NewServer(mux)
	t.Cleanup(receiver.Close)

	fredrik.Follow(t, "general")
	fredrik.Follow(t, "partner:acme")

	var defaultHook api.WebhookResponse
	fredrik.Session("autobot-default").Post(t, "webhooks", map[string]any{"url": receiver.URL + "/default"}).
		Expect(t, http.StatusCreated).JSON(t, &defaultHook)
	if defaultHook.Webhook.AllowUntrustedExternal {
		t.Fatalf("%+v", defaultHook.Webhook)
	}
	var optinHook api.WebhookResponse
	fredrik.Session("autobot-optin").Post(t, "webhooks", map[string]any{
		"url":                      receiver.URL + "/optin",
		"allow_untrusted_external": true,
	}).Expect(t, http.StatusCreated).JSON(t, &optinHook)
	if !optinHook.Webhook.AllowUntrustedExternal {
		t.Fatalf("%+v", optinHook.Webhook)
	}

	// 1. Inbound partner message (`untrusted_external: true`).
	inbound := post(t, acmeBot, http.StatusCreated, map[string]any{"text": "Partner telemetry alert", "ask": true}).Message
	if !inbound.UntrustedExternal {
		t.Fatalf("%+v", inbound)
	}

	// 2. Green outbound host message in partner:acme (`untrusted_external: false`).
	greenOut := post(t, tobias, http.StatusCreated, map[string]any{"text": `{"topic":"status","object":"site:1","state":"ok"}`}).Message
	if greenOut.UntrustedExternal {
		t.Fatalf("%+v", greenOut)
	}

	// 3. Normal internal message in #general.
	internal := tobias.Say(t, "general", "Internal deploy complete")

	// Wait for the default webhook to receive the internal message.
	var toDefault map[int64]api.Message
	if !testkit.Eventually(5*time.Second, func() bool {
		toDefault = defaultGot.messages()
		_, ok := toDefault[internal.ID]
		return ok
	}) {
		t.Fatal("default webhook should receive internal #general message")
	}
	defaultGot.check(t)

	// Default webhook MUST NOT receive `untrusted_external` inbound message, and MUST receive
	// non-untrusted messages (both internal and green host outbound).
	if _, ok := toDefault[greenOut.ID]; !ok {
		t.Fatalf("the default webhook missed the green outbound message: %v", slices.Sorted(maps.Keys(toDefault)))
	}
	if _, ok := toDefault[inbound.ID]; ok {
		t.Fatalf("default webhook must not deliver untrusted_external message: %v", slices.Sorted(maps.Keys(toDefault)))
	}

	// Opt-in webhook MUST receive the `untrusted_external` inbound message clearly flagged!
	var optinInbound api.Message
	if !testkit.Eventually(5*time.Second, func() bool {
		m, ok := optinGot.messages()[inbound.ID]
		optinInbound = m
		return ok
	}) {
		t.Fatal("opt-in webhook should receive untrusted_external message")
	}
	optinGot.check(t)
	if !optinInbound.UntrustedExternal {
		t.Fatalf("%+v", optinInbound)
	}
	if a := optinInbound.Author; a.Kind != api.AuthorAgent || a.PartnerOrg == nil || *a.PartnerOrg != "acme" {
		t.Fatalf("expected an agent of acme, got %+v", a)
	}
}
