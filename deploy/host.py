#!/usr/bin/env python3
"""Runs Myllra's organisations on the Myllra host in AWS, from a laptop with AWS access.

docs/HOSTING.md says what the host is and how it was made. Each organisation has its own address
(NAME.myllra.io), database, settings and secrets, and a container of the server on the host.
deploy/myllra_host.py is the part that runs on the host; this script reaches it through SSM, so
nobody needs SSH and no secret passes through a chat or a screen.

    ./host.py add NAME [--host H] [--order N] [--from DIR]   a new organisation, from nothing to a first key
    ./host.py up NAME          push its settings again and roll its container (no outage)
    ./host.py deploy [SHA]     roll every organisation to SHA (default: origin/main), as CI does
    ./host.py install          copy this checkout's myllra_host.py to the host
    ./host.py status           what runs on the host
    ./host.py logs NAME [MIN]  the last MIN minutes (default 30) of NAME's server log

`add` does, and skips what is already done:
  1. the parameter /myllra/orgs/NAME: address, port, order (lowest is the canary in a deploy);
  2. the secret myllra/NAME/env: admin token, encryption key, database password. --from DIR takes
     the admin token and encryption key from the files admin-token and encryption-key in DIR, for
     an instance that moves here: stored secrets only open with the key they were sealed with;
  3. the log group /myllra/NAME;
  4. on the host: the database and role, the container, the address in Caddy;
  5. DNS: an A record for the address to the host's Elastic IP, DNS only, through
     CLOUDFLARE_API_TOKEN (DNS edit on myllra.io) if set, else through Cloudflare's `cf` command
     line if it is installed and signed in; else it names the record to make, and you run `add` again;
  6. it waits for /healthz over HTTPS (the certificate comes on the first request);
  7. the first person, agent and key, if there is none: the key goes to a file, never to a screen.

The secrets are also kept in ~/.config/myllra-instances/NAME/ (mode 0600), as deploy/instance.py
keeps them, so that `myllra admin` works from this machine.
"""

from __future__ import annotations

import base64
import json
import os
import secrets
import shutil
import subprocess
import sys
import tempfile
import time
import urllib.error
import urllib.parse
import urllib.request
from pathlib import Path

REGION = "eu-north-1"
ZONE = "myllra.io"
HOST_TAG = "myllra-host"
FIRST_PORT = 9100
PORT_STEP = 10
FIRST_PERSON = "owner"
FIRST_AGENT = "owner-agent"
RESERVED_NAMES = ("mcp", "www", "api", "admin", "app", "docs", "status", "team", "caddy")
HERE = Path(__file__).resolve().parent

sys.path.insert(0, str(HERE))
import myllra_host  # noqa: E402  (the same rules for names on both sides)

Failed = myllra_host.Failed


# ---------------------------------------------------------------- pure parts (tested)


def check_name(name: str) -> str:
    myllra_host.check_name(name)
    if name in RESERVED_NAMES:
        raise Failed(f"{name!r} is kept for the product itself")
    return name


def next_port(orgs: list[dict]) -> int:
    used = [int(o["port"]) for o in orgs]
    return max(used) + PORT_STEP if used else FIRST_PORT


def org_param(name: str, host: str, port: int, order: int, env: dict | None = None) -> dict:
    return {"name": name, "host": host, "port": port, "order": order, "env": env or {}}


def new_secrets(from_dir: Path | None = None) -> dict:
    out = {"DB_PASSWORD": secrets.token_hex(32)}
    for key, file in (("MYLLRA_ADMIN_TOKEN", "admin-token"), ("MYLLRA_ENCRYPTION_KEY", "encryption-key")):
        if from_dir:
            value = (from_dir / file).read_text().strip()
            if len(value) < 32:
                raise Failed(f"{from_dir / file} holds fewer than 32 characters")
        else:
            value = secrets.token_hex(32)
        out[key] = value
    return out


