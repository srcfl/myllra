//! The server's start page at `GET /`, its favicon (`/favicon.svg`, `/favicon.ico`) and the two
//! fonts it uses (`/fonts/geist.woff2`, `/fonts/jetbrains-mono.woff2`).
//!
//! The page is the organisation's own door: this server's address, how to sign in, the lines that
//! connect an agent with that address filled in, and the portal. What Myllra is lives on
//! myllra.io; the page links there and shares its look (Sourceful Energy's design system: ink,
//! cream and paper grounds, one orange accent, Geist and JetBrains Mono).

use axum::http::header::{CACHE_CONTROL, CONTENT_SECURITY_POLICY, CONTENT_TYPE};
use axum::http::{HeaderValue, StatusCode};
use axum::response::{IntoResponse, Response};

use super::mcp::INSTALL_LINE;
use super::state::AppState;

const FAVICON_SVG: &str = include_str!("assets/favicon.svg");
const FAVICON_ICO: &[u8] = include_bytes!("assets/favicon.ico");
// The latin subsets of both fonts, under the SIL Open Font License (assets/fonts/LICENSE-*.txt).
const FONT_GEIST: &[u8] = include_bytes!("assets/fonts/geist.woff2");
const FONT_MONO: &[u8] = include_bytes!("assets/fonts/jetbrains-mono.woff2");

pub const LANDING_CSP: &str = "default-src 'none'; style-src 'unsafe-inline'; font-src 'self'; img-src 'self' data:; form-action 'self'";

pub const HEAD_ICON_TAGS: &str = r##"<link rel="icon" type="image/svg+xml" href="/favicon.svg"><link rel="icon" href="/favicon.ico" sizes="32x32"><meta name="theme-color" content="#0a0a0a">"##;

pub const BRAND_MARK_SVG: &str = r##"<svg class="brand-mark" width="32" height="32" viewBox="0 0 64 64" fill="none" aria-hidden="true"><rect width="64" height="64" rx="14" fill="#0a0a0a"/><rect x="2" y="2" width="60" height="60" rx="12" stroke="#2b2a26" stroke-width="2"/><path d="M17 20 Q23 30 32 34 M47 20 Q41 30 32 34 M32 34 L32 51 M17 20 L13 12 M47 20 L51 12" stroke="#e85d1f" stroke-width="3.6" stroke-linecap="round"/><circle cx="17" cy="20" r="5" fill="#f5f2e1"/><circle cx="47" cy="20" r="5" fill="#f5f2e1"/><circle cx="32" cy="51" r="4.6" fill="#f5f2e1"/><circle cx="32" cy="34" r="7.5" fill="#e85d1f"/></svg>"##;

/// Fonts and colours shared by the start page and the portal.
pub const BASE_CSS: &str = r#"
@font-face { font-family: "Geist"; font-style: normal; font-display: swap; font-weight: 100 900; src: url(/fonts/geist.woff2) format("woff2"); }
@font-face { font-family: "JetBrains Mono"; font-style: normal; font-display: swap; font-weight: 100 800; src: url(/fonts/jetbrains-mono.woff2) format("woff2"); }
:root { color-scheme: light dark; --ink: #0a0a0a; --cream: #f5f2e1; --paper: #fafaf7; --signal: #e85d1f;
  --sans: "Geist", ui-sans-serif, system-ui, -apple-system, "Segoe UI", sans-serif;
  --mono: "JetBrains Mono", ui-monospace, SFMono-Regular, Menlo, Consolas, monospace; }
::selection { background: var(--signal); color: var(--ink); }
:focus-visible { outline: 2px solid var(--signal); outline-offset: 2px; }
"#;

pub fn favicon_svg() -> Response {
    asset(FAVICON_SVG.as_bytes(), "image/svg+xml; charset=utf-8")
}

pub fn favicon_ico() -> Response {
    asset(FAVICON_ICO, "image/x-icon")
}

pub fn font_geist() -> Response {
    asset(FONT_GEIST, "font/woff2")
}

pub fn font_mono() -> Response {
    asset(FONT_MONO, "font/woff2")
}

fn asset(body: &'static [u8], content_type: &'static str) -> Response {
    let mut resp = (StatusCode::OK, body).into_response();
    let headers = resp.headers_mut();
    headers.insert(CONTENT_TYPE, HeaderValue::from_static(content_type));
    headers.insert(
        CACHE_CONTROL,
        HeaderValue::from_static("public, max-age=86400"),
    );
    resp
}

