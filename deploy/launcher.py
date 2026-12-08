#!/usr/bin/env -S uv run --script
# /// script
# requires-python = ">=3.11"
# dependencies = ["mcp>=1.9,<2"]
# ///
"""The launcher's tools from a shell, for the deployment `myller` (Myllra's; the slug keeps the old name).

The launcher (srcfl/srcful-launcher) runs the small core on Sourceful's cluster. People drive it
from a chat, through its MCP server. This script calls the same tools from a shell, so that the
admin token is made, kept and sent without passing through a chat. README.md, "Run it for the
team", says when to run what.

    ./launcher.py up                 first start, safe to run again: deploy, database, settings
    ./launcher.py sync-env           push hardened runtime settings (encryption key, trust proxy)
    ./launcher.py redeploy [--wait]  build launch again, roll to it, optionally wait for /healthz
    ./launcher.py status
    ./launcher.py logs [N]           the last N lines, 50 unless given
    ./launcher.py stop               no container runs; the address, settings and database stay
    ./launcher.py start              runs it again after a stop

It reads the launcher's token from LAUNCHER_TOKEN, else asks for it without showing it. The token
is a core-api admin token: keep it out of files and chats.
"""

import asyncio
import getpass
import json
import os
import re
import secrets
import sys
import urllib.error
import urllib.request
from pathlib import Path

from mcp import ClientSession
from mcp.client.streamable_http import streamablehttp_client

LAUNCHER_MCP = os.environ.get("LAUNCHER_MCP_URL", "https://mcp.launch.sourceful.dev/launcher-mcp/mcp")
SLUG = "myller"
# The team's address (.launcher.toml). The launcher still serves https://myller.launch.sourceful.dev.
PUBLIC_URL = "https://sourceful.myllra.io"
GIT_URL = "https://github.com/srcfl/myllra"
# CI moves this branch to each commit on main that passes CI (.github/workflows/ci.yml, job launch).
GIT_REF = "launch"
PORT = 8787
# Tools that take the slug and nothing else. Each is a command here under the launcher's own name.
PLAIN = ("redeploy", "status", "stop", "start")


def env(name: str) -> str:
    """A MYLLRA_ variable, else the same one under its name from before the rename (MYLLER_)."""
    value = os.environ.get(name, "").strip()
    if not value and name.startswith("MYLLRA_"):
        value = os.environ.get("MYLLER_" + name.removeprefix("MYLLRA_"), "").strip()
    return value


# Where Myllra's secrets are kept locally (mode 0600). Env vars can override file paths or values.
# A machine set up before the rename keeps them in ~/.config/myller; they are read from there, never
# made anew, because a new encryption key could not open the webhook secrets already stored.
_NEW_DIR = Path.home() / ".config" / "myllra"
_OLD_DIR = Path.home() / ".config" / "myller"
CONFIG_DIR = _OLD_DIR if not _NEW_DIR.exists() and _OLD_DIR.exists() else _NEW_DIR
ADMIN_TOKEN_FILE = Path(env("MYLLRA_ADMIN_TOKEN_FILE") or CONFIG_DIR / "admin-token")
ENCRYPTION_KEY_FILE = Path(env("MYLLRA_ENCRYPTION_KEY_FILE") or CONFIG_DIR / "encryption-key")


class Failed(Exception):
    pass


def read_or_create_secret(path: Path, label: str, env_var: str | None = None) -> str:
    """Loads a secret from env_var/file, or creates 64 hex chars on disk (mode 0600)."""
    if env_var:
        from_env = env(env_var)
        if from_env:
            if len(from_env) < 32:
                raise Failed(f"{env_var} holds fewer than 32 characters")
            return from_env
    if path.exists():
        token = path.read_text().strip()
        if len(token) < 32:
            raise Failed(f"{path} holds fewer than 32 characters; delete it to make a new one")
        return token
    path.parent.mkdir(mode=0o700, parents=True, exist_ok=True)
    token = secrets.token_hex(32)
    fd = os.open(path, os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600)
    with os.fdopen(fd, "w") as f:
        f.write(token + "\n")
    print(f"made {label} in {path}")
    return token


def admin_token() -> str:
    return read_or_create_secret(ADMIN_TOKEN_FILE, "an admin token", "MYLLRA_ADMIN_TOKEN")


def existing_admin_token() -> str | None:
    from_env = env("MYLLRA_ADMIN_TOKEN")
    if from_env:
        if len(from_env) < 32:
            raise Failed("MYLLRA_ADMIN_TOKEN holds fewer than 32 characters")
        return from_env
    if ADMIN_TOKEN_FILE.exists():
        return admin_token()
    return None


def encryption_key() -> str:
    return read_or_create_secret(ENCRYPTION_KEY_FILE, "an encryption key", "MYLLRA_ENCRYPTION_KEY")


def extract_observed_state(status_text: str) -> str | None:
    try:
        data = json.loads(status_text)
        if isinstance(data, dict) and isinstance(data.get("observed_state"), str):
            return data["observed_state"].strip().lower()
    except json.JSONDecodeError:
        pass
    m = re.search(r'"?observed_state"?\s*[:=]\s*"?([a-zA-Z0-9_-]+)"?', status_text, re.IGNORECASE)
    return m.group(1).strip().lower() if m else None


