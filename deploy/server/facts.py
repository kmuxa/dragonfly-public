#!/usr/bin/env python3
"""Host facts for Dragonfly: what its container can't see by itself.

Run every minute by dragonfly-facts.timer (systemd --user), which install.sh
sets up. It reads the service manifests (*.json in SERVICES_DIR), and for each
one that names a systemd unit or a loopback health URL it records:

  unit  the answer of `systemctl [--user] is-active <unit>`
  http  the HTTP status of the loopback health URL (0 when it doesn't answer)

and, so its card has something to show: the memory, CPU, tasks, restarts and
start time of a running unit; the last run of a timer; the size of a manifest's
`path` (measured once a day).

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
import time
import urllib.error
import urllib.parse
import urllib.request
from datetime import datetime, timezone

ID_RE = re.compile(r"^[A-Za-z0-9][A-Za-z0-9_.-]{0,63}$")
UNIT_RE = re.compile(r"^(user|system):([A-Za-z0-9@._-]{1,200}\.(service|timer|socket|mount|path))$")
TIMEOUT = 5
SIZE_EVERY = 24 * 3600  # seconds between measurements of a folder's size
CGROUPS = "/sys/fs/cgroup"
SHOW = ("Id", "ControlGroup", "MemoryCurrent", "MemoryMax", "CPUUsageNSec", "TasksCurrent", "NRestarts",
        "ActiveEnterTimestampMonotonic", "Unit", "ExecMainStartTimestampMonotonic", "Result")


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


def show(scope, name):
    """`systemctl show` as a dict; empty when it doesn't answer."""
    cmd = ["systemctl"] + (["--user"] if scope == "user" else []) + ["show", "-p", ",".join(SHOW), "--", name]
    try:
        out = subprocess.run(cmd, capture_output=True, text=True, timeout=TIMEOUT, check=False)
    except (OSError, subprocess.TimeoutExpired):
        return {}
    return dict(line.split("=", 1) for line in out.stdout.splitlines() if "=" in line)


def number(value):
    """A systemd number; None for "[not set]", "infinity" and the maximum it uses for unset."""
    try:
        n = int(value)
    except (TypeError, ValueError):
        return None
    return n if 0 <= n < 2**63 else None


def when(monotonic):
    """A monotonic systemd timestamp (microseconds) as ISO text."""
    n = number(monotonic)
    if not n:
        return ""
    at = time.time() - time.clock_gettime(time.CLOCK_MONOTONIC) + n / 1e6
    return datetime.fromtimestamp(at, timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")


def reclaimable(cgroup):
    """Bytes of file cache the kernel can drop, which `docker stats` leaves out too."""
    try:
        with open(os.path.join(CGROUPS, cgroup.lstrip("/"), "memory.stat"), encoding="utf-8") as f:
            for line in f:
                if line.startswith("inactive_file "):
                    return int(line.split()[1])
    except (OSError, ValueError, IndexError):
        pass
    return 0


def usage(unit, before, elapsed):
    """What a unit uses. CPU is the share of one CPU since the previous run."""
    scope, name = UNIT_RE.match(unit).group(1, 2)
    p = show(scope, name)
    if name.endswith(".timer"):
        job = show(scope, p.get("Unit") or name[: -len("timer")] + "service")
        return {"lastRun": when(job.get("ExecMainStartTimestampMonotonic")), "lastResult": job.get("Result", "")}
    out = {}
    memory, cpu = number(p.get("MemoryCurrent")), number(p.get("CPUUsageNSec"))
    if memory is not None:
        out["memory"] = max(0, memory - reclaimable(p.get("ControlGroup", "")))
        out["memoryMax"] = number(p.get("MemoryMax")) or 0
    if cpu is not None:
        out["cpuNsec"] = cpu
        last = before.get("cpuNsec")
        if isinstance(last, int) and 0 < elapsed < 600 and cpu >= last:
            out["cpuPercent"] = round((cpu - last) / (elapsed * 1e9) * 100, 2)
    for key, prop in (("tasks", "TasksCurrent"), ("restarts", "NRestarts")):
        if number(p.get(prop)) is not None:
            out[key] = number(p.get(prop))
    out["since"] = when(p.get("ActiveEnterTimestampMonotonic"))
    return out


def folder_size(path):
    total = 0
    for root, _, files in os.walk(path):
        for name in files:
            try:
                total += os.lstat(os.path.join(root, name)).st_blocks * 512
            except OSError:
                pass
    return total


def size_of(path, before):
    """A folder's size, measured again when a day has passed."""
    path = os.path.expanduser(path)
    at = before.get("sizeAt")
    if before.get("sizePath") == path and isinstance(at, (int, float)) and 0 <= time.time() - at < SIZE_EVERY:
        return {k: before[k] for k in ("size", "sizeAt", "sizePath") if k in before}
    if not os.path.isabs(path) or not os.path.isdir(path):
        return {}
    return {"size": folder_size(path), "sizeAt": int(time.time()), "sizePath": path}


def http_status(url):
    try:
        with OPENER.open(url, timeout=TIMEOUT) as resp:
            return resp.status, ""
    except urllib.error.HTTPError as err:
        return err.code, ""
    except (urllib.error.URLError, OSError, ValueError) as err:
        return 0, str(getattr(err, "reason", err))[:160]


def collect(services_dir, previous=None):
    previous = previous or {}
    before, elapsed = previous.get("services") or {}, time.time() - (previous.get("measuredAt") or 0)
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
        path_ = m.get("path") if isinstance(m.get("path"), str) else ""
        if not unit and not health and not path_:
            continue
        last = before.get(sid) if isinstance(before.get(sid), dict) else {}
        fact = {"unit": "", "http": 0, "error": ""}
        if unit:
            fact["unit"], fact["error"] = unit_state(unit)
        if health:
            fact["http"], error = http_status(health)
            fact["error"] = fact["error"] or error
        if unit:
            fact.update(usage(unit, last, elapsed))
        if path_:
            fact.update(size_of(path_, last))
        facts[sid] = fact
    return facts


def main():
    services_dir = os.environ.get("SERVICES_DIR") or os.path.expanduser("~/.config/services.d")
    out = os.environ.get("FACTS_FILE") or os.path.expanduser("~/.local/state/dragonfly/facts.json")
    try:
        with open(out, encoding="utf-8") as f:
            previous = json.load(f)
    except (OSError, ValueError):
        previous = {}
    services = collect(services_dir, previous if isinstance(previous, dict) else {})
    doc = {
        "generatedAt": datetime.now(timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ"),
        "measuredAt": time.time(),
        "services": services,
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
