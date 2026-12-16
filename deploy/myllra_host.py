#!/usr/bin/env python3
"""Runs Myllra's organisations on one machine: the Myllra host in AWS.

This file runs on the host itself, as root, under the system Python of Amazon Linux 2023 (3.9), with
the standard library only. It is not run by hand: the SSM document `myllra-deploy` fetches it from
GitHub at the commit being deployed and runs `deploy`, and deploy/host.py runs the other commands
through SSM. docs/HOSTING.md says how the pieces fit.

    myllra_host.py deploy SHA     roll every organisation to the image SHA, one after the other
    myllra_host.py up NAME        make or refresh one organisation: database, container, address
    myllra_host.py status         what runs, as JSON

Each organisation is one container of the server image, published on 127.0.0.1 only, with its own
database and role on the RDS instance and its own settings. Caddy, in a container on the host
network, ends TLS for every address and passes each one to its organisation's container.

A deploy never stops an organisation: it starts the new image next to the running one, on the
organisation's other port (blue and green), waits for /healthz, points Caddy at it, and only then
stops the old container. If the new one is not healthy, or Caddy does not take its new settings, the
old one keeps serving and the deploy fails.

Where things live, none of it on this machine alone:
  SSM parameter /myllra/host        the shared settings (registry, database host, images)
  SSM parameter /myllra/orgs/NAME   one organisation: address, port, order, plain settings
  Secret myllra/NAME/env            its secret settings and its database password
The machine can be replaced at any time: a new one rebuilds everything from these.

Nothing here prints a secret: they go to containers through env files under /run (mode 0600) that
are removed once the container has started, and to psql on its standard input.
"""

from __future__ import annotations

import json
import os
import re
import subprocess
import sys
import time
import urllib.request
from typing import Dict, List, Optional

ROOT = "/opt/myllra"
STATE = "/var/lib/myllra"
RUN = "/run/myllra"
CADDYFILE = f"{ROOT}/caddy/Caddyfile"
RDS_CA = f"{ROOT}/rds-ca.pem"
CADDY = "myllra-caddy"
NAME_RE = re.compile(r"^[a-z][a-z0-9-]{1,30}[a-z0-9]$")
SHA_RE = re.compile(r"^[0-9a-f]{40}$")
COLORS = ("blue", "green")
# Set from the organisation's name and address, never from its parameter or secret.
RESERVED = {"DATABASE_URL", "MYLLRA_PUBLIC_URL", "MYLLRA_CANONICAL_URL", "MYLLRA_TRUST_PROXY", "PORT", "MYLLRA_BIND"}
SERVER_PORT = 8787
REGION = os.environ.get("AWS_REGION", "eu-north-1")


class Failed(Exception):
    pass


class CaddyUnsure(Failed):
    """Caddy took neither its new settings nor its old ones back, so which it runs is not known."""


# ---------------------------------------------------------------- pure parts (tested)


def check_name(name: str) -> str:
    if not NAME_RE.match(name) or "--" in name:
        raise Failed(f"{name!r} is not an organisation name")
    return name


def db_name(name: str) -> str:
    """The database and its role: myllra_ and the name, with - as _."""
    return "myllra_" + check_name(name).replace("-", "_")


def database_url(name: str, password: str, db_host: str) -> str:
    if not re.fullmatch(r"[0-9a-f]{32,}", password):
        raise Failed("a database password must be hex, 32 characters or more")
    db = db_name(name)
    return (f"postgres://{db}:{password}@{db_host}:5432/{db}"
            f"?sslmode=verify-full&sslrootcert=/etc/myllra/rds-ca.pem")


def db_sql(name: str, password: str) -> str:
    """Makes the role and its database, or sets the role's password again. Safe to run twice.
    The role owns its database, so the server owns its tables and runs its own migrations."""
    if not re.fullmatch(r"[0-9a-f]{32,}", password):
        raise Failed("a database password must be hex, 32 characters or more")
    db = db_name(name)
    return f"""\\set ON_ERROR_STOP on
DO $$ BEGIN
  IF NOT EXISTS (SELECT FROM pg_roles WHERE rolname = '{db}') THEN
    CREATE ROLE {db} LOGIN PASSWORD '{password}';
  ELSE
    ALTER ROLE {db} LOGIN PASSWORD '{password}';
  END IF;
END $$;
GRANT {db} TO CURRENT_USER;
SELECT 'CREATE DATABASE {db} OWNER {db}' WHERE NOT EXISTS (SELECT FROM pg_database WHERE datname = '{db}')\\gexec
REVOKE ALL ON DATABASE {db} FROM PUBLIC;
GRANT CONNECT, TEMPORARY ON DATABASE {db} TO {db};
"""