def ssm_script(lines: list[str]) -> list[str]:
    return ["set -euo pipefail", *lines]


# ---------------------------------------------------------------- AWS


def aws(*args: str, check: bool = True) -> dict:
    done = subprocess.run(["aws", "--region", REGION, *args, "--output", "json"], capture_output=True, text=True)
    if done.returncode != 0:
        if not check:
            return {"error": done.stderr}
        raise Failed(f"aws {' '.join(args[:2])}: {done.stderr.strip().splitlines()[-1] if done.stderr.strip() else 'failed'}")
    return json.loads(done.stdout or "{}")


def host_instance() -> str:
    res = aws("ec2", "describe-instances", "--filters", f"Name=tag:Role,Values={HOST_TAG}",
              "Name=instance-state-name,Values=running")
    ids = [i["InstanceId"] for r in res["Reservations"] for i in r["Instances"]]
    if len(ids) != 1:
        raise Failed(f"expected one running instance tagged Role={HOST_TAG}, found {len(ids)}")
    return ids[0]


def host_ip() -> str:
    res = aws("ec2", "describe-addresses", "--filters", f"Name=tag:Name,Values={HOST_TAG}")
    if not res["Addresses"]:
        raise Failed(f"no Elastic IP tagged Name={HOST_TAG}")
    return res["Addresses"][0]["PublicIp"]


def on_host(lines: list[str], timeout: int = 900) -> str:
    """Runs a shell script on the host as root and returns what it printed."""
    iid = host_instance()
    cmd = aws("ssm", "send-command", "--instance-ids", iid, "--document-name", "AWS-RunShellScript",
              "--timeout-seconds", "60", "--parameters",
              json.dumps({"commands": ssm_script(lines), "executionTimeout": [str(timeout)]}))
    cid = cmd["Command"]["CommandId"]
    deadline = time.time() + timeout + 60
    while time.time() < deadline:
        time.sleep(3)
        res = aws("ssm", "get-command-invocation", "--command-id", cid, "--instance-id", iid, check=False)
        status = res.get("Status")
        if status in ("Pending", "InProgress", "Delayed", None):
            continue
        out = res.get("StandardOutputContent", "")
        if status == "Success":
            return out
        raise Failed(f"on the host: {status}\n{out}{res.get('StandardErrorContent', '')}".rstrip())
    raise Failed("on the host: no answer in time")


def orgs() -> list[dict]:
    params = aws("ssm", "get-parameters-by-path", "--path", "/myllra/orgs/", "--recursive")["Parameters"]
    return [json.loads(p["Value"]) for p in params]


def put_json_param(name: str, value: dict, overwrite: bool) -> None:
    args = ["ssm", "put-parameter", "--name", name, "--type", "String", "--value", json.dumps(value)]
    if overwrite:
        args.append("--overwrite")
    else:
        args += ["--tags", "Key=Project,Value=myllra", "Key=ManagedBy,Value=cli"]
    aws(*args)


def secret_exists(sid: str) -> bool:
    return "error" not in aws("secretsmanager", "describe-secret", "--secret-id", sid, check=False)


def create_secret(sid: str, value: dict) -> None:
    """The value goes through a file only this user can read, never through argv."""
    with tempfile.TemporaryDirectory() as d:
        os.chmod(d, 0o700)
        path = Path(d) / "secret.json"
        fd = os.open(path, os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600)
        with os.fdopen(fd, "w") as f:
            json.dump(value, f)
        aws("secretsmanager", "create-secret", "--name", sid, "--secret-string", f"file://{path}",
            "--tags", "Key=Project,Value=myllra", "Key=ManagedBy,Value=cli")


def read_secret(sid: str) -> dict:
    return json.loads(aws("secretsmanager", "get-secret-value", "--secret-id", sid)["SecretString"])


