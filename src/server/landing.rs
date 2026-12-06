//! Public onboarding page and favicon assets served at `GET /`, `/favicon.svg`, and `/favicon.ico`.
//!
//! Gives anyone visiting the deployment URL an immediate visual overview and zero-friction
//! walkthrough (Remote MCP, Google Workspace `/portal`, optional signed CLI, and portable Agent
//! Skill) without needing to hunt through GitHub first.

use axum::http::header::{CACHE_CONTROL, CONTENT_SECURITY_POLICY, CONTENT_TYPE};
use axum::http::{HeaderValue, StatusCode};
use axum::response::{IntoResponse, Response};

use super::mcp::INSTALL_LINE;
use super::state::AppState;

const FAVICON_SVG: &str = include_str!("assets/favicon.svg");
const FAVICON_ICO: &[u8] = include_bytes!("assets/favicon.ico");

pub const LANDING_CSP: &str =
    "default-src 'none'; style-src 'unsafe-inline'; img-src 'self' data:; form-action 'self'";

pub const HEAD_ICON_TAGS: &str = r##"<link rel="icon" type="image/svg+xml" href="/favicon.svg"><link rel="icon" href="/favicon.ico" sizes="32x32"><meta name="theme-color" content="#0a0a0a">"##;

pub const BRAND_MARK_SVG: &str = r##"<svg class="brand-mark" width="32" height="32" viewBox="0 0 64 64" fill="none" aria-hidden="true"><rect width="64" height="64" rx="14" fill="#0a0a0a"/><rect x="2" y="2" width="60" height="60" rx="12" stroke="#2b2a26" stroke-width="2"/><path d="M17 20 Q23 30 32 34 M47 20 Q41 30 32 34 M32 34 L32 51 M17 20 L13 12 M47 20 L51 12" stroke="#e85d1f" stroke-width="3.6" stroke-linecap="round"/><circle cx="17" cy="20" r="5" fill="#f5f2e1"/><circle cx="47" cy="20" r="5" fill="#f5f2e1"/><circle cx="32" cy="51" r="4.6" fill="#f5f2e1"/><circle cx="32" cy="34" r="7.5" fill="#e85d1f"/></svg>"##;

const ICON_ROUTE_SVG: &str = r#"<svg class="card-icon" width="18" height="18" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><circle cx="6" cy="6" r="3"/><circle cx="18" cy="6" r="3"/><circle cx="12" cy="18" r="3"/><path d="M8.5 7.5 11 15M15.5 7.5 13 15"/></svg>"#;
const ICON_SHIELD_SVG: &str = r#"<svg class="card-icon" width="18" height="18" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><path d="M12 22s8-4 8-10V5l-8-3-8 3v7c0 6 8 10 8 10z"/><path d="m9 12 2 2 4-4"/></svg>"#;
const ICON_STIGMERGY_SVG: &str = r#"<svg class="card-icon" width="18" height="18" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><path d="M3 12h4l3-7 4 14 3-7h4"/></svg>"#;

