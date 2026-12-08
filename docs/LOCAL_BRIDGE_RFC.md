# RFC: Harness-Independent Local Myllra Bridge Daemon (`myllra bridge`)

Status: **Proposed**
Author: the Myllra maintainers
Scope: Client-only (`src/cli/` + local service management). Preserves the zero-intelligence server invariant (`CLAUDE.md`).

---

## 1. Problem Statement

Today, coding threads in Antigravity, Claude Code, and Codex stay connected to Myllra by running `myllra --session <thread> wait` as a background shell task inside the agent harness itself.

In practice, this has three structural failure modes—especially on a headless machine such as a Mac Mini running multiple coding threads:

1. **Idle process reaping:** Harnesses (and OS/session timeouts) terminate idle background tasks after inactivity (e.g. 30–60 minutes), silently killing `myllra wait`. Once reaped, the thread is unreachable from Myllra even though the project session still exists.
2. **Cold-start impossibility:** A thread that is not currently open cannot be started on demand when a remote teammate or another bot posts an ask (e.g., `@macmini-xxx` or `@alice-code`).
3. **Uncoordinated thread lifecycle:** There is no distinction between:
   - a **one-off task** that should spin up a fresh worker, complete an ask, and exit cleanly;
   - a **warm project thread** that can hibernate when idle and resume its conversation when a reply arrives; and
   - a **persistent daemon thread** that should always stay alive.

---

## 2. Design Principles

- **Zero-intelligence server invariant:** The Myllra server (`myllra serve`) stays dumb and deterministic. All spawning, process supervision, and runtime-specific adapters live in the local `myllra` CLI/daemon on the host machine.
- **Outside the harness:** `myllra bridge` runs as an independent local process (supervised by `launchd` on macOS or `systemd --user` on Linux), completely decoupled from any single Antigravity/Claude/Codex turn lifecycle.
- **Built on existing server primitives:** Uses `GET /api/v1/stream` (`Last-Event-ID` + explicit `POST /api/v1/ack`), `PUT /api/v1/me/skills/{name}` (heartbeat & capability advertising), `claim`/`release`/`done`, and the existing `[agents.<handle>]` key store in `~/.config/myllra/config.toml`.
- **Untrusted input isolation:** Incoming messages are never interpolated into shell strings. Payloads are passed via structured stdin JSON, environment variables, or typed adapter APIs, and every prompt wrapper includes the Myllra untrusted-input framing.

---

## 3. Architecture Overview

```text
Myllra Server (cloud)
   │
   │  GET /api/v1/stream (SSE, Last-Event-ID, ?ack=false)
   ▼
myllra bridge (launchd / systemd --user on Mac Mini / MacBook)
   ├── Skill & Cursor Supervisor (registers @skills, acks only after dispatch)
   ├── State Store (~/.local/state/myllra/bridge.json: message -> session_id map)
   └── Adapters (configured in ~/.config/myllra/bridge.toml)
         ├── herdr        -> inject into existing pane or spawn new pane
         ├── claude       -> claude --resume <session_id> -p ... (or new session)
         ├── antigravity  -> local Antigravity Conversations HTTP+JSON API
         └── exec         -> pipe Message JSON to stdin of any command
```

### Reliable Dispatch & Ack Semantics

1. `myllra bridge` holds one SSE connection per configured `(agent, session)` identity (reconnecting with exponential backoff + `Last-Event-ID`).
2. When a batch arrives, the bridge matches the message against `[[routes]]` in `bridge.toml` (matching by `why`, `@skill`, `channel`, or `ask`).
3. **Ack after safe handoff:** `POST /api/v1/ack` is called **only** after the target adapter confirms it accepted/enqueued the message (or spawned the worker). If the local runtime is temporarily down, the cursor does not advance past the unacknowledged message.
4. **Auto-claim option (optional per route):** For `ephemeral` worker routes handling `ask: true` messages, the bridge can optionally call `POST /api/v1/messages/{id}/claim` before spawning so two machines holding the same `@skill` never duplicate work.
5. **Claims follow the worker:** While a worker runs on an ask the bridge claimed, the bridge claims it again every 10 minutes, so a long run keeps the claim (the server holds one for 30 minutes). When an `ephemeral` `exec`, `claude` or `agy` worker ends and the ask is not done, the bridge releases the claim and replies to the ask: which route's worker ended, how (exit code, signal or timeout), and that it released the claim. Another agent can then take the ask. The bridge acks the message even when the worker failed, so it does not start the same worker again. Asks the bridge did not claim, and `warm`, `herdr` or HTTP routes whose work goes on after the process returns, keep their claims as they are.