def ensure_log_group(group: str) -> None:
    res = aws("logs", "describe-log-groups", "--log-group-name-prefix", group)
    if any(g["logGroupName"] == group for g in res["logGroups"]):
        return
    aws("logs", "create-log-group", "--log-group-name", group, "--tags", "Project=myllra,ManagedBy=cli")
    aws("logs", "put-retention-policy", "--log-group-name", group, "--retention-in-days", "30")


# ---------------------------------------------------------------- DNS and HTTPS


def doh(name: str, rtype: str) -> list[str]:
    url = f"https://cloudflare-dns.com/dns-query?name={urllib.parse.quote(name)}&type={rtype}"
    req = urllib.request.Request(url, headers={"accept": "application/dns-json"})
    with urllib.request.urlopen(req, timeout=15) as r:
        data = json.load(r)
    want = {"A": 1, "CNAME": 5}[rtype]
    return [a["data"].rstrip(".") for a in data.get("Answer", []) if a.get("type") == want]


def cloudflare(token: str, method: str, path: str, body: dict | None = None) -> dict:
    req = urllib.request.Request(
        "https://api.cloudflare.com/client/v4" + path, method=method,
        data=None if body is None else json.dumps(body).encode(),
        headers={"Authorization": f"Bearer {token}", "Content-Type": "application/json"})
    try:
        with urllib.request.urlopen(req, timeout=30) as r:
            return json.load(r)
    except urllib.error.HTTPError as e:
        raise Failed(f"Cloudflare {method} {path}: HTTP {e.code}") from None


def ensure_dns(host: str, ip: str) -> bool:
    """True when the address points at the host. Never changes a record that points elsewhere:
    moving an address that is in use is a step of its own (docs/HOSTING.md)."""
    if doh(host, "CNAME"):
        raise Failed(f"dns: {host} is a CNAME, not an A record to {ip}; not changing it")
    have = doh(host, "A")
    if have:
        if have == [ip]:
            return True
        raise Failed(f"dns: {host} points at {', '.join(have)}, not {ip}; not changing it")
    record = {"type": "A", "name": host, "content": ip, "ttl": 300, "proxied": False,
              "comment": "Myllra host in AWS (docs/HOSTING.md)"}
    token = os.environ.get("CLOUDFLARE_API_TOKEN", "").strip()
    if not token:
        if shutil.which("cf"):
            return dns_with_cf(record)
        print(f"dns: make this record in Cloudflare (zone {ZONE}), DNS only (grey cloud), TTL 300, "
              f"then run this again, or set CLOUDFLARE_API_TOKEN, or sign in with `cf`:\n  A  {host}  ->  {ip}")
        return False
    zone = cloudflare(token, "GET", f"/zones?name={ZONE}")["result"]
    if not zone:
        raise Failed(f"dns: the token cannot see the zone {ZONE}")
    zid = zone[0]["id"]
    if cloudflare(token, "GET", f"/zones/{zid}/dns_records?name={host}")["result"]:
        raise Failed(f"dns: {host} already has a record in Cloudflare; not changing it")
    cloudflare(token, "POST", f"/zones/{zid}/dns_records", record)
    print(f"dns: made A {host} -> {ip} (DNS only)")
    return True


def dns_with_cf(record: dict, run=subprocess.run) -> bool:
    """The same record through Cloudflare's own command line, signed in as the person running this."""
    def cf(*args: str) -> str:
        done = run(["cf", *args], capture_output=True, text=True, timeout=60)
        if done.returncode != 0:
            raise Failed(f"cf {' '.join(args[:3])}: {(done.stderr or done.stdout).strip()[-300:]}")
        return done.stdout
    if json.loads(cf("dns", "records", "list", "-z", ZONE, "--name", record["name"]) or "[]"):
        raise Failed(f"dns: {record['name']} already has a record in Cloudflare; not changing it")
    cf("dns", "records", "create", "-z", ZONE, "--body", json.dumps(record))
    print(f"dns: made A {record['name']} -> {record['content']} (DNS only, with cf)")
    return True