def org_env(org: dict, secrets: Dict[str, str], db_host: str, releases_url: str) -> Dict[str, str]:
    """Everything the organisation's server is started with."""
    env: Dict[str, str] = {}
    for source in (org.get("env") or {}, secrets):
        for k, v in source.items():
            if k == "DB_PASSWORD":
                continue
            if k in RESERVED:
                raise Failed(f"{org['name']}: {k} is set from the name and address, not by hand")
            if not re.fullmatch(r"[A-Z][A-Z0-9_]*", k) or "\n" in str(v):
                raise Failed(f"{org['name']}: {k!r} is not a setting")
            env[k] = str(v)
    url = f"https://{org['host']}"
    env.update({
        "DATABASE_URL": database_url(org["name"], secrets["DB_PASSWORD"], db_host),
        "MYLLRA_PUBLIC_URL": url,
        "MYLLRA_CANONICAL_URL": url,
        "MYLLRA_TRUST_PROXY": "1",
    })
    if releases_url:
        env.setdefault("MYLLRA_RELEASES_URL", releases_url)
    return env


def env_file(env: Dict[str, str]) -> str:
    return "".join(f"{k}={v}\n" for k, v in sorted(env.items()))


def port_of(org: dict, color: str) -> int:
    return int(org["port"]) + COLORS.index(color)


def other(color: str) -> str:
    return COLORS[1 - COLORS.index(color)]


def caddyfile(routes: Dict[str, int]) -> str:
    """One site per address. Caddy gets and renews each address's certificate by itself.
    flush_interval -1 passes streams (SSE, long waits) through as they come; no compression, which
    could hold a stream back."""
    out = ["{\n\tadmin localhost:2019\n}\n"]
    for host in sorted(routes):
        out.append(
            f"\n{host} {{\n"
            f"\treverse_proxy 127.0.0.1:{routes[host]} {{\n"
            f"\t\tflush_interval -1\n"
            f"\t}}\n"
            f"}}\n")
    return "".join(out)


def sort_orgs(orgs: List[dict]) -> List[dict]:
    """The order a deploy takes: the lowest `order` first, so the first one is the canary."""
    return sorted(orgs, key=lambda o: (int(o.get("order", 100)), o["name"]))


# ---------------------------------------------------------------- the machine


def sh(args: List[str], stdin: Optional[str] = None, check: bool = True) -> str:
    done = subprocess.run(args, input=stdin, capture_output=True, text=True)
    if check and done.returncode != 0:
        tail = (done.stderr or done.stdout).strip().splitlines()[-5:]
        raise Failed(f"{' '.join(args[:3])} failed: " + " / ".join(tail))
    return done.stdout


def aws(*args: str) -> dict:
    return json.loads(sh(["aws", "--region", REGION, *args, "--output", "json"]) or "{}")


def host_config() -> dict:
    return json.loads(aws("ssm", "get-parameter", "--name", "/myllra/host")["Parameter"]["Value"])


def load_orgs() -> List[dict]:
    params = aws("ssm", "get-parameters-by-path", "--path", "/myllra/orgs/", "--recursive")["Parameters"]
    orgs = [json.loads(p["Value"]) for p in params]
    for o in orgs:
        check_name(o["name"])
    return sort_orgs(orgs)


def load_org(name: str) -> dict:
    for o in load_orgs():
        if o["name"] == name:
            return o
    raise Failed(f"no organisation {name!r} in /myllra/orgs")


def org_secrets(name: str) -> Dict[str, str]:
    raw = aws("secretsmanager", "get-secret-value", "--secret-id", f"myllra/{name}/env")["SecretString"]
    return json.loads(raw)


def master_secret(cfg: dict) -> Dict[str, str]:
    return json.loads(aws("secretsmanager", "get-secret-value", "--secret-id", cfg["db_master_secret_arn"])["SecretString"])


def container(name: str, color: str) -> str:
    return f"myllra-{name}-{color}"


def running(cname: str) -> bool:
    out = sh(["docker", "ps", "--filter", f"name=^{cname}$", "--format", "{{.Names}}"], check=False)
    return out.strip() == cname


def active_color(name: str) -> Optional[str]:
    path = f"{STATE}/{name}.active"
    if os.path.exists(path):
        c = open(path).read().strip()
        if c in COLORS and running(container(name, c)):
            return c
    for c in COLORS:
        if running(container(name, c)):
            return c
    return None


def set_active(name: str, color: str) -> None:
    os.makedirs(STATE, exist_ok=True)
    with open(f"{STATE}/{name}.active", "w") as f:
        f.write(color + "\n")


def current_image(cfg: dict) -> str:
    path = f"{STATE}/image"
    if not os.path.exists(path):
        raise Failed("no image deployed yet; run deploy SHA first")
    return f"{cfg['registry']}:{open(path).read().strip()}"