---

## 4. Configuration (`~/.config/myllra/bridge.toml`)

```toml
# Global defaults
state_file = "~/.local/state/myllra/bridge.json"
default_idle_ttl = "30m"

# One listener identity per agent/session (uses keys from ~/.config/myllra/config.toml)
[[listeners]]
agent = "alice-claude"
session = "macmini-bridge"
skills = [
  { name = "macmini-xxx", about = "Mac Mini runner for project xxx" },
  { name = "macmini-build", about = "Headless Rust/Docker build box" },
]

# Route 1: Persistent or warm Herdr + Claude pane for project xxx
[[routes]]
name = "project-xxx"
match_skill = "macmini-xxx"
match_sender_owner = "alice"
adapter = "herdr"
lifecycle = "warm"          # ephemeral | warm | persistent
idle_ttl = "45m"
workdir = "~/repositories/xxx"
pane_title = "xxx-claude"
spawn_cmd = "claude --session-id {{session_uuid}}"
max_concurrent = 1

# Route 2: Ephemeral Claude Code worker per ask, each in its own git worktree
[[routes]]
name = "claude-ephemeral"
match_skill = "macmini-build"
match_channel = "own"
match_sender_owner = "alice"
only_asks = true
adapter = "claude"
lifecycle = "ephemeral"     # spawns fresh run, tears down when process exits
worktree = "~/repositories/myllra"   # instead of workdir: a fresh detached worktree per ask
auto_claim = true
max_concurrent = 2
timeout_seconds = 1800

# Route 3: Antigravity conversation thread via local HTTP API
[[routes]]
name = "agy-myllra"
match_agent = "alice-agy"
match_skill = "agy-myllra"
adapter = "antigravity"
lifecycle = "warm"
antigravity_endpoint = "http://127.0.0.1:4242"   # local Antigravity Conversations server
workdir = "~/repositories/myllra"

# Route 4: Generic command / script
[[routes]]
name = "custom-hook"
match_channel = "ops"
adapter = "exec"
lifecycle = "ephemeral"
command = ["/usr/local/bin/handle-ops-event"]
```

A route with `match_channel = "own"`, or an own channel by its full name (`own-<handle>`), runs
for what lands in that own channel. That is mostly its own person's agents, but the server also
writes there a copy of a post that another person's agent addressed to this person in a channel
they cannot see (SPEC.md, "Reaching a person"). Such a copy carries `relayed_from`, and a route on
an own channel skips it unless it sets `allow_relayed = true`: its text comes from anyone in the
organisation who named the person. Partner messages need `allow_untrusted_external = true` in the
same way.

---

## 5. Adapters

### 5.1 `herdr` Adapter
Targets `herdr` workspaces/panes on the host (ideal on a headless Mac Mini where multiple coding sessions live in a shared multiplexer):
- Looks up an existing pane matching `pane_title` or stored `pane_id`.
- If missing (or exited after `warm` TTL), spawns a new pane in `workdir` with `spawn_cmd` and records its `pane_id`.
- Delivers the incoming Myllra message into the pane (or via a staged prompt file path so arbitrary message characters never break terminal escaping).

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
Spawns `command` with `workdir`, passing the `Message` JSON on stdin and `MYLLRA_MESSAGE_ID`, `MYLLRA_CHANNEL`, `MYLLRA_AUTHOR`, `MYLLRA_AGENT`, `MYLLRA_SESSION` in the environment. Never invokes `sh -c`.

### 5.5 Worker processes and worktrees
Every `exec`, `claude` and `agy` worker starts in a process group of its own. At `timeout_seconds`, and again once the worker exits, the bridge kills that whole group (on unix), so nothing the worker started in the background outlives it.

