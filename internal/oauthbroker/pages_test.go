package oauthbroker

import (
	"crypto/sha256"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/srcfl/myllra/internal/htmlx"
	"github.com/srcfl/myllra/internal/web"
)

func choiceAgentOf(handle string, isDefault bool) choiceAgent {
	return choiceAgent{Handle: handle, Name: handle, IsDefault: isDefault}
}

func strp(s string) *string { return &s }

// Rust: the_page_picks_the_named_agent_else_the_mcp_agent_else_the_default_else_the_oldest
func TestThePagePicksTheNamedAgentElseTheMcpAgentElseTheDefaultElseTheOldest(t *testing.T) {
	withMCP := []choiceAgent{choiceAgentOf("viktor-claude-ai", true), choiceAgentOf("viktor-mcp", false)}
	if got := preselected("viktor", nil, withMCP); got != "viktor-mcp" {
		t.Errorf("got %q", got)
	}
	if got := preselected("viktor", strp("viktor-claude-ai"), withMCP); got != "viktor-claude-ai" {
		t.Errorf("got %q", got)
	}
	// A name that is not on the page picks nothing of its own.
	if got := preselected("viktor", strp("viktor-gone"), withMCP); got != "viktor-mcp" {
		t.Errorf("got %q", got)
	}
	withDefault := []choiceAgent{choiceAgentOf("viktor-lab", false), choiceAgentOf("viktor-claude-ai", true)}
	if got := preselected("viktor", nil, withDefault); got != "viktor-claude-ai" {
		t.Errorf("got %q", got)
	}
	neither := []choiceAgent{choiceAgentOf("viktor-lab", false), choiceAgentOf("viktor-codex", false)}
	if got := preselected("viktor", nil, neither); got != "viktor-lab" {
		t.Errorf("got %q", got)
	}
	if got := preselected("viktor", nil, nil); got != "" {
		t.Errorf("got %q", got)
	}
	// The -mcp agent after a rename, by its handle now, before the default.
	renamed := []choiceAgent{choiceAgentOf("viktor-claude-ai", true), {Handle: "viktor-laptop", IsMCP: true}}
	if got := preselected("viktor", nil, renamed); got != "viktor-laptop" {
		t.Errorf("got %q", got)
	}
}

// Rust: the_choice_page_lets_its_form_reach_the_client_and_nothing_else
func TestTheChoicePageLetsItsFormReachTheClientAndNothingElse(t *testing.T) {
	if web.LandingCSP != "" && !strings.HasSuffix(PageCSP, "form-action 'self'") {
		t.Errorf("PageCSP = %q", PageCSP)
	}
	for uri, want := range map[string]string{
		"https://claude.ai/api/mcp/auth_callback": PageCSP + " https://claude.ai; frame-ancestors 'none'",
		"http://127.0.0.1:44444/callback":         PageCSP + " http://127.0.0.1:44444; frame-ancestors 'none'",
		"https://app.example:443/cb":              PageCSP + " https://app.example; frame-ancestors 'none'",
		"http://[::1]:9000/cb":                    PageCSP + " http://[::1]:9000; frame-ancestors 'none'",
		"not a url":                               PageCSP + "; frame-ancestors 'none'",
		"myllra-cli:/callback":                    PageCSP + "; frame-ancestors 'none'",
	} {
		if got := choiceCSP(uri); got != want {
			t.Errorf("choiceCSP(%q) = %q, want %q", uri, got, want)
		}
	}
}

func escapingPage() *choicePage {
	return &choicePage{
		PersonHandle: "eve",
		PersonName:   "Eve <Evil>",
		ClientName:   "<img src=x onerror=alert(1)>",
		RedirectURI:  "https://claude.ai/api/mcp/auth_callback",
		Choice:       "choice-id-1",
		CSRFToken:    "csrf-1",
		Agents: []choiceAgent{
			{Handle: "eve-lab", Name: "<b>Lab</b>", Kind: `"kind"`, Description: "<script>alert(1)</script>", IsDefault: true},
			choiceAgentOf("eve-mcp", false),
		},
	}
}

// Rust: the_choice_page_escapes_what_others_wrote_and_preselects
func TestTheChoicePageEscapesWhatOthersWroteAndPreselects(t *testing.T) {
	rec := httptest.NewRecorder()
	if err := writeChoicePage(rec, escapingPage()); err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d", rec.Code)
	}
	if got, want := rec.Header().Get("Content-Security-Policy"), PageCSP+" https://claude.ai; frame-ancestors 'none'"; got != want {
		t.Errorf("CSP %q, want %q", got, want)
	}
	html := rec.Body.String()
	for _, absent := range []string{"<script>", "<img", "<b>Lab", `value="eve-lab" checked`, "It asked for"} {
		if strings.Contains(html, absent) {
			t.Errorf("the page holds %q", absent)
		}
	}
	for _, present := range []string{
		"&lt;script&gt;alert(1)&lt;/script&gt;",
		"Eve &lt;Evil&gt;",
		`name="choice" value="choice-id-1"`,
		`name="csrf_token" value="csrf-1"`,
		`value="eve-mcp" checked`,
		"<code>claude.ai</code>",
		`action="/oauth/choose"`,
	} {
		if !strings.Contains(html, present) {
			t.Errorf("the page lacks %q", present)
		}
	}
}

