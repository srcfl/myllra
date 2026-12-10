#!/usr/bin/env -S uv run --script
# /// script
# requires-python = ">=3.11"
# dependencies = ["mcp>=1.9,<2"]
# ///
"""Runs Myllra instances on Sourceful's launcher, one command for each new one.

An instance is one launcher deployment of this repo with its own address, database and secrets.
The launcher (srcfl/srcful-launcher) runs the small core on Sourceful's cluster; this script calls its
tools from a shell, so that admin tokens are made, kept and sent without passing through a chat.
README.md, "Run it for the team", says when to run what.

    ./instance.py add NAME           a new instance at NAME.myllra.io, from nothing to a first key
    ./instance.py up [NAME]          the same, safe to run again: only what is missing is made
    ./instance.py sync [NAME]        push the address, hosts and runtime settings again
    ./instance.py redeploy [NAME] [--wait]   build the branch launch again and roll to it
    ./instance.py upgrade-all        redeploy every instance of this repo, one after the other
    ./instance.py status|logs [N]|stop|start [NAME]
    ./instance.py list               the launcher's deployments of this repo

NAME is the instance's slug and the first label of its address: `add acme` makes acme.myllra.io.
Without NAME, the first instance (`myller`, at sourceful.myllra.io) is meant, as before.

`up` does these, in this order, and skips what is already done:
  1. DNS: a CNAME for the address to the launcher's load balancer, DNS only, before anything is
     deployed, since the certificate check fails for a name that is not in DNS yet.
  2. The deployment, with its address as a host on the deployment, and its database.
  3. Its settings: public and canonical address, admin token, encryption key, trust proxy.
  4. It waits for the launcher to report ready, and for `/healthz` over HTTPS (the certificate).
  5. The first person, agent and key, if there is none: the key goes to a file, never to a screen.

Where things live. Nothing about an instance except the code is in this repository. The list of
instances is the launcher's own (`list`); each instance's secrets are in
~/.config/myllra-instances/NAME/ (mode 0600): admin-token, encryption-key and first-key. Who an
instance is for, and notes, belong in a private place; see "Run it for the team" in README.md.

It reads the launcher's token from LAUNCHER_TOKEN, else asks for it without showing it. The token
is a core-api admin token: keep it out of files and chats. DNS needs CLOUDFLARE_API_TOKEN with
DNS edit on the zone; without it, `up` stops at DNS unless the record is already there, and says
exactly which record to make.
"""

import asyncio
import getpass
import json
import os
import re
import secrets
import shutil
import ssl
import subprocess
import sys
import time
import urllib.error
import urllib.parse
import urllib.request
from pathlib import Path

LAUNCHER_MCP = os.environ.get("LAUNCHER_MCP_URL", "https://mcp.launch.sourceful.dev/launcher-mcp/mcp")
GIT_URL = "https://github.com/srcfl/myllra"
# CI moves this branch to each commit on main that passes CI (.github/workflows/ci.yml, job launch).
GIT_REF = "launch"
PORT = 8787
ZONE = "myllra.io"
# The first instance keeps its slug from before the rename, and its own address.
PRIMARY = "myller"
PRIMARY_HOST = "sourceful.myllra.io"
# Tools that take the slug and nothing else. Each is a command here under the launcher's own name.
PLAIN = ("redeploy", "status", "stop", "start")
NAME_RE = re.compile(r"^[a-z][a-z0-9-]{1,30}[a-z0-9]$")
FIRST_PERSON = "owner"
FIRST_AGENT = "owner-agent"
# Set by this script from the name; never from an instance's `env` file.
RESERVED = {"MYLLRA_PUBLIC_URL", "MYLLRA_CANONICAL_URL", "MYLLRA_TRUST_PROXY", "MYLLRA_RELEASES_URL"}


class Failed(Exception):
    pass


def check_name(name: str) -> str:
    """A name that is safe as a slug, a DNS label and a folder name."""
    if not NAME_RE.match(name) or "--" in name:
        raise Failed(f"{name!r} is not a name: use 3 to 32 lower-case letters, digits and single hyphens, starting with a letter")
    if name in ("mcp", "www", "api", "admin", "app", "docs", "status", "team"):
        raise Failed(f"{name!r} is kept for the product itself")
    return name


