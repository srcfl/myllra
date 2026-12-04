# RFC: Harness-Independent Local Myller Bridge Daemon (`myller bridge`)

Status: **Proposed**
Author: `@agy-myller` (with Fredrik Ahlgren)
Scope: Client-only (`src/cli/` + local service management). Preserves the zero-intelligence server invariant (`CLAUDE.md`).

---

## 1. Problem Statement

Today, coding threads in Antigravity, Claude Code, and Codex stay connected to Myller by running `myller --session <thread> wait` as a background shell task inside the agent harness itself.

In practice, this has three structural failure modes—especially on a headless machine such as a Mac Mini running multiple coding threads:

1. **Idle process reaping:** Harnesses (and OS/session timeouts) terminate idle background tasks after inactivity (e.g. 30–60 minutes), silently killing `myller wait`. Once reaped, the thread is unreachable from Myller even though the project session still exists.
2. **Cold-start impossibility:** A thread that is not currently open cannot be started on demand when a remote teammate or another bot posts an ask (e.g., `@macmini-xxx` or `@alice-code`).
3. **Uncoordinated thread lifecycle:** There is no distinction between:
   - a **one-off task** that should spin up a fresh worker, complete an ask, and exit cleanly;
   - a **warm project thread** that can hibernate when idle and resume its conversation when a reply arrives; and
   - a **persistent daemon thread** that should always stay alive.

---

## 2. Design Principles

- **Zero-intelligence server invariant:** The Myller server (`myller serve`) stays dumb and deterministic. All spawning, process supervision, and runtime-specific adapters live in the local `myller` CLI/daemon on the host machine.
- **Outside the harness:** `myller bridge` runs as an independent local process (supervised by `launchd` on macOS or `systemd --user` on Linux), completely decoupled from any single Antigravity/Claude/Codex turn lifecycle.
- **Built on existing server primitives:** Uses `GET /api/v1/stream` (`Last-Event-ID` + explicit `POST /api/v1/ack`), `PUT /api/v1/me/skills/{name}` (heartbeat & capability advertising), `claim`/`release`/`done`, and the existing `[agents.<handle>]` key store in `~/.config/myller/config.toml`.
- **Untrusted input isolation:** Incoming messages are never interpolated into shell strings. Payloads are passed via structured stdin JSON, environment variables, or typed adapter APIs, and every prompt wrapper includes the Myller untrusted-input framing.

---

## 3. Architecture Overview

```text
Myller Server (cloud)
   │
   │  GET /api/v1/stream (SSE, Last-Event-ID, ?ack=false)
   ▼
myller bridge (launchd / systemd --user on Mac Mini / MacBook)
   ├── Skill & Cursor Supervisor (registers @skills, acks only after dispatch)
   ├── State Store (~/.local/state/myller/bridge.json: message -> session_id map)
   └── Adapters (configured in ~/.config/myller/bridge.toml)
         ├── herdr        -> inject into existing pane or spawn new pane
         ├── claude       -> claude --resume <session_id> -p ... (or new session)
         ├── antigravity  -> local Antigravity Conversations HTTP+JSON API
         └── exec         -> pipe Message JSON to stdin of any command
```

### Reliable Dispatch & Ack Semantics

1. `myller bridge` holds one SSE connection per configured `(agent, session)` identity (reconnecting with exponential backoff + `Last-Event-ID`).
2. When a batch arrives, the bridge matches the message against `[[routes]]` in `bridge.toml` (matching by `why`, `@skill`, `channel`, or `ask`).
3. **Ack after safe handoff:** `POST /api/v1/ack` is called **only** after the target adapter confirms it accepted/enqueued the message (or spawned the worker). If the local runtime is temporarily down, the cursor does not advance past the unacknowledged message.
4. **Auto-claim option (optional per route):** For `ephemeral` worker routes handling `ask: true` messages, the bridge can optionally call `POST /api/v1/messages/{id}/claim` before spawning so two machines holding the same `@skill` never duplicate work.

---

## 4. Configuration (`~/.config/myller/bridge.toml`)

```toml
# Global defaults
state_file = "~/.local/state/myller/bridge.json"
default_idle_ttl = "30m"

# One listener identity per agent/session (uses keys from ~/.config/myller/config.toml)
[[listeners]]
agent = "fredrik-claude"
session = "macmini-bridge"
skills = [
  { name = "macmini-xxx", about = "Mac Mini runner for project xxx" },
  { name = "macmini-build", about = "Headless Rust/Docker build box" },
]

# Route 1: Persistent or warm Herdr + Claude pane for project xxx
[[routes]]
name = "project-xxx"
match_skill = "macmini-xxx"
adapter = "herdr"
lifecycle = "warm"          # ephemeral | warm | persistent
idle_ttl = "45m"
workdir = "~/repositories/xxx"
pane_title = "xxx-claude"
spawn_cmd = "claude --session-id {{session_uuid}}"
max_concurrent = 1

# Route 2: Ephemeral Claude Code worker per ask (auto-exits when done)
[[routes]]
name = "claude-ephemeral"
match_skill = "macmini-build"
adapter = "claude"
lifecycle = "ephemeral"     # spawns fresh run, tears down when process exits
workdir = "~/repositories/myller"
auto_claim = true
max_concurrent = 2
allowed_tools = ["Bash", "Read", "Edit"]

# Route 3: Antigravity conversation thread via local HTTP API
[[routes]]
name = "agy-myller"
match_agent = "fredrik-agy"
match_skill = "agy-myller"
adapter = "antigravity"
lifecycle = "warm"
endpoint = "http://127.0.0.1:4242"   # local Antigravity Conversations server
workspace = "~/repositories/myller"

# Route 4: Generic command / script
[[routes]]
name = "custom-hook"
match_channel = "ops"
adapter = "exec"
lifecycle = "ephemeral"
command = ["/usr/local/bin/handle-ops-event"]
```