def ecr_login(cfg: dict) -> None:
    registry = cfg["registry"].split("/")[0]
    password = sh(["aws", "--region", REGION, "ecr", "get-login-password"])
    sh(["docker", "login", "--username", "AWS", "--password-stdin", registry], stdin=password)


def ensure_files(cfg: dict) -> None:
    os.makedirs(f"{ROOT}/caddy", exist_ok=True)
    os.makedirs(STATE, exist_ok=True)
    os.makedirs(RUN, mode=0o700, exist_ok=True)
    if not os.path.exists(RDS_CA):
        url = f"https://truststore.pki.rds.amazonaws.com/{REGION}/{REGION}-bundle.pem"
        with urllib.request.urlopen(url, timeout=30) as r:
            data = r.read()
        with open(RDS_CA, "wb") as f:
            f.write(data)
        os.chmod(RDS_CA, 0o644)


def routes(orgs: List[dict]) -> Dict[str, int]:
    out = {}
    for o in orgs:
        c = active_color(o["name"])
        if c:
            out[o["host"]] = port_of(o, c)
    return out


def put_caddyfile(text: str) -> None:
    tmp = CADDYFILE + ".new"
    with open(tmp, "w") as f:
        f.write(text)
    os.replace(tmp, CADDYFILE)


def load_caddy(cfg: dict) -> None:
    """Has Caddy run what the Caddyfile says: a reload, or a start when it does not run."""
    if running(CADDY):
        # Graceful: open connections finish on the old config.
        sh(["docker", "exec", CADDY, "caddy", "reload", "--config", "/etc/caddy/Caddyfile", "--force"])
    else:
        sh(["docker", "rm", "-f", CADDY], check=False)
        sh(["docker", "run", "-d", "--name", CADDY, "--restart", "unless-stopped", "--network", "host",
            "-v", f"{ROOT}/caddy:/etc/caddy:ro", "-v", "myllra-caddy-data:/data", "-v", "myllra-caddy-config:/config",
            "--log-driver", "awslogs", "--log-opt", f"awslogs-region={REGION}", "--log-opt", "awslogs-group=/myllra/caddy",
            cfg["caddy_image"]])


def write_caddy(cfg: dict, table: Dict[str, int]) -> None:
    """Points Caddy at the ports in table. If Caddy does not take them, the old Caddyfile comes back,
    so that a later start of Caddy does not read the refused one, and Caddy loads it again. Fails
    with CaddyUnsure when that fails too, and otherwise with Failed: Caddy then runs as before."""
    before = None
    if os.path.exists(CADDYFILE):
        with open(CADDYFILE) as f:
            before = f.read()
    put_caddyfile(caddyfile(table))
    try:
        load_caddy(cfg)
    except Failed as e:
        if before is None:
            os.remove(CADDYFILE)
            raise
        put_caddyfile(before)
        try:
            load_caddy(cfg)
        except Failed as again:
            raise CaddyUnsure(f"{e}; and with the old Caddyfile back: {again}") from e
        raise


def ensure_db(cfg: dict, name: str, secrets: Dict[str, str]) -> None:
    m = master_secret(cfg)
    sql = db_sql(name, secrets["DB_PASSWORD"])
    # The password goes in the environment of a container that exists for this command only.
    envfile = f"{RUN}/psql-{name}.env"
    fd = os.open(envfile, os.O_WRONLY | os.O_CREAT | os.O_TRUNC, 0o600)
    with os.fdopen(fd, "w") as f:
        f.write(env_file({"PGHOST": cfg["db_host"], "PGUSER": m["username"], "PGPASSWORD": m["password"],
                          "PGDATABASE": "postgres", "PGSSLMODE": "verify-full", "PGSSLROOTCERT": "/ca.pem"}))
    try:
        sh(["docker", "run", "--rm", "-i", "--env-file", envfile, "-v", f"{RDS_CA}:/ca.pem:ro",
            cfg["psql_image"], "psql", "-q", "-X"], stdin=sql)
    finally:
        os.remove(envfile)
    print(f"{name}: database {db_name(name)} is there")