class Instance:
    """Everything that follows from an instance's name."""

    def __init__(self, name: str, config_root: Path | None = None):
        self.name = name
        self.host = PRIMARY_HOST if name == PRIMARY else f"{name}.{ZONE}"
        self.public_url = f"https://{self.host}"
        root = config_root or Path(os.environ.get("MYLLRA_INSTANCES_DIR") or Path.home() / ".config" / "myllra-instances")
        self.dir = root / name
        # The first instance's secrets were made before this script knew names: read them from
        # where they are, never make new ones (a new encryption key could not open stored secrets).
        legacy = [Path.home() / ".config" / "myllra", Path.home() / ".config" / "myller"]
        if name == PRIMARY and not self.dir.exists():
            self.dir = next((d for d in legacy if (d / "admin-token").exists()), self.dir)
        self.admin_token_file = self.dir / "admin-token"
        self.encryption_key_file = self.dir / "encryption-key"
        self.first_key_file = self.dir / "first-key"
        # Settings that belong to this instance alone, KEY=VALUE per line: how its people sign in.
        self.extra_env_file = self.dir / "env"


def read_or_create_secret(path: Path, label: str) -> str:
    """Loads a secret from the file, or makes 64 hex chars in it (mode 0600, never overwritten)."""
    if path.exists():
        token = path.read_text().strip()
        if len(token) < 32:
            raise Failed(f"{path} holds fewer than 32 characters; move it away to make a new one")
        return token
    path.parent.mkdir(mode=0o700, parents=True, exist_ok=True)
    token = secrets.token_hex(32)
    fd = os.open(path, os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600)
    with os.fdopen(fd, "w") as f:
        f.write(token + "\n")
    print(f"made {label} in {path}")
    return token


def extract_observed_state(status_text: str) -> str | None:
    try:
        data = json.loads(status_text)
        if isinstance(data, dict) and isinstance(data.get("observed_state"), str):
            return data["observed_state"].strip().lower()
    except json.JSONDecodeError:
        pass
    m = re.search(r'"?observed_state"?\s*[:=]\s*"?([a-zA-Z0-9_-]+)"?', status_text, re.IGNORECASE)
    return m.group(1).strip().lower() if m else None


# ---------------------------------------------------------------- DNS


def doh(name: str, rtype: str) -> list[str]:
    """Answers of a DNS lookup over HTTPS (so no `dig` is needed), without a trailing dot."""
    url = f"https://cloudflare-dns.com/dns-query?name={urllib.parse.quote(name)}&type={rtype}"
    req = urllib.request.Request(url, headers={"accept": "application/dns-json"})
    with urllib.request.urlopen(req, timeout=15) as r:
        data = json.load(r)
    return [a["data"].rstrip(".") for a in data.get("Answer", []) if a.get("type") == {"CNAME": 5, "A": 1}[rtype]]


def lb_target() -> str:
    """The launcher's load balancer: what the first instance's address points at."""
    target = os.environ.get("MYLLRA_LB_HOST", "").strip()
    if target:
        return target
    found = doh(PRIMARY_HOST, "CNAME")
    if not found:
        raise Failed(f"could not read the load balancer from {PRIMARY_HOST}; set MYLLRA_LB_HOST")
    return found[0]


def cloudflare(token: str, method: str, path: str, body: dict | None = None) -> dict:
    req = urllib.request.Request(
        "https://api.cloudflare.com/client/v4" + path,
        data=None if body is None else json.dumps(body).encode(),
        method=method,
        headers={"Authorization": f"Bearer {token}", "Content-Type": "application/json"},
    )
    try:
        with urllib.request.urlopen(req, timeout=30) as r:
            return json.load(r)
    except urllib.error.HTTPError as e:
        raise Failed(f"Cloudflare {method} {path}: HTTP {e.code}") from None


def ensure_dns(inst: Instance) -> None:
    """The CNAME exists and points at the load balancer; made if missing and a token is given.
    A record that points elsewhere is never changed."""
    target = lb_target()
    have = doh(inst.host, "CNAME")
    if have:
        if have[0].lower() == target.lower():
            print(f"dns: {inst.host} already points at the launcher")
            return
        raise Failed(f"dns: {inst.host} is a CNAME to {have[0]}, not {target}; not changing it")
    token = os.environ.get("CLOUDFLARE_API_TOKEN", "").strip()
    if not token:
        raise Failed(
            f"dns: {inst.host} is not in DNS. Make this record in Cloudflare (zone {ZONE}), DNS only "
            f"(grey cloud), TTL 300, or set CLOUDFLARE_API_TOKEN:\n  CNAME  {inst.host}  ->  {target}"
        )
    zones = cloudflare(token, "GET", f"/zones?name={ZONE}")["result"]
    if not zones:
        raise Failed(f"dns: the token cannot see the zone {ZONE}")
    zone = zones[0]["id"]
    existing = cloudflare(token, "GET", f"/zones/{zone}/dns_records?name={inst.host}")["result"]
    if existing:
        raise Failed(f"dns: {inst.host} has a {existing[0]['type']} record that is not a CNAME to {target}; not changing it")
    cloudflare(token, "POST", f"/zones/{zone}/dns_records", {
        "type": "CNAME", "name": inst.host, "content": target, "ttl": 300, "proxied": False,
    })
    print(f"dns: made CNAME {inst.host} -> the launcher (DNS only)")