// Rust: the_choice_page_shows_and_picks_the_named_agent
func TestTheChoicePageShowsAndPicksTheNamedAgent(t *testing.T) {
	rec := httptest.NewRecorder()
	err := writeChoicePage(rec, &choicePage{
		PersonHandle: "eve",
		PersonName:   "Eve",
		ClientName:   "Some app",
		RedirectURI:  "https://app.example/cb",
		Choice:       "choice-id-2",
		CSRFToken:    "csrf-2",
		Agents:       []choiceAgent{choiceAgentOf("eve-lab", false), choiceAgentOf("eve-mcp", true)},
		Named:        strp("eve-lab"),
	})
	if err != nil {
		t.Fatal(err)
	}
	html := rec.Body.String()
	for _, present := range []string{`value="eve-lab" checked`, "It asked for <strong>@eve-lab</strong>", "<code>app.example</code>"} {
		if !strings.Contains(html, present) {
			t.Errorf("the page lacks %q", present)
		}
	}
	if strings.Contains(html, `value="eve-mcp" checked`) {
		t.Error("the page picks eve-mcp")
	}
}

// An agent another client already uses says so, so the person can pick or make another (SPEC.md,
// "Shared agents"); the page is otherwise the Rust build's, byte for byte.
func TestTheChoicePageSaysWhichAgentsAnotherAppUses(t *testing.T) {
	page := escapingPage()
	page.Agents[1].AlsoUsedBy = inWords([]string{"Grok", "<i>Claude Code</i>"})
	rec := httptest.NewRecorder()
	if err := writeChoicePage(rec, page); err != nil {
		t.Fatal(err)
	}
	html := rec.Body.String()
	has := func(part string) {
		t.Helper()
		if !strings.Contains(html, part) {
			t.Errorf("the page lacks %q:\n%s", part, html)
		}
	}
	has(`<strong>@eve-mcp</strong> <span class="muted">eve-mcp</span><br><span class="muted">Also used by Grok and &lt;i&gt;Claude Code&lt;/i&gt;</span></span></label>`)
	has(`</fieldset><p class="muted">An agent another app already uses would be shared with it, and what either posts would read as the same agent's. To give this app an agent of its own, add one in <a href="/portal">/portal</a> and connect again.</p><div><button`)
	if strings.Count(html, "Also used by") != 1 {
		t.Errorf("an agent no other client uses says it is used:\n%s", html)
	}

	// Without one, nothing of it is on the page.
	rec = httptest.NewRecorder()
	if err := writeChoicePage(rec, escapingPage()); err != nil {
		t.Fatal(err)
	}
	if body := rec.Body.String(); strings.Contains(body, "Also used by") || strings.Contains(body, "/portal") {
		t.Errorf("a page with no shared agent:\n%s", body)
	}

	for want, names := range map[string][]string{"": nil, "A": {"A"}, "A and B": {"A", "B"}, "A, B and C": {"A", "B", "C"}} {
		if got := inWords(names); got != want {
			t.Errorf("inWords(%q) = %q, want %q", names, got, want)
		}
	}
}

// Rust: html_escaping_escapes_special_chars, for the esc the templates call.
func TestHTMLEscapingEscapesSpecialChars(t *testing.T) {
	esc := PageFuncs["esc"].(func(string) string)
	if got, want := esc(`<script>"a" & 'b'</script>`), "&lt;script&gt;&quot;a&quot; &amp; &#39;b&#39;&lt;/script&gt;"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
	if esc("x") != htmlx.Escape("x") {
		t.Error("esc is not htmlx.Escape")
	}
}

// Rust: cli_callback_includes_copy_button_and_matching_sha256_csp
func TestCliCallbackIncludesCopyButtonAndMatchingSha256Csp(t *testing.T) {
	rec := httptest.NewRecorder()
	if err := writeCLICallback(rec, &cliCallbackQuery{Code: strp("myllra_oc_abc"), State: strp("st-1")}); err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d", rec.Code)
	}
	csp := rec.Header().Get("Content-Security-Policy")
	if !strings.Contains(csp, "script-src 'sha256-") || strings.Contains(csp, "script-src 'unsafe-inline'") {
		t.Errorf("CSP %q", csp)
	}
	html := rec.Body.String()
	for _, present := range []string{`id="copy-btn"`, `id="cli-code"`, "<script>" + cliCallbackScript + "</script>"} {
		if !strings.Contains(html, present) {
			t.Errorf("the page lacks %q", present)
		}
	}
	start := strings.Index(html, "<script>") + len("<script>")
	end := start + strings.Index(html[start:], "</script>")
	sum := sha256.Sum256([]byte(html[start:end]))
	if hash := base64.StdEncoding.EncodeToString(sum[:]); !strings.Contains(csp, "script-src 'sha256-"+hash+"'") {
		t.Errorf("CSP %q does not hash the embedded script (%s)", csp, hash)
	}

	rec = httptest.NewRecorder()
	if err := writeCLICallback(rec, &cliCallbackQuery{}); err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusBadRequest || rec.Header().Get("Content-Security-Policy") != PageCSP {
		t.Errorf("status %d, CSP %q", rec.Code, rec.Header().Get("Content-Security-Policy"))
	}
}