def start(cfg: dict, org: dict, color: str, image: str) -> None:
    name = org["name"]
    cname = container(name, color)
    sh(["docker", "rm", "-f", cname], check=False)
    env = org_env(org, org_secrets(name), cfg["db_host"], cfg.get("releases_url", ""))
    envfile = f"{RUN}/{cname}.env"
    fd = os.open(envfile, os.O_WRONLY | os.O_CREAT | os.O_TRUNC, 0o600)
    with os.fdopen(fd, "w") as f:
        f.write(env_file(env))
    try:
        sh(["docker", "run", "-d", "--name", cname, "--restart", "unless-stopped",
            "--env-file", envfile, "-p", f"127.0.0.1:{port_of(org, color)}:{SERVER_PORT}",
            "--read-only", "--tmpfs", "/tmp", "--cap-drop", "ALL", "--security-opt", "no-new-privileges",
            "--memory", str(org.get("memory", "512m")), "--label", f"myllra.org={name}",
            "-v", f"{RDS_CA}:/etc/myllra/rds-ca.pem:ro",
            "--log-driver", "awslogs", "--log-opt", f"awslogs-region={REGION}",
            "--log-opt", f"awslogs-group=/myllra/{name}", "--log-opt", f"awslogs-stream={cname}",
            image, "serve"])
    finally:
        os.remove(envfile)


def healthy(port: int) -> bool:
    try:
        with urllib.request.urlopen(f"http://127.0.0.1:{port}/healthz", timeout=5) as r:
            return r.status == 200 and json.load(r).get("ok") is True
    except Exception:
        return False


def wait_healthy(port: int, cname: str, timeout: int = 120) -> None:
    deadline = time.time() + timeout
    while time.time() < deadline:
        if healthy(port):
            return
        if not running(cname):
            break
        time.sleep(2)
    raise Failed(f"{cname} did not answer /healthz with ok on port {port}")


def roll(cfg: dict, org: dict, image: str, orgs: List[dict]) -> None:
    """Start the new container next to the old one, switch Caddy, then stop the old one. The active
    color changes only once Caddy sends to the new one: the next roll removes the container of the
    other color first, and that must never be the one that serves."""
    name = org["name"]
    old = active_color(name)
    if old:
        # Both may be up if this roll fails, and then only this file says which one serves.
        set_active(name, old)
    new = other(old) if old else COLORS[0]
    cname = container(name, new)
    start(cfg, org, new, image)
    try:
        wait_healthy(port_of(org, new), cname)
    except Failed:
        sh(["docker", "rm", "-f", cname], check=False)
        raise
    table = routes(orgs)
    table[org["host"]] = port_of(org, new)
    try:
        write_caddy(cfg, table)
    except CaddyUnsure:
        # Caddy may send to either one, so both stay up.
        raise
    except Failed:
        sh(["docker", "rm", "-f", cname], check=False)
        raise
    set_active(name, new)
    if old:
        # The server answers held waits and streams before it exits.
        sh(["docker", "stop", "-t", "30", container(name, old)], check=False)
        sh(["docker", "rm", "-f", container(name, old)], check=False)
    print(f"{name}: {org['host']} runs {image.rsplit(':', 1)[-1][:12]} ({new})")


def set_image(sha: str) -> None:
    with open(f"{STATE}/image.new", "w") as f:
        f.write(sha + "\n")
    os.replace(f"{STATE}/image.new", f"{STATE}/image")


def cmd_deploy(sha: str) -> None:
    if not SHA_RE.match(sha):
        raise Failed("deploy takes a full commit SHA")
    cfg = host_config()
    ensure_files(cfg)
    ecr_login(cfg)
    image = f"{cfg['registry']}:{sha}"
    sh(["docker", "pull", "-q", image])
    orgs = load_orgs()
    if not orgs:
        set_image(sha)
    for i, org in enumerate(orgs):
        roll(cfg, org, image, orgs)
        if i == 0:
            # The canary runs it. `up` starts this image, so it is never one the canary refused.
            set_image(sha)
    sh(["docker", "image", "prune", "-af", "--filter", "until=168h"], check=False)


def cmd_up(name: str) -> None:
    check_name(name)
    cfg = host_config()
    ensure_files(cfg)
    ecr_login(cfg)
    org = load_org(name)
    ensure_db(cfg, name, org_secrets(name))
    image = current_image(cfg)
    sh(["docker", "pull", "-q", image])
    roll(cfg, org, image, load_orgs())


def cmd_status() -> None:
    out = {"image": open(f"{STATE}/image").read().strip() if os.path.exists(f"{STATE}/image") else None,
           "caddy": running(CADDY), "orgs": []}
    for o in load_orgs():
        c = active_color(o["name"])
        out["orgs"].append({"name": o["name"], "host": o["host"], "color": c,
                            "healthy": healthy(port_of(o, c)) if c else False})
    print(json.dumps(out, indent=2))


def main(argv: List[str]) -> int:
    try:
        if len(argv) == 2 and argv[0] == "deploy":
            cmd_deploy(argv[1])
        elif len(argv) == 2 and argv[0] == "up":
            cmd_up(argv[1])
        elif argv == ["status"]:
            cmd_status()
        else:
            print(__doc__.split("\n\n")[2], file=sys.stderr)
            return 2
    except Failed as e:
        print(f"error: {e}", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