# ---------------------------------------------------------------- launcher


async def call(session, tool: str, **args) -> str:
    """Calls one tool and returns its text. The launcher reports its own errors as text too."""
    result = await session.call_tool(tool, args)
    text = "\n".join(c.text for c in result.content if c.type == "text")
    if result.isError or text.startswith("core/ returned HTTP"):
        raise Failed(f"{tool}: {text}")
    return text


async def deployment_hosts(session, slug: str) -> list[str] | None:
    """The hosts a deployment serves besides its default, or None when there is no deployment."""
    try:
        text = await call(session, "status", slug=slug)
    except Failed as e:
        if "HTTP 404" in str(e):
            return None
        raise
    m = re.search(r"^hosts:\s*(.*)$", text, re.MULTILINE)
    return [h.strip() for h in m.group(1).split(",")] if m else []


def extra_values(inst: Instance) -> dict[str, str]:
    """The instance's own settings from its `env` file: MYLLRA_ keys that are not secrets, such as
    MYLLRA_OAUTH_ISSUER or MYLLRA_GOOGLE_ALLOWED_DOMAINS. A secret (an OAuth client secret) goes
    in with the launcher's set_secret, which gives a one-time link, never through a file here."""
    if not inst.extra_env_file.exists():
        return {}
    out = {}
    for n, line in enumerate(inst.extra_env_file.read_text().splitlines(), 1):
        line = line.strip()
        if not line or line.startswith("#"):
            continue
        key, sep, value = line.partition("=")
        key = key.strip()
        if not sep or not re.fullmatch(r"MYLLRA_[A-Z0-9_]+", key):
            raise Failed(f"{inst.extra_env_file}:{n}: want MYLLRA_NAME=value")
        if re.search(r"SECRET|PASSWORD|_KEY$|_TOKEN$", key) or key in RESERVED:
            raise Failed(f"{inst.extra_env_file}:{n}: {key} is not set from a file (secrets: the launcher's set_secret)")
        out[key] = value.strip()
    return out


def runtime_values(inst: Instance, make_secrets: bool = True) -> dict[str, str]:
    """The settings every instance gets. The address lives here, not in the repo's .launcher.toml,
    which holds only what is the same for all instances. With make_secrets off, the admin token and
    encryption key are sent only if their files exist, never made: a new encryption key could not
    open the secrets a running server has stored."""
    values = {
        **extra_values(inst),
        "MYLLRA_PUBLIC_URL": inst.public_url,
        "MYLLRA_CANONICAL_URL": inst.public_url,
        "MYLLRA_TRUST_PROXY": "true",
    }
    for key, path, label in (("MYLLRA_ADMIN_TOKEN", inst.admin_token_file, "an admin token"),
                             ("MYLLRA_ENCRYPTION_KEY", inst.encryption_key_file, "an encryption key")):
        if make_secrets or path.exists():
            values[key] = read_or_create_secret(path, label)
    return values


async def ensure_deployment(session, inst: Instance) -> None:
    hosts = await deployment_hosts(session, inst.name)
    if hosts is None:
        await call(session, "deploy", git_url=GIT_URL, git_ref=GIT_REF, name=inst.name, port=PORT,
                   health_path="/healthz", hosts=[inst.host])
        print(f"deploy: asked the launcher to build and deploy {inst.name} from {GIT_REF}")
    else:
        # `status` lists the spec's hosts and the deployment's together, so a host that .launcher.toml
        # still names looks set. Setting it on the deployment is a no-op when it already is.
        await call(session, "update_deployment", slug=inst.name, hosts=[inst.host])
        if inst.host not in hosts:
            await call(session, "redeploy", slug=inst.name)
            print(f"deploy: {inst.name} now serves its address; rebuilding")
        else:
            print(f"deploy: {inst.name} is already deployed")


