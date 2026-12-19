#!/usr/bin/env python3
"""Start, stop or restart a native service for Dragonfly.

Dragonfly's container can't reach systemd, so a button on a native service
in Apps > Dev drops a request file into REQUESTS_DIR. dragonfly-control.path
(systemd --user), which install.sh sets up, notices it and runs this script.

A request is acted on only when all of these hold:
  - its action is start, stop or restart, and it is under two minutes old;
  - its id names a service manifest (*.json in SERVICES_DIR) that has a valid
    `unit` and no `container`: the unit is always taken from the manifest,
    never from the request.

Each request file is removed before anything runs, so it can't run twice.
The answer goes to RESULTS_FILE, keyed by the request's nonce, and the host
facts are refreshed straight away so the page shows the new state.
"""

import glob
import json
import os
import re
import subprocess
import sys
import tempfile
import time
from datetime import datetime, timezone

import facts

ACTIONS = ("start", "stop", "restart")
NONCE_RE = re.compile(r"^[0-9a-f]{24}$")
MAX_AGE = 120  # seconds
KEEP = 50  # results kept
ACT_TIMEOUT = 90


def now():
    return datetime.now(timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")


def native_units(services_dir):
    """Manifest id -> unit, for services that run natively."""
    units = {}
    for path in sorted(glob.glob(os.path.join(services_dir, "*.json"))):
        try:
            with open(path, encoding="utf-8") as f:
                m = json.load(f)
        except (OSError, ValueError):
            continue
        if not isinstance(m, dict) or m.get("schema") != 1 or m.get("container"):
            continue
        sid, unit = m.get("id"), m.get("unit")
        if isinstance(sid, str) and facts.ID_RE.match(sid) and isinstance(unit, str) and facts.UNIT_RE.match(unit):
            units.setdefault(sid, unit)
    return units


def parse_time(value):
    try:
        return datetime.fromisoformat(str(value).replace("Z", "+00:00")).timestamp()
    except ValueError:
        return 0


def run(unit, action):
    scope, name = facts.UNIT_RE.match(unit).group(1, 2)
    cmd = ["systemctl"] + (["--user"] if scope == "user" else []) + ["--no-ask-password", action, "--", name]
    try:
        out = subprocess.run(cmd, capture_output=True, text=True, timeout=ACT_TIMEOUT, check=False)
    except subprocess.TimeoutExpired:
        return False, f"systemctl {action} {name} took longer than {ACT_TIMEOUT}s"
    except OSError as err:
        return False, str(err)[:200]
    if out.returncode == 0:
        return True, ""
    detail = (out.stderr or out.stdout).strip().splitlines()
    return False, (detail[0] if detail else f"systemctl {action} {name} failed")[:200]


def handle(path, units):
    """Act on one request file; returns (nonce, result) or None."""
    try:
        with open(path, encoding="utf-8") as f:
            raw = f.read(4096)
    except OSError:
        return None
    finally:
        try:
            os.unlink(path)
        except OSError:
            pass
    try:
        req = json.loads(raw)
    except ValueError:
        return None
    if not isinstance(req, dict) or not NONCE_RE.match(str(req.get("nonce", ""))):
        return None
    nonce, sid, action = req["nonce"], str(req.get("id", "")), str(req.get("action", ""))
    result = {"id": sid, "action": action, "ok": False, "message": "", "at": now()}
    if action not in ACTIONS:
        result["message"] = f"unknown action {action!r}"
    elif abs(time.time() - parse_time(req.get("at"))) > MAX_AGE:
        result["message"] = "the request expired before the host saw it"
    elif sid not in units:
        result["message"] = f"{sid} is not a native service with a unit in its manifest"
    else:
        result["ok"], result["message"] = run(units[sid], action)
    return nonce, result


def save(results_file, new):
    try:
        with open(results_file, encoding="utf-8") as f:
            results = json.load(f).get("results", {})
    except (OSError, ValueError, AttributeError):
        results = {}
    results.update(new)
    keep = sorted(results.items(), key=lambda kv: kv[1].get("at", ""))[-KEEP:]
    os.makedirs(os.path.dirname(results_file), exist_ok=True)
    fd, tmp = tempfile.mkstemp(prefix=".control.", dir=os.path.dirname(results_file))
    try:
        with os.fdopen(fd, "w", encoding="utf-8") as f:
            json.dump({"results": dict(keep)}, f, indent=2)
        os.chmod(tmp, 0o644)
        os.replace(tmp, results_file)
    except BaseException:
        os.unlink(tmp)
        raise


def main():
    services_dir = os.environ.get("SERVICES_DIR") or os.path.expanduser("~/.config/services.d")
    state = os.path.expanduser("~/.local/state/dragonfly")
    requests_dir = os.environ.get("REQUESTS_DIR") or os.path.join(state, "requests")
    results_file = os.environ.get("RESULTS_FILE") or os.path.join(state, "control.json")
    acted = False
    # Requests can arrive while one runs; go round until the folder is empty.
    for _ in range(20):
        paths = [p for p in sorted(glob.glob(os.path.join(requests_dir, "*.json"))) if not os.path.basename(p).startswith(".")]
        if not paths:
            break
        units = native_units(services_dir)
        new = dict(r for r in (handle(p, units) for p in paths) if r)
        if new:
            save(results_file, new)
            acted = True
    if acted:
        facts.main()  # show the new state now, not at the next minute
    return 0


if __name__ == "__main__":
    sys.exit(main())