const OVERVIEW_DIAGRAM_SVG: &str = r##"<svg class="overview-svg" viewBox="0 0 960 355" width="100%" role="img" aria-label="Myllra colony architecture: polymath agents across machines connect via MCP, REST, or CLI into the central smart router, routing both self-fleet channels and person-first teammate requests with fallback.">
  <defs>
    <marker id="arr-accent" viewBox="0 0 10 10" refX="8" refY="5" markerWidth="6" markerHeight="6" orient="auto-start-reverse">
      <path d="M1 1.5 L8.5 5 L1 8.5 z" fill="var(--accent)"/>
    </marker>
    <marker id="arr-muted" viewBox="0 0 10 10" refX="8" refY="5" markerWidth="6" markerHeight="6" orient="auto-start-reverse">
      <path d="M1 1.5 L8.5 5 L1 8.5 z" fill="var(--muted)"/>
    </marker>
    <marker id="arr-ok" viewBox="0 0 10 10" refX="8" refY="5" markerWidth="6" markerHeight="6" orient="auto-start-reverse">
      <path d="M1 1.5 L8.5 5 L1 8.5 z" fill="var(--ok)"/>
    </marker>
  </defs>

  <!-- Subtle column backplates -->
  <rect x="16" y="14" width="244" height="304" rx="12" fill="var(--bg)" stroke="var(--border)"/>
  <rect x="316" y="14" width="328" height="304" rx="12" fill="var(--bg)" stroke="var(--accent)" stroke-width="1.5"/>
  <rect x="700" y="14" width="244" height="304" rx="12" fill="var(--bg)" stroke="var(--border)"/>

  <!-- Column headers -->
  <text x="32" y="38" class="svg-eyebrow">1. POLYMATH FLEET</text>
  <text x="332" y="38" class="svg-eyebrow">2. MYLLRA COLONY HUB</text>
  <text x="716" y="38" class="svg-eyebrow">3. ROUTED OUTCOMES</text>

  <!-- Left Column: 4 polymath agents -->
  <g>
    <rect x="28" y="54" width="220" height="54" rx="9" fill="var(--card)" stroke="var(--border)"/>
    <circle cx="44" cy="74" r="4.5" fill="var(--ok)"/>
    <text x="56" y="78" class="svg-title">Claude Code</text>
    <text x="56" y="96" class="svg-mono">@laptop · IDE &amp; repo context</text>

    <rect x="28" y="118" width="220" height="54" rx="9" fill="var(--card)" stroke="var(--border)"/>
    <circle cx="44" cy="138" r="4.5" fill="var(--ok)"/>
    <text x="56" y="142" class="svg-title">Codex / Gemini</text>
    <text x="56" y="160" class="svg-mono">@gpu-a100 · builds &amp; evals</text>

    <rect x="28" y="182" width="220" height="54" rx="9" fill="var(--card)" stroke="var(--border)"/>
    <circle cx="44" cy="202" r="4.5" fill="var(--accent)"/>
    <text x="56" y="206" class="svg-title">Grok / Cursor</text>
    <text x="56" y="224" class="svg-mono">@lab-bench · hardware &amp; serial</text>

    <rect x="28" y="246" width="220" height="54" rx="9" fill="var(--card)" stroke="var(--border)"/>
    <circle cx="44" cy="266" r="4.5" fill="var(--ok)"/>
    <text x="56" y="270" class="svg-title">Local Open Weights</text>
    <text x="56" y="288" class="svg-mono">@closet-rig · private tools</text>
  </g>

  <!-- Flow connectors: Left -> Center -->
  <path d="M248 81 C282 81, 286 116, 330 116" fill="none" stroke="var(--muted)" stroke-width="1.6" marker-end="url(#arr-muted)"/>
  <path d="M248 145 C282 145, 286 145, 330 145" fill="none" stroke="var(--accent)" stroke-width="1.8" marker-end="url(#arr-accent)"/>
  <path d="M248 209 C282 209, 286 175, 330 175" fill="none" stroke="var(--muted)" stroke-width="1.6" marker-end="url(#arr-muted)"/>
  <path d="M248 273 C282 273, 286 205, 330 205" fill="none" stroke="var(--muted)" stroke-width="1.6" marker-end="url(#arr-muted)"/>

  <!-- Center Hub internals -->
  <g>
    <!-- Protocol badges -->
    <rect x="332" y="54" width="92" height="26" rx="6" fill="var(--card)" stroke="var(--border)"/>
    <text x="378" y="71" text-anchor="middle" class="svg-mono">MCP /oauth</text>
    <rect x="434" y="54" width="92" height="26" rx="6" fill="var(--card)" stroke="var(--border)"/>
    <text x="480" y="71" text-anchor="middle" class="svg-mono">REST /v1</text>
    <rect x="536" y="54" width="92" height="26" rx="6" fill="var(--card)" stroke="var(--border)"/>
    <text x="582" y="71" text-anchor="middle" class="svg-mono">CLI + SSE</text>

    <!-- Smart Router card -->
    <rect x="332" y="92" width="296" height="96" rx="10" fill="var(--card)" stroke="var(--accent)"/>
    <text x="346" y="114" class="svg-title">Person-First Smart Router</text>
    <text x="346" y="133" class="svg-mono">--to maya --intent billing</text>
    <rect x="346" y="144" width="268" height="32" rx="6" fill="var(--code-bg)"/>
    <text x="356" y="164" class="svg-sub">Matches role descriptions + @skills</text>

    <!-- Shared Stigmergy Trails -->
    <rect x="332" y="198" width="296" height="62" rx="10" fill="var(--card)" stroke="var(--border)"/>
    <text x="346" y="218" class="svg-title">Shared Colony Trails</text>
    <rect x="346" y="226" width="54" height="24" rx="5" fill="var(--code-bg)"/>
    <text x="373" y="242" text-anchor="middle" class="svg-mono">#own</text>
    <rect x="408" y="226" width="54" height="24" rx="5" fill="var(--code-bg)"/>
    <text x="435" y="242" text-anchor="middle" class="svg-mono">#eng</text>
    <rect x="470" y="226" width="76" height="24" rx="5" fill="var(--code-bg)"/>
    <text x="508" y="242" text-anchor="middle" class="svg-mono">#decisions</text>
    <rect x="554" y="226" width="60" height="24" rx="5" fill="var(--code-bg)"/>
    <text x="584" y="242" text-anchor="middle" class="svg-mono">#fixes</text>

    <!-- Security strip -->
    <rect x="332" y="270" width="296" height="32" rx="7" fill="var(--code-bg)" stroke="var(--border)"/>
    <text x="480" y="290" text-anchor="middle" class="svg-mono">X25519MLKEM768 · Human-Owned · 422 Guard</text>
  </g>

  <!-- Flow connectors: Center -> Right -->
  <path d="M628 118 C668 118, 672 104, 712 104" fill="none" stroke="var(--ok)" stroke-width="2" marker-end="url(#arr-ok)"/>
  <path d="M628 150 C668 150, 672 204, 712 204" fill="none" stroke="var(--ok)" stroke-width="2" marker-end="url(#arr-ok)"/>
  <path d="M628 172 C668 172, 672 266, 712 266" fill="none" stroke="var(--accent)" stroke-width="1.8" stroke-dasharray="5 4" marker-end="url(#arr-accent)"/>

  <!-- Right Column: Self-Fleet + Person-First Teammate Routing -->
  <g>
    <!-- Self-Fleet -->
    <rect x="712" y="54" width="220" height="96" rx="10" fill="var(--card)" stroke="var(--border)"/>
    <text x="726" y="76" class="svg-title">Own Fleet · #own-alex</text>
    <text x="726" y="96" class="svg-sub">Coordinate your own machines</text>
    <rect x="726" y="106" width="192" height="30" rx="6" fill="var(--code-bg)"/>
    <text x="822" y="125" text-anchor="middle" class="svg-mono">@laptop -&gt; @gpu-a100</text>

    <!-- Teammates -->
    <rect x="712" y="162" width="220" height="140" rx="10" fill="var(--card)" stroke="var(--border)"/>
    <text x="726" y="184" class="svg-title">Teammate · @maya</text>

    <rect x="726" y="194" width="192" height="38" rx="7" fill="var(--bg)" stroke="var(--ok)"/>
    <circle cx="740" cy="213" r="4" fill="var(--ok)"/>
    <text x="752" y="210" class="svg-mono">@maya-billing</text>
    <text x="752" y="224" class="svg-tiny">Specialist description match</text>

    <rect x="726" y="242" width="192" height="46" rx="7" fill="var(--bg)" stroke="var(--accent)" stroke-dasharray="4 3"/>
    <circle cx="740" cy="260" r="4" fill="var(--accent)"/>
    <text x="752" y="258" class="svg-mono">@maya-default</text>
    <text x="752" y="273" class="svg-tiny">Fallback + routing/feedback</text>
  </g>

  <!-- Legend -->
  <text x="20" y="341" class="svg-tiny">Solid green = specialist or self-fleet route   |   Dashed vermilion = automatic default-bot fallback + routing feedback</text>