def wait_https(host: str, timeout: int = 300) -> None:
    deadline = time.time() + timeout
    last = ""
    while time.time() < deadline:
        try:
            with urllib.request.urlopen(f"https://{host}/healthz", timeout=10) as r:
                if json.load(r).get("ok") is True:
                    print(f"https: {host} is healthy")
                    return
        except Exception as e:  # noqa: BLE001 - DNS, TLS and HTTP errors are all "not yet"
            last = str(e)
        time.sleep(5)
    raise Failed(f"https://{host}/healthz did not answer ok in time ({last})")


# ---------------------------------------------------------------- first admin


def local_dir(name: str) -> Path:
    root = Path(os.environ.get("MYLLRA_INSTANCES_DIR") or Path.home() / ".config" / "myllra-instances")
    return root / name


def keep_locally(name: str, value: dict) -> None:
    d = local_dir(name)
    d.mkdir(mode=0o700, parents=True, exist_ok=True)
    for key, file in (("MYLLRA_ADMIN_TOKEN", "admin-token"), ("MYLLRA_ENCRYPTION_KEY", "encryption-key")):
        path = d / file
        if path.exists():
            continue
        fd = os.open(path, os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600)
        with os.fdopen(fd, "w") as f:
            f.write(value[key] + "\n")


def myllra_admin(host: str, token: str, *args: str) -> str:
    exe = shutil.which("myllra")
    if not exe:
        raise Failed("`myllra` is not on PATH; install it first (README.md, Install)")
    env = {**os.environ, "MYLLRA_URL": f"https://{host}", "MYLLRA_ADMIN_TOKEN": token}
    env.pop("MYLLRA_KEY", None)
    done = subprocess.run([exe, *args], env=env, capture_output=True, text=True, timeout=60)
    if done.returncode != 0:
        err = done.stderr.strip().splitlines()
        raise Failed(f"myllra {' '.join(args[:3])}: {err[-1] if err else 'failed'}")
    return done.stdout


def ensure_first_admin(name: str, host: str, token: str, run=myllra_admin) -> None:
    key_file = local_dir(name) / "first-key"
    who = json.loads(run(host, token, "admin", "person", "list", "--json") or "{}")
    persons = who.get("persons") or []
    if FIRST_PERSON not in {p.get("handle") for p in persons}:
        run(host, token, "admin", "person", "add", FIRST_PERSON, "--name", f"{name} owner")
        print(f"admin: made the person {FIRST_PERSON}")
    if FIRST_AGENT not in {a.get("handle") for p in persons for a in p.get("agents") or []}:
        run(host, token, "admin", "agent", "add", FIRST_AGENT, "--owner", FIRST_PERSON, "--kind", "claude-code", "--default")
        print(f"admin: made the agent {FIRST_AGENT}")
    if key_file.exists():
        print(f"admin: the first key is already in {key_file}")
        return
    key = run(host, token, "admin", "key", "add", FIRST_AGENT, "--label", "first key").strip()
    if not key.startswith("myllra_sk_"):
        raise Failed("the server did not answer with a key")
    fd = os.open(key_file, os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600)
    with os.fdopen(fd, "w") as f:
        f.write(key + "\n")
    print(f"admin: the first key is in {key_file}; give it to the organisation's first admin")


# ---------------------------------------------------------------- commands


def host_cmd(*args: str) -> list[str]:
    return ["python3 /opt/myllra/bin/myllra_host.py " + " ".join(args)]


def cmd_install() -> None:
    data = base64.b64encode((HERE / "myllra_host.py").read_bytes()).decode()
    on_host(["install -d -m 0755 /opt/myllra/bin",
             f"echo '{data}' | base64 -d > /opt/myllra/bin/myllra_host.py.new",
             "python3 -m py_compile /opt/myllra/bin/myllra_host.py.new",
             "mv /opt/myllra/bin/myllra_host.py.new /opt/myllra/bin/myllra_host.py",
             "echo installed"])
    print("install: the host has this checkout's myllra_host.py")