async def wait_ready(session: ClientSession, timeout_secs: int = 900) -> None:
    loop = asyncio.get_running_loop()
    deadline = loop.time() + timeout_secs
    await asyncio.sleep(5)
    while True:
        status_text = await call(session, "status", slug=SLUG)
        state = extract_observed_state(status_text)
        print(f"status: observed_state={state or 'unknown'}")
        if state == "ready":
            break
        if state in ("failed", "error", "crashloopbackoff"):
            raise Failed(f"deployment entered {state}:\n{status_text}")
        if loop.time() >= deadline:
            raise Failed(f"timed out after {timeout_secs}s waiting for observed_state=ready:\n{status_text}")
        await asyncio.sleep(10)

    for attempt in range(6):
        try:
            with urllib.request.urlopen(f"{PUBLIC_URL}/healthz", timeout=10) as resp:
                body = resp.read().decode("utf-8", errors="replace")
                if resp.status == 200 and '"ok":true' in body.replace(" ", ""):
                    print(f"healthy: {PUBLIC_URL}/healthz -> {body.strip()}")
                    return
        except (urllib.error.URLError, TimeoutError) as err:
            if attempt == 5:
                raise Failed(f"{PUBLIC_URL}/healthz did not become healthy: {err}") from err
        await asyncio.sleep(5)
    raise Failed(f"{PUBLIC_URL}/healthz did not return {{\"ok\":true}}")


async def call(session: ClientSession, tool: str, **args) -> str:
    """Calls one tool and returns its text. The launcher reports its own errors as text too."""
    result = await session.call_tool(tool, args)
    text = "\n".join(c.text for c in result.content if c.type == "text")
    if result.isError or text.startswith("core/ returned HTTP"):
        raise Failed(f"{tool}: {text}")
    return text


async def up(session: ClientSession) -> None:
    try:
        await call(session, "status", slug=SLUG)
        print(f"{SLUG} is already deployed")
    except Failed as e:
        if "HTTP 404" not in str(e):
            raise
        await call(session, "deploy", git_url=GIT_URL, git_ref=GIT_REF, name=SLUG, port=PORT, health_path="/healthz")
        print(f"asked the launcher to build and deploy {SLUG} from {GIT_REF}")
    # Safe to repeat: the same database comes back.
    await call(session, "enable_database", slug=SLUG)
    print("the database is on; the launcher sets DATABASE_URL")
    # One call, so the pod rolls once. The answer names the keys, never the values.
    values = {
        "MYLLRA_PUBLIC_URL": PUBLIC_URL,
        "MYLLRA_ADMIN_TOKEN": admin_token(),
        "MYLLRA_ENCRYPTION_KEY": encryption_key(),
        "MYLLRA_TRUST_PROXY": "true",
    }
    print(await call(session, "set_env_bulk", slug=SLUG, values=values))
    print(await call(session, "status", slug=SLUG))
    print(f"\nThe build takes some minutes. Follow it with `{sys.argv[0]} status`, then try {PUBLIC_URL}/healthz")


async def sync_env(session: ClientSession) -> None:
    """Pushes runtime hardening settings without overwriting an unknown existing admin token."""
    values = {
        "MYLLRA_PUBLIC_URL": PUBLIC_URL,
        "MYLLRA_ENCRYPTION_KEY": encryption_key(),
        "MYLLRA_TRUST_PROXY": "true",
    }
    tok = existing_admin_token()
    if tok:
        values["MYLLRA_ADMIN_TOKEN"] = tok
    print(await call(session, "set_env_bulk", slug=SLUG, values=values))


async def run(argv: list[str]) -> None:
    command = argv[0] if argv else ""
    if command not in ("up", "sync-env", "logs", *PLAIN):
        raise Failed("give one of: up, sync-env, redeploy [--wait], status, logs [N], stop, start")
    wait_after = False
    if command == "redeploy" and len(argv) > 1:
        if argv[1:] == ["--wait"]:
            wait_after = True
        else:
            raise Failed("redeploy takes at most --wait")
    tail = 50
    if command == "logs" and len(argv) > 1:
        if not argv[1].isdigit():
            raise Failed(f"logs takes a number of lines, not {argv[1]!r}")
        tail = int(argv[1])
    token = os.environ.get("LAUNCHER_TOKEN", "").strip()
    if not token:
        if not sys.stdin.isatty():
            raise Failed("set LAUNCHER_TOKEN, or run this in a terminal to be asked for the token")
        token = getpass.getpass("Launcher token: ").strip()
    if not token:
        raise Failed("no launcher token given")
    headers = {"Authorization": f"Bearer {token}"}
    async with (
        streamablehttp_client(LAUNCHER_MCP, headers=headers) as (read, write, _),
        ClientSession(read, write) as session,
    ):
        await session.initialize()
        if command == "up":
            await up(session)
        elif command == "sync-env":
            await sync_env(session)
        elif command == "logs":
            print(await call(session, "logs", slug=SLUG, tail=tail))
        else:
            print(await call(session, command, slug=SLUG))
            if wait_after:
                await wait_ready(session)


def causes(e: BaseException) -> list[BaseException]:
    """The errors inside a group: a refused connection or a 401 comes wrapped in one."""
    if isinstance(e, BaseExceptionGroup):
        return [c for inner in e.exceptions for c in causes(inner)]
    return [e]


def main() -> int:
    try:
        asyncio.run(run(sys.argv[1:]))
    # Whatever went wrong, here or in the connection, comes out as one line each.
    except Exception as e:  # noqa: BLE001
        for cause in causes(e):
            if isinstance(cause, Failed):
                print(f"launcher: {cause}", file=sys.stderr)
                continue
            # The first line only: httpx adds a link to a page about the status code.
            why = (str(cause) or type(cause).__name__).splitlines()[0]
            print(f"launcher: could not talk to {LAUNCHER_MCP}: {why}", file=sys.stderr)
            if "401" in why or "403" in why:
                print("launcher: the token is wrong, has run out, or is not an admin's", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main())
