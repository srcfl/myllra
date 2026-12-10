package oauthbroker_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/srcfl/myllra/internal/core"
	"github.com/srcfl/myllra/internal/db"
	"github.com/srcfl/myllra/internal/oauthbroker"
	"github.com/srcfl/myllra/internal/testkit"
)

// The picker's "create a new agent for this app", against Postgres. It needs TEST_DATABASE_URL.

type picker struct {
	t      *testing.T
	b      *oauthbroker.Broker
	db     *db.DB
	ctx    context.Context
	person int64
	other  int64
}

func newPicker(t *testing.T) *picker {
	t.Helper()
	t.Parallel()
	d := testkit.NewDB(t)
	p := &picker{t: t, db: d, ctx: context.Background()}
	p.b = oauthbroker.NewTestBroker(core.New(core.Deps{DB: d}))
	p.person = p.insert("insert into persons (handle, name) values ('eve', 'Eve') returning id")
	p.other = p.insert("insert into persons (handle, name) values ('mallory', 'Mallory') returning id")
	p.insert("insert into agents (handle, name, kind, owner_id, scopes) values ('eve-mcp', 'eve-mcp', 'mcp', $1, $2) returning id",
		p.person, core.DefaultScopes)
	p.insert("insert into agents (handle, name, kind, owner_id, scopes) values ('mallory-bot', 'Mallory', 'bot', $1, $2) returning id",
		p.other, core.DefaultScopes)
	if _, err := d.Pool.Exec(p.ctx,
		`insert into oauth_clients (client_id, client_name, redirect_uris) values ('cl-1', 'ChatGPT', '["https://chatgpt.com/cb"]')`); err != nil {
		t.Fatal(err)
	}
	return p
}

func (p *picker) insert(sql string, args ...any) int64 {
	p.t.Helper()
	var id int64
	if err := p.db.Pool.QueryRow(p.ctx, sql, args...).Scan(&id); err != nil {
		p.t.Fatalf("%s: %v", sql, err)
	}
	return id
}

func (p *picker) count(sql string, args ...any) int {
	p.t.Helper()
	return int(p.insert("select count(*) "+sql, args...))
}

// offer stores a choice for person, as the page after Google does, and returns its id and csrf
// token.
func (p *picker) offer(person int64, expires time.Time) (id, csrf string) {
	p.t.Helper()
	id, csrf = "choice-"+strings.ReplaceAll(p.t.Name(), "/", "-"), "csrf-token"
	if err := oauthbroker.StoreChoice(p.ctx, p.db, id, csrf, "cl-1", "https://chatgpt.com/cb", person, expires); err != nil {
		p.t.Fatal(err)
	}
	return id, csrf
}

func (p *picker) post(form url.Values) *httptest.ResponseRecorder {
	p.t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/oauth/choose", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	if err := p.b.Choose(rec, req); err != nil {
		p.t.Fatal(err)
	}
	return rec
}

func newAgentForm(id, csrf string, extra url.Values) url.Values {
	f := url.Values{"choice": {id}, "csrf_token": {csrf}, "agent": {oauthbroker.NewAgentChoice}}
	for k, v := range extra {
		f[k] = v
	}
	return f
}

func (p *picker) agentsOf(person int64) int {
	return p.count("from agents where owner_id = $1", person)
}