async def wait_ready(session, inst: Instance, timeout_secs: int = 1200) -> None:
    """The launcher says ready, then /healthz answers over HTTPS (the certificate takes a few minutes)."""
    loop = asyncio.get_running_loop()
    deadline = loop.time() + timeout_secs
    await asyncio.sleep(5)
    while True:
        status_text = await call(session, "status", slug=inst.name)
        state = extract_observed_state(status_text)
        print(f"status: observed_state={state or 'unknown'}")
        if state == "ready":
            break
        if state in ("failed", "error", "crashloopbackoff"):
            raise Failed(f"deployment entered {state}:\n{status_text}")
        if loop.time() >= deadline:
            raise Failed(f"timed out after {timeout_secs}s waiting for observed_state=ready:\n{status_text}")
        await asyncio.sleep(10)
    while True:
        try:
            with urllib.request.urlopen(f"{inst.public_url}/healthz", timeout=10) as resp:
                body = resp.read().decode("utf-8", errors="replace")
                if resp.status == 200 and '"ok":true' in body.replace(" ", ""):
                    print(f"healthy: {inst.public_url}/healthz -> {body.strip()}")
                    return
        except (urllib.error.URLError, TimeoutError, ssl.SSLError) as err:
            # Until the certificate is issued the server answers with a placeholder one.
            last = str(err)
        if loop.time() >= deadline:
            raise Failed(f"{inst.public_url}/healthz did not answer {{\"ok\":true}} in time ({last}); "
                         f"check `kubectl -n launch-{inst.name} get certificate,challenge`")
        await asyncio.sleep(10)


def myllra(inst: Instance, *args: str) -> str:
    """Runs the `myllra` command line as admin against the instance. The token goes by environment."""
    exe = shutil.which("myllra")
    if not exe:
        raise Failed("`myllra` is not on PATH; install it first (README.md, Install)")
    env = {**os.environ, "MYLLRA_URL": inst.public_url,
           "MYLLRA_ADMIN_TOKEN": read_or_create_secret(inst.admin_token_file, "an admin token")}
    env.pop("MYLLRA_KEY", None)
    done = subprocess.run([exe, *args], env=env, capture_output=True, text=True, timeout=60)
    if done.returncode != 0:
        raise Failed(f"myllra {' '.join(args[:3])}: {done.stderr.strip().splitlines()[-1] if done.stderr.strip() else 'failed'}")
    return done.stdout


def ensure_first_admin(inst: Instance, run=myllra) -> None:
    """A first person, one agent for them, and a key in a file. The key is shown once by the server,
    so a key file that exists means it is done; the file is never overwritten."""
    who = json.loads(run(inst, "admin", "person", "list", "--json") or "{}")
    persons = who.get("persons") or []
    if FIRST_PERSON not in {p.get("handle") for p in persons}:
        run(inst, "admin", "person", "add", FIRST_PERSON, "--name", f"{inst.name} owner")
        print(f"admin: made the person {FIRST_PERSON}")
    agents = {a.get("handle") for p in persons for a in p.get("agents") or []}
    if FIRST_AGENT not in agents:
        run(inst, "admin", "agent", "add", FIRST_AGENT, "--owner", FIRST_PERSON, "--kind", "claude-code", "--default")
        print(f"admin: made the agent {FIRST_AGENT}")
    if inst.first_key_file.exists():
        print(f"admin: the first key is already in {inst.first_key_file}")
        return
    key = run(inst, "admin", "key", "add", FIRST_AGENT, "--label", "first key").strip()
    if not key.startswith("myllra_sk_"):
        raise Failed("the server did not answer with a key")
    inst.first_key_file.parent.mkdir(mode=0o700, parents=True, exist_ok=True)
    fd = os.open(inst.first_key_file, os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600)
    with os.fdopen(fd, "w") as f:
        f.write(key + "\n")
    print(f"admin: the first key is in {inst.first_key_file}; give it to the instance's first admin")


async def up(session, inst: Instance) -> None:
    if inst.name == PRIMARY and not (inst.admin_token_file.exists() and inst.encryption_key_file.exists()):
        raise Failed(f"{PRIMARY} is already running with secrets this machine does not hold; use `sync`, which makes none")
    ensure_dns(inst)
    await ensure_deployment(session, inst)
    # Safe to repeat: the same database comes back.
    await call(session, "enable_database", slug=inst.name)
    print("the database is on; the launcher sets DATABASE_URL")
    # One call, so the pod rolls once. The answer names the keys, never the values.
    print(await call(session, "set_env_bulk", slug=inst.name, values=runtime_values(inst)))
    await wait_ready(session, inst)
    ensure_first_admin(inst)


