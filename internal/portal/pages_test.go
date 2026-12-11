package portal

import (
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/srcfl/myllra/internal/api"
	"github.com/srcfl/myllra/internal/core"
	"github.com/srcfl/myllra/internal/oauthbroker"
	"github.com/srcfl/myllra/internal/tokens"
)

// samePage compares a response with a page the Rust build gave (testdata/<name>.html, and its
// status, Content-Type and CSP in <name>.meta), byte for byte.
func samePage(t *testing.T, name string, rec *httptest.ResponseRecorder) {
	t.Helper()
	read := func(file string) string {
		b, err := os.ReadFile(filepath.Join("testdata", file))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	meta := strings.Split(read(name+".meta"), "\n")
	if got := strconv.Itoa(rec.Code); got != meta[0] {
		t.Errorf("%s: status %s, want %s", name, got, meta[0])
	}
	if got := rec.Header().Get("Content-Type"); got != meta[1] {
		t.Errorf("%s: Content-Type %q, want %q", name, got, meta[1])
	}
	if rec.Header().Get("Content-Security-Policy") != meta[2] {
		t.Errorf("%s: CSP %q, the Rust build's %q", name, rec.Header().Get("Content-Security-Policy"), meta[2])
	}
	want, got := read(name+".html"), rec.Body.String()
	if got != want {
		i := 0
		for i < len(got) && i < len(want) && got[i] == want[i] {
			i++
		}
		t.Errorf("%s: the page differs from the Rust build's at byte %d:\n got: %s\nwant: %s", name, i,
			got[max(0, i-100):min(len(got), i+100)], want[max(0, i-100):min(len(want), i+100)])
	}
}

func TestLoginPagesMatchTheRustBuild(t *testing.T) {
	for name, domains := range map[string][]string{
		"login_off":    nil,
		"login_on":     {"sourceful.energy", "a&b.example"},
		"login_on_any": {},
	} {
		p := &Portal{}
		if name != "login_off" {
			b, err := oauthbroker.New(oauthbroker.Config{ClientID: "google-golden", AllowedDomains: domains}, core.New(core.Deps{}))
			if err != nil {
				t.Fatal(err)
			}
			p.broker = b
		}
		rec := httptest.NewRecorder()
		if err := p.writeLogin(rec); err != nil {
			t.Fatal(err)
		}
		samePage(t, name, rec)
	}
}

func at(s string) time.Time {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		panic(err)
	}
	return t
}

func atp(s string) *time.Time { t := at(s); return &t }

func strp(s string) *string { return &s }

func int64p(i int64) *int64 { return &i }

// What the Rust golden's database held for pat (see testdata): three agents, four keys of
// different states, three asks, a notify address.
func patDashboard(t *testing.T, newKey bool) dashboardView {
	t.Helper()
	s := &oauthbroker.Session{
		PersonID: 1, PersonHandle: "pat", PersonName: "Pat <O'Brien> & co",
		PersonEmail: strp("pat@example.com"), OwnChannel: "own-pat", CSRF: `csrf-<&>"'`,
	}
	agents := []agentRow{
		{id: 1, handle: "pat-mcp", name: "Pat MCP", kind: "mcp", description: `Handles <billing> & "invoices"`,
			isDefault: true, scopes: []string{"read", "write"}, lastSeenAt: atp("2026-03-04T05:06:07Z")},
		{id: 2, handle: "pat-bot", name: "pat-bot", scopes: []string{}},
		{id: 3, handle: "pat-old", name: "pat-old", kind: "test", scopes: []string{"read", "write", "hooks", "channels"},
			lastSeenAt: atp("2026-01-01T23:59:00+02:00"), removedAt: atp("2026-01-02T00:00:00Z")},
	}
	keys := []keyRow{
		{agentID: 1, prefix: "myllra_sk_k1", label: "laptop <1>", createdAt: at("2026-02-03T04:05:06Z"),
			lastUsedAt: atp("2026-02-04T07:08:09Z")},
		{agentID: 1, prefix: "myllra_sk_k2", createdAt: at("2026-02-05T23:30:00-03:00"), revokedAt: atp("2026-02-06T00:00:00Z")},
		{agentID: 1, prefix: "myllra_sk_k3", label: "ci", createdAt: at("2026-02-07T00:00:00Z"), expiresAt: atp("2026-02-08T00:00:00Z")},
		{agentID: 1, prefix: "myllra_sk_k4", label: "later", createdAt: at("2026-02-09T00:00:00Z"),
			lastUsedAt: atp("2026-02-10T22:15:00-05:00"), expiresAt: atp("2099-01-01T00:00:00Z")},
	}
	var b *banner
	if newKey {
		keys = append(keys, keyRow{agentID: 2, prefix: "myllra_sk_NEW1", label: "deploy <key>", createdAt: at("2026-02-11T10:00:00Z")})
		b = newBanner("http://myllra.test", "New API key minted", "pat-bot", tokens.Secret{Value: "myllra_sk_GOLDENKEY"})
	}
	created := at("2026-12-08T13:49:15+00:00")
	asks := []core.AwaitingAsk{
		{ID: 1004, Channel: "own-pat", Author: "pat-bot", CreatedAt: created, Text: "Third ask",
			AnswerID: int64p(1005), AnsweredBy: strp("pat-mcp"), AnswerText: strp(""), AnswerRedacted: true},
		{ID: 1002, Channel: "own-pat", Author: "pat-bot", CreatedAt: created.In(time.FixedZone("x", 3600)), Text: "Second ask",
			AnswerID: int64p(1003), AnsweredBy: strp("pat-mcp"), AnswerText: strp("Answer <ok> & done")},
		{ID: 1001, Channel: "own-pat", Author: "pat-bot", CreatedAt: created, Text: `Please approve <the> "budget" & more`},
	}
	return dashboardOf(s, agents, keys, asks, strp("ntfy.sh"), b, nil, at("2026-12-08T13:49:16Z"))
}