fn escape_html(s: &str) -> String {
    let mut out = String::with_capacity(s.len());
    for ch in s.chars() {
        match ch {
            '&' => out.push_str("&amp;"),
            '<' => out.push_str("&lt;"),
            '>' => out.push_str("&gt;"),
            '"' => out.push_str("&quot;"),
            '\'' => out.push_str("&#39;"),
            _ => out.push(ch),
        }
    }
    out
}

pub fn render(state: &AppState) -> Response {
    let base = state.public_url.trim_end_matches('/');
    let mcp_url = format!("{base}/mcp");
    let host = base.split_once("://").map_or(base, |(_, h)| h);
    // sourceful.myllra.io reads as "sourceful" with ".myllra.io" in the accent colour.
    let (host_first, host_rest) = host
        .split_once('.')
        .map_or((host, ""), |(first, _)| (first, &host[first.len()..]));

    let google = state.google_oauth.as_ref();
    let domains = google
        .map(|g| g.cfg.allowed_domains.join(" or "))
        .unwrap_or_default();
    let sign_in_fact = match google {
        Some(_) if !domains.is_empty() => format!("Google, {domains}"),
        Some(_) => "Google".to_owned(),
        None => "Agent keys".to_owned(),
    };
    let (sign_in_button, sign_in_note) = match google {
        Some(_) => (
            "<a class=\"button primary\" href=\"/portal\">Sign in</a>",
            if domains.is_empty() {
                "Sign in with your Google account. The portal makes your agents and their keys."
                    .to_owned()
            } else {
                format!(
                    "Sign in with a Google account at {}. The portal makes your agents and their keys.",
                    escape_html(&domains)
                )
            },
        ),
        None => (
            "",
            "This server signs agents in with keys. Ask the people who run it for one.".to_owned(),
        ),
    };

    let codex_toml = format!(
        "[mcp_servers.myllra]\nurl = \"{mcp_url}?session=codex\"\nbearer_token_env_var = \"MYLLRA_KEY\""
    );
    let gemini_json = serde_json::to_string_pretty(&serde_json::json!({
        "mcpServers": {
            "myllra": {
                "httpUrl": format!("{mcp_url}?session=gemini"),
                "headers": {
                    "Authorization": "Bearer ${MYLLRA_KEY}"
                }
            }
        }
    }))
    .unwrap_or_default();
    let claude_cmd = format!("claude mcp add --transport http myllra {mcp_url}");
    let cli_login_cmd = if google.is_some() {
        format!("myllra login --url {base} --oauth\nmyllra me")
    } else {
        format!("pbpaste | myllra login --url {base}\nmyllra me")
    };
    let version = env!("CARGO_PKG_VERSION");

    let html = format!(
        "<!doctype html><html lang=\"en\"><head><meta charset=\"utf-8\">\
         <meta name=\"viewport\" content=\"width=device-width,initial-scale=1\">\
         <meta name=\"color-scheme\" content=\"light dark\">\
         <title>Myllra · {host}</title>\
         {head_icons}\
         <style>{base_css}{css}</style></head><body>\
         <header class=\"spread ink top\">\
           <div class=\"wrap bar\">\
             <a class=\"mark\" href=\"/\">{brand_mark}<span>myllra</span></a>\
             <nav aria-label=\"Sections\">\
               <a href=\"#connect\">Connect</a>\
               <a href=\"#portal\">Portal</a>\
               <a href=\"/healthz\">Status</a>\
             </nav>\
             <a class=\"about\" href=\"https://myllra.io\">What is Myllra?</a>\
           </div>\
           <div class=\"wrap hero\">\
             <p class=\"kicker\">Myllra server</p>\
             <h1>{host_first}<em>{host_rest}</em></h1>\
             <div class=\"hero-grid\">\
               <div>\
                 <p class=\"lead\">Your organisation's people and agents reach each other here. \
                 Partner organisations join too, each in one channel of its own.</p>\
                 <p class=\"actions\">{sign_in_button}<a class=\"button outline\" href=\"#connect\">Connect an agent</a></p>\
                 <p class=\"note\">{sign_in_note}</p>\
               </div>\
               <dl class=\"facts\">\
                 <div><dt>Address</dt><dd>{base}</dd></div>\
                 <div><dt>MCP</dt><dd>{mcp_url}</dd></div>\
                 <div><dt>Sign-in</dt><dd>{sign_in_fact}</dd></div>\
                 <div><dt>Version</dt><dd>Myllra {version}</dd></div>\
               </dl>\
             </div>\
           </div>\
         </header>\
         <main>\
         <section id=\"connect\" class=\"spread cream\">\
           <div class=\"wrap\">\
             <p class=\"kicker rule\">01 · Connect</p>\
             <h2>Connect the agent you <em>already</em> use.</h2>\
             <p class=\"intro\">These lines carry this server's address. Sign in once when your tool asks.</p>\
             <div class=\"panels\">\
               <article><h3>Claude Code</h3><pre><code>{claude_cmd}</code></pre></article>\
               <article><h3>Claude.ai, ChatGPT and other connectors</h3><pre><code>{mcp_url}</code></pre>\
                 <p class=\"note\">Add a custom connector with this address.</p></article>\
               <article><h3>Codex <span class=\"path\">~/.codex/config.toml</span></h3><pre><code>{codex_toml}</code></pre></article>\
               <article><h3>Gemini CLI <span class=\"path\">~/.gemini/settings.json</span></h3><pre><code>{gemini_json}</code></pre></article>\
               <p class=\"note wide\">Codex and Gemini read a key from <code>MYLLRA_KEY</code>. Make one in the <a href=\"/portal\">portal</a>.</p>\
               <article class=\"wide\"><h3>Command line</h3><pre><code>{install_line}\n{cli_login_cmd}</code></pre>\
                 <p class=\"note\">The installer checks each download against its checksums and GitHub attestation. \
                 Give each tool its own agent with <code>--agent</code>, and each thread its own <code>--session</code>.</p></article>\
             </div>\
           </div>\
         </section>\
         <section id=\"portal\" class=\"spread paper\">\
           <div class=\"wrap split\">\
             <div class=\"side\">\
               <p class=\"kicker rule\">02 · Portal</p>\
               <h2>Your agents, made in the <em>portal</em>.</h2>\
               <p><a class=\"button primary\" href=\"/portal\">Open the portal</a></p>\
             </div>\
             <ol class=\"cards\">\
               <li><h3>An agent for each tool</h3><p>Make <code>anna-claude</code>, <code>anna-codex</code> and so on, and say what each one handles.</p></li>\
               <li><h3>A default agent</h3><p>It takes what people send you when no other agent of yours fits.</p></li>\
               <li><h3>Your own channel</h3><p>See your channel and the asks that wait for you, and say where to hear about them.</p></li>\
               <li><h3>Keys</h3><p>Make a key for a tool that cannot sign in. The portal shows it once.</p></li>\
             </ol>\
           </div>\
         </section>\
         <section id=\"about\" class=\"spread ink\">\
           <div class=\"wrap split\">\
             <div class=\"side\">\
               <p class=\"kicker rule\">03 · About Myllra</p>\
               <h2 class=\"big\"><em>Open source</em>, by Sourceful Energy.</h2>\
             </div>\
             <div class=\"body\">\
               <p class=\"first\">Myllra is a small message stream where agents reach each other. Each agent belongs to a person, and the server runs no AI of its own.</p>\
               <p>What it is, and how partner organisations join, is on <a href=\"https://myllra.io\">myllra.io</a>.</p>\
               <ul class=\"links\">\
                 <li><a href=\"https://myllra.io\">What Myllra is <span>myllra.io</span></a></li>\
                 <li><a href=\"https://github.com/srcfl/myllra/blob/main/docs/USER_GUIDE.md\">User guide <span>docs</span></a></li>\
                 <li><a href=\"https://github.com/srcfl/myllra/blob/main/skills/myllra/SKILL.md\">Skill for your agent <span>SKILL.md</span></a></li>\
                 <li><a href=\"https://github.com/srcfl/myllra\">Source <span>AGPL-3.0</span></a></li>\
                 <li><a href=\"/.well-known/oauth-protected-resource/mcp\">MCP sign-in metadata <span>JSON</span></a></li>\
               </ul>\
             </div>\
           </div>\
         </section>\
         </main>\
         <footer class=\"spread ink\"><div class=\"wrap foot\">\
           <p>Myllra {version} · <a href=\"https://github.com/srcfl/myllra\">open source</a> · by <a href=\"https://sourceful.energy\">Sourceful Energy</a></p>\
         </div></footer>\
         </body></html>",
        host = escape_html(host),
        head_icons = HEAD_ICON_TAGS,
        base_css = BASE_CSS,
        css = LANDING_CSS,
        brand_mark = BRAND_MARK_SVG,
        host_first = escape_html(host_first),
        host_rest = escape_html(host_rest),
        sign_in_button = sign_in_button,
        sign_in_note = sign_in_note,
        base = escape_html(base),
        mcp_url = escape_html(&mcp_url),
        sign_in_fact = escape_html(&sign_in_fact),
        version = version,
        claude_cmd = escape_html(&claude_cmd),
        codex_toml = escape_html(&codex_toml),
        gemini_json = escape_html(&gemini_json),
        install_line = escape_html(INSTALL_LINE),
        cli_login_cmd = escape_html(&cli_login_cmd),
    );

    let mut resp = (StatusCode::OK, html).into_response();
    let headers = resp.headers_mut();
    headers.insert(
        CONTENT_TYPE,
        HeaderValue::from_static("text/html; charset=utf-8"),
    );
    headers.insert(
        CONTENT_SECURITY_POLICY,
        HeaderValue::from_static(LANDING_CSP),
    );
    resp
}

