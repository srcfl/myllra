#!/usr/bin/env python3
"""Redeploys the other Myllra instances on the launcher after a push to main, from CI.

The instances' addresses are secret: LAUNCHER_FLEET_DEPLOY_URLS holds their keyless redeploy
URLs (the same form as LAUNCHER_DEPLOY_URL), one per line or comma-separated, in a GitHub secret.
Nothing here prints a URL, a slug, a count or a launcher answer: the log is public. Each instance is
redeployed and waited for before the next, so a build that fails stops the rest.
"""

import json
import os
import sys
import time
import urllib.parse
import urllib.request

AUDIENCE = os.environ.get("LAUNCHER_OIDC_AUDIENCE") or "https://launch.sourceful.dev"
TERMINAL_BAD = ("failed", "error", "crashloopbackoff")


def parse_urls(text: str) -> list[str]:
    """The URLs in the secret, in order, without blanks or repeats."""
    seen = []
    for raw in text.replace(",", "\n").splitlines():
        url = raw.strip().rstrip("/")
        if url and url not in seen:
            if not url.startswith("https://"):
                raise ValueError("an entry is not an https:// URL")
            seen.append(url)
    return seen


def mint_oidc() -> str:
    url = os.environ["ACTIONS_ID_TOKEN_REQUEST_URL"] + "&audience=" + urllib.parse.quote(AUDIENCE, safe="")
    req = urllib.request.Request(url, headers={"Authorization": "bearer " + os.environ["ACTIONS_ID_TOKEN_REQUEST_TOKEN"]})
    with urllib.request.urlopen(req, timeout=30) as r:
        return json.load(r)["value"]


def call(method: str, url: str, jwt: str) -> dict:
    req = urllib.request.Request(url, method=method, data=b"" if method == "POST" else None,
                                 headers={"Authorization": "Bearer " + jwt})
    with urllib.request.urlopen(req, timeout=30) as r:
        return json.load(r)


def redeploy(url: str, timeout: int = 900) -> str:
    """Redeploys one and returns its final state: ready, or the bad one it ended in."""
    jwt, minted = mint_oidc(), time.time()
    call("POST", url + "/redeploy", jwt)
    deadline = time.time() + timeout
    time.sleep(5)
    while True:
        if time.time() - minted >= 240:
            jwt, minted = mint_oidc(), time.time()
        state = str(call("GET", url + "/status", jwt).get("observed_state", "")).lower()
        if state == "ready" or state in TERMINAL_BAD:
            return state
        if time.time() >= deadline:
            return "timeout"
        time.sleep(10)


def main() -> int:
    try:
        urls = parse_urls(os.environ.get("LAUNCHER_FLEET_DEPLOY_URLS", ""))
    except ValueError as e:
        print(f"::error::LAUNCHER_FLEET_DEPLOY_URLS: {e}")
        return 1
    if not urls:
        print("::notice::LAUNCHER_FLEET_DEPLOY_URLS is not set; no other instances to redeploy.")
        return 0
    for u in urls:
        print(f"::add-mask::{u}")
    for url in urls:
        try:
            state = redeploy(url)
        except Exception as e:  # noqa: BLE001 - a launcher answer or an address must not reach the log
            state = f"error ({type(e).__name__})"
        if state != "ready":
            print(f"::error::an instance ended as {state}; the rest were not redeployed")
            return 1
    print("the other instances are redeployed and ready")
    return 0


if __name__ == "__main__":
    sys.exit(main())