// The script's hash is pinned: the copy-code page's CSP admits that script and no other.
func TestCliCallbackScriptHashIsPinned(t *testing.T) {
	const want = "; script-src 'sha256-"
	if !strings.HasPrefix(cliCallbackCSP, PageCSP+want) || !strings.HasSuffix(cliCallbackCSP, "'") {
		t.Fatalf("cliCallbackCSP = %q", cliCallbackCSP)
	}
	if got := goldenPage(t, "cli_ok").csp; got != cliCallbackCSP {
		t.Errorf("cliCallbackCSP = %q, the Rust build's is %q", cliCallbackCSP, got)
	}
}

// ---- the pages, byte for byte against the Rust build's ----

func TestChoicePagesMatchTheRustBuild(t *testing.T) {
	plain := []choiceAgent{
		{Handle: "ann-codex", Name: "Codex", Kind: "codex"},
		{Handle: "ann-lab", Name: "Lab & Co", Description: "Experiments", IsDefault: true},
	}
	pages := map[string]*choicePage{
		"choice_escapes": escapingPage(),
		"choice_named": {
			PersonHandle: "eve", PersonName: "Eve", ClientName: "  Some app ",
			RedirectURI: "https://app.example/cb", Choice: "choice-id-2", CSRFToken: "csrf-2",
			Agents: []choiceAgent{choiceAgentOf("eve-lab", false), choiceAgentOf("eve-mcp", true)},
			Named:  strp("eve-lab"),
		},
		"choice_loopback": {
			PersonHandle: "ann", PersonName: "Ann", ClientName: "   ",
			RedirectURI: "http://127.0.0.1:44444/callback?x=1", Choice: "c3", CSRFToken: "k3", Agents: plain,
		},
		"choice_ipv6": {
			PersonHandle: "ann", PersonName: "Ann", RedirectURI: "http://[::1]:9000/cb",
			Choice: "c4", CSRFToken: "k4", Agents: plain, Named: strp("ann-gone"),
		},
		"choice_opaque": {
			PersonHandle: "ann", PersonName: "Ann", ClientName: "x", RedirectURI: "not a url",
			Choice: "c5", CSRFToken: "k5",
		},
	}
	for name, p := range pages {
		t.Run(name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			if err := writeChoicePage(rec, p); err != nil {
				t.Fatal(err)
			}
			samePage(t, name, rec)
		})
	}
}

func TestErrorPageMatchesTheRustBuild(t *testing.T) {
	rec := httptest.NewRecorder()
	if err := writeErrorPage(rec, http.StatusBadRequest, "Sign-in <cancelled>", `Google & "you" said 'no'.`); err != nil {
		t.Fatal(err)
	}
	samePage(t, "error_page", rec)
}

func TestCliCallbackPagesMatchTheRustBuild(t *testing.T) {
	long, longState := strings.Repeat("a", 513), strings.Repeat("s", 513)
	cases := map[string]cliCallbackQuery{
		"cli_ok":            {Code: strp("myllra_oc_abc"), State: strp("st-1")},
		"cli_ok_trim":       {Code: strp(`  <x>&"' `), State: strp("  ")},
		"cli_ok_bad_state":  {Code: strp("c"), State: strp("a\u0007b")},
		"cli_ok_long_state": {Code: strp("c"), State: &longState},
		"cli_failed":        {Code: strp("c"), Error: strp(" access_denied "), ErrorDescription: strp(" <b>no</b> ")},
		"cli_failed_nodesc": {Error: strp("x&y"), ErrorDescription: strp("  ")},
		"cli_missing":       {Error: strp("  ")},
		"cli_invalid":       {Code: strp("a\u0007b")},
		"cli_too_long":      {Code: &long},
	}
	for name, q := range cases {
		t.Run(name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			if err := writeCLICallback(rec, &q); err != nil {
				t.Fatal(err)
			}
			samePage(t, name, rec)
		})
	}
}

// The template loader drops line breaks and the indentation after them, and nothing else.
func TestParseTemplatesJoinsLinesAsRustContinuationsDo(t *testing.T) {
	fsys := fstest.MapFS{"a.html": {Data: []byte("{{/* note */}}\n<p>\n    one {{esc .}}</p>\n\t<p>two</p>\n")}}
	tm := ParseTemplates(fsys, "*.html")
	got, err := Render(tm, "a.html", "<x>")
	if err != nil {
		t.Fatal(err)
	}
	if want := "<p>one &lt;x&gt;</p><p>two</p>"; string(got) != want {
		t.Errorf("got %q, want %q", got, want)
	}
}