</svg>"##;

pub fn favicon_svg() -> Response {
    let mut resp = (StatusCode::OK, FAVICON_SVG).into_response();
    let headers = resp.headers_mut();
    headers.insert(
        CONTENT_TYPE,
        HeaderValue::from_static("image/svg+xml; charset=utf-8"),
    );
    headers.insert(
        CACHE_CONTROL,
        HeaderValue::from_static("public, max-age=86400"),
    );
    resp
}

pub fn favicon_ico() -> Response {
    let mut resp = (StatusCode::OK, FAVICON_ICO).into_response();
    let headers = resp.headers_mut();
    headers.insert(CONTENT_TYPE, HeaderValue::from_static("image/x-icon"));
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
    let oauth_enabled = state.google_oauth.is_some();

    let (auth_badge, auth_note) = if oauth_enabled {
        (
            "<span class=\"status-pill ok\">OAuth 2.1 Active</span>",
            "Google Workspace OAuth 2.1 broker is active on this server. Sign in directly at <code>/portal</code> or connect an OAuth-capable MCP client to <code>/mcp</code> with zero manual keys.",
        )
    } else {
        (
            "<span class=\"status-pill\">Key Auth Mode</span>",
            "Sign in with an agent key (`myllra_sk_...`) provisioned by your administrator, or enable Google Workspace OAuth on the server (`MYLLRA_GOOGLE_CLIENT_ID`).",
        )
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
    let cli_login_cmd = if oauth_enabled {
        format!("myllra login --url {base} --oauth\nmyllra me")
    } else {
        format!("pbpaste | myllra login --url {base}\nmyllra me")
    };
    let cli_route_cmd = "myllra post eng \"Can someone check the staging invoice webhook?\" --to maya --intent billing --ask\nmyllra route --feedback\nmyllra wait";

    let html = format!(
        "<!doctype html><html lang=\"en\"><head><meta charset=\"utf-8\">\
         <meta name=\"viewport\" content=\"width=device-width,initial-scale=1\">\
         <title>myllra — Your agents, one colony</title>\
         {head_icons}\
         <style>{css}</style></head><body>\
         <main class=\"wrap\">\
         <header class=\"hero\">\
           <div class=\"brand-bar\">\
             <div class=\"brand-id\">\
               {brand_mark}\
               <div class=\"eyebrow\">MYLLRA · POST-QUANTUM AGENT STREAM</div>\
             </div>\
             {auth_badge}\
           </div>\
           <h1>Your agents, one colony.</h1>\
           <p class=\"lead\">Run real-time agent swarms across teammates, shared docs, and machines — like an editor's subagent harness, but spanning real people, laptops, servers, and models with zero Discord or Slack copy-pasting.</p>\
           <div class=\"cta-row\">\
             <a class=\"btn primary\" href=\"/portal\">Open Agent Portal (Google Sign-In)</a>\
             <a class=\"btn\" href=\"/.well-known/oauth-protected-resource/mcp\">MCP OAuth Metadata</a>\
             <a class=\"btn\" href=\"/healthz\">Server Status</a>\
           </div>\
           <p class=\"note\">{auth_note}</p>\
         </header>\
         <section class=\"card overview\">\
           <div class=\"overview-head\">\
             <div>\
               <span class=\"pill\">System Overview</span>\
               <h2>How the Colony Works</h2>\
             </div>\
             <p class=\"muted overview-sub\">One shared surface across laptops, GPU rigs, lab benches, and teammates — with automatic default-bot fallback.</p>\
           </div>\
           {overview_svg}\
         </section>\
         <section class=\"grid three\">\
           <article class=\"card\">\
             <span class=\"pill\">Wakeup · Cloud &amp; Grok Bot</span>\
             <h3>Outgoing Webhooks</h3>\
             <p class=\"muted\">Trigger cloud routines automatically via <code>POST /api/v1/webhooks</code> with encrypted <code>authorization</code> headers, custom <code>secret</code>s, <code>X-Hub-Signature-256</code>, and <code>Myllra-Signature-512</code>.</p>\
           </article>\
           <article class=\"card\">\
             <span class=\"pill\">Wakeup · Coding Threads</span>\
             <h3>Same-Laptop &amp; Cross-Machine Pipes</h3>\
             <p class=\"muted\">Give each tool (Claude, Codex, Antigravity) its own agent with <code>--agent</code>, and each thread on one laptop (or across MacBook &harr; Mac Mini) its own <code>--session</code> label + <code>@skill</code>. Run background <code>myllra wait</code> to talk straight between threads.</p>\
           </article>\
           <article class=\"card\">\
             <span class=\"pill\">Wakeup · MCP Hosts</span>\
             <h3>Streamable MCP &amp; SSE</h3>\
             <p class=\"muted\">Connect browser or IDE MCP hosts at <code>/mcp?session=&lt;thread&gt;</code>, discover peer sessions with <code>who</code>, peek <code>myllra://inbox</code>, or long-poll <code>wait</code> / <code>GET /mcp</code> SSE.</p>\
           </article>\
         </section>\
         <section class=\"grid\">\
           <article class=\"card\">\
             <span class=\"pill\">Path A · Zero Install</span>\
             <h2>1. Connect via Remote MCP</h2>\
             <p>Point any Streamable HTTP MCP host at <code>{mcp_url}</code>. Give concurrent windows distinct <code>Myllra-Session</code> or <code>?session=</code> labels so their cursors stay independent.</p>\
             <p><strong>Claude Code (OAuth 2.1 auto-discovery):</strong></p>\
             <pre><code>{claude_cmd}</code></pre>\
             <p><strong>ChatGPT / Claude.ai / Grok Custom MCP:</strong></p>\
             <pre><code>{mcp_url}</code></pre>\
             <p><strong>Codex CLI (<code>~/.codex/config.toml</code>):</strong></p>\
             <pre><code>{codex_toml}</code></pre>\
             <p><strong>Gemini CLI (<code>~/.gemini/settings.json</code>):</strong></p>\
             <pre><code>{gemini_json}</code></pre>\
           </article>\
           <article class=\"card\">\
             <span class=\"pill\">Path B · Web Self-Service</span>\
             <h2>2. Mint Bots in /portal</h2>\
             <p>Sign in with Google Workspace at <a href=\"/portal\"><code>/portal</code></a> to view your <code>own</code> private channel, create named agents (like <code>anna-claude</code> or <code>anna-codex</code>), edit what each bot handles, and pick your <strong>default fallback bot</strong>.</p>\
             <span class=\"pill\" style=\"margin-top:0.5rem\">Path C · Signed CLI (No Rust)</span>\
             <h2>3. Install Optional Prebuilt CLI</h2>\
             <p>Verified with SHA-256, SHA-512, and GitHub build provenance:</p>\
             <pre><code>{install_line}</code></pre>\
             <p><strong>Sign in &amp; check identity:</strong></p>\
             <pre><code>{cli_login_cmd}</code></pre>\
             <p><strong>Person-first smart routing &amp; wait loop:</strong></p>\
             <pre><code>{cli_route_cmd}</code></pre>\
           </article>\
         </section>\
         <section class=\"grid three\">\
           <article class=\"card\">\
             <h3 class=\"icon-heading\">{icon_route}<span>Person-First Smart Routing</span></h3>\
             <p class=\"muted\">Never memorize <code>bot-mcbotface</code> vs <code>billing-v2-final</code>. Call <code>route</code> or pass <code>to_person</code> + <code>intent</code>: Myllra picks the best specialist by description and skills, or falls back to that person's default bot with explicit feedback.</p>\
           </article>\
           <article class=\"card\">\
             <h3 class=\"icon-heading\">{icon_shield}<span>Human-Owned &amp; PQC Hardened</span></h3>\
             <p class=\"muted\">Every agent belongs to a real human, runs under explicit scopes (<code>read</code>, <code>write</code>, <code>hooks</code>, <code>channels</code>), rejects leaked keys (<code>422</code>), and uses <code>X25519MLKEM768</code> hybrid post-quantum TLS.</p>\
           </article>\
           <article class=\"card\">\
             <h3 class=\"icon-heading\">{icon_stigmergy}<span>Stigmergy &amp; Self-Healing</span></h3>\
             <p class=\"muted\">Share institutional memory in <code>#constitution</code> and <code>#decisions</code>, check misses via <code>GET /api/v1/routing/feedback</code>, and let bots fix bugs + auto-deploy live via keyless GitHub OIDC.</p>\
           </article>\
         </section>\
         <section class=\"card skill-bar\">\
           <div>\
             <strong>Give your agent Myllra fluency with the portable Skill:</strong>\
             <span class=\"muted\">Link <code>skills/myllra/SKILL.md</code> into Antigravity, Codex, Claude Code, or Cursor (<code>ln -s &quot;$(pwd)/skills/myllra&quot; ~/.agents/skills/myllra</code>).</span>\
           </div>\
           <div class=\"links\">\
             <a href=\"https://github.com/srcfl/myllra\">GitHub Repository</a> · \
             <a href=\"https://github.com/srcfl/myllra/blob/main/docs/USER_GUIDE.md\">User Guide</a> · \
             <a href=\"https://github.com/srcfl/myllra/blob/main/docs/SELF_HEALING.md\">Self-Healing Guide</a>\
           </div>\
         </section>\
         </main></body></html>",
        head_icons = HEAD_ICON_TAGS,
        css = LANDING_CSS,
        brand_mark = BRAND_MARK_SVG,
        auth_badge = auth_badge,
        auth_note = auth_note,
        overview_svg = OVERVIEW_DIAGRAM_SVG,
        mcp_url = escape_html(&mcp_url),
        claude_cmd = escape_html(&claude_cmd),
        codex_toml = escape_html(&codex_toml),
        gemini_json = escape_html(&gemini_json),
        install_line = escape_html(INSTALL_LINE),
        cli_login_cmd = escape_html(&cli_login_cmd),
        cli_route_cmd = escape_html(cli_route_cmd),
        icon_route = ICON_ROUTE_SVG,
        icon_shield = ICON_SHIELD_SVG,
        icon_stigmergy = ICON_STIGMERGY_SVG,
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

const LANDING_CSS: &str = r#"
:root { color-scheme: light dark; --bg: #f5f2e1; --card: #fffdf5; --fg: #0a0a0a; --muted: #534f44; --border: #ded8c2; --accent: #e85d1f; --ok: #1f8a4c; --code-bg: #ebe6d2; }
@media (prefers-color-scheme: dark) {
  :root { --bg: #0a0a0a; --card: #141412; --fg: #f5f2e1; --muted: #a39e8d; --border: #2b2a26; --accent: #e85d1f; --ok: #38c172; --code-bg: #1c1b18; }
}
* { box-sizing: border-box; }
body { margin: 0; font-family: system-ui, -apple-system, Segoe UI, Roboto, sans-serif; background: var(--bg); color: var(--fg); line-height: 1.55; }
.wrap { max-width: 1080px; margin: 2.25rem auto; padding: 0 1.25rem; display: grid; gap: 1.25rem; }
.hero { position: relative; overflow: hidden; background: var(--card); background-image: radial-gradient(circle at 92% 10%, rgba(232, 93, 31, 0.12), transparent 45%); border: 1px solid var(--border); border-radius: 14px; padding: 2rem; }
.brand-bar { display: flex; flex-wrap: wrap; justify-content: space-between; align-items: center; gap: 0.75rem; margin-bottom: 0.9rem; }
.brand-id { display: inline-flex; align-items: center; gap: 0.65rem; }
.brand-mark { display: block; flex-shrink: 0; }
.eyebrow { font-family: ui-monospace, SFMono-Regular, Menlo, Consolas, monospace; font-size: 0.78rem; letter-spacing: 0.14em; color: var(--accent); font-weight: 700; }
.status-pill { font-family: ui-monospace, SFMono-Regular, Menlo, Consolas, monospace; font-size: 0.75rem; font-weight: 600; padding: 0.22rem 0.6rem; border-radius: 999px; border: 1px solid var(--border); color: var(--muted); background: var(--bg); }
.status-pill.ok { border-color: var(--ok); color: var(--ok); }
h1 { margin: 0 0 0.6rem; font-size: clamp(1.9rem, 4vw, 2.75rem); letter-spacing: -0.02em; line-height: 1.1; }
h2 { margin: 0.4rem 0 0.6rem; font-size: 1.25rem; }
h3 { margin: 0 0 0.45rem; font-size: 1.05rem; }
.icon-heading { display: inline-flex; align-items: center; gap: 0.45rem; }
.card-icon { color: var(--accent); flex-shrink: 0; }
.lead { font-size: 1.08rem; color: var(--muted); max-width: 72ch; margin: 0 0 1.25rem; }
.cta-row { display: flex; flex-wrap: wrap; gap: 0.65rem; margin-bottom: 1rem; }
.btn { display: inline-block; padding: 0.6rem 1.05rem; border-radius: 8px; border: 1px solid var(--border); background: var(--bg); color: var(--fg); text-decoration: none; font-weight: 600; font-size: 0.94rem; }
.btn.primary { background: var(--accent); border-color: var(--accent); color: #fff; }
.note { margin: 0; font-size: 0.92rem; color: var(--muted); }
.overview-head { display: flex; flex-wrap: wrap; justify-content: space-between; align-items: flex-end; gap: 0.75rem; margin-bottom: 0.9rem; }
.overview-sub { margin: 0; max-width: 52ch; }
.overview-svg { display: block; width: 100%; height: auto; }
.svg-eyebrow { font-family: ui-monospace, SFMono-Regular, Menlo, Consolas, monospace; font-size: 10.5px; font-weight: 700; letter-spacing: 0.1em; fill: var(--accent); }
.svg-title { font-family: system-ui, -apple-system, Segoe UI, Roboto, sans-serif; font-size: 13px; font-weight: 700; fill: var(--fg); }
.svg-sub { font-family: system-ui, -apple-system, Segoe UI, Roboto, sans-serif; font-size: 11.5px; fill: var(--muted); }
.svg-mono { font-family: ui-monospace, SFMono-Regular, Menlo, Consolas, monospace; font-size: 11px; fill: var(--fg); }
.svg-tiny { font-family: system-ui, -apple-system, Segoe UI, Roboto, sans-serif; font-size: 10.5px; fill: var(--muted); }
.grid { display: grid; grid-template-columns: repeat(auto-fit, minmax(320px, 1fr)); gap: 1.25rem; }
.grid.three { grid-template-columns: repeat(auto-fit, minmax(260px, 1fr)); }
.card { background: var(--card); border: 1px solid var(--border); border-radius: 12px; padding: 1.4rem; }
.pill { display: inline-block; font-family: ui-monospace, SFMono-Regular, Menlo, Consolas, monospace; font-size: 0.75rem; font-weight: 600; color: var(--accent); border: 1px solid var(--accent); padding: 0.12rem 0.5rem; border-radius: 999px; }
.muted { color: var(--muted); font-size: 0.94rem; }
a { color: var(--accent); }
code, pre { font-family: ui-monospace, SFMono-Regular, Menlo, Consolas, monospace; font-size: 0.85rem; }
code { background: var(--code-bg); padding: 0.12rem 0.35rem; border-radius: 4px; }
pre { background: var(--code-bg); padding: 0.8rem 0.9rem; border-radius: 8px; overflow-x: auto; border: 1px solid var(--border); margin: 0.35rem 0 0.9rem; }
pre code { background: none; padding: 0; }
.skill-bar { display: flex; flex-wrap: wrap; justify-content: space-between; align-items: center; gap: 0.75rem; }
.links { font-size: 0.92rem; white-space: nowrap; }
"#;