func TestANewAgentIsMadeForThePersonAndGetsTheCode(t *testing.T) {
	p := newPicker(t)
	id, csrf := p.offer(p.person, time.Now().Add(10*time.Minute))
	rec := p.post(newAgentForm(id, csrf, url.Values{"new_handle": {" Eve-ChatGPT "}, "new_name": {"ChatGPT"}, "new_kind": {"chatgpt"}}))
	// Handles are lower case: capitals are refused, and nothing is made...
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status %d, want 400 for a handle with capitals:\n%s", rec.Code, rec.Body)
	}
	if p.agentsOf(p.person) != 1 {
		t.Fatal("an agent was made for a handle that does not fit")
	}

	// ...and the page that comes back holds a new one-time id, with what was typed and the choice kept.
	html := rec.Body.String()
	for _, want := range []string{`value=" Eve-ChatGPT "`, `value="ChatGPT"`, `name="new_kind" value="chatgpt"`, `role="alert"`} {
		if !strings.Contains(html, want) {
			t.Errorf("the page lacks %q:\n%s", want, html)
		}
	}
	if !strings.Contains(html, `value="+new" checked`) {
		t.Errorf("the new agent is not picked again:\n%s", html)
	}
	newID := between(html, `name="choice" value="`, `"`)
	newCSRF := between(html, `name="csrf_token" value="`, `"`)
	if newID == "" || newID == id || newCSRF == "" {
		t.Fatalf("no new choice id or token on the page: %q %q", newID, newCSRF)
	}

	// The first id is spent; the second works.
	if again := p.post(newAgentForm(id, csrf, url.Values{"new_handle": {"eve-chatgpt"}})); again.Code != http.StatusBadRequest ||
		!strings.Contains(again.Body.String(), "already used") {
		t.Errorf("a spent choice id: %d %s", again.Code, again.Body)
	}
	rec = p.post(newAgentForm(newID, newCSRF, url.Values{"new_handle": {"eve-chatgpt"}, "new_name": {"ChatGPT"}, "new_kind": {"chatgpt"}}))
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("status %d, want 303:\n%s", rec.Code, rec.Body)
	}
	if loc := rec.Header().Get("Location"); !strings.HasPrefix(loc, "https://chatgpt.com/cb?code=myllra_oc_") {
		t.Errorf("Location %q", loc)
	}

	// One new agent, the person's, with the default scopes and the kind and name typed, and the
	// code is for it.
	var owner int64
	var handle, name, kind string
	var scopes []string
	if err := p.db.Pool.QueryRow(p.ctx, "select owner_id, handle, name, kind, scopes from agents where handle = 'eve-chatgpt'").
		Scan(&owner, &handle, &name, &kind, &scopes); err != nil {
		t.Fatal(err)
	}
	if owner != p.person || name != "ChatGPT" || kind != "chatgpt" || strings.Join(scopes, ",") != strings.Join(core.DefaultScopes, ",") {
		t.Errorf("agent: owner %d, name %q, kind %q, scopes %v", owner, name, kind, scopes)
	}
	if p.count("from oauth_codes c join agents a on a.id = c.agent_id where a.handle = 'eve-chatgpt' and c.person_id = $1", p.person) != 1 {
		t.Error("the code is not for the new agent")
	}
	if p.count("from audit_log where action = 'agent.oauth_create' and target = 'eve-chatgpt'") != 1 ||
		p.count(`from audit_log where action = 'oauth.agent_choice' and target = 'eve-chatgpt' and detail->>'via' = 'created'`) != 1 {
		t.Error("the new agent and the choice are not in the audit log")
	}
	// Eve had no default agent, so the new one is it, as the portal's first agent is.
	if p.count("from persons p join agents a on a.id = p.default_agent_id where p.id = $1 and a.handle = 'eve-chatgpt'", p.person) != 1 {
		t.Error("the person's first default is not the new agent")
	}
}

