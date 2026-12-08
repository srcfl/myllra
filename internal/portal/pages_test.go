package portal

import (
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/srcfl/myllra/internal/core"
	"github.com/srcfl/myllra/internal/oauthbroker"
	"github.com/srcfl/myllra/internal/tokens"
	"github.com/srcfl/myllra/internal/web"
)

// samePage compares a response with a page the Rust build gave (testdata/<name>.html, and its
// status, Content-Type and CSP in <name>.meta). The pages hold the landing page's shared pieces
// as the Rust build had them (testdata/web_*.txt); each is put back as package web has it, so the
// comparison holds both before web's constants are ported and after (then it changes nothing).
func samePage(t *testing.T, name string, rec *httptest.ResponseRecorder) {
	t.Helper()
	read := func(file string) string {
		b, err := os.ReadFile(filepath.Join("testdata", file))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	swap := strings.NewReplacer(
		read("web_head_icons.txt"), web.HeadIconTags,
		read("web_brand_mark.txt"), web.BrandMarkSVG,
		read("web_base_css.txt"), web.BaseCSS,
	)
	meta := strings.Split(read(name+".meta"), "\n")
	if got := strconv.Itoa(rec.Code); got != meta[0] {
		t.Errorf("%s: status %s, want %s", name, got, meta[0])
	}
	if got := rec.Header().Get("Content-Type"); got != meta[1] {
		t.Errorf("%s: Content-Type %q, want %q", name, got, meta[1])
	}
	if meta[2] != read("web_landing_csp.txt") || rec.Header().Get("Content-Security-Policy") != web.LandingCSP {
		t.Errorf("%s: CSP %q, the Rust build's %q", name, rec.Header().Get("Content-Security-Policy"), meta[2])
	}
	want, got := swap.Replace(read(name+".html")), rec.Body.String()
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
	return dashboardOf(s, agents, keys, asks, strp("ntfy.sh"), b, at("2026-12-08T13:49:16Z"))
}

func TestDashboardsMatchTheRustBuild(t *testing.T) {
	quinn := dashboardOf(&oauthbroker.Session{PersonHandle: "quinn", PersonName: "Person quinn", OwnChannel: "own-quinn", CSRF: "c2"},
		nil, nil, nil, nil, nil, time.Now())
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