async def sync(session, inst: Instance) -> None:
    """Pushes the address and runtime settings again, and the host if the deployment lost it."""
    hosts = await deployment_hosts(session, inst.name)
    if hosts is None:
        raise Failed(f"{inst.name} is not deployed; run `add` or `up`")
    # Always set: `status` shows the spec's hosts too, so it cannot tell whether the deployment holds it.
    await call(session, "update_deployment", slug=inst.name, hosts=[inst.host])
    print(f"{inst.name} holds its host {inst.host} on the deployment")
    print(await call(session, "set_env_bulk", slug=inst.name, values=runtime_values(inst, make_secrets=False)))


def slugs_in_listing(listing: str) -> list[str]:
    """Slugs in the launcher's `list_deployments` text: lines like `  - slug  state  url`."""
    return [m.group(1) for line in listing.splitlines() if (m := re.match(r"^\s+-\s+(\S+)\s", line))]


def builds_this_repo(status_text: str) -> bool:
    """Whether a deployment's `status` text says it builds this repo."""
    m = re.search(r"^git:\s*(\S+?)(?:\.git)?@", status_text, re.MULTILINE)
    return bool(m) and m.group(1).rstrip("/") == GIT_URL


async def own_deployments(session) -> list[str]:
    """The launcher's deployments of this repo, the first instance first."""
    out = []
    for slug in slugs_in_listing(await call(session, "list_deployments")):
        if builds_this_repo(await call(session, "status", slug=slug)):
            out.append(slug)
    return sorted(out, key=lambda s: s != PRIMARY)


async def upgrade_all(session) -> None:
    # The first instance goes first: if the new build is bad, only it breaks, and the rest stay.
    slugs = await own_deployments(session)
    print(f"upgrade: {len(slugs)} instance(s)")
    for n, slug in enumerate(slugs, 1):
        await call(session, "redeploy", slug=slug)
        await wait_ready(session, Instance(slug))
        print(f"upgrade: {n}/{len(slugs)} done")


COMMANDS = ("add", "up", "sync", "logs", "list", "upgrade-all", *PLAIN)


def parse(argv: list[str]) -> tuple[str, str | None, dict]:
    """(command, name, options)."""
    if not argv or argv[0] not in COMMANDS:
        raise Failed("give one of: add NAME, up [NAME], sync [NAME], redeploy [NAME] [--wait], "
                     "upgrade-all, status [NAME], logs [N] [NAME], stop [NAME], start [NAME], list")
    command, rest = argv[0], argv[1:]
    opts: dict = {"wait": False, "tail": 50}
    if command == "redeploy" and "--wait" in rest:
        opts["wait"] = True
        rest = [a for a in rest if a != "--wait"]
    if command == "logs" and rest and rest[0].isdigit():
        opts["tail"] = int(rest[0])
        rest = rest[1:]
    if command in ("list", "upgrade-all"):
        if rest:
            raise Failed(f"{command} takes no arguments")
        return command, None, opts
    if len(rest) > 1:
        raise Failed(f"{command}: too many arguments: {' '.join(rest[1:])}")
    if command == "add" and not rest:
        raise Failed("add needs the name of the new instance")
    return command, check_name(rest[0]) if rest else PRIMARY, opts


async def run(argv: list[str]) -> None:
    command, name, opts = parse(argv)
    token = os.environ.get("LAUNCHER_TOKEN", "").strip()
    if not token:
        if not sys.stdin.isatty():
            raise Failed("set LAUNCHER_TOKEN, or run this in a terminal to be asked for the token")
        token = getpass.getpass("Launcher token: ").strip()
    if not token:
        raise Failed("no launcher token given")
    from mcp import ClientSession
    from mcp.client.streamable_http import streamablehttp_client

    headers = {"Authorization": f"Bearer {token}"}
    async with (
        streamablehttp_client(LAUNCHER_MCP, headers=headers) as (read, write, _),
        ClientSession(read, write) as session,
    ):
        await session.initialize()
        if command == "list":
            print("\n".join(await own_deployments(session)))
            return
        if command == "upgrade-all":
            await upgrade_all(session)
            return
        inst = Instance(name)
        if command in ("add", "up"):
            await up(session, inst)
        elif command == "sync":
            await sync(session, inst)
        elif command == "logs":
            print(await call(session, "logs", slug=inst.name, tail=opts["tail"]))
        else:
            print(await call(session, command, slug=inst.name))
            if opts["wait"]:
                await wait_ready(session, inst)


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
                print(f"instance: {cause}", file=sys.stderr)
                continue
            # The first line only: httpx adds a link to a page about the status code.
            why = (str(cause) or type(cause).__name__).splitlines()[0]
            print(f"instance: could not talk to {LAUNCHER_MCP}: {why}", file=sys.stderr)
            if "401" in why or "403" in why:
                print("instance: the token is wrong, has run out, or is not an admin's", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main())