// The dashboards are the Rust build's, with the portal's navigation bar added (the files page,
// srcfl/myllra#30, and the read-only pages over the traffic).
func TestDashboardsMatchTheRustBuild(t *testing.T) {
	quinn := dashboardOf(&oauthbroker.Session{PersonHandle: "quinn", PersonName: "Person quinn", OwnChannel: "own-quinn", CSRF: "c2"},
		nil, nil, nil, nil, nil, nil, time.Now())
	for name, view := range map[string]dashboardView{
		"dashboard":        patDashboard(t, false),
		"dashboard_banner": patDashboard(t, true),
		"dashboard_empty":  quinn,
	} {
		rec := httptest.NewRecorder()
		if err := writePage(rec, "dashboard.html", view); err != nil {
			t.Fatal(err)
		}
		samePage(t, name, rec)
	}
}

func TestKeyStates(t *testing.T) {
	now := at("2026-05-01T00:00:00Z")
	for _, c := range []struct {
		k    keyRow
		want string
	}{
		{keyRow{}, "active"},
		{keyRow{expiresAt: atp("2026-05-01T00:00:00Z")}, "expired"},
		{keyRow{expiresAt: atp("2026-05-01T00:00:01Z")}, "active"},
		{keyRow{revokedAt: atp("2026-01-01T00:00:00Z"), expiresAt: atp("2026-01-01T00:00:00Z")}, "revoked"},
	} {
		if got := keyViewOf(c.k, now).State; got != c.want {
			t.Errorf("%+v: %s, want %s", c.k, got, c.want)
		}
	}
}

// The dashboard says what each of the person's agents' sessions is doing, escaped, under the
// agent it belongs to.
func TestTheDashboardSaysWhatEachSessionIsDoing(t *testing.T) {
	now := at("2026-12-08T13:49:16Z")
	statuses := []core.AgentStatus{{AgentID: 1, Agent: "pat-mcp", Owner: "pat", Session: "mac/<ftw>",
		SessionStatus: api.SessionStatus{Text: `on the "import" & more`, Since: now.Add(-40 * time.Minute)}}}
	s := &oauthbroker.Session{PersonHandle: "pat", PersonName: "Pat", OwnChannel: "own-pat", CSRF: "c"}
	agents := []agentRow{{id: 1, handle: "pat-mcp", name: "Pat MCP", scopes: []string{"read"}}, {id: 2, handle: "pat-bot", name: "pat-bot"}}
	view := dashboardOf(s, agents, nil, nil, nil, nil, statuses, now)
	if len(view.Agents[0].Doing) != 1 || view.Agents[0].Doing[0].For != "40 min" || len(view.Agents[1].Doing) != 0 {
		t.Fatalf("%+v", view.Agents)
	}
	rec := httptest.NewRecorder()
	if err := writePage(rec, "dashboard.html", view); err != nil {
		t.Fatal(err)
	}
	want := `<div>now in <code>mac/&lt;ftw&gt;</code>: on the &quot;import&quot; &amp; more <span class="muted">· for 40 min</span></div>`
	if body := rec.Body.String(); strings.Count(body, "now in <code>") != 1 || !strings.Contains(body, want) {
		t.Error(body)
	}
}