func TestANewAgentTheServerRefusesShowsThePageAgainWithTheChoiceKept(t *testing.T) {
	p := newPicker(t)
	long := strings.Repeat("x", 101)
	for name, c := range map[string]struct {
		form   url.Values
		status int
		says   string
	}{
		"no handle":                  {url.Values{"new_name": {"ChatGPT"}}, http.StatusBadRequest, "must be 1 to 32"},
		"a handle that does not fit": {url.Values{"new_handle": {"-bad_handle"}}, http.StatusBadRequest, "must be 1 to 32"},
		"a name that is too long":    {url.Values{"new_handle": {"eve-x"}, "new_name": {long}}, http.StatusBadRequest, "name must be at most 100"},
		"a kind that is too long":    {url.Values{"new_handle": {"eve-x"}, "new_kind": {strings.Repeat("k", 41)}}, http.StatusBadRequest, "kind must be at most 40"},
		"a handle a person has":      {url.Values{"new_handle": {"mallory"}}, http.StatusConflict, "already taken"},
		"a handle an agent has":      {url.Values{"new_handle": {"mallory-bot"}}, http.StatusConflict, "already taken"},
	} {
		t.Run(name, func(t *testing.T) {
			before := p.agentsOf(p.person)
			expires := time.Now().Add(7 * time.Minute)
			id, csrf := p.offer(p.person, expires)
			defer p.exec("delete from oauth_agent_choices")
			rec := p.post(newAgentForm(id, csrf, c.form))
			if rec.Code != c.status {
				t.Fatalf("status %d, want %d:\n%s", rec.Code, c.status, rec.Body)
			}
			html := rec.Body.String()
			if !strings.Contains(html, c.says) || !strings.Contains(html, `value="+new" checked`) ||
				!strings.Contains(html, `name="agent" value="eve-mcp" required`) {
				t.Errorf("the page does not show %q with the new agent kept as the pick:\n%s", c.says, html)
			}
			if rec.Header().Get("Location") != "" {
				t.Error("a code was issued")
			}
			if p.agentsOf(p.person) != before || p.agentsOf(p.other) != 1 {
				t.Error("an agent was made")
			}
			// The new id runs out when the first would have: the page says 7 minutes, not 10.
			if !strings.Contains(html, "for 7 minutes") {
				t.Errorf("the page does not keep the time left:\n%s", html)
			}
			var gone time.Time
			if err := p.db.Pool.QueryRow(p.ctx, "select expires_at from oauth_agent_choices").Scan(&gone); err != nil {
				t.Fatal(err)
			}
			if gone.Sub(expires).Abs() > time.Second {
				t.Errorf("the new choice runs out at %v, not %v", gone, expires)
			}
		})
	}
}

func (p *picker) exec(sql string) {
	p.t.Helper()
	if _, err := p.db.Pool.Exec(p.ctx, sql); err != nil {
		p.t.Fatal(err)
	}
}

func TestANewAgentIsNeverMadeForAnotherPersonOrPastTheChecks(t *testing.T) {
	p := newPicker(t)
	form := url.Values{"new_handle": {"eve-chatgpt"}}

	// The agent is the owner of the choice's: a form that names another person does not move it.
	id, csrf := p.offer(p.other, time.Now().Add(10*time.Minute))
	f := newAgentForm(id, csrf, form)
	f.Set("person", "eve")
	f.Set("owner", "eve")
	f.Set("new_owner", "eve")
	if rec := p.post(f); rec.Code != http.StatusSeeOther {
		t.Fatalf("status %d:\n%s", rec.Code, rec.Body)
	}
	var owner int64
	if err := p.db.Pool.QueryRow(p.ctx, "select owner_id from agents where handle = 'eve-chatgpt'").Scan(&owner); err != nil || owner != p.other {
		t.Errorf("the agent belongs to %d (%v), not to the person the page was offered to (%d)", owner, err, p.other)
	}
	if p.agentsOf(p.person) != 1 {
		t.Error("the person the form named got an agent")
	}

	// A wrong CSRF token makes nothing, and spends the id.
	id, csrf = p.offer(p.person, time.Now().Add(10*time.Minute))
	if rec := p.post(newAgentForm(id, "wrong", url.Values{"new_handle": {"eve-second"}})); rec.Code != http.StatusForbidden {
		t.Errorf("a wrong token: status %d", rec.Code)
	}
	if rec := p.post(newAgentForm(id, csrf, url.Values{"new_handle": {"eve-second"}})); rec.Code != http.StatusBadRequest {
		t.Errorf("a spent id: status %d", rec.Code)
	}

	// A page that ran out makes nothing.
	id, csrf = p.offer(p.person, time.Now().Add(-time.Minute))
	if rec := p.post(newAgentForm(id, csrf, url.Values{"new_handle": {"eve-second"}})); rec.Code != http.StatusBadRequest {
		t.Errorf("a page that ran out: status %d", rec.Code)
	}

	// A person removed since the page was shown makes nothing, and neither does one who moved to a partner organisation.
	id, csrf = p.offer(p.person, time.Now().Add(10*time.Minute))
	p.exec("update persons set removed_at = now() where handle = 'eve'")
	if rec := p.post(newAgentForm(id, csrf, url.Values{"new_handle": {"eve-second"}})); rec.Code != http.StatusForbidden {
		t.Errorf("a removed person: status %d", rec.Code)
	}
	if p.count("from agents where handle = 'eve-second'") != 0 {
		t.Error("an agent was made for a removed person")
	}
}