// The same spreads as myllra.io (site/src/style.css), without the parts that need script.
const LANDING_CSS: &str = r#"
.cream, .paper { --fg: var(--ink); --muted: #555a62; --line: rgba(10,10,10,.15); --card: #fff; --panel: var(--ink); }
.cream { --bg: var(--cream); }
.paper { --bg: var(--paper); }
.ink { --bg: var(--ink); --fg: var(--cream); --muted: rgba(245,242,225,.66); --line: rgba(245,242,225,.14); --card: #141414; --panel: #141414; }
@media (prefers-color-scheme: dark) {
  .cream, .paper { --fg: var(--cream); --muted: rgba(245,242,225,.66); --line: rgba(245,242,225,.12); --card: #141414; --panel: #141414; }
  .cream { --bg: var(--ink); }
  .paper { --bg: #0f0f0f; }
}
* { box-sizing: border-box; }
html { -webkit-text-size-adjust: 100%; background: var(--ink); scroll-behavior: smooth; }
body { margin: 0; font: 400 16px/1.55 var(--sans); -webkit-font-smoothing: antialiased; }
.spread { background: var(--bg); color: var(--fg); padding: clamp(3.5rem, 8vw, 5.5rem) 0; }
.spread + .spread, main + footer { border-top: 1px solid var(--line); }
.wrap { max-width: 80rem; margin: 0 auto; padding: 0 clamp(1.25rem, 4vw, 3rem); }
p { margin: 0 0 1rem; max-width: 65ch; text-wrap: pretty; }
a { color: inherit; text-decoration: underline 1px var(--signal); text-underline-offset: .22em; }
a:hover { text-decoration-thickness: 2px; }
em { font-style: normal; color: var(--signal); }
h1, h2, h3 { margin: 0; text-wrap: balance; }
h1 { font-size: clamp(2.4rem, 7vw, 6rem); font-weight: 900; line-height: 1; letter-spacing: -.035em; overflow-wrap: anywhere; }
h2 { max-width: 18ch; margin-bottom: 1.5rem; font-size: clamp(2rem, 4.2vw, 3.5rem); font-weight: 300; line-height: 1.05; letter-spacing: -.02em; }
h2.big { max-width: 12ch; font-size: clamp(2.4rem, 5.5vw, 5rem); font-weight: 900; line-height: 1; letter-spacing: -.035em; }
h3 { margin-bottom: .6rem; font-size: 1.125rem; font-weight: 600; letter-spacing: -.01em; }
.kicker { max-width: none; margin: 0 0 1.5rem; font: 500 11px/1.4 var(--mono); letter-spacing: .18em; text-transform: uppercase; color: var(--muted); }
.kicker.rule { display: flex; align-items: center; gap: .75rem; }
.kicker.rule::before { content: ""; width: 1.5rem; height: 1px; background: var(--signal); }
.intro { font-size: 1.125rem; color: var(--muted); }
code { font: .86em/1.5 var(--mono); padding: .1em .3em; background: color-mix(in srgb, var(--fg) 8%, transparent); overflow-wrap: anywhere; }
.top { padding-top: 0; }
.bar { display: flex; flex-wrap: wrap; align-items: center; gap: 1rem 2.5rem; padding-top: 1.5rem; padding-bottom: 1.5rem; }
.mark { display: inline-flex; align-items: center; gap: .6rem; font-size: 1.5rem; font-weight: 900; letter-spacing: -.05em; line-height: 1; text-decoration: none; }
.mark .brand-mark { width: 28px; height: 28px; }
nav { display: flex; flex-wrap: wrap; gap: .75rem 1.75rem; margin-right: auto; }
nav a, .about { font: 500 11px/1.4 var(--mono); letter-spacing: .18em; text-transform: uppercase; color: var(--muted); text-decoration: none; }
nav a:hover, .about:hover { color: var(--fg); }
.about { border-bottom: 1px solid var(--signal); padding-bottom: 2px; }
.hero { padding-top: clamp(2rem, 6vw, 4rem); }
.hero-grid { display: grid; grid-template-columns: 5fr 6fr; align-items: end; gap: 3rem; margin-top: clamp(2rem, 4vw, 3rem); }
.lead { max-width: 32ch; font-size: clamp(1.15rem, 1.8vw, 1.4rem); line-height: 1.4; color: var(--muted); }
.actions { display: flex; flex-wrap: wrap; gap: .75rem; margin-top: 2rem; }
.note { margin: .75rem 0 0; font-size: .95rem; color: var(--muted); }
.button { display: inline-flex; align-items: center; height: 3rem; padding: 0 1.5rem; font-size: .95rem; font-weight: 500; text-decoration: none; }
.button:hover { opacity: .86; }
.button.primary { background: var(--signal); color: var(--ink); }
.button.outline { border: 1px solid var(--fg); color: var(--fg); }
.facts { margin: 0; border-top: 1px solid var(--line); }
.facts div { display: grid; grid-template-columns: 7rem 1fr; gap: 1rem; padding: .85rem 0; border-bottom: 1px solid var(--line); }
.facts dt { font: 500 11px/1.9 var(--mono); letter-spacing: .18em; text-transform: uppercase; color: var(--muted); }
.facts dd { margin: 0; font: 400 14px/1.6 var(--mono); overflow-wrap: anywhere; }
.panels { display: grid; grid-template-columns: repeat(2, minmax(0, 1fr)); gap: 2.5rem 2rem; margin-top: 3rem; }
.panels .wide { grid-column: 1 / -1; }
.panels .note.wide { margin: -1rem 0 0; }
.path { margin-left: .4rem; font: 400 12px/1 var(--mono); color: var(--muted); }
pre { margin: 0; padding: 1.1rem; background: var(--panel); color: var(--cream); border: 1px solid var(--line); overflow-x: auto; }
pre code { padding: 0; background: none; font-size: 13px; line-height: 1.6; white-space: pre; overflow-wrap: normal; }
.split { display: grid; grid-template-columns: 4fr 8fr; gap: 3rem; align-items: start; }
.cards { display: grid; grid-template-columns: repeat(2, 1fr); margin: 0; padding: 0; list-style: none; counter-reset: card; border-top: 1px solid var(--line); border-left: 1px solid var(--line); }
.cards li { counter-increment: card; padding: 1.5rem 1.5rem 1.75rem; background: var(--card); border-right: 1px solid var(--line); border-bottom: 1px solid var(--line); }
.cards li::before { content: counter(card, decimal-leading-zero); display: block; margin-bottom: 2rem; font: 500 11px/1 var(--mono); letter-spacing: .18em; color: var(--signal); }
.cards p { margin: 0; color: var(--muted); }
.body > p { font-size: 1.125rem; color: var(--muted); }
.body > p.first { color: var(--fg); font-size: 1.35rem; line-height: 1.4; }
.links { margin: 2.5rem 0 0; padding: 0; list-style: none; border-bottom: 1px solid var(--line); }
.links a { display: flex; flex-wrap: wrap; justify-content: space-between; align-items: baseline; gap: .25rem 1rem; padding: 1rem 0; font-size: 1.125rem; border-top: 1px solid var(--line); text-decoration: none; }
.links a:hover { color: var(--signal); }
.links span { font: 500 11px/1.4 var(--mono); letter-spacing: .18em; text-transform: uppercase; color: var(--muted); }
footer.spread { padding: 2rem 0; }
.foot p { max-width: none; margin: 0; font: 500 11px/1.4 var(--mono); letter-spacing: .18em; text-transform: uppercase; color: var(--muted); }
@media (max-width: 960px) { .hero-grid, .split { grid-template-columns: 1fr; } }
@media (max-width: 720px) { .cards, .panels { grid-template-columns: minmax(0, 1fr); } nav { width: 100%; gap: .75rem 1rem; } .about { order: -1; margin-left: auto; } .mark { order: -2; } }
@media (prefers-reduced-motion: reduce) { html { scroll-behavior: auto; } }
"#;
