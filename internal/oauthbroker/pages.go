package oauthbroker

import (
	"bytes"
	"crypto/sha256"
	"embed"
	"encoding/base64"
	"io/fs"
	"net/http"
	"path"
	"strconv"
	"strings"
	"text/template"
	"unicode"

	"github.com/srcfl/myllra/internal/htmlx"
	"github.com/srcfl/myllra/internal/httpx"
	"github.com/srcfl/myllra/internal/web"
)

// The pages the broker shows (the agent picker, an error, the CLI's copy-code page) and what the
// portal's pages share with them: the stylesheet, the policy, and the way templates are read.

// PageCSP is the policy of every portal page: the landing page's.
const PageCSP = web.LandingCSP

// PageCSS is the portal's stylesheet, after web.BaseCSS.
const PageCSS = `
:root { --bg: var(--paper); --card: #fff; --fg: var(--ink); --muted: #555a62; --border: rgba(10,10,10,.15); --accent: var(--signal); --danger: #c62828; --code-bg: rgba(10,10,10,.06); --banner-bg: #fff4ed; }
@media (prefers-color-scheme: dark) {
  :root { --bg: var(--ink); --card: #141414; --fg: var(--cream); --muted: rgba(245,242,225,.66); --border: rgba(245,242,225,.12); --danger: #ef5350; --code-bg: rgba(245,242,225,.08); --banner-bg: #22150e; }
}
* { box-sizing: border-box; }
body { margin: 0; font: 400 16px/1.55 var(--sans); background: var(--bg); color: var(--fg); -webkit-font-smoothing: antialiased; }
.wrap { max-width: 820px; margin: 2.5rem auto; padding: 0 1.25rem; display: grid; grid-template-columns: minmax(0, 1fr); gap: 1.25rem; }
.wrap > * { min-width: 0; }
.top { display: flex; justify-content: space-between; align-items: flex-start; gap: 1rem; flex-wrap: wrap; padding-bottom: 1.25rem; border-bottom: 1px solid var(--border); }
.brand-head { display: flex; align-items: flex-start; gap: .75rem; }
.brand-mark { display: block; flex-shrink: 0; margin-top: .2rem; }
.head-actions { display: flex; align-items: center; gap: .5rem; flex-wrap: wrap; }
h1, h2 { margin: 0 0 .5rem; text-wrap: balance; }
h1 { font-size: 1.9rem; font-weight: 900; letter-spacing: -.03em; line-height: 1.05; }
h2 { font-size: 1.2rem; font-weight: 600; letter-spacing: -.01em; }
a { color: inherit; text-decoration: underline 1px var(--accent); text-underline-offset: .22em; }
.card { background: var(--card); border: 1px solid var(--border); padding: 1.5rem; overflow-wrap: anywhere; }
@media (max-width: 480px) { .wrap { margin: 1.25rem auto; } .card { padding: 1rem; } }
.banner { background: var(--banner-bg); border-color: var(--accent); }
.warn { font-weight: 600; color: var(--danger); }
.muted { color: var(--muted); font-size: .92rem; }
code, pre { font-family: var(--mono); font-size: .86rem; }
code { background: var(--code-bg); padding: .1rem .35rem; }
pre { background: var(--code-bg); padding: .85rem; overflow-x: auto; border: 1px solid var(--border); }
pre code { background: none; padding: 0; }
pre.text { white-space: pre-wrap; overflow-wrap: anywhere; overflow-x: visible; }
pre.text code { white-space: inherit; overflow-wrap: inherit; }
.btn { display: inline-flex; align-items: center; min-height: 2.5rem; padding: .45rem 1rem; border: 1px solid var(--fg); background: transparent; color: var(--fg); text-decoration: none; cursor: pointer; font: 500 .92rem/1.2 var(--sans); }
.btn:hover { opacity: .86; }
.btn.primary { background: var(--accent); border-color: var(--accent); color: var(--ink); }
.btn.danger { color: var(--danger); border-color: var(--danger); }
.stack { display: grid; gap: .75rem; }
.stack label { display: grid; gap: .25rem; font-weight: 500; }
input[type="text"] { padding: .5rem 0; border: 0; border-bottom: 1px solid var(--fg); background: transparent; color: var(--fg); font: .95rem var(--sans); }
input[type="text"]:focus { outline: none; border-bottom: 2px solid var(--accent); }
fieldset { border: 1px solid var(--border); padding: .5rem .75rem; display: flex; gap: 1rem; flex-wrap: wrap; }
label.chk { display: inline-flex; align-items: center; gap: .35rem; font-weight: 400; }
.agent { border-top: 1px solid var(--border); padding: .9rem 0; }
.agent:first-of-type { border-top: 0; padding-top: .25rem; }
.agent-head { display: grid; gap: .2rem; }
.agent-actions { display: flex; gap: .5rem; flex-wrap: wrap; margin-top: .5rem; }
.inline-form { display: inline-flex; gap: .4rem; align-items: center; flex-wrap: wrap; max-width: 100%; }
.inline-form input[type="text"], .inline-form input[type="url"] { flex: 1 1 12rem; min-width: 0; }
.agent-head > * { min-width: 0; }
.keys { margin: .4rem 0; padding-left: 1.25rem; font-size: .9rem; }
.badge { display: inline-block; font: 500 11px/1.6 var(--mono); letter-spacing: .14em; text-transform: uppercase; padding: 0 .45rem; border: 1px solid var(--border); }
.badge.active { color: #15803d; border-color: #15803d; }
.badge.default { color: var(--accent); border-color: var(--accent); }
.badge.removed { color: var(--danger); border-color: var(--danger); }
`