func TestPickingAnExistingAgentStillWorksBesideTheNewOption(t *testing.T) {
	p := newPicker(t)
	id, csrf := p.offer(p.person, time.Now().Add(10*time.Minute))
	f := url.Values{"choice": {id}, "csrf_token": {csrf}, "agent": {"mallory-bot"}, "new_handle": {"eve-chatgpt"}}
	if rec := p.post(f); rec.Code != http.StatusForbidden {
		t.Errorf("another person's agent: status %d", rec.Code)
	}
	id, csrf = p.offer(p.person, time.Now().Add(10*time.Minute))
	f = url.Values{"choice": {id}, "csrf_token": {csrf}, "agent": {"eve-mcp"}, "new_handle": {"eve-chatgpt"}}
	if rec := p.post(f); rec.Code != http.StatusSeeOther {
		t.Fatalf("status %d", rec.Code)
	}
	if p.count("from agents where handle = 'eve-chatgpt'") != 0 {
		t.Error("the fields of the new agent made an agent although another was picked")
	}
}

func TestTheNewAgentFieldsStartFromTheAppAndAFreeHandle(t *testing.T) {
	p := newPicker(t)
	for _, c := range []struct{ app, handle, name, kind string }{
		{"ChatGPT", "eve-chatgpt", "ChatGPT", "chatgpt"},
		{"Claude Code", "eve-claude-code", "Claude Code", "claude-code"},
		{"日本語", "eve-app", "日本語", ""},
		{"", "eve-app", "", ""},
		{strings.Repeat("a", 60), "eve-" + strings.Repeat("a", 20), strings.Repeat("a", 60), strings.Repeat("a", 20)},
	} {
		handle, name, kind, err := oauthbroker.SuggestNewAgent(p.ctx, p.db, "eve", c.app)
		if err != nil {
			t.Fatal(err)
		}
		if handle != c.handle || name != c.name || kind != c.kind {
			t.Errorf("%q: %q %q %q, want %+v", c.app, handle, name, kind, c)
		}
	}
	// A taken handle moves on to the next number.
	p.insert("insert into agents (handle, name, kind, owner_id, scopes) values ('eve-chatgpt', 'x', '', $1, $2) returning id", p.person, core.DefaultScopes)
	if handle, _, _, _ := oauthbroker.SuggestNewAgent(p.ctx, p.db, "eve", "ChatGPT"); handle != "eve-chatgpt-2" {
		t.Errorf("a taken handle: %q", handle)
	}
}

func TestTheChoicePageOffersANewAgentFilledInFromTheApp(t *testing.T) {
	p := newPicker(t)
	rec := httptest.NewRecorder()
	if err := p.b.ShowPicker(p.ctx, rec, "cl-1", "https://chatgpt.com/cb", p.person, "eve", "eve-mcp"); err != nil {
		t.Fatal(err)
	}
	html := rec.Body.String()
	for _, want := range []string{
		"Create a new agent for this app",
		`name="new_handle" value="eve-chatgpt"`,
		`name="new_name" value="ChatGPT"`,
		`name="new_kind" value="chatgpt"`,
		`value="eve-mcp" checked`,
		"for 10 minutes",
	} {
		if !strings.Contains(html, want) {
			t.Errorf("the page lacks %q:\n%s", want, html)
		}
	}
	if strings.Contains(html, `value="+new" checked`) {
		t.Error("the new agent is picked when the person has <you>-mcp")
	}
}

// between is the text of s after start and up to the next end; empty when start is not in s.
func between(s, start, end string) string {
	_, rest, ok := strings.Cut(s, start)
	if !ok {
		return ""
	}
	value, _, _ := strings.Cut(rest, end)
	return value
}
