#!/usr/bin/env python3
"""Host facts for Dragonfly: what its container can't see by itself.

Run every minute by dragonfly-facts.timer (systemd --user), which install.sh
sets up. It reads the service manifests (*.json in SERVICES_DIR), and for each
one that names a systemd unit or a loopback health URL it records:

  unit  the answer of `systemctl [--user] is-active <unit>`
  http  the HTTP status of the loopback health URL (0 when it doesn't answer)

The result goes to FACTS_FILE, replaced atomically and readable by the
container (it holds no secrets). Only names and loopback http(s) URLs that
pass the same checks as Dragonfly's are ever used, and nothing else is run.
"""

import glob
import ipaddress
import json
import os
import re
import subprocess
import sys
import tempfile
import urllib.error
import urllib.parse
import urllib.request
from datetime import datetime, timezone

ID_RE = re.compile(r"^[A-Za-z0-9][A-Za-z0-9_.-]{0,63}$")
UNIT_RE = re.compile(r"^(user|system):([A-Za-z0-9@._-]{1,200}\.(service|timer|socket|mount|path))$")
TIMEOUT = 5


class NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, *args, **kwargs):
        return None


OPENER = urllib.request.build_opener(NoRedirect, urllib.request.ProxyHandler({}))


def loopback(url):
    try:
        parts = urllib.parse.urlsplit(url)
    except ValueError:
        return False
    if parts.scheme not in ("http", "https") or not parts.hostname:
        return False
    if parts.hostname.lower() == "localhost":
        return True
    try:
        return ipaddress.ip_address(parts.hostname).is_loopback
    except ValueError:
        return False


def unit_state(unit):
    scope, name = UNIT_RE.match(unit).group(1, 2)
    cmd = ["systemctl"] + (["--user"] if scope == "user" else []) + ["is-active", "--", name]
    try:
        out = subprocess.run(cmd, capture_output=True, text=True, timeout=TIMEOUT, check=False)
    except (OSError, subprocess.TimeoutExpired) as err:
        return "unknown", str(err)[:160]
    return (out.stdout.strip().splitlines() or ["unknown"])[0], ""


def http_status(url):
    try:
        with OPENER.open(url, timeout=TIMEOUT) as resp:
            return resp.status, ""
    except urllib.error.HTTPError as err:
        return err.code, ""
    except (urllib.error.URLError, OSError, ValueError) as err:
        return 0, str(getattr(err, "reason", err))[:160]


def collect(services_dir):
    facts = {}
    for path in sorted(glob.glob(os.path.join(services_dir, "*.json"))):
        try:
            with open(path, encoding="utf-8") as f:
                m = json.load(f)
        except (OSError, ValueError):
            continue
        if not isinstance(m, dict) or m.get("schema") != 1:
            continue
        sid, unit, health = m.get("id"), m.get("unit") or "", m.get("healthUrl") or ""
        if not isinstance(sid, str) or not ID_RE.match(sid) or sid in facts:
            continue
        unit = unit if isinstance(unit, str) and UNIT_RE.match(unit) else ""
        health = health if isinstance(health, str) and loopback(health) else ""
        if not unit and not health:
            continue
        fact = {"unit": "", "http": 0, "error": ""}
        if unit:
            fact["unit"], fact["error"] = unit_state(unit)
        if health:
            fact["http"], error = http_status(health)
            fact["error"] = fact["error"] or error
        facts[sid] = fact
    return facts


def main():
    services_dir = os.environ.get("SERVICES_DIR") or os.path.expanduser("~/.config/services.d")
    out = os.environ.get("FACTS_FILE") or os.path.expanduser("~/.local/state/dragonfly/facts.json")
    doc = {
        "generatedAt": datetime.now(timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ"),
        "services": collect(services_dir),
    }
    os.makedirs(os.path.dirname(out), exist_ok=True)
    fd, tmp = tempfile.mkstemp(prefix=".facts.", dir=os.path.dirname(out))
    try:
        with os.fdopen(fd, "w", encoding="utf-8") as f:
            json.dump(doc, f, indent=2)
        os.chmod(tmp, 0o644)
        os.replace(tmp, out)
    except BaseException:
        os.unlink(tmp)
        raise
    return 0


if __name__ == "__main__":
    sys.exit(main())