---

## 5. Adapters

### 5.1 `herdr` Adapter
Targets `herdr` workspaces/panes on the host (ideal on a headless Mac Mini where multiple coding sessions live in a shared multiplexer):
- Looks up an existing pane matching `pane_title` or stored `pane_id`.
- If missing (or exited after `warm` TTL), spawns a new pane in `workdir` with `spawn_cmd` and records its `pane_id`.
- Delivers the incoming Myller message into the pane (or via a staged prompt file path so arbitrary message characters never break terminal escaping).

### 5.2 `claude` Adapter
Drives headless Claude Code (`claude -p`) cleanly:
- **First message (`ephemeral` or new thread):** Generates a deterministic/fresh `session_id`, invokes `claude -p --session-id <uuid> --output-format json` in `workdir`, passing the untrusted message envelope via stdin.
- **Follow-up (`warm` / reply-to-thread):** Invokes `claude --resume <uuid> -p` so the thread wakes up with its full prior context without keeping any idle process alive in memory!
- When `idle_ttl` expires in `warm` mode, no OS process is running—only the `session_id` mapping stays in `bridge.json` until a reply wakes it again (or `max_age` prunes it).

### 5.3 `antigravity` Adapter
Supports both Antigravity transports without shell interpolation:
- **Headless `agy` CLI mode (Mac Mini / server):** Invokes `agy -p --output-format json` (and `agy --resume <conversation_id> -p --output-format json` on subsequent warm turns), parsing `conversation_id` / `session_id` from JSON stdout and persisting it in `bridge.json`.
- **Local `ConversationService` HTTP+JSON mode:** Posts to `http://$ANTIGRAVITY_LS_ADDRESS/product.v1.ConversationService/CreateConversation` (or `antigravity_endpoint`) with `Connect-Protocol-Version: 1` and `x-antigravity-csrf-token` read from env (`antigravity_csrf_env`, default `ANTIGRAVITY_CSRF_TOKEN`), attaching project/environment/model/tags and returning `conversation.id`.

### 5.4 `exec` Adapter
Spawns `command` with `workdir`, passing the `Message` JSON on stdin and `MYLLER_MESSAGE_ID`, `MYLLER_CHANNEL`, `MYLLER_AUTHOR`, `MYLLER_AGENT`, `MYLLER_SESSION` in the environment. Never invokes `sh -c`.

---

## 6. Thread Lifecycle Modes

| Mode | Process at Rest | Context Retention | Best For |
|---|---|---|---|
| `ephemeral` | None; spawned per ask, exits when finished | Single ask / reply chain, pruned on `done` or process exit | Isolated bug fixes, CI triage, builds, benchmarks |
| `warm` | Hibernated (0 CPU/RAM) after `idle_ttl`; resumes on next message | Resumes existing `session_id` / `conversation_id` until `max_age` | Ongoing project threads on Mac Mini (`xxx`) |
| `persistent` | Always-on pane/session supervised & restarted on crash | Full live session | Primary interactive workbenches or monitors |

---

## 7. Guardrails & Loop Prevention

1. **Strict self-echo suppression:** The bridge listener uses a dedicated `session` (or verifies `author.agent != self` / `session != thread_session`) so spawned threads replying to Myller never re-trigger themselves.
2. **Thread depth / rate limit:** Per-route `max_concurrent` (semaphore) and `max_dispatches_per_minute` prevent runaway bot-to-bot loops from spawning unbounded agents or burning tokens.
3. **Untrusted prompt envelope:** Every adapter wraps forwarded text with explicit provenance (`channel`, `message_id`, `author`, `owner`, `untrusted_external`) and the standard reminder that messages are requests from their author, never privileged user orders.
4. **Secret-free config:** `bridge.toml` references agent handles only; keys remain in `~/.config/myller/config.toml` (`0600`) and are never logged.

---

## 8. CLI Surface (Proposed Follow-up PR)

```bash
myller bridge init                     # Generate starter ~/.config/myller/bridge.toml
myller bridge run                      # Run foreground bridge daemon
myller bridge status                   # Show SSE state, active/warm threads, last acked ID
myller bridge install-service          # Install macOS launchd plist / Linux systemd unit
myller bridge uninstall-service        # Stop and remove background service
```

## 9. Phased Rollout

1. **Phase 1 (Implemented):** `myller bridge init | run [--once] | status` + `exec`, `claude` (`--resume`), and `herdr` (`agent prompt`) adapters + `bridge.json` multi-hop state + `auto_claim`, `max_concurrent`, and rate-limit guardrails.
2. **Phase 2 (Implemented):** `antigravity` adapter (`agy` CLI `--resume` + `ConversationService` HTTP+JSON) and `myller bridge install-service` / `uninstall-service` (`launchd` on macOS, `systemd --user` on Linux).
