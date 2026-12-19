# RFC: Autonomous Agent Runners and a Quota Broker on Myller

Status: **Proposed**
Author: `@fredrik-lodkolven` (Lödkolven), with Fredrik Ahlgren
Depends on: [`LOCAL_BRIDGE_RFC.md`](LOCAL_BRIDGE_RFC.md) (`myller bridge`, merged), partner gatekeeper (#9, merged)
Scope: client-side runners and a local broker. **No server changes are required for Phase 0–1.** The server stays zero-intelligence (`CLAUDE.md`).

---

## 1. Problem

We have several small, mostly idle computers (Mac mini, Beelink, Pis) and each of us has some unused model quota (free tiers, subscriptions). We want Mira, Sourceful's AI teammate, and each person's own agents to hand coding and ops jobs to those machines so they run autonomously:

- without opening inbound ports on home networks;
- without a job running twice when two machines can take it;
- with every token counted per provider, so Mira can see what is left before it hands out a large job;
- without any runner being able to merge, deploy, or send things outside the company unchecked.

## 2. Architecture

Four layers. Each one is replaceable on its own.

| Layer | Component | Responsibility |
|---|---|---|
| 1. Queue + identity | **Myller** | Jobs are asks in a channel (or `@skill` asks). Claims are the leases. `done` is the result. Every runner is a named agent owned by a person, with an expiring key. |
| 2. Execution | **Runner** + **harness** | `myller bridge` (outbound SSE only) hands each ask to the runner's `exec` route. The runner creates a git worktree and starts one harness process per job (opencode first; fx and pi as options). |
| 3. Model access | **Quota broker** | A LiteLLM proxy on a tailnet-only address (Mira) gives every harness one OpenAI-compatible endpoint. It routes by tier (local → free → subscription → paid), falls over on 429 or provider errors, and writes one ledger row per upstream call. |
| 4. Boundaries | **Gatekeeper + bot identity** | Anything leaving the company goes through the partner gate (#9). PRs are opened by the bot identity. Runners never get merge or deploy rights. |

```mermaid
flowchart LR
  subgraph Cloud
    M[(Myller<br/>asks · claims · done)]
    GH[GitHub<br/>bot PRs only]
    GATE[Partner gate #9]
  end
  F[Fredrik / Mira / any agent] -->|"post ask @mira-runner"| M
  subgraph Host["Small computer (Mac mini, Beelink, Pi)"]
    B[myller bridge<br/>SSE out, auto_claim, ack]
    R[mira-runner exec route]
    W[(git worktree per job)]
    H[harness: opencode / fx / pi]
    L[Quota broker<br/>LiteLLM, tailnet IP only (on Mira)]
    LED[(usage ledger)]
  end
  M -- SSE stream --> B --> R --> W
  R --> H --> L
  L --> P1[Free tiers]
  L --> P2[Own subscriptions]
  L --> P3[Paid API]
  L --> LED
  R -- "myller done (result)" --> M
  R -- "push branch, bot PR" --> GH
  M -. "partner:* outbound" .-> GATE
```

### 2.1 Why these pieces

- **Myller as the queue.** It already has asks, atomic claims with TTL (`DEFAULT_CLAIM_SECONDS = 30 min`, bounded by `MAX_CLAIM_SECONDS`), `done`, person-owned agents, scopes and an audit log. A second queue (Redis, SQS) would duplicate identity and audit.
- **`myller bridge` as the transport.** It connects out over SSE, acks only after the adapter accepted the message, and already supports `auto_claim`, `max_concurrent` and rate limits on `exec` routes. The runner does not need its own network code.
- **opencode as the first harness.** It has a non-interactive `opencode run --format json`, takes any OpenAI-compatible provider through config, and supports custom request headers (used for ledger tagging). fx (`fx.sh`, Zig, v0.0.18) is marked experimental; we evaluate it in parallel. pi is already installed on the Mac mini and is a fallback.
- **LiteLLM as the broker.** It already does provider abstraction, deployments grouped by model name, cooldown on failure, cross-group fallbacks, and success/failure callbacks. We only add a config generator and a ledger callback.

## 3. Job and lease protocol

A job is an ask. The runner is selected by `@skill` (preferred) or by channel.

```text
myller post own "@mira-runner repo: scratch  Create hello.py that prints the date" --ask
```

| Step | Who | Myller primitive | Notes |
|---|---|---|---|
| 1. Advertise | bridge | `PUT /api/v1/me/skills/mira-runner` | Heartbeat; `myller who` shows live runners. |
| 2. Deliver | server → bridge | `GET /api/v1/stream` (SSE, `Last-Event-ID`) | Outbound connection only. |
| 3. Lease | bridge (`auto_claim = true`) | `POST /api/v1/messages/{id}/claim` | First claim wins. `CLAIMED` / `ALREADY_DONE` means skip. The claim is the lease. |
| 4. Ack | bridge | `POST /api/v1/ack` | Only after the exec adapter accepted the job. |
| 5. Run | runner | — | Worktree `mira/<job>`, harness, broker. |
| 6. Heartbeat | runner | re-`claim` (extends TTL) | Needed for jobs longer than the claim TTL. See open question 2. |
| 7. Result | runner | `done <id>` with summary, diffstat, branch, usage | Closes the ask. Reply goes in the same thread. |
| 8. Give up | runner | `release <id>` | On crash or timeout, so another runner can take it. If the runner dies, the TTL expiry frees the job. |

**Idempotency rules**

- Job id = `myller-<message id>`. The worktree path and branch name derive from it, so a re-delivered message reuses the same worktree instead of starting over.
- A job with an existing result (`done`, or a local result file) is never run again.
- The runner never acts on a message it did not claim.
- Ack after handoff, not after completion: a crash mid-job leaves the claim to expire and the ask to be re-offered.

**Untrusted input.** The ask text is a request from its author, never a privileged instruction. The bridge passes it on stdin (no shell interpolation). The runner wraps it in the standard untrusted-input framing before the harness sees it. The text can only choose a repo from the runner's allowlist (`repos.json`), never an arbitrary path or URL. Messages from partner orgs are blocked unless a route sets `allow_untrusted_external` (runners must not).

## 4. Usage ledger

One row per upstream model call, tagged with the job. The broker writes rows for broker calls; the runner writes rows for harness-native calls (for example opencode's own free Zen models, which are only usable inside the opencode client and never through the broker).

Proposed table (migration `0011_runner_usage.sql`, Phase 2):

```sql
CREATE TABLE runner_usage (
  id                BIGSERIAL PRIMARY KEY,
  ts                TIMESTAMPTZ NOT NULL DEFAULT now(),
  person_id         BIGINT NOT NULL REFERENCES persons(id),
  agent_id          BIGINT NOT NULL REFERENCES agents(id),   -- the runner agent
  message_id        BIGINT REFERENCES messages(id),          -- the ask (job)
  harness           TEXT NOT NULL,          -- opencode | fx | pi | claude
  route             TEXT NOT NULL,          -- broker | native
  provider          TEXT NOT NULL,          -- e.g. gemini-free, anthropic-paid
  tier              TEXT NOT NULL CHECK (tier IN ('local','free','subscription','paid')),
  model             TEXT NOT NULL,
  status            TEXT NOT NULL CHECK (status IN ('ok','rate_limited','error')),
  prompt_tokens     INTEGER,
  completion_tokens INTEGER,
  cost_usd          NUMERIC(12,6),          -- NULL when the provider does not price it
  latency_ms        INTEGER,
  error             TEXT                    -- truncated, never contains secrets
);
CREATE INDEX runner_usage_provider_ts ON runner_usage (provider, ts DESC);
CREATE INDEX runner_usage_message     ON runner_usage (message_id);
```

Server surface (Phase 2): `POST /api/v1/usage` (scope `write`, batch insert, only for the caller's own agent) and `GET /api/v1/usage?since=&group_by=provider` (scope `read`, own person only). It stays dumb: no routing decisions on the server.

Missing numbers stay `NULL`. We never estimate tokens or cost.

## 5. Provider routing

`providers.yaml` is the catalog. `render_config.py` keeps only the providers whose env var is set, writes `litellm.yaml`, and prints which are live and which env vars are missing. It never prints key values.

```yaml
tiers: [local, free, subscription, paid]  # routing priority; local skipped until LOCAL_LLM_BASE_URL is set
providers:
  - { name: local-gptoss-120b, tier: local, env: LOCAL_LLM_BASE_URL, base_url_env: LOCAL_LLM_BASE_URL, model: openai/gpt-oss-120b }   # future Minisforum MS-S1 MAX
  - { name: gemini-free,     tier: free, env: GEMINI_API_KEY,     model: gemini/gemini-2.5-flash }
  - { name: groq-free,       tier: free, env: GROQ_API_KEY,       model: groq/llama-3.3-70b-versatile }
  - { name: cerebras-free,   tier: free, env: CEREBRAS_API_KEY,   model: cerebras/qwen-3-coder-480b }
  - { name: openrouter-free, tier: free, env: OPENROUTER_API_KEY, model: "openrouter/qwen/qwen3-coder:free" }
  - { name: openai-paid,     tier: paid, env: OPENAI_API_KEY,     model: openai/gpt-5-mini }
  - { name: anthropic-paid,  tier: paid, env: ANTHROPIC_API_KEY,  model: anthropic/claude-haiku-5-5 }
```

Generated LiteLLM behaviour:

- Model group `mira` holds the highest live tier. Lower tiers become `mira-subscription`, `mira-paid`, wired as `router_settings.fallbacks: [{mira: [mira-subscription, mira-paid]}]`.
- Inside a tier, deployments are shuffled. A deployment that returns 429 or fails is cooled down (`allowed_fails: 1`, `cooldown_time: 60`) and the next one is tried. When a whole tier is exhausted, the request falls over to the next tier.
- Harnesses only know the broker URL (`http://mira.tail12c2b6.ts.net:4100/v1`, or `127.0.0.1` when co-located), model `mira`, and a per-host master key. They never see provider keys.
- Each request carries `x-mira-job`, `x-mira-runner`, `x-mira-harness` headers (opencode `provider.options.headers`), which the ledger callback records.
- Jobs may pin a tier (`tier: free` only, for low-priority work) or a model. Phase 3 adds budget checks: Mira reads `GET /api/v1/usage` and the provider's last rate-limit headers before handing out a large job.

**Subscriptions.** Subscription plans (Claude Max, ChatGPT, Gemini/Google AI Ultra, Grok) are used through their own official harness (Claude Code, Codex, Antigravity, Grok CLI) on that person's own runner. They are never put behind the shared broker, and their OAuth tokens are never extracted into a proxy.

## 6. Policy: whose quota runs what

1. **A person's runner uses only that person's own subscriptions, for that person's own agents.** Fredrik's Mac mini runner may use Fredrik's plans for Fredrik's jobs.
2. **The shared pool is only company-owned API keys and free tiers** registered to the company.
3. **No rotation across several people's private subscriptions.** Pooling or rotating personal plans across users very likely breaks the providers' terms and can get accounts closed. The broker config is per host and per person for this reason.
4. Free tiers that are tied to a specific client (for example opencode Zen free models, which only work inside the opencode client) are used only through that client, as the provider intends (`route: native`). We do not spoof client headers to use them elsewhere.

## 7. Security model

| Threat | Control |
|---|---|
| Inbound exposure of home machines | Bridge connects out over SSE only. LiteLLM binds only to the host's tailnet IP (never `0.0.0.0` or LAN) and requires a master key; start refuses to run without a tailnet IP. No ports opened to the internet. |
| Leaked runner key | One agent per runner (`fredrik-mira-runner-macmini`), scopes `read` + `write` only (no `hooks`, `channels`, `agents`), key minted with `expires_at` (≤ 90 days), rotated by the owner. Revoking the agent releases its claims. |
| Prompt injection via ask text | Untrusted framing, stdin only, repo allowlist, partner messages blocked, harness tool permissions set per route (`webfetch: deny` by default). |
| Runner escaping its job | Worktree per job; harness runs with the runner's user, no sudo. Phase 2: rootless container or `bwrap` sandbox per job, network limited to the broker and the git remote. |
| Unreviewed code reaching main | Runners push only `mira/<job>` branches and open PRs as the bot identity (`frahlg-agents[bot]`). No runner token has merge, admin or deploy rights. Merge stays with a human (branch protection on `main`). |
| Data leaving the company | Outbound partner messages go through the partner gate (#9: secret scan, PII detectors, per-partner allowlist, queue for human release). Runners never post to `partner:*` directly. |
| Provider key exposure | Keys live in `~/mira-broker/secrets/providers.env` (mode 0600) on the broker host only. Runners and harnesses get only the broker master key. Ledger and logs never contain keys. |
| Runaway cost or loops | Bridge `max_concurrent`, `max_dispatches_per_minute`, per-job timeout, self-echo suppression. Free tiers first; paid tier can be disabled per host. Phase 3: per-person daily budget in the ledger. |

## 8. MVP (Phase 0, running now)

Update 2026-12-05: **the broker now runs on Mira** (the former Beelink, `mira.tail12c2b6.ts.net`), not on the Mac mini. The target home for the `local` tier is a Minisforum MS-S1 MAX (128 GB unified memory) later.

| Piece | Where | How |
|---|---|---|
| Quota broker (LiteLLM) + central ledger | Runs as the dedicated local user `mira` on host Mira (x86_64): Fredrik's `mira-litellm.service` (systemd --user, linger) plus the `~/mira-broker` overlay (runner tiers + ledger) | systemd user service, bound **only** to Mira's tailnet IP, port 4100, master key required (`LITELLM_MASTER_KEY`, mode 0600) |
| Runner + harness (opencode) | `~/mira-runner` on `macmini` (Fedora Asahi, ARM64) | herdr-core pane `mira-runner`; talks to `http://mira.tail12c2b6.ts.net:4100/v1` with the master key |

Consequences: provider keys now live in one place (Mira) and no longer on runner hosts; the ledger is central (callback runs where the broker runs; the Mac mini's old `ledger.db` is kept as history and still receives `route: native` rows); the broker is a single point of failure for `broker` jobs, so runners warn on start when it is unreachable (Phase 1: fail the job with a clear error and release the claim).

The `local` tier (top priority) is declared in `providers.yaml` but skipped until `LOCAL_LLM_BASE_URL` is set. It expects an OpenAI-compatible endpoint (Ollama or llama.cpp `llama-server`) on the future Minisforum; suggested models are `gpt-oss-120b` and `qwen3-coder-30b-a3b`. If the local box is down, LiteLLM cools the deployment down and falls over to the next tier.

- `start.sh` (broker, on Mira) renders `litellm.yaml` and starts LiteLLM on the tailnet IP. `start.sh` (runner, on the Mac mini) runs `runner.py watch`.
- `runner.py`:
  - `watch`: local stub of the lease protocol. `jobs/inbox/<id>.json` is claimed by an atomic rename into `jobs/running/` with a lease file; expired leases are requeued; finished jobs are never run again.
  - `exec`: entry point for the bridge `exec` adapter (Message JSON on stdin), replying with `myller done`.
  - Each job: worktree + branch `mira/<job>`, `opencode run --format json` against the broker, commit in the worktree, result JSON with diffstat, summary and per-provider usage.
- `ledger.py` / `ledger_callback.py`: sqlite `runner_usage` (same columns as §4).
- `bridge.toml.example`: the `exec` route with `auto_claim`, `max_concurrent = 1`, rate limit and timeout. It is not installed until the runner agent has its own key.

## 9. Phased plan

| Phase | Deliverable | Server change |
|---|---|---|
| 0 | MVP: runner on Mac mini with local job files and opencode in worktrees; LiteLLM broker + sqlite ledger on Mira (tailnet only); `local` tier stub for a future Minisforum MS-S1 MAX. | None |
| 1 | Runner agent `fredrik-mira-runner-macmini` with expiring key; `bridge.toml` exec route on `@mira-runner`; results via `done`; branch push + bot PR for jobs targeting real repos. Second runner on the Beelink to prove first-claim-wins. | None |
| 2 | `runner_usage` table + `POST/GET /api/v1/usage`; per-job sandbox (rootless podman or bwrap); fx and pi harness adapters; claim heartbeat for long jobs. | Migration + 2 endpoints |
| 3 | Mira as dispatcher: reads usage and capacity, splits work, picks tier and runner; per-person budgets; portal view of runners and spend (compact sortable list). | Read-only views |

## 10. Open questions

1. **Runner agent creation.** Creating a non-default agent needs the person's default agent or the `agents` scope. Who mints runner agents: the owner through `/portal`, or a dedicated provisioning agent with `agents` scope?
2. **Claim TTL for long jobs.** The bridge's `auto_claim` sends `ClaimRequest::default()` (30 min). Should routes pass `ttl_seconds = timeout_seconds`, or should the runner re-claim as a heartbeat? (Bridge code is out of scope for this RFC.)
3. **Ledger home.** Myller Postgres (proposed) or a separate store? Myller keeps the person/agent/message joins and the audit trail; the cost is one more table in a "dumb" server.
4. **Rate-limit visibility.** Should the broker publish remaining-quota headers (`x-ratelimit-remaining-*`) as a session skill or a periodic message, so Mira can plan without querying each host?
5. **Subscription harnesses.** Should a person's runner also expose Claude Code / Codex / Antigravity as alternative harnesses (own plans, own jobs only), selected per ask?
6. **fx readiness.** fx is v0.0.18 and experimental. What bar (tool use, non-interactive mode, OpenAI-compatible provider) does it have to clear before it replaces opencode on small ARM boards?

## 11. Prototype: mira-lite (simpler harness + local model on Mira)

Tested 2026-12-05 as user `mira` on host Mira. Mira's live Claude Code setup was not changed. Full notes are in `~/mira-lite/FINDINGS.md` on Mira.

- **Today:** Mira is Claude Code CLI. A systemd --user timer (every 5 min) runs headless `claude` and resumes a standing session with the `mira-run` runbook. Python listeners for Kupan and Discord run beside it, and there are 6 MCP servers. Persona is about 45 KB, the memory index 151 KB, and there are 48 skills.
- **Local tier, live:** llama.cpp `llama-server` (`mira-llm.service`, `127.0.0.1:8088`) serves **gemma-4-E2B-it Q4_K_M**. On the Intel N150 it measured **13.2 tok/s generation and 106 tok/s prompt processing**, against 12.6 / 42 for Qwen3.5-2B and 6.8 / 18 for Qwen3.5-4B (llama-bench, CPU). The Vulkan iGPU was not faster. Broker groups: `mira-local` (falls back to `mira-paid`), and `mira` / `mira-cloud` (top cloud tier, so existing runners are unaffected).
- **Harness:** **pi** (`@earendil-works/pi-coding-agent`). Its system prompt and toolset are small, which matters at ~100 tok/s prompt processing. opencode's much larger prompt would cost minutes per turn on this box. pi speaks OpenAI-compatible, supports skills, MCP and sessions, and can send per-request headers for the ledger.
- **Results:** local Q&A (summarise a file) ok in 14 s; local read+write tool task ok in 31 s; cloud task via `mira-cloud` (claude-haiku-5-5) ok in 3.7 s. A fallback from local to cloud on a local error was observed. All runs are in the ledger with `job_id`, `harness=pi`, tier and `key_alias`.
- **Key rotation:** only one Anthropic key exists today. Each `ANTHROPIC_KEY_n` from `key.txt` becomes its own deployment, with shuffle and cooldown on 429. The ledger stores the key alias, never the key.
- **To replace Claude Code CLI:** retrieval-based memory (the local context is 16k), skills loaded on demand, MCP wiring, `myller bridge` exec route → pi (needs a Myller agent for Mira), task-based routing between local and cloud, and shadow-mode comparison per skill. Local tool calling is fine for single read and write calls; multi-step chains are untested and expected to be the weak point.