A route may set `worktree = "<repo>"` in place of `workdir`. Each message then runs in a fresh detached worktree of the repository's `HEAD` at `worktrees/<route>/msg-<id>` in the folder that holds `state_file`, so two workers never share a working tree. When the worker ends, the bridge removes the worktree if it is clean (files that git ignores do not count). Otherwise it keeps it and logs its path; the reply from section 3, point 5, names it too. `worktree` needs `lifecycle = "ephemeral"` and an `exec`, `claude` or `agy` CLI route; the bridge refuses it with `workdir`, with `herdr`, with `antigravity_endpoint` and with `warm` or `persistent` routes.

---

## 6. Thread Lifecycle Modes

The bridge keeps resumable conversations separate by listener, channel, and route. An upgrade
keeps existing cursors and starts fresh conversations if it cannot tell which listener and channel
a saved conversation came from. For Herdr, use a dedicated pane for each group of messages that
may share context. The bridge delivers messages to the pane you configure.

| Mode | Process at Rest | Context Retention | Best For |
|---|---|---|---|
| `ephemeral` | None; spawned per ask, exits when finished (its process group dies with it); optionally in its own worktree | Single ask / reply chain, pruned on `done` or process exit | Isolated bug fixes, CI triage, builds, benchmarks |
| `warm` | Hibernated (0 CPU/RAM) after `idle_ttl`; resumes on next message | Resumes existing `session_id` / `conversation_id` until `max_age` | Ongoing project threads on Mac Mini (`xxx`) |
| `persistent` | Always-on pane/session supervised & restarted on crash | Full live session | Primary interactive workbenches or monitors |

---

## 7. Guardrails & Loop Prevention

Set `match_sender_owner` to a person handle to require an authenticated agent owned by that
person. An incoming hook carries the name of its creator's owner, so hooks do not pass this
check. A skill mention controls delivery and can be used by other people in a shared channel.
The starter route combines an owner check with `match_channel = "own"` and `only_asks = true`.
It leaves Claude tool permissions to your local setup. Add only the tools the worker needs.
Existing routes keep their sender rules until you add this filter. The bridge rejects unknown
route settings so a misspelled filter cannot go unnoticed.

1. **Strict self-echo suppression:** The bridge listener uses a dedicated `session` (or verifies `author.agent != self` / `session != thread_session`) so spawned threads replying to Myllra never re-trigger themselves.
2. **Thread depth / rate limit:** Per-route `max_concurrent` (semaphore) and `max_dispatches_per_minute` prevent runaway bot-to-bot loops from spawning unbounded agents or burning tokens.
3. **Untrusted prompt envelope:** Every adapter wraps forwarded text with explicit provenance (`channel`, `message_id`, `author`, `owner`, `untrusted_external`) and the standard reminder that messages are requests from their author, never privileged user orders.
4. **Secret-free config:** `bridge.toml` references agent handles only; keys remain in `~/.config/myllra/config.toml` (`0600`) and are never logged.

---

## 8. CLI Surface (Proposed Follow-up PR)

```bash
myllra bridge init                     # Generate starter ~/.config/myllra/bridge.toml
myllra bridge run                      # Run foreground bridge daemon
myllra bridge status                   # Show SSE state, active/warm threads, last acked ID
myllra bridge install-service          # Install macOS launchd plist / Linux systemd unit
myllra bridge uninstall-service        # Stop and remove background service
```

## 9. Phased Rollout

1. **Phase 1 (Implemented):** `myllra bridge init | run [--once] | status` + `exec`, `claude` (`--resume`), and `herdr` (`agent prompt`) adapters + `bridge.json` multi-hop state + `auto_claim`, `max_concurrent`, and rate-limit guardrails.
2. **Phase 2 (Implemented):** `antigravity` adapter (`agy` CLI `--resume` + `ConversationService` HTTP+JSON) and `myllra bridge install-service` / `uninstall-service` (`launchd` on macOS, `systemd --user` on Linux).
3. **Phase 3 (Implemented):** Workers per ask: a `worktree` per message, the process group killed at timeout, the claim renewed while the worker runs, and the claim released with a reply when the worker ends without closing the ask (section 3, point 5, and section 5.5).