// choiceCSS is the picker's own few rules.
const choiceCSS = ".choices { flex-direction: column; gap: 0.5rem; min-width: 0; } " +
	"label.choice, div.choice { display: flex; align-items: flex-start; gap: 0.6rem; font-weight: 400; " +
	"padding: 0.5rem 0.6rem; border: 1px solid var(--border); min-width: 0; } " +
	"label.choice > span, label.pick > span { min-width: 0; } " +
	"label.choice input, label.pick input { margin-top: 0.3rem; } " +
	"div.choice { flex-direction: column; gap: 0.25rem; } " +
	"label.pick { display: flex; align-items: flex-start; gap: 0.6rem; font-weight: 400; } " +
	".new-fields { display: grid; grid-template-columns: minmax(0, 1fr); gap: 0.5rem; padding-left: 1.6rem; } " +
	".new-fields input[type=text] { width: 100%; min-width: 0; }"

// PageFuncs are what the pages' templates call: esc escapes a value with htmlx; headIcons,
// brandMark, baseCSS and pageCSS are the shared pieces of the look.
var PageFuncs = template.FuncMap{
	"esc":       htmlx.Escape,
	"headIcons": func() string { return web.HeadIconTags },
	"brandMark": func() string { return web.BrandMarkSVG },
	"baseCSS":   func() string { return web.BaseCSS },
	"pageCSS":   func() string { return PageCSS },
}

// ParseTemplates reads the templates in fsys that match pattern, each named by its file name,
// with PageFuncs. A line break and the indentation after it are dropped, as a Rust string's
// '\' continuation drops them, so a template can be laid out on lines without adding a byte to
// the page; a space that matters is never at the start or end of a line. These are text
// templates: every value is escaped with esc where it goes in.
func ParseTemplates(fsys fs.FS, pattern string) *template.Template {
	names, err := fs.Glob(fsys, pattern)
	if err != nil || len(names) == 0 {
		panic("oauthbroker: no templates match " + pattern)
	}
	root := template.New("").Funcs(PageFuncs)
	for _, name := range names {
		raw, err := fs.ReadFile(fsys, name)
		if err != nil {
			panic(err)
		}
		var joined strings.Builder
		for line := range strings.SplitSeq(string(raw), "\n") {
			joined.WriteString(strings.TrimLeft(line, " \t"))
		}
		template.Must(root.New(path.Base(name)).Parse(joined.String()))
	}
	return root
}

// Render runs one template of t.
func Render(t *template.Template, name string, data any) ([]byte, error) {
	var b bytes.Buffer
	if err := t.ExecuteTemplate(&b, name, data); err != nil {
		return nil, err
	}
	return b.Bytes(), nil
}