def cmd_add(name: str, host: str | None, order: int | None, from_dir: Path | None) -> None:
    check_name(name)
    host = host or f"{name}.{ZONE}"
    existing = {o["name"]: o for o in orgs()}
    if name in existing:
        org = existing[name]
        print(f"param: /myllra/orgs/{name} is already there ({org['host']}, port {org['port']})")
    else:
        org = org_param(name, host, next_port(list(existing.values())), order if order is not None else 100)
        put_json_param(f"/myllra/orgs/{name}", org, overwrite=False)
        print(f"param: made /myllra/orgs/{name} ({host}, port {org['port']})")
    sid = f"myllra/{name}/env"
    if secret_exists(sid):
        print(f"secret: {sid} is already there")
    else:
        create_secret(sid, new_secrets(from_dir))
        print(f"secret: made {sid}")
    keep_locally(name, read_secret(sid))
    ensure_log_group(f"/myllra/{name}")
    print(on_host(host_cmd("up", name)).rstrip())
    if not ensure_dns(org["host"], host_ip()):
        return
    wait_https(org["host"])
    token = (local_dir(name) / "admin-token").read_text().strip()
    ensure_first_admin(name, org["host"], token)


def cmd_deploy(sha: str | None) -> None:
    if not sha:
        subprocess.run(["git", "fetch", "-q", "origin", "main"], cwd=HERE, check=True)
        sha = subprocess.run(["git", "rev-parse", "origin/main"], cwd=HERE, capture_output=True, text=True, check=True).stdout.strip()
    iid = host_instance()
    cmd = aws("ssm", "send-command", "--instance-ids", iid, "--document-name", "myllra-deploy",
              "--parameters", json.dumps({"sha": [sha]}))
    cid = cmd["Command"]["CommandId"]
    while True:
        time.sleep(5)
        res = aws("ssm", "get-command-invocation", "--command-id", cid, "--instance-id", iid, check=False)
        if res.get("Status") in ("Pending", "InProgress", "Delayed", None):
            continue
        print((res.get("StandardOutputContent", "") + res.get("StandardErrorContent", "")).rstrip())
        if res["Status"] != "Success":
            raise Failed(f"deploy {sha[:12]}: {res['Status']}")
        return


def cmd_logs(name: str, minutes: int) -> None:
    check_name(name)
    done = subprocess.run(["aws", "--region", REGION, "logs", "tail", f"/myllra/{name}", "--since", f"{minutes}m"])
    if done.returncode != 0:
        raise Failed("aws logs tail failed")


def main(argv: list[str]) -> int:
    try:
        if not argv or argv[0] in ("-h", "--help"):
            print(__doc__)
            return 0
        cmd, rest = argv[0], argv[1:]
        if cmd == "add" and rest:
            name, host, order, from_dir = rest[0], None, None, None
            it = iter(rest[1:])
            for a in it:
                if a == "--host":
                    host = next(it)
                elif a == "--order":
                    order = int(next(it))
                elif a == "--from":
                    from_dir = Path(next(it)).expanduser()
                else:
                    raise Failed(f"add: unknown option {a}")
            cmd_add(name, host, order, from_dir)
        elif cmd == "up" and len(rest) == 1:
            print(on_host(host_cmd("up", check_name(rest[0]))).rstrip())
        elif cmd == "deploy" and len(rest) <= 1:
            cmd_deploy(rest[0] if rest else None)
        elif cmd == "install" and not rest:
            cmd_install()
        elif cmd == "status" and not rest:
            print(on_host(host_cmd("status")).rstrip())
        elif cmd == "logs" and 1 <= len(rest) <= 2:
            cmd_logs(rest[0], int(rest[1]) if len(rest) == 2 else 30)
        else:
            print(__doc__, file=sys.stderr)
            return 2
    except Failed as e:
        print(f"error: {e}", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