// WriteHTML writes a page with its status, text/html and the policy csp.
func WriteHTML(w http.ResponseWriter, status int, csp string, body []byte) {
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Content-Security-Policy", csp)
	h.Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

//go:embed templates/*.html
var templateFiles embed.FS

var pages = ParseTemplates(templateFiles, "templates/*.html")

// writePage renders a broker page and writes it; a template that fails is a 500.
func writePage(w http.ResponseWriter, status int, csp, name string, data any) error {
	body, err := Render(pages, name, data)
	if err != nil {
		return err
	}
	WriteHTML(w, status, csp, body)
	return nil
}

// writeErrorPage shows a failure in the browser.
func writeErrorPage(w http.ResponseWriter, status int, title, message string) error {
	return writePage(w, status, PageCSP, "error.html", struct{ Title, Message string }{title, message})
}

// ---- the agent picker ----

// choicePage is what the page where a person picks an agent shows.
type choicePage struct {
	PersonHandle string
	PersonName   string
	// ClientName is what the client called itself when it registered; anyone may register any
	// name.
	ClientName  string
	RedirectURI string
	Choice      string
	CSRFToken   string
	Agents      []choiceAgent
	// Named is the agent the client named (requested_agent), for the person to confirm.
	Named *string
	// NewAgent is what the "new agent" fields start with, or hold when the page comes back
	// because they were refused (NewError is the refusal, NewSelected that the option is on).
	NewAgent    newAgentFields
	NewSelected bool
	NewError    string
	// Status is the page's status; zero is 200.
	Status int
	// Minutes is how long the page still works, in whole minutes; zero is the whole TTL.
	Minutes int
}

type choiceOption struct {
	choiceAgent
	Checked bool
}

// choiceView is what choice.html takes.
type choiceView struct {
	PersonHandle string
	PersonName   string
	// Client is the client's name, trimmed; empty is "An app".
	Client    string
	ReturnsTo string
	Named     string
	Choice    string
	CSRF      string
	ChoiceCSS string
	Options   []choiceOption
	// Shared: another client already uses one of the agents (AlsoUsedBy).
	Shared bool
	TTL    int
	// New is the option that makes an agent for the app; NewValue is its radio's value.
	New        newAgentFields
	NewChecked bool
	NewError   string
	NewValue   string
}

// preselected is the agent the page picks to begin with: the one the client named, else the
// person's <handle>-mcp (by the handle it goes by now, when it was renamed), which a sign-in got
// before there were picks, else their default agent, else the oldest. Empty when there is none.
func preselected(personHandle string, named *string, agents []choiceAgent) string {
	find := func(handle string) bool {
		for _, a := range agents {
			if a.Handle == handle {
				return true
			}
		}
		return false
	}
	if named != nil && find(*named) {
		return *named
	}
	if mcp := mcpHandle(personHandle); find(mcp) {
		return mcp
	}
	for _, a := range agents {
		if a.IsMCP {
			return a.Handle
		}
	}
	for _, a := range agents {
		if a.IsDefault {
			return a.Handle
		}
	}
	if len(agents) > 0 {
		return agents[0].Handle
	}
	return ""
}

// choiceCSP is the policy of the picker: the portal's, with the client's origin added to
// form-action, since browsers hold the redirect that answers the form to it too. The page is all
// that stands between a client and a code, so no one may frame it.
func choiceCSP(redirectURI string) string {
	policy := PageCSP
	if u, ok := parseWebURL(redirectURI); ok {
		if origin, ok := u.origin(); ok {
			policy += " " + origin
		}
	}
	return policy + "; frame-ancestors 'none'"
}

func writeChoicePage(w http.ResponseWriter, p *choicePage) error {
	picked := preselected(p.PersonHandle, p.Named, p.Agents)
	newChecked := p.NewSelected || picked == ""
	if newChecked {
		picked = ""
	}
	options := make([]choiceOption, len(p.Agents))
	shared := false
	for i, a := range p.Agents {
		options[i] = choiceOption{choiceAgent: a, Checked: a.Handle == picked && picked != ""}
		shared = shared || a.AlsoUsedBy != ""
	}
	var returnsTo string
	if u, ok := parseWebURL(p.RedirectURI); ok {
		returnsTo = u.host
	}
	var named string
	if p.Named != nil {
		named = *p.Named
	}
	status, minutes := p.Status, p.Minutes
	if status == 0 {
		status = http.StatusOK
	}
	if minutes == 0 {
		minutes = choiceTTLMinutes
	}
	return writePage(w, status, choiceCSP(p.RedirectURI), "choice.html", choiceView{
		PersonHandle: p.PersonHandle,
		PersonName:   p.PersonName,
		Client:       strings.TrimSpace(p.ClientName),
		ReturnsTo:    returnsTo,
		Named:        named,
		Choice:       p.Choice,
		CSRF:         p.CSRFToken,
		ChoiceCSS:    choiceCSS,
		Options:      options,
		Shared:       shared,
		TTL:          minutes,
		New:          p.NewAgent,
		NewChecked:   newChecked,
		NewError:     p.NewError,
		NewValue:     newAgentChoice,
	})
}

// ---- /oauth/cli-callback ----

// cliCallbackScript is the copy button of the copy-code page. The page's policy admits it by its
// hash: change a byte and the hash changes with it.
const cliCallbackScript = `(function(){var b=document.getElementById("cli-code"),btn=document.getElementById("copy-btn"),s=document.getElementById("copy-status");if(!b||!btn)return;var t=null;function show(l,m){btn.textContent=l;if(s)s.textContent=m;clearTimeout(t);t=setTimeout(function(){btn.textContent="Copy code";},2000);}function fb(){b.focus();b.select();try{if(document.execCommand("copy")){show("Copied!","Code copied to clipboard.");return;}}catch(_){}if(s)s.textContent="Selected. Press Ctrl+C or Cmd+C to copy.";}b.addEventListener("click",function(){b.select();});btn.addEventListener("click",function(){if(navigator.clipboard&&navigator.clipboard.writeText){navigator.clipboard.writeText(b.value).then(function(){show("Copied!","Code copied to clipboard.");},fb);}else{fb();}});})();`

// cliCallbackCSP is the portal's policy with the script admitted by its SHA-256.
var cliCallbackCSP = func() string {
	sum := sha256.Sum256([]byte(cliCallbackScript))
	return PageCSP + "; script-src 'sha256-" + base64.StdEncoding.EncodeToString(sum[:]) + "'"
}()

type cliCallbackQuery struct {
	Code             *string `json:"code"`
	State            *string `json:"state"`
	Error            *string `json:"error"`
	ErrorDescription *string `json:"error_description"`
}

// CLICallback is GET /oauth/cli-callback: the page that shows the CLI's copy code, for a
// myllra login --oauth whose browser runs on another machine than the CLI. It is served whether
// or not the broker is on.
func CLICallback(w http.ResponseWriter, r *http.Request) error {
	var q cliCallbackQuery
	if err := httpx.ReadQuery(r, &q); err != nil {
		return err
	}
	return writeCLICallback(w, &q)
}

func writeCLICallback(w http.ResponseWriter, q *cliCallbackQuery) error {
	if failure := strings.TrimSpace(deref(q.Error)); failure != "" {
		detail := failure
		if desc := strings.TrimSpace(deref(q.ErrorDescription)); desc != "" {
			detail = failure + ": " + desc
		}
		return writePage(w, http.StatusBadRequest, PageCSP, "cli_failed.html", detail)
	}
	code := strings.TrimSpace(deref(q.Code))
	if code == "" {
		return writePage(w, http.StatusBadRequest, PageCSP, "cli_missing.html", nil)
	}
	if len(code) > 512 || strings.ContainsFunc(code, unicode.IsControl) {
		return writePage(w, http.StatusBadRequest, PageCSP, "cli_invalid.html", nil)
	}
	if state := strings.TrimSpace(deref(q.State)); state != "" && len(state) <= 512 &&
		!strings.ContainsFunc(state, unicode.IsControl) {
		code += "#" + state
	}
	return writePage(w, http.StatusOK, cliCallbackCSP, "cli_approved.html", struct{ Code, Script string }{code, cliCallbackScript})
}
