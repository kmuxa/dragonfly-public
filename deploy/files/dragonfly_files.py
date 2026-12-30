#!/usr/bin/env python3
"""Dragonfly Files: the server side of phone backup and the cloud file browser.

It runs in the files-sync container (deploy/server/compose.yml, profile
"files") with rclone, and keeps no files of its own: everything lives in your
cloud accounts. Settings are in FILES_CONFIG_DIR: rclone.conf (your accounts,
made with `rclone config`) and files.json (which account is in which group).

    run            the service: everything below on a schedule, plus
                   rclone's WebDAV server for the file browser and the
                   Telegram inbox
    mirror         sync the library (group A) and the mirror (group B) now
    check          say what a sync would do, without changing anything
    pause [1h]     hold everything automatic: 30m, 1h, tonight, tomorrow, or until you resume
    stop           stop the sync that is running
    accounts       read every connected account's free space now
    resume [name]  end your pause; or carry on after a provider refused, once
                   you've dealt with its reason
    health         the monthly check now (accounts, write and read back, mirror)
    organize       sort Keep/_Inbox now (and turn WhatsApp exports into pages)
    status         print the status Dragonfly shows
    phone-config   print an rclone.conf for the phone (group A only)
    check-config   say what's wrong with files.json, if anything

Group A is "the library": rclone pools its accounts into one drive
(dflibrary:) under the folder files.json names as root. The phone uploads
there. Group B pools the others (dfmirror:) and holds a second copy, kept up
by sync_engine.py soon after changes and every night; what you delete from the
library is kept in the mirror's .trash/<date>/ for trashDays. files_control.py
is what the Files page, the Telegram bot and the commands below ask it to do. The phone deletes a file only after
it was verified in the library and a later mirror run succeeded, which it
learns from .status/server.json in the library.

Providers lock accounts that misbehave, so this service never presses one that
says no: a refusal stops that account (or task), sends you a Telegram message
with the reason and the next step, and nothing is tried again until you act.
Keep it that way: see "External services" in AGENTS.md.

Only accounts that are signed in are used, so one that isn't never stops the
others, and an account without room gets no new files (see "accounts" below).

Only the Python standard library is used.
"""

import fcntl
import hashlib
import json
import os
import re
import secrets
import shutil
import socket
import subprocess
import sys
import tempfile
import threading
import time
import urllib.error
import urllib.parse
import urllib.request
from contextlib import contextmanager
from datetime import datetime, timedelta, timezone

import whatsapp_export

VERSION = "1"
CONFIG_DIR = os.environ.get("FILES_CONFIG_DIR", "/config")
STATE_DIR = os.environ.get("FILES_STATE_DIR", "/state")
CONFIG_FILE = os.path.join(CONFIG_DIR, "files.json")
RCLONE_CONF = os.environ.get("RCLONE_CONFIG", os.path.join(CONFIG_DIR, "rclone.conf"))
STATUS_FILE = os.path.join(STATE_DIR, "status.json")
STATE_FILE = os.path.join(STATE_DIR, "state.json")
LOCK_FILE = os.path.join(STATE_DIR, ".lock")

LIBRARY, MIRROR, BROWSE = "dflibrary", "dfmirror", "dfbrowse"
# The library again, through the WebDAV server below, which is signed in already:
# everyday reads and writes go this way, so they cost no new sign-in.
KEEP = "dfkeep"
OPENLIST_URL = os.environ.get("OPENLIST_URL", "http://files-browser:5244/files").rstrip("/")
OPENLIST_USER = "admin"
WEBDAV_ADDR = os.environ.get("FILES_WEBDAV_ADDR", ":8080")
WEBDAV_USER = "dragonfly"
TELEGRAM_MAX = 20 * 1024 * 1024  # the Bot API won't hand bots bigger files

DEFAULTS = {
    "root": "Dragonfly",
    "library": [],
    "mirror": [],
    "browse": [],
    "mirrorHour": 3,
    "healthDays": 30,
    "trashDays": 30,
    "maxDelete": 500,
    "createPolicy": "mfs",
    "organizeMinutes": 60,
    "maxConvertMB": 500,
    "keepFreeMB": 200,
    "syncAfterMinutes": 30,
    "syncEveryHours": 3,
    "severalAllowed": [],
}

# Where a sorted Keep file goes, by extension.
CATEGORIES = {
    "Images": {"jpg", "jpeg", "png", "gif", "webp", "heic", "heif", "bmp", "svg", "avif"},
    "Videos": {"mp4", "mov", "mkv", "webm", "3gp", "avi", "m4v"},
    "Audio": {"mp3", "m4a", "aac", "ogg", "opus", "wav", "flac", "amr"},
    "Documents": {"pdf", "doc", "docx", "xls", "xlsx", "ppt", "pptx", "odt", "ods", "odp", "txt", "rtf", "csv", "epub", "md", "json", "html"},
    "Archives": {"zip", "rar", "7z", "tar", "gz", "tgz", "xz", "bz2"},
}

# Where to sign in on the web, by rclone backend type: some providers count only
# a web or app sign-in as activity, so the monthly check reminds you.
SIGN_IN = {
    "mega": "https://mega.nz/login",
    "koofr": "https://app.koofr.net",
    "pcloud": "https://my.pcloud.com",
    "drive": "https://drive.google.com",
    "filen": "https://app.filen.io",
    "onedrive": "https://onedrive.live.com",
    "dropbox": "https://www.dropbox.com/login",
    "box": "https://app.box.com",
    "protondrive": "https://drive.proton.me",
}


def log(*parts):
    print(datetime.now().strftime("%Y-%m-%d %H:%M:%S"), *parts, flush=True)


def utcnow():
    return datetime.now(timezone.utc)


def iso(t=None):
    return (t or utcnow()).replace(microsecond=0).isoformat().replace("+00:00", "Z")


def parse_iso(s):
    try:
        return datetime.fromisoformat(s.replace("Z", "+00:00"))
    except (AttributeError, ValueError):
        return None


# ── state and status ───────────────────────────────────────────────


def _read_json(path, default):
    try:
        with open(path, encoding="utf-8") as f:
            return json.load(f)
    except (OSError, ValueError):
        return default


def _write_json(path, data, mode=0o644):
    os.makedirs(os.path.dirname(path), exist_ok=True)
    fd, tmp = tempfile.mkstemp(dir=os.path.dirname(path), prefix=".tmp-")
    with os.fdopen(fd, "w", encoding="utf-8") as f:
        json.dump(data, f, indent=2, sort_keys=True)
    os.chmod(tmp, mode)
    os.replace(tmp, path)


_status_lock = threading.Lock()


@contextmanager
def _file_lock():
    """One writer at a time, across this process and `docker compose exec` runs."""
    os.makedirs(STATE_DIR, exist_ok=True)
    with _status_lock, open(LOCK_FILE, "a") as f:
        fcntl.flock(f, fcntl.LOCK_EX)
        try:
            yield
        finally:
            fcntl.flock(f, fcntl.LOCK_UN)


def update_status(section, value):
    """Status is what Dragonfly shows (it holds no secrets)."""
    with _file_lock():
        status = _read_json(STATUS_FILE, {})
        status[section] = value
        status["updatedAt"] = iso()
        status["version"] = VERSION
        _write_json(STATUS_FILE, status)


def read_state():
    return _read_json(STATE_FILE, {})


def update_state(**changes):
    with _file_lock():
        state = _read_json(STATE_FILE, {})
        state.update(changes)
        _write_json(STATE_FILE, state, 0o600)


ACTIVITY_MAX = 4 * 1024 * 1024
_activity_lock = threading.Lock()


def activity(kind, text, by="", ok=True, files=None, **more):
    """One line in the activity list: kind is sync, you, phone, telegram, inbox or pause."""
    path = os.path.join(STATE_DIR, "activity.jsonl")
    entry = {"id": secrets.token_hex(6), "at": iso(), "kind": kind, "text": text[:1000], "by": by, "ok": ok, **more}
    if files:
        entry.update(files=files[:500], fileCount=len(files))
    with _activity_lock:
        try:
            os.makedirs(STATE_DIR, exist_ok=True)
            with open(os.open(path, os.O_WRONLY | os.O_CREAT | os.O_APPEND, 0o600), "a", encoding="utf-8") as f:
                f.write(json.dumps(entry, separators=(",", ":")) + "\n")
            if os.path.getsize(path) > ACTIVITY_MAX:  # keep the newer half
                with open(path, encoding="utf-8") as f:
                    lines = f.readlines()
                with open(path + ".tmp", "w", encoding="utf-8") as f:
                    f.writelines(lines[len(lines) // 2:])
                os.replace(path + ".tmp", path)
        except OSError as e:
            log("activity:", e)


def read_activity(query=""):
    """The latest first. ?kind=you&limit=50, or ?id=… for one with all its files."""
    q = {k: v[0] for k, v in urllib.parse.parse_qs(query).items()}
    limit = min(int(q["limit"]), 200) if q.get("limit", "").isdigit() else 50
    try:
        with open(os.path.join(STATE_DIR, "activity.jsonl"), encoding="utf-8") as f:
            lines = f.readlines()
    except OSError:
        lines = []
    out = []
    for line in reversed(lines):
        try:
            entry = json.loads(line)
        except ValueError:
            continue
        if q.get("id"):
            if entry.get("id") == q["id"]:
                return {"entries": [entry]}
            continue
        if q.get("kind") and entry.get("kind") != q["kind"]:
            continue
        entry["files"] = entry.get("files", [])[:5]
        out.append(entry)
        if len(out) >= limit:
            break
    return {"entries": out}


def changed(what):
    """Something new to sync: it starts syncAfterMinutes after the last of these."""
    update_state(changedAt=time.time(), changedWhat=what)


def search_touched(folders):
    """These folders of the file manager changed: their part of the search index is renewed."""
    with _file_lock():
        state = _read_json(STATE_FILE, {})
        touched = sorted({*(state.get("searchTouched") or []), *folders})
        state["searchTouched"] = ["/Library"] if len(touched) > 40 else touched
        _write_json(STATE_FILE, state, 0o600)


def server_file(now=True, **changes):
    """.status/server.json in the library: what the phone needs to know."""
    update_state(server={**(read_state().get("server") or {}), **changes}, serverDirty=True)
    if now and webdav_up():
        try:
            send_server_file()
        except (RcloneError, subprocess.TimeoutExpired) as e:
            log("couldn't write the phone's note yet:", e)


def send_server_file():
    server = read_state().get("server") or {}
    rcat(f"{KEEP}:.status/server.json", json.dumps({"mirrorAt": 0, **server, "at": iso()}).encode())
    update_state(serverDirty=False)


class Busy(RuntimeError):
    pass


@contextmanager
def task_lock(name):
    """Tasks never overlap, even when one is started by hand."""
    os.makedirs(STATE_DIR, exist_ok=True)
    with open(os.path.join(STATE_DIR, f".task-{name}.lock"), "a") as f:
        try:
            fcntl.flock(f, fcntl.LOCK_EX | fcntl.LOCK_NB)
        except BlockingIOError:
            raise Busy(f"{name} is already running")
        try:
            yield
        finally:
            fcntl.flock(f, fcntl.LOCK_UN)


# ── configuration ──────────────────────────────────────────────────


class ConfigError(Exception):
    pass


NAME_RE = re.compile(r"^[A-Za-z0-9][A-Za-z0-9_. -]{0,62}$")


_config = {"cfg": None}


def config():
    """The settings the service runs with (read afresh by a command)."""
    return _config["cfg"] or load_config()


def load_config(remotes=None):
    """files.json with defaults, checked against the remotes in rclone.conf."""
    raw = _read_json(CONFIG_FILE, None)
    if raw is None:
        raise ConfigError(f"{CONFIG_FILE} is missing or not valid JSON; run ./install.sh --files")
    cfg = dict(DEFAULTS)
    cfg.update({k: v for k, v in raw.items() if k in DEFAULTS})
    for key in ("library", "mirror", "browse"):
        if not isinstance(cfg[key], list) or not all(isinstance(r, str) and NAME_RE.match(r) for r in cfg[key]):
            raise ConfigError(f'"{key}" in files.json must be a list of rclone remote names')
    if not isinstance(cfg["severalAllowed"], list):
        raise ConfigError('"severalAllowed" in files.json must be a list of providers, such as ["koofr"]')
    if not cfg["library"]:
        raise ConfigError('files.json names no "library" accounts (group A)')
    seen = {}
    for key in ("library", "mirror", "browse"):
        for r in cfg[key]:
            if r in seen:
                raise ConfigError(f'remote "{r}" is in both "{seen[r]}" and "{key}"')
            seen[r] = key
            if r.lower() in (LIBRARY, MIRROR, BROWSE, KEEP):
                raise ConfigError(f'"{r}" is a name Dragonfly uses itself; rename that remote')
    if not isinstance(cfg["root"], str) or not re.match(r"^[A-Za-z0-9][A-Za-z0-9_. -]{0,62}$", cfg["root"]):
        raise ConfigError('"root" must be a plain folder name, such as "Dragonfly"')
    for key in ("mirrorHour", "healthDays", "trashDays", "maxDelete", "organizeMinutes", "maxConvertMB", "keepFreeMB", "syncAfterMinutes", "syncEveryHours"):
        if not isinstance(cfg[key], int) or cfg[key] < 0:
            raise ConfigError(f'"{key}" must be a whole number')
    if not 0 <= cfg["mirrorHour"] <= 23:
        raise ConfigError('"mirrorHour" must be 0 to 23')
    if remotes is not None:
        missing = [r for r in seen if r not in remotes]
        if missing:
            raise ConfigError(f"not in rclone.conf: {', '.join(missing)} (add them with rclone config)")
    return cfg


def group_remote(upstreams, root, policy, full=()):
    """The options of a group's remote: a union, or an alias when it has one account
    (rclone refuses a union of one). Full accounts get no new files (":nc")."""
    if len(upstreams) == 1:
        return {"type": "alias", "remote": f"{upstreams[0]}:{root}"}
    return {
        "type": "union",
        "upstreams": " ".join(f"{r}:{root}" + (":nc" if r in full else "") for r in upstreams),
        "create_policy": policy,
        "action_policy": "epall",
        "search_policy": "ff",
        "min_free_space": "100Mi",
    }


def union_env(name, upstreams, root, policy, full=()):
    """rclone remotes defined by environment variables: nothing is written to rclone.conf."""
    key = f"RCLONE_CONFIG_{name.upper()}_"
    return {key + k.upper(): v for k, v in group_remote(upstreams, root, policy, full).items()}


def remote_env(cfg, accounts=None):
    """The library, mirror and browser remotes, from the accounts that are signed in.
    rclone refuses a whole group when one of its accounts fails, so the others are
    left out. accounts=None: every account in files.json."""
    def usable(group, states):
        return [r for r in cfg[group] if accounts is None or accounts.get(r, {}).get("state") in states]

    full = {r for r, a in (accounts or {}).items() if a.get("state") == "full"}
    env = {}
    library, mirror = usable("library", ("ok", "full")), usable("mirror", ("ok", "full"))
    if library:
        env.update(union_env(LIBRARY, library, cfg["root"], cfg["createPolicy"], full))
    if mirror:
        env.update(union_env(MIRROR, mirror, cfg["root"], cfg["createPolicy"], full))
    # The browser's one tree: the library first, then every account as it is.
    dirs = [f"Library={LIBRARY}:"] if library else []
    dirs += [f"{r}={r}:" for g in ("library", "mirror", "browse") for r in usable(g, CONNECTED)]
    if not dirs:
        return env
    key = f"RCLONE_CONFIG_{BROWSE.upper()}_"
    env.update({key + "TYPE": "combine", key + "UPSTREAMS": " ".join(f'"{d}"' if " " in d else d for d in dirs)})
    return env


def phone_config(cfg, accounts=None):
    """An rclone.conf with only group A's signed-in accounts and the library, for the phone."""
    library = [r for r in cfg["library"] if not accounts or accounts.get(r, {}).get("state") in ("ok", "full")]
    if not library:
        raise ConfigError("no library account is signed in yet; run ./install.sh --files")
    out = subprocess.run(["rclone", "--config", RCLONE_CONF, "config", "show"], capture_output=True, text=True, check=True).stdout
    sections, current = {}, None
    for line in out.splitlines():
        m = re.match(r"^\[(.+)\]\s*$", line)
        if m:
            current = m.group(1)
            sections[current] = []
        elif current is not None and line.strip():
            sections[current].append(line)
    lines = ["# Dragonfly Files: the phone's rclone.conf (group A only). Keep it private:", "# it can read and write your library accounts.", ""]
    for r in library:
        lines += [f"[{r}]", *sections.get(r, []), ""]
    lines += [f"[{LIBRARY}]", *(f"{k} = {v}" for k, v in group_remote(library, cfg["root"], cfg["createPolicy"]).items()), ""]
    return "\n".join(lines)


# ── rclone ─────────────────────────────────────────────────────────

# rclone's own habits, made gentle: no second try after an error, and few requests at once.
GENTLE = {"RCLONE_RETRIES": "1", "RCLONE_LOW_LEVEL_RETRIES": "2", "RCLONE_TPSLIMIT": "3", "RCLONE_TPSLIMIT_BURST": "3"}
_ENV = {**os.environ, **GENTLE}
_env_lock = threading.Lock()


class RcloneError(Exception):
    def __init__(self, message, stderr=""):
        super().__init__(message)
        self.stderr = stderr


class Refused(RcloneError):
    """Not even tried: paused until the user resumes."""


def rclone_env():
    with _env_lock:
        return dict(_ENV)


def use_accounts(cfg, accounts):
    """Point the library, mirror and browser remotes at these accounts. True if that changed them."""
    new = remote_env(cfg, accounts)
    prefixes = tuple(f"RCLONE_CONFIG_{n.upper()}_" for n in (LIBRARY, MIRROR, BROWSE))
    with _env_lock:
        old = {k: v for k, v in _ENV.items() if k.startswith(prefixes)}
        for k in old:
            del _ENV[k]
        _ENV.update(new)
    return old != new


def has_remote(name):
    with _env_lock:
        return f"RCLONE_CONFIG_{name.upper()}_TYPE" in _ENV


SPACING = 3.0  # seconds between sign-ins; rclone's Mega page: closer ones get an account blocked


def contacts_providers(args):
    return args[0] not in ("config", "listremotes", "obscure") and not any(a.startswith(f"{KEEP}:") for a in args)


def pace():
    """Every rclone run signs in again, so they are spaced, counted and limited. This is
    the last line of defence: whatever goes wrong elsewhere, it can't become a flood."""
    state = read_state()
    if state.get("stopped"):
        raise Refused(f"stopped: {state['stopped']}")
    hourly = 25 + 6 * len(state.get("accounts") or {})
    os.makedirs(STATE_DIR, exist_ok=True)
    path = os.path.join(STATE_DIR, "launches.json")
    with open(os.path.join(STATE_DIR, ".launches.lock"), "a") as lock:
        fcntl.flock(lock, fcntl.LOCK_EX)
        now = time.time()
        times = [t for t in _read_json(path, []) if now - 86400 < t <= now]
        if len([t for t in times if t > now - 3600]) >= hourly or len(times) >= 3 * hourly:
            reason = f"more sign-ins than expected ({len(times)} today); something is wrong"
            update_state(stopped=reason)
            report("all cloud accounts", reason, "look at docker logs dragonfly-files-sync-1 before you resume")
            raise Refused(f"stopped: {reason}")
        if times and now - times[-1] < SPACING:
            time.sleep(SPACING - (now - times[-1]))
        _write_json(path, times + [time.time()])


def report(what, reason, step):
    """Something was paused: say what, why and what to do. Once: callers pause only once."""
    log(f"paused: {what}: {reason}")
    notify(f"⏸ Dragonfly Files paused {what}\n\nWhy: {reason}\n\nNext: {step}\n\nNothing is tried again until you do. "
           "Then send /files_resume here (or run ./install.sh --files on the server).")


def rclone(*args, data=None, timeout=None, ok_codes=(0,)):
    if contacts_providers(args):
        pace()
    cmd = ["rclone", "--config", RCLONE_CONF, *args]
    p = subprocess.run(cmd, input=data, capture_output=True, timeout=timeout, env=rclone_env())
    if p.returncode not in ok_codes:
        stderr = p.stderr.decode(errors="replace")
        raise RcloneError(rclone_reason(stderr, p.returncode), stderr)
    return p


def rclone_reason(stderr, code):
    """The last error rclone logged, in text or JSON logs, without its timestamp."""
    lines = stderr.strip().splitlines()
    for line in reversed(lines):
        try:
            entry = json.loads(line)
        except ValueError:
            entry = None
        if isinstance(entry, dict):
            if entry.get("level") in ("error", "critical", "fatal"):
                obj = entry.get("object")
                return (f"{obj}: " if obj else "") + str(entry.get("msg", ""))[:300]
            continue
        if "ERROR" in line or "CRITICAL" in line or "Failed" in line:
            return re.sub(r"^\S+ \S+ (ERROR|CRITICAL|NOTICE) *: *", "", line)[:300]
    return (lines[-1][:300] if lines else f"rclone exited with code {code}")


def remote_types():
    p = rclone("listremotes", "--long", timeout=60)
    out = {}
    for line in p.stdout.decode().splitlines():
        if ":" in line:
            name, kind = line.split(":", 1)
            out[name.strip()] = kind.strip()
    return out


def about(remote):
    """An account's free space: over the connection that is open, if it's in use there."""
    if ((read_state().get("accounts") or {}).get(remote) or {}).get("state") in CONNECTED and sync_engine.up():
        return sync_engine.about(remote)
    p = rclone("about", f"{remote}:", "--json", timeout=180)
    data = json.loads(p.stdout or b"{}")
    return {k: data[k] for k in ("total", "used", "free") if isinstance(data.get(k), (int, float))}


def lsjson(path, *extra):
    p = rclone("lsjson", path, *extra, timeout=1800, ok_codes=(0, 3))  # 3: directory not found
    if p.returncode == 3:
        return []
    return json.loads(p.stdout or b"[]")


def rcat(path, data):
    rclone("rcat", path, data=data, timeout=1800)


def cat(path):
    return rclone("cat", path, timeout=600).stdout


def exists(path):
    p = rclone("lsjson", path, "--stat", timeout=300, ok_codes=(0, 3, 4))  # 3, 4: not found
    return p.returncode == 0


def move_unique(src, dst_dir, name):
    """Move src into dst_dir as name, or as "name (2)" etc. if that is taken."""
    stem, ext = os.path.splitext(name)
    for i in range(1, 100):
        candidate = name if i == 1 else f"{stem} ({i}){ext}"
        dst = f"{dst_dir}/{candidate}"
        if not exists(dst):
            rclone("moveto", src, dst, timeout=3600)
            return dst
    raise RcloneError(f"too many files named {name} in {dst_dir}")


# ── accounts ───────────────────────────────────────────────────────
#
# Each account has a state, kept in state.json so a restart doesn't sign in
# again for nothing:
#   ok       signed in, with room for new files
#   full     signed in, but less than keepFreeMB free: its files stay in use, new ones go elsewhere
#   nospace  signed in, but the provider gives it no storage at all
#   signin   the provider refused the sign-in, or it was never finished: ./install.sh --files
#   paused   the provider refused something else, or we don't know what happened: you decide
#   held     never contacted: a second account at a provider that allows one each
#   down     no answer (network trouble, not a refusal): three more tries, hours apart, then paused
# Only "down" is ever tried again without you.

CONNECTED = ("ok", "full", "nospace")
AWAY = ("signin", "paused", "held", "down", "")
# Backends that sign in through a browser: nothing works without the token that gives.
OAUTH = {"drive", "pcloud", "onedrive", "dropbox", "box"}
CHECK_EVERY = 24 * 3600  # and before each mirror run
NETWORK_TRIES = (1800, 2 * 3600, 6 * 3600)
MEGA_WAIT = 24 * 3600  # after "too many sign-ins": Mega says an hour, rclone's users have seen days
FIX = "run ./install.sh --files on the server"
# Providers whose terms allow one (free) account per person, or that count on it.
ONE_EACH = {"mega": "Mega", "koofr": "Koofr", "pcloud": "pCloud", "filen": "Filen"}
NETWORK_RE = re.compile(r"dial tcp|i/o timeout|no such host|connection (refused|reset)|network is unreachable|no route to host|handshake timeout|unexpected EOF|deadline exceeded|timed out|HTTP error 5\d\d|\b50[0234]\b|Bad Gateway|Service Unavailable|Resource temporarily", re.I)
LIMIT_RE = re.compile(r"rate.?limit|too many|\b429\b|dailyLimit|downloadQuota|throttl", re.I)
FULL_RE = re.compile(r"max_storage|storage (is )?(full|reached)|maximum storage|quota ?exceeded|not enough (quota|space|storage)|insufficient (storage|space)|storageQuotaExceeded", re.I)


def account_groups(cfg):
    return [(g, r) for g in ("library", "mirror", "browse") for r in cfg[g]]


def remote_sections():
    """rclone.conf as {remote: {option: value}}. Never logged: it holds sign-ins."""
    return json.loads(rclone("config", "dump", timeout=60).stdout or b"{}")


def fingerprint(section):
    return hashlib.sha256(json.dumps(section, sort_keys=True).encode()).hexdigest()[:16]


def unfinished_signin(section):
    """Why this account can't work as it is saved, without contacting it, or None.
    Trying anyway only gets the account locked."""
    kind = section.get("type", "")
    if kind == "mega" and section.get("2fa") and not section.get("session_id"):
        return f"needs a fresh 2FA code: the one saved has expired; {FIX}"
    if kind in OAUTH and not section.get("token"):
        if section.get("service_account_file") or section.get("service_account_credentials") or section.get("env_auth") == "true" or section.get("access_token") or section.get("client_credentials") == "true":
            return None
        return f"the browser sign-in wasn't finished, so no token was saved; {FIX}"
    return None


MEGA_LOCKED = "Mega is refusing sign-ins after too many of them"


def explain(kind, error):
    """(state, message) for what rclone said, in words that say what to do."""
    if kind == "mega" and re.search(r"over quota|enough quota", error):
        return "paused", "Mega says it is over its storage or transfer quota"
    if FULL_RE.search(error):
        return "full", "the provider says its storage is full"
    if kind == "mega":
        # rclone shows Mega's error numbers with the texts they have for uploads.
        if "couldn't login" in error:
            if "The upload failed" in error:  # EFAILED
                return "signin", f"Mega refused the 2FA code (wrong or expired); {FIX}"
            if "Too many concurrent IP" in error or "Rate limit" in error:  # ETOOMANY
                return "paused", MEGA_LOCKED
            if "Multi-factor" in error:  # EMFAREQUIRED
                return "signin", f"Mega wants a 2FA code; {FIX}"
            if "not found" in error:  # ENOENT
                return "signin", f"Mega doesn't know this email and password; {FIX}"
        if "expired user session" in error:  # ESID
            return "signin", f"Mega ended the session; {FIX}"
    if re.search(r"empty token found|invalid_grant|invalid_client|token (has been )?(expired|revoked)|Invalid 'access_token'|expired_access_token|invalid_access_token|reconnect", error):
        return "signin", f"the sign-in has expired or was refused; {FIX}"
    if LIMIT_RE.search(error):
        return "paused", f"the provider says it gets too many requests: {error[:200]}"
    if NETWORK_RE.search(error):
        return "down", error[:300]
    return "paused", error[:300]  # unknown: better to ask you than to press on


def check_account(cfg, name, section, write_test):
    """Sign in, read the free space and (the first time) write a file."""
    kind = section.get("type", "")
    acct = {"type": kind, "checkedAt": iso()}
    reason = unfinished_signin(section)
    if reason:
        return {**acct, "state": "signin", "error": reason}
    try:
        try:
            acct.update(about(name))
        except RcloneError as e:
            if "doesn't support about" not in str(e):
                raise
            rclone("lsf", f"{name}:", "--max-depth", "1", timeout=180)
        reserve = cfg["keepFreeMB"] * 1024 * 1024
        if acct.get("total") == 0 and not acct.get("used"):
            return {**acct, "state": "nospace", "error": "the provider gives this account no storage (0 B in total); see docs/files.md"}
        if "free" in acct and acct["free"] < reserve:
            return {**acct, "state": "full"}
        if write_test:
            canary(cfg, name)
            acct["wroteAt"] = time.time()
        return {**acct, "state": "ok"}
    except Refused:
        raise
    except (RcloneError, ValueError, subprocess.TimeoutExpired) as e:
        state, message = explain(kind, str(e))
        return {**acct, "state": state, "error": message}


def canary(cfg, name):
    path = f"{name}:{cfg['root']}/.health/canary.txt"
    token = f"dragonfly {iso()} {secrets.token_hex(8)}\n".encode()
    rcat(path, token)
    if cat(path) != token:
        raise RcloneError("the file read back differs from the one written")


def held_accounts(cfg, sections):
    """Second accounts at a provider that allows one each, unless files.json allows them."""
    first, held = {}, {}
    for _, name in account_groups(cfg):
        kind = sections.get(name, {}).get("type", "")
        if kind not in ONE_EACH or kind in cfg["severalAllowed"]:
            continue
        if kind in first:
            held[name] = (f"a second {ONE_EACH[kind]} account next to {first[kind]}. Providers that allow one free account per "
                          f"person can suspend both. If they belong to different people or are paid for, {FIX} and say so")
        else:
            first[kind] = name
    return held


def next_step(acct):
    if acct["state"] == "signin":
        return f"{FIX}; it signs in to this account again with you"
    if acct.get("notBefore"):
        when = datetime.fromtimestamp(acct["notBefore"]).strftime("%a %H:%M")
        return f"leave it alone until {when}, check that you can sign in on the provider's website, then {FIX}"
    return "check that you can sign in on the provider's website and look for an email from them"


def refresh_accounts(cfg, force=False):
    """Check the accounts that are due (force: every connected one, for its free space
    now), publish their status and point the groups at those that work. One that was
    refused is never due. Returns ({name: account}, whether the groups changed)."""
    known = read_state().get("accounts") or {}
    try:
        with task_lock("accounts"):
            accounts = check_due(cfg, known, force)
    except Busy:  # another run is checking them: use what is known
        accounts = known
    return accounts, use_accounts(cfg, accounts)


def signed_in_by_you():
    """Accounts ./install.sh --files has just signed in to with you."""
    path = os.path.join(CONFIG_DIR, ".resume")
    try:
        with open(path, encoding="utf-8") as f:
            names = set(f.read().split("\n")) - {""}
        os.unlink(path)
    except OSError:
        return set()
    resume_tasks()
    return names


def check_due(cfg, known, force):
    sections = remote_sections()
    held = held_accounts(cfg, sections)
    fresh = signed_in_by_you()
    refused = read_state().get("refusedBy") or []
    now = time.time()
    accounts, checked, news = {}, [], []
    for group, name in account_groups(cfg):
        old = known.get(name) or {}
        state = old.get("state")
        if name in held:
            accounts[name] = {**old, "group": group, "type": sections[name]["type"], "state": "held", "error": held[name]}
            if state != "held":
                log(f"accounts: {name}: held: {held[name]}")
                news.append(f"⏸ {name} is not being used: {held[name]}, or take it out of files.json")
            continue
        changed = old.get("fp") != fingerprint(sections.get(name, {}))
        if state in CONNECTED:
            # "force" just after a check would only be one more sign-in.
            due = now >= old.get("nextCheck", 0) or (force and now - old.get("checked", 0) > 600)
        elif state == "down":
            due = changed or now >= old.get("nextCheck", 0)
        else:  # new, resumed, no longer held, or its sign-in was changed by you
            due = state in (None, "", "held") or changed
        if name in fresh:
            due = True
        elif name in refused:  # it refused a file: not even its daily check until you resume
            due = False
        elif now < old.get("notBefore", 0):
            due = False
        if not due:
            accounts[name] = {**old, "group": group}
            continue
        accounts[name] = {**check_account(cfg, name, sections.get(name, {}), write_test=state not in CONNECTED), "group": group}
        checked.append(name)
    if checked:
        settle(cfg, known, accounts, checked, news)
    if accounts != known:
        update_state(accounts=accounts)
        publish_accounts(cfg, accounts)
    tell(news)
    return accounts


def tell(news):
    if news:
        paused = any(n.startswith("⏸") for n in news)
        notify("Dragonfly Files\n\n" + "\n\n".join(news) + ("\n\nPaused accounts are left alone until you act. After that, "
               "./install.sh --files signs in again, or /files_resume here tries once more." if paused else ""))


def settle(cfg, known, accounts, checked, news):
    """What the checks mean: carry on, wait, or pause and report."""
    now = time.time()
    # Everything that worked going quiet at once is this server's connection.
    before = [n for n in checked if (known.get(n) or {}).get("state") in CONNECTED]
    if len(before) > 1 and all(accounts[n]["state"] == "down" for n in before):
        log("accounts: none can be reached; is this server online? Keeping them, next look in 2 hours")
        for n in before:
            accounts[n] = {**known[n], "nextCheck": now + 7200, "checked": now}
        checked = [n for n in checked if n not in before]
    sections = remote_sections()  # signing in may have saved a session or a new token
    for name in checked:
        acct, old = accounts[name], known.get(name) or {}
        fine = acct["state"] in CONNECTED
        acct.update(fp=fingerprint(sections.get(name, {})), checked=now, everOk=bool(old.get("everOk")) or acct["state"] in ("ok", "full"))
        if fine:
            acct["nextCheck"] = now + CHECK_EVERY
        elif acct["state"] == "down":
            tries = old.get("tries", 0) + 1
            if tries > len(NETWORK_TRIES):
                acct.update(state="paused", error=f"no answer in {tries} tries over several hours: {acct['error']}")
            else:
                acct.update(tries=tries, nextCheck=now + NETWORK_TRIES[tries - 1])
        if acct.get("error") == MEGA_LOCKED:
            acct["notBefore"] = now + MEGA_WAIT
        if acct["state"] != old.get("state"):
            log(f"accounts: {name}: {acct['state']}{': ' + acct['error'] if acct.get('error') else ''}")
            if acct["state"] in ("signin", "paused"):
                news.append(f"⏸ {name} is paused: {acct['error']}\n   Next: {next_step(acct)}")
            elif acct["state"] == "down" and old.get("state") in CONNECTED:
                news.append(f"⚠️ {name} doesn't answer; {len(NETWORK_TRIES)} more tries over the next hours, then it's paused: {acct['error']}")
            elif old.get("everOk") and fine and old.get("state") not in CONNECTED:
                news.append(f"✅ {name} is connected again")
            elif acct["state"] in ("full", "nospace"):
                news.append(f"⚠️ {name}: " + acct.get("error", "full, so new files go to the other accounts in its group"))


def set_aside(cfg, name, error):
    """Another part of the service found this account failing: record it like a check would."""
    accounts = read_state().get("accounts") or {}
    if name not in accounts:
        return None
    old = accounts[name]
    state, message = explain(old.get("type", ""), error)
    known = {name: old}
    new = {name: {**{k: old[k] for k in ("group", "type", "total", "used", "free") if k in old}, "checkedAt": iso(), "state": state, "error": message}}
    news = []
    settle(cfg, known, new, [name], news)
    accounts[name] = new[name]
    update_state(accounts=accounts)
    publish_accounts(cfg, accounts)
    tell(news)
    return new[name]["state"]


def resume_tasks():
    state = read_state()
    changes = {k: None for k in state if k.endswith("Paused")}
    changes.update({k: 0 for k in state if k.endswith("Fails")}, mirrorRetryAt=None, refusedBy=None)
    if state.get("mirrorPaused"):
        changes["mirrorAt"] = None
    update_state(stopped=None, **changes)


def resume(name=None):
    """You dealt with the reason: let paused accounts and tasks go on. Says what it did."""
    resume_tasks()
    accounts, lines = read_state().get("accounts") or {}, []
    for n, a in accounts.items():
        if name and n != name or a.get("state") not in ("paused", "down", "signin", "held"):
            continue
        if a["state"] in ("signin", "held"):
            lines.append(f"{n}: {a['error']}")
        elif time.time() < a.get("notBefore", 0):
            lines.append(f"{n}: not yet. Trying now could make it worse; leave it until {datetime.fromtimestamp(a['notBefore']).strftime('%a %H:%M')}")
        else:
            accounts[n] = {**a, "state": "", "tries": 0}
            lines.append(f"{n}: tried once more within a minute")
    update_state(accounts=accounts)
    return "\n".join(lines) or "Nothing else was paused."


def publish_accounts(cfg, accounts):
    shown = ("group", "type", "state", "error", "total", "used", "free", "checkedAt")
    rows = [{"name": n, **{k: accounts[n][k] for k in shown if k in accounts[n]}} for _, n in account_groups(cfg) if n in accounts]
    update_status("accounts", {"checkedAt": iso(), "list": rows})


def in_state(cfg, accounts, group, states):
    return [r for r in cfg[group] if accounts.get(r, {}).get("state") in states]


def room(cfg, accounts, group):
    """Bytes a group can still take, leaving keepFreeMB in each account; None: unknown."""
    reserve = cfg["keepFreeMB"] * 1024 * 1024
    total = 0
    for r in in_state(cfg, accounts, group, ("ok",)):
        if "free" not in accounts[r]:
            return None
        total += max(0, accounts[r]["free"] - reserve)
    return total


def human(n):
    for unit in ("B", "KB", "MB", "GB"):
        if n < 1024:
            return f"{n:.0f} {unit}" if unit in ("B", "KB") else f"{n:.1f} {unit}"
        n /= 1024
    return f"{n:.1f} TB"


# ── Telegram ───────────────────────────────────────────────────────


def tg_token():
    return os.environ.get("TELEGRAM_BOT_TOKEN", "").strip()


def tg_chat():
    return os.environ.get("TELEGRAM_CHAT_ID", "").strip()


def tg_api(method, params=None, timeout=30):
    url = f"https://api.telegram.org/bot{tg_token()}/{method}"
    body = urllib.parse.urlencode(params or {}).encode()
    with urllib.request.urlopen(url, data=body, timeout=timeout) as r:
        reply = json.load(r)
    if not reply.get("ok"):
        raise RuntimeError(reply.get("description", "Telegram refused the request"))
    return reply["result"]


def keyboard(buttons):
    """[[(label, what it sends back)]] as Telegram's inline buttons."""
    return json.dumps({"inline_keyboard": [[{"text": label, "callback_data": data[:64]} for label, data in row] for row in buttons]})


def notify(text, buttons=None):
    """A message to your Telegram, if alerts are set up. Never fails the caller."""
    if not (tg_token() and tg_chat()):
        return
    try:
        params = {"chat_id": tg_chat(), "text": text[:4000], "disable_web_page_preview": "true"}
        if buttons:
            params["reply_markup"] = keyboard(buttons)
        tg_api("sendMessage", params)
    except Exception as e:  # noqa: BLE001 - alerts are best effort
        log("telegram: couldn't send:", e)


# ── tasks ──────────────────────────────────────────────────────────


def category_of(name):
    lower = name.lower()
    if lower.endswith(".link.md"):  # shared to Termux on the phone
        return "Links"
    if lower.endswith(".note.md"):
        return "Notes"
    ext = os.path.splitext(name)[1].lower().lstrip(".")
    for category, exts in CATEGORIES.items():
        if ext in exts:
            return category
    return "Other"


def month_of(item):
    """YYYY-MM for a Keep file: the inbox folder the phone chose, else its time."""
    m = re.match(r"^(\d{4}-\d{2})/", item["Path"])
    if m:
        return m.group(1)
    t = parse_iso(item.get("ModTime", "")) or utcnow()
    return t.strftime("%Y-%m")


def safe_name(name):
    name = re.sub(r'[\\/:*?"<>|\x00-\x1f]', "_", name).strip(" .")
    return name[:120] or "untitled"


def task_organize(cfg):
    """Sort Keep/_Inbox into Keep/<category>/<YYYY-MM>/, and WhatsApp exports into pages."""
    inbox = f"{KEEP}:Keep/_Inbox"
    items = [i for i in lsjson(inbox, "-R", "--files-only") if not i["Name"].startswith(".")]
    sorted_count = converted = 0
    errors, notes, filed = [], [], []
    for item in items:
        src = f"{inbox}/{item['Path']}"
        try:
            chat = whatsapp_export.chat_name_from(item["Name"]) if item["Name"].lower().endswith(".zip") else None
            if chat and item.get("Size", 0) > cfg["maxConvertMB"] * 1024 * 1024:
                notes.append(f"{item['Name']}: bigger than maxConvertMB ({cfg['maxConvertMB']} MB); left in the inbox")
            elif chat:
                filed.append({"do": "sort", "path": convert_whatsapp(cfg, src, item, chat), "from": item["Path"], "size": item.get("Size", 0)})
                converted += 1
            else:
                dst = move_unique(src, f"{KEEP}:Keep/{category_of(item['Name'])}/{month_of(item)}", item["Name"])
                filed.append({"do": "sort", "path": dst.split(":", 1)[1], "from": item["Path"], "size": item.get("Size", 0)})
                sorted_count += 1
        except Exception as e:  # noqa: BLE001 - one bad file mustn't stop the rest
            errors.append(f"{item['Name']}: {e}")
            log("organize:", item["Name"], e)
            if len(errors) >= 3:  # it isn't the files
                break
    rclone("rmdirs", inbox, "--leave-root", timeout=600, ok_codes=(0, 3))
    result = {"lastRun": iso(), "ok": not errors, "sorted": sorted_count, "converted": converted}
    if errors or notes:
        result["message"] = "; ".join((errors + notes)[:3])
    update_status("inbox", result)
    if sorted_count or converted:
        log(f"organize: sorted {sorted_count}, turned {converted} WhatsApp export(s) into pages")
        text = f"Sorted {sorted_count} file(s) from the Keep inbox" + (f" and made {converted} WhatsApp chat(s) readable" if converted else "")
        activity("inbox", text, by="schedule", ok=not errors, files=filed)
        changed("the Keep inbox was sorted")
        search_touched({"/Library/Keep/_Inbox", *(f"/Library/{os.path.dirname(f['path'])}" for f in filed)})
    return result


def convert_whatsapp(cfg, src, item, chat):
    day = (parse_iso(item.get("ModTime", "")) or utcnow()).strftime("%Y-%m-%d")
    base = f"{KEEP}:Keep/WhatsApp/{safe_name(chat)}"
    dest = f"{base}/{day}"
    n = 2
    while exists(dest):
        dest = f"{base}/{day} ({n})"
        n += 1
    with tempfile.TemporaryDirectory(prefix="whatsapp-") as tmp:
        zip_path = os.path.join(tmp, "export.zip")
        rclone("copyto", src, zip_path, timeout=3600)
        out = os.path.join(tmp, "page")
        info = whatsapp_export.convert(zip_path, out, chat)
        rclone("copy", out, dest, timeout=3600)
    rclone("moveto", src, f"{dest}/export.zip", timeout=3600)
    log(f"organize: WhatsApp chat {chat!r}: {info['messages']} messages, {info['media']} files → {dest}")
    return f"{dest.split(':', 1)[1]}/index.html"


def task_mirror(cfg, by="schedule", why=""):
    """Sync the library and the mirror: see sync_engine.py."""
    return sync_engine.task_sync(cfg, by=by, why=why)


def prune_trash(cfg):
    """Empty what has been in the mirror's trash for trashDays."""
    cutoff = (datetime.now() - timedelta(days=cfg["trashDays"])).strftime("%Y-%m-%d")
    for name in in_state(cfg, read_state().get("accounts") or {}, "mirror", ("ok", "full")):
        trash = f"{cfg['root']}/.trash"
        try:
            days = sync_engine.do("operations/list", fs=f"{name}:", remote=trash, opt={"dirsOnly": True}).get("list") or []
        except sync_engine.Gone:
            continue
        for d in days:
            if re.match(r"^\d{4}-\d{2}-\d{2}$", d["Name"]) and d["Name"] < cutoff:
                sync_engine.do("operations/purge", fs=f"{name}:", remote=f"{trash}/{d['Name']}")
                log(f"sync: emptied {name}'s trash from", d["Name"])


def task_health(cfg):
    """Every connected account: read its free space, write a file and read it back."""
    states, changed = refresh_accounts(cfg, force=True)
    for group, name in account_groups(cfg):
        state = states.get(name) or {}
        if state.get("state") == "ok" and time.time() - state.get("wroteAt", 0) > 86400:  # a full one can't take a file
            try:
                canary(cfg, name)
            except Refused:
                raise
            except (RcloneError, subprocess.TimeoutExpired) as e:
                set_aside(cfg, name, str(e))
                changed = True
    states = read_state().get("accounts") or {}
    use_accounts(cfg, states)
    if changed:
        restart_webdav()
    accounts = []
    for group, name in account_groups(cfg):
        state = states.get(name) or {}
        acct = {"name": name, "group": group, "type": state.get("type", ""), "checkedAt": iso(), "ok": state.get("state") in ("ok", "full")}
        acct.update({k: state[k] for k in ("total", "used", "free", "error") if k in state})
        accounts.append(acct)
        log(f"health: {name}: {'ok' if acct['ok'] else acct.get('error')}")
    result = {"lastRun": iso(), "accounts": accounts, "ok": all(a["ok"] for a in accounts)}
    if has_remote(LIBRARY) and has_remote(MIRROR):
        result.update(mirror_check(cfg))
        result["ok"] = result["ok"] and result.get("mirrorMissing", 1) == 0 and result.get("mirrorDiffer", 1) == 0
    update_status("health", result)
    lines = ["Dragonfly Files: monthly check"]
    for a in accounts:
        space = f": {human(a['free'])} free of {human(a['total'])}" if "free" in a and "total" in a else ""
        lines.append(f"{'✅' if a['ok'] else '❌'} {a['name']} ({a['group']}){space if a['ok'] else ': ' + a.get('error', '')}")
    if "mirrorMissing" in result:
        lines.append(f"Mirror: {result['mirrorMissing']} missing, {result['mirrorDiffer']} different")
    elif result.get("mirrorError"):
        lines.append(f"Mirror check failed: {result['mirrorError']}")
    links = sorted({SIGN_IN[a["type"]] for a in accounts if a["type"] in SIGN_IN})
    if links:
        lines += ["", "Some providers only count a web or app sign-in as activity. Sign in to each once this month:", *links]
    notify("\n".join(lines))
    return result


def mirror_check(cfg):
    """Does the mirror hold everything the library does? Changes nothing."""
    try:
        sync_engine.wait_up()
        accounts = read_state().get("accounts") or {}
        sides = sync_engine.survey(cfg, accounts)
        plan, _ = sync_engine.make_plan(cfg, read_state().get("accounts") or {}, sides, sync_engine.read_manifest())
    except (RcloneError, subprocess.TimeoutExpired) as e:
        return {"mirrorError": str(e)}
    lacking = plan["copies"] + [c for c in plan["nofit"] if c["group"] == "mirror"] + plan["bad"]
    return {"mirrorMissing": len([c for c in lacking if not c.get("old")]) + len(plan["moves"]), "mirrorDiffer": len([c for c in lacking if c.get("old")])}


def task_phone():
    """The phone writes .status/phone.json into the library after each run."""
    try:
        data = json.loads(cat(f"{KEEP}:.status/phone.json"))
    except (RcloneError, ValueError, subprocess.TimeoutExpired):
        data = None
    if not isinstance(data, dict):
        data = {"seen": False}
    before = read_status().get("phone") or {}
    update_status("phone", data)
    if data.get("updatedAt") and data["updatedAt"] != before.get("updatedAt"):
        up, gone, failed = (int(data.get(k) or 0) for k in ("uploaded", "deleted", "failed"))
        if up or gone or failed or data.get("error"):
            words = [f"{n} {w}" for n, w in ((up, "uploaded"), (gone, "removed from the phone (two copies exist)"), (failed, "not uploaded yet")) if n]
            activity("phone", f"{data.get('device') or 'Phone'}: {', '.join(words) or data.get('error')}", by="phone", ok=not (failed or data.get("error")))
        if up:
            changed("the phone uploaded something new")
            search_touched({"/Library/Camera", "/Library/Keep/_Inbox", "/Library/On my phone"})


def read_status():
    return _read_json(STATUS_FILE, {})


# ── file browser (OpenList) ────────────────────────────────────────


def ol_call(method, path, body=None, token=None, timeout=20):
    req = urllib.request.Request(OPENLIST_URL + path, method=method)
    if token:
        req.add_header("Authorization", token)
    data = None
    if body is not None:
        data = json.dumps(body).encode()
        req.add_header("Content-Type", "application/json")
    with urllib.request.urlopen(req, data=data, timeout=timeout) as r:
        reply = json.load(r)
    if reply.get("code") != 200:
        raise RuntimeError(f"{path}: {reply.get('message', 'refused')}")
    return reply.get("data")


def ol_login():
    password = os.environ.get("FILES_ADMIN_PASSWORD", "")
    if not password:
        raise RuntimeError("FILES_ADMIN_PASSWORD is not set")
    status = ol_call("GET", "/api/public/init_status") or {}
    if status.get("initialized") is False:
        ol_call("POST", "/api/public/init/setup", {"username": OPENLIST_USER, "password": password, "site_title": "Dragonfly Files"})
        log("browser: created the file browser's admin user")
    return ol_call("POST", "/api/auth/login", {"username": OPENLIST_USER, "password": password})["token"]


def ensure_browser(cfg):
    """One WebDAV storage at / that shows every account, and a search index."""
    token = ol_login()
    addition = json.dumps({
        "vendor": "other",
        "address": os.environ.get("FILES_WEBDAV_URL", "http://files-sync:8080"),
        "username": WEBDAV_USER,
        "password": os.environ.get("FILES_WEBDAV_PASSWORD", ""),
        "root_folder_path": "/",
        "tls_insecure_skip_verify": False,
    })
    storages = (ol_call("GET", "/api/admin/storage/list?page=1&per_page=500", token=token) or {}).get("content") or []
    mine = next((s for s in storages if s.get("mount_path") == "/"), None)
    if mine is None:
        ol_call("POST", "/api/admin/storage/create", {
            "mount_path": "/", "order": 0, "driver": "WebDav", "cache_expiration": 5,
            "addition": addition, "remark": "Managed by Dragonfly: every cloud account, through rclone",
            "web_proxy": True, "webdav_policy": "native_proxy", "down_proxy_url": "", "order_by": "name", "order_direction": "asc",
        }, token=token)
        log("browser: added the cloud accounts at /")
    elif mine.get("driver") == "WebDav" and "Dragonfly" in (mine.get("remark") or "") and not same_settings(mine.get("addition"), addition):
        mine["addition"] = addition
        ol_call("POST", "/api/admin/storage/update", mine, token=token)
        log("browser: updated the cloud accounts' address")
    # Search by file name from a small local index; the accounts' own copies of
    # the library are left out, so each photo is found once (under Library).
    wanted = {
        "search_index": "database_non_full_text",
        "auto_update_index": "true",  # a folder you open brings its part of the index up to date
        "ignore_paths": "\n".join(f"/{r}/{cfg['root']}" for r in cfg["library"] + cfg["mirror"]),
        "site_title": "Dragonfly Files",
    }
    items = ol_call("GET", "/api/admin/setting/list", token=token) or []
    changed = []
    for item in items:
        if item.get("key") in wanted and item.get("value") != wanted[item["key"]]:
            item["value"] = wanted[item["key"]]
            changed.append(item)
    if changed:
        ol_call("POST", "/api/admin/setting/save", changed, token=token)
        log("browser: settings:", ", ".join(i["key"] for i in changed))
    update_status("browser", {"ok": True, "checkedAt": iso()})


def same_settings(saved, wanted):
    """OpenList writes these settings back in its own order, with some of its own:
    only a different value counts. Saving them again resets the file manager's connection."""
    try:
        saved, wanted = json.loads(saved or "{}"), json.loads(wanted)
    except ValueError:
        return False
    return all(saved.get(k) == v for k, v in wanted.items())


SEARCH_EVERY = 7 * 86400
SEARCH_TRIES = (600, 3600, 6 * 3600)


def task_search(cfg):
    """Keep the file manager's search index right: built once the accounts are being
    served, renewed where files changed, and called ready only when it holds something."""
    state = read_state()
    search = state.get("search") or {}
    token = ol_login()
    progress = ol_call("GET", "/api/admin/index/progress", token=token) or {}
    now = time.time()
    if search.get("state") == "building":
        if not progress.get("is_done"):
            if now - search.get("startedAt", now) < 6 * 3600:
                if progress.get("obj_count") != search.get("items"):
                    update_state(search={**search, "items": progress.get("obj_count", 0)})
                return
            progress = {"error": "it took over six hours"}
        items, error = progress.get("obj_count", 0), progress.get("error")
        if items and not error:
            log(f"search: ready, {items} files and folders")
            update_state(search={"state": "ok", "items": items, "builtAt": now, "of": search.get("of")}, searchFails=0, searchRetryAt=None)
            return
        fails = state.get("searchFails", 0) + 1
        why = error or "it found no files"
        again = now + SEARCH_TRIES[fails - 1] if fails <= len(SEARCH_TRIES) else None
        log(f"search: the index wasn't built: {why}")
        update_state(search={"state": "failed", "message": why, "of": search.get("of")}, searchFails=fails, searchRetryAt=again)
        return
    of = sorted(n for n, a in (state.get("accounts") or {}).items() if a.get("state") in CONNECTED)
    if search.get("state") == "failed" and not state.get("searchWanted") and search.get("of") == of:
        if not state.get("searchRetryAt") or now < state["searchRetryAt"]:
            return
        due = True
    else:
        due = state.get("searchWanted") or not search.get("builtAt") or search.get("of") != of or now - search["builtAt"] > SEARCH_EVERY
    if due:
        if of != search.get("of"):
            update_state(searchFails=0)
        ol_call("POST", "/api/admin/index/build", {}, token=token)
        update_state(search={"state": "building", "items": 0, "startedAt": now, "of": of}, searchWanted=False, searchTouched=[])
        log("search: building the index")
        return
    touched = state.get("searchTouched") or []
    if touched and progress.get("is_done", True):
        paths = existing_folders(token, touched)
        update_state(searchTouched=[t for t in read_state().get("searchTouched") or [] if t not in touched])
        if paths:
            ol_call("POST", "/api/admin/index/update", {"paths": paths, "max_depth": 20}, token=token)


def existing_folders(token, folders):
    """These folders, or the nearest one above that still exists, freshly listed."""
    sync_engine.forget_cache()
    found = set()
    for path in folders:
        path = "/" + path.strip("/")
        while path != "/":
            try:
                ol_call("POST", "/api/fs/list", {"path": path, "password": "", "page": 1, "per_page": 1, "refresh": True}, token=token, timeout=120)
                break
            except RuntimeError:  # it isn't there (any more)
                path = os.path.dirname(path)
        if path != "/":
            found.add(path)
    return sorted(p for p in found if not any(p.startswith(q + "/") for q in found))


# ── Telegram inbox ─────────────────────────────────────────────────


def telegram_loop(cfg_ref):
    """Anything you send the bot from TELEGRAM_CHAT_ID lands in Keep."""
    if not (tg_token() and tg_chat()):
        update_status("telegram", {"enabled": False})
        return
    update_status("telegram", {**(read_status().get("telegram") or {}), "enabled": True})
    offer_commands()
    offset = read_state().get("telegramOffset", 0)
    backoff = 5
    while True:
        try:
            updates = tg_api("getUpdates", {"offset": offset, "timeout": 50, "allowed_updates": '["message","channel_post","callback_query"]'}, timeout=70)
            backoff = 5
        except urllib.error.HTTPError as e:
            if e.code in (401, 403, 404, 409):  # a wrong token, or another program reading this bot
                why = "another program reads this bot's messages" if e.code == 409 else "Telegram refuses the bot's token"
                log(f"telegram: {why} (HTTP {e.code}); the inbox is off until files-sync restarts")
                update_status("telegram", {"enabled": False, "message": why})
                return
            try:
                wait = int(json.load(e).get("parameters", {}).get("retry_after", 0))
            except (ValueError, AttributeError):
                wait = 0
            log(f"telegram: HTTP {e.code}; next try in {max(wait, backoff)}s")
            time.sleep(max(wait, backoff))
            backoff = min(backoff * 2, 900)
            continue
        except Exception as e:  # noqa: BLE001
            log("telegram: getUpdates failed:", type(e).__name__)
            time.sleep(backoff)
            backoff = min(backoff * 2, 900)
            continue
        for update in updates:
            offset = update["update_id"] + 1
            if update.get("callback_query"):
                pressed(update["callback_query"])
                continue
            msg = update.get("message") or update.get("channel_post") or {}
            if str((msg.get("chat") or {}).get("id")) != tg_chat():
                continue  # only you: the chat install.sh connected
            try:
                reply = save_message(cfg_ref[0], msg)
            except Exception as e:  # noqa: BLE001
                reply = f"Couldn't save that: {e}"
                log("telegram:", e)
            if reply:
                try:
                    params = {"chat_id": tg_chat(), "text": reply, "reply_to_message_id": msg.get("message_id", 0), "disable_web_page_preview": "true"}
                    if (asked_for(msg.get("text")) or "").startswith("/files"):
                        params["reply_markup"] = keyboard(buttons_now())
                    tg_api("sendMessage", params)
                except Exception as e:  # noqa: BLE001
                    log("telegram: couldn't reply:", e)
        if updates:
            update_state(telegramOffset=offset)


# The bot speaks for the whole server, so everything about files starts with /files.
# What each one does here, and how Telegram's / menu describes it.
COMMANDS = {
    "/files": ("status", "Files: how syncing is going, with buttons"),
    "/files_sync": ("sync", "Files: sync the library and the mirror now"),
    "/files_check": ("check", "Files: what the next sync would do"),
    "/files_pause": ("pause", "Files: pause syncing and the phone's backup (1h, tonight, tomorrow)"),
    "/files_resume": ("resume", "Files: carry on syncing"),
    "/files_stop": ("stop", "Files: stop the sync that is running"),
}
RENAMED = {"/status": "/files", "/sync": "/files_sync", "/check": "/files_check", "/pause": "/files_pause", "/resume": "/files_resume", "/stop": "/files_stop"}


def asked_for(text):
    """The /command a message starts with, without the bot's name (groups add it); or None."""
    m = re.match(r"(/[a-z_]+)(@\w+)?(?=\s|$)", (text or "").strip())
    return m.group(1) if m else None


def offer_commands():
    """Show the Files commands in Telegram's / menu. Ones you gave the bot yourself stay."""
    try:
        have = [{"command": c["command"], "description": c["description"]} for c in tg_api("getMyCommands")]
        mine = [{"command": name[1:], "description": words} for name, (_, words) in COMMANDS.items()]
        want = [c for c in have if c["command"] != "files" and not c["command"].startswith("files_")] + mine
        if want != have:
            tg_api("setMyCommands", {"commands": json.dumps(want)})
    except Exception as e:  # noqa: BLE001 - a nicety: the commands work without it
        log("telegram: couldn't list the commands:", type(e).__name__)


def buttons_now():
    """What makes sense to press now."""
    if files_control.running():
        return [[("⏸ Pause syncing", "pause"), ("⏹ Stop this sync", "stop")], [("🔄 Files status", "status")]]
    if read_state().get("hold"):
        return [[("▶️ Resume syncing", "resume"), ("🔄 Files status", "status")]]
    return [[("🔁 Sync files now", "sync")], [("⏸ Pause syncing 1 h", "pause 1h"), ("⏸ Pause syncing", "pause")], [("🔄 Files status", "status")]]


def command(text, by="Telegram"):
    """What a button, a /files command or the command line asks for ("pause 1h"), and the answer."""
    word, _, rest = text.strip().partition(" ")
    rest = rest.strip()
    try:
        if word == "status":
            return status_text()
        if word == "sync":
            return files_control.sync(by)
        if word == "check":
            return files_control.check(by)
        if word == "pause":
            return files_control.pause(rest, by)
        if word == "stop":
            return files_control.stop(by)
        if word in ("remove", "keep"):
            return files_control.decide(rest, word, by)
        if word == "resume":
            # Your own pause first. A provider's refusal is never cleared along with it.
            return files_control.resume(by) if read_state().get("hold") and not rest else files_control.carry_on(rest or None)
    except files_control.Refusal as e:
        return str(e)
    return None


def about_files(word, answer):
    """In a chat about the whole server, say what an answer is about."""
    return answer if not answer or word.startswith("status") else f"📁 Files: {answer}"


def pressed(query):
    """A button under one of the bot's messages, from your chat only."""
    chat = str(((query.get("message") or {}).get("chat") or {}).get("id"))
    if chat != tg_chat():
        return
    word = str(query.get("data") or "")
    answer = about_files(word, command(word)) or "That button is no longer used"
    try:
        tg_api("answerCallbackQuery", {"callback_query_id": query.get("id", ""), "text": answer[:190]})
        tg_api("sendMessage", {"chat_id": chat, "text": answer[:4000], "disable_web_page_preview": "true", "reply_markup": keyboard(buttons_now())})
    except Exception as e:  # noqa: BLE001
        log("telegram: couldn't answer a button:", type(e).__name__)


def message_file(msg):
    """(file_id, name, size) of the file in a message, if it has one."""
    stamp = datetime.fromtimestamp(msg.get("date", time.time())).strftime("%Y-%m-%d_%H%M%S")
    if msg.get("photo"):
        p = max(msg["photo"], key=lambda x: x.get("file_size", 0))
        return p["file_id"], f"photo_{stamp}.jpg", p.get("file_size", 0)
    for kind, ext in (("document", ""), ("video", ".mp4"), ("audio", ".mp3"), ("voice", ".ogg"), ("video_note", ".mp4"), ("animation", ".mp4")):
        f = msg.get(kind)
        if f:
            name = f.get("file_name") or f"{kind}_{stamp}{ext}"
            return f["file_id"], safe_name(name), f.get("file_size", 0)
    return None


def save_message(cfg, msg):
    text = (msg.get("text") or msg.get("caption") or "").strip()
    if text in ("/start", "/help"):
        return ("This is your Dragonfly bot. It alerts you about your server, and looks after your files.\n\n"
                "📥 Keep something: send or forward photos, videos, files, voice notes, links or notes here, and they go to Keep in "
                "your library. For WhatsApp, export the chat and share the zip here (up to 20 MB).\n\n"
                "📁 Files\n" + "\n".join(f"{name}: {words.removeprefix('Files: ')}" for name, (_, words) in COMMANDS.items()))
    asked = asked_for(text)
    if asked in COMMANDS:
        word = COMMANDS[asked][0]
        return about_files(word, command(f"{word} {' '.join(text.split()[1:])}"))
    if asked in RENAMED:
        return f"{asked} is now {RENAMED[asked]}, as this bot is for the whole server. Nothing was done."
    if asked and text == text.split()[0]:
        return f"I don't know {asked}. /help lists what I can do."
    accounts = read_state().get("accounts")
    if accounts is not None:
        if not in_state(cfg, accounts, "library", ("ok", "full")):
            return f"Not saved: no library account is connected; {FIX}. Send it again after that."
        if room(cfg, accounts, "library") == 0:
            return "Not saved: the library accounts are full. Free some space or add an account, then send it again."
    if not webdav_up():
        return "Not saved: the cloud accounts aren't being served right now (/files says why). Send it again later."
    month = datetime.now().strftime("%Y-%m")
    stamp = datetime.fromtimestamp(msg.get("date", time.time())).strftime("%Y-%m-%d %H%M%S")
    origin = forwarded_from(msg)
    found = message_file(msg)
    saved = []
    if found:
        file_id, name, size = found
        if size and size > TELEGRAM_MAX:
            return "That file is over 20 MB, which Telegram bots can't download. Share it to Termux on your phone instead (it goes to the Keep folder)."
        info = tg_api("getFile", {"file_id": file_id})
        if info.get("file_size", 0) > TELEGRAM_MAX:
            return "That file is over 20 MB, which Telegram bots can't download."
        url = f"https://api.telegram.org/file/bot{tg_token()}/{info['file_path']}"
        with urllib.request.urlopen(url, timeout=600) as r:
            data = r.read(TELEGRAM_MAX + 1)
        dest = f"{KEEP}:Keep/_Inbox/{month}/{name}"
        if exists(dest):
            stem, ext = os.path.splitext(name)
            dest = f"{KEEP}:Keep/_Inbox/{month}/{stem}_{secrets.token_hex(3)}{ext}"
        rcat(dest, data)
        saved.append(dest.split(":", 1)[1])
    if text:
        urls = re.findall(r"https?://\S+", text)
        is_link = bool(urls) and len(text) <= len(urls[0]) + 200
        folder = "Links" if is_link else "Notes"
        if found:  # a caption goes next to its file
            folder, title = "Notes", f"caption of {found[1]}"
        else:
            title = (urllib.parse.urlparse(urls[0]).netloc if is_link else text.splitlines()[0])[:50]
        body = f"# {title}\n\n{text}\n\n---\nSaved {stamp}" + (f" · forwarded from {origin}" if origin else "") + "\n"
        dest = f"{KEEP}:Keep/{folder}/{month}/{stamp} {safe_name(title)}.md"
        rcat(dest, body.encode())
        saved.append(dest.split(":", 1)[1])
    if not saved:
        return "Nothing to keep in that message (stickers, polls and locations aren't saved)."
    status = read_status().get("telegram") or {}
    update_status("telegram", {"enabled": True, "lastSaved": iso(), "saved": int(status.get("saved", 0)) + len(saved)})
    activity("telegram", "Kept from Telegram: " + ", ".join(saved), by="Telegram")
    changed("something new from Telegram")
    search_touched({f"/Library/{os.path.dirname(p)}" for p in saved})
    return "Kept: " + ", ".join(saved)


def forwarded_from(msg):
    origin = msg.get("forward_origin") or {}
    for key in ("sender_user", "chat"):
        who = origin.get(key) or {}
        name = " ".join(x for x in (who.get("first_name"), who.get("last_name")) if x) or who.get("title")
        if name:
            return name
    return origin.get("sender_user_name") or (msg.get("forward_from") or {}).get("first_name")


def sync_lines(mirror):
    state, run = read_state(), sync_engine.read_run()
    lines = []
    if run.get("state") == "running":
        line = f"Syncing now: {run.get('step')}, {run.get('files', 0)} of {run.get('totalFiles', 0)} files"
        if run.get("totalBytes"):
            line += f", {human(run.get('bytes', 0))} of {human(run['totalBytes'])}"
        lines.append(line + (f", about {max(1, run['eta'] // 60)} min left" if run.get("eta") else ""))
        lines += [f"  {os.path.basename(a['path'])}: {a['from']} → {a['to']} {a['percent']}%" for a in run.get("active", [])]
    if mirror.get("lastRun"):
        ended = "ok" if mirror.get("ok") else mirror.get("halted") and "not finished" or "failed"
        lines.append(f"Last sync: {ended} {mirror['lastRun']}, {sync_engine.said(mirror)}" + (f" ({mirror['message']})" if mirror.get("message") and ended == "failed" else ""))
    else:
        lines.append("Last sync: none yet")
    try:
        at, why = sync_engine.next_sync(config(), state)
        lines.append(f"Next sync: {datetime.fromtimestamp(at).strftime('%a %H:%M') if at else 'none'} ({why})")
    except ConfigError:
        pass
    return lines


def status_text():
    s = read_status()
    phone, mirror = s.get("phone") or {}, s.get("mirror") or {}
    lines = ["Dragonfly Files"]
    lines.append(f"Phone: last backup {phone.get('updatedAt', 'never')}" + (f", {phone.get('waitingToDelete', 0)} waiting to be removed" if phone.get("updatedAt") else ""))
    lines += sync_lines(mirror)
    rows = (s.get("accounts") or {}).get("list") or []
    bad = [a["name"] for a in rows if a["state"] not in ("ok", "full")]
    lines.append(f"Accounts: {len(rows) - len(bad)} of {len(rows)} connected")
    lines += [f"  {a['name']}: {a.get('error') or a['state']}" for a in rows if a["name"] in bad]
    lines += [f"Paused: {v}" for k, v in read_state().items() if v and (k == "stopped" or k.endswith("Paused"))]
    return "\n".join(lines)


# ── the service ────────────────────────────────────────────────────


def due_daily(last, hour, now=None):
    """True once a day, from the given hour on, if it hasn't run since then."""
    now = now or datetime.now()
    slot = now.replace(hour=hour, minute=0, second=0, microsecond=0)
    if now < slot:
        slot -= timedelta(days=1)
    last_t = parse_iso(last) if isinstance(last, str) else None
    return last_t is None or last_t.astimezone() < slot.astimezone()


def due_every(last, seconds, now=None):
    last_t = parse_iso(last) if isinstance(last, str) else None
    now = now or utcnow()
    return last_t is None or (now - last_t).total_seconds() >= seconds


_webdav = {"process": None}
_wake = threading.Event()  # don't wait for the next minute
_accounts_changed = threading.Event()
NUDGE = ".nudge"  # a command in another process wants the service to look now


def wake():
    _wake.set()
    try:
        with open(os.path.join(STATE_DIR, NUDGE), "w", encoding="utf-8"):
            pass
    except OSError:
        pass


def idle(seconds):
    """Wait, but not longer than until someone asks for something."""
    nudge = os.path.join(STATE_DIR, NUDGE)
    deadline = time.monotonic() + seconds
    while time.monotonic() < deadline and not _wake.wait(1) and not os.path.exists(nudge):
        pass
    _wake.clear()
    try:
        os.unlink(nudge)
    except OSError:
        pass


def webdav_up():
    """True while the server that is signed in to the accounts answers."""
    try:
        with socket.create_connection(("127.0.0.1", int(WEBDAV_ADDR.rsplit(":", 1)[1])), timeout=2):
            return True
    except OSError:
        return False


def use_keep():
    """Define the KEEP remote: the library, through the server."""
    password = os.environ.get("FILES_WEBDAV_PASSWORD", "")
    hidden = rclone("obscure", "-", data=password.encode(), timeout=30).stdout.decode().strip()
    key = f"RCLONE_CONFIG_{KEEP.upper()}_"
    with _env_lock:
        _ENV.update({key + "TYPE": "webdav", key + "VENDOR": "rclone", key + "USER": WEBDAV_USER, key + "PASS": hidden,
                     key + "URL": f"http://127.0.0.1:{WEBDAV_ADDR.rsplit(':', 1)[1]}/Library"})


def restart_webdav():
    """The accounts changed: serve the new set."""
    p = _webdav["process"]
    if p and p.poll() is None:
        p.terminate()
        try:
            p.wait(20)
        except subprocess.TimeoutExpired:
            p.kill()


def webdav_server(cfg):
    """rclone serves every connected account as one WebDAV tree, for the file browser only."""
    password = os.environ.get("FILES_WEBDAV_PASSWORD", "")
    if not password:
        log("webdav: FILES_WEBDAV_PASSWORD is not set; the file browser can't reach the accounts")
        return
    cache = os.environ.get("FILES_CACHE_SIZE", "2G")
    crashed_at = 0.0
    while True:
        if not has_remote(BROWSE) or read_state().get("webdavPaused"):
            time.sleep(5)  # no account is connected, or it waits for you
            continue
        env = rclone_env()
        try:
            pace()  # it signs in to every connected account, once, and stays signed in
        except Refused:
            time.sleep(60)
            continue
        log("webdav: serving the connected accounts to the file browser")
        p = subprocess.Popen(
            ["rclone", "--config", RCLONE_CONF, "serve", "webdav", f"{BROWSE}:", "--addr", WEBDAV_ADDR,
             "--user", WEBDAV_USER, "--pass", password, "--dir-cache-time", "5m",
             "--vfs-cache-mode", "writes", "--vfs-cache-max-size", cache, "--vfs-cache-max-age", "6h",
             # Loopback only: the sync engine works through this process, which is signed in.
             "--rc", "--rc-addr", sync_engine.RC_ADDR, "--log-level", "NOTICE"],
            env={**env, "RCLONE_RC_USER": sync_engine.RC_USER, "RCLONE_RC_PASS": sync_engine.rc_password()}, stderr=subprocess.PIPE, text=True, errors="replace",
        )
        _webdav["process"] = p
        if rclone_env() != env:  # they changed while it started
            p.terminate()
        last = ""
        for line in p.stderr:
            print(line, end="", flush=True)
            if "CRITICAL" in line or "Failed" in line:
                last = line
        p.wait()
        if rclone_env() != env:
            continue  # restart_webdav: go on with the new accounts
        # It stopped by itself. Set aside the account it names and go on with the others;
        # without a name, start it once more and then leave it to you.
        found = re.search(r'upstream "([^":]+):', last)
        if found and set_aside(cfg, found.group(1), rclone_reason(last, p.returncode)) in AWAY:
            use_accounts(cfg, read_state().get("accounts"))
            _accounts_changed.set()
            _wake.set()
            continue
        reason = rclone_reason(last, p.returncode) if last else f"rclone exited ({p.returncode})"
        if time.time() - crashed_at < 86400:
            update_state(webdavPaused=f"the file manager's connection: {reason}")
            report("the file manager's connection to your accounts", reason, "look at docker logs dragonfly-files-sync-1")
        else:
            log("webdav:", reason, "(starting it once more in 5 minutes)")
            crashed_at = time.time()
            time.sleep(300)


def run_task(name, fn, *args):
    """Run a task on its schedule. A failure waits for the next turn like a success does;
    a refusal, or a third failure in a row, pauses the task until you resume it."""
    try:
        with task_lock(name):
            result = fn(*args)
            if name == "organize" and not result["ok"]:  # some files couldn't be filed
                raise RcloneError(result["message"])
        update_state(**{f"{name}At": iso(), f"{name}Fails": 0})
        return result
    except Busy:
        return None
    except Exception as e:  # noqa: BLE001 - the service keeps going
        fails = read_state().get(f"{name}Fails", 0) + 1
        update_state(**{f"{name}At": iso(), f"{name}Fails": fails})
        log(f"{name}: failed:", e)
        state, why = explain("", str(e))
        if not isinstance(e, Refused) and (state in ("signin", "paused") or fails >= 3):
            update_state(**{f"{name}Paused": f"{name}: {why}"})
            report(name, why, "see docs/files.md, Troubleshooting")
        return None


def after_a_restart():
    """A sync was running when the service stopped: carry on once, not in a loop.
    A search index that was being built then lacks the accounts it hadn't reached."""
    if (read_state().get("search") or {}).get("state") == "building":
        update_state(search={"state": "waiting"}, searchWanted=True)
    run = sync_engine.read_run()
    if run.get("state") != "running":
        return
    _write_json(os.path.join(STATE_DIR, "run.json"), {**run, "state": "stopped", "active": [], "speed": 0, "eta": None, "message": "the service restarted", "endedAt": iso()})
    restarts = read_state().get("mirrorRestarts", 0) + 1
    if run.get("mode") != "sync":
        return
    if restarts > 1:
        log("sync: it was cut short twice; the next one is on its schedule")
        update_state(mirrorAt=iso(), syncWanted=None)
        return
    update_state(mirrorRestarts=restarts, syncWanted={"by": "schedule", "why": "carrying on after a restart", "at": time.time()})


def mind_the_pause(state):
    """End your pause when its time comes, and remind you of one that lasts."""
    hold = state.get("hold")
    if not hold:
        return
    now = time.time()
    if hold.get("until") and now >= hold["until"]:
        files_control.resume("schedule")
    elif not hold.get("until") and now - (hold.get("reminded") or hold["since"]) > 3 * 86400:
        update_state(hold={**hold, "reminded": now})
        notify(f"Dragonfly Files has been paused for {int((now - hold['since']) / 86400)} days: nothing is backed up or mirrored.", buttons=[[("▶️ Resume syncing", "resume")]])


def sync_step(cfg, name, fn):
    """Run something of the engine, unless another process is at it."""
    try:
        with task_lock("mirror"):
            return fn()
    except Busy:
        return None


def allowed(task, state):
    """May this background job run? Not while you paused everything, nor while it was
    itself refused; and after an account refused a file, none that would contact it."""
    if state.get("stopped") or state.get(f"{task}Paused") or state.get("refusedBy"):
        return False
    return not (state.get("hold") and task in ("organize", "health"))


def syncing(cfg):
    """Start what you asked for, or the sync that is due."""
    state = read_state()
    if state.get("stopped") or state.get("mirrorPaused"):
        return
    if state.get("checkWanted"):
        update_state(checkWanted=None)
        sync_step(cfg, "check", lambda: sync_engine.task_sync(cfg, mode="check", by=state["checkWanted"].get("by", "you")))
        state = read_state()
    if state.get("restoreWanted"):
        want = state["restoreWanted"]
        update_state(restoreWanted=None, trashChanged=time.time())
        sync_step(cfg, "restore", lambda: sync_engine.task_sync(cfg, mode="restore", by=want.get("by", "you"), files=want["files"]))
        update_state(trashChanged=time.time())
        state = read_state()
    at, why = sync_engine.next_sync(cfg, state)
    if at and at <= time.time():
        by = (state.get("syncWanted") or {}).get("by", "schedule")
        sync_step(cfg, "sync", lambda: task_mirror(cfg, by=by, why=why))


def serve():
    log(f"Dragonfly Files {VERSION}: starting")
    cfg_ref = [None]
    while True:
        try:
            types = remote_types()
            cfg_ref[0] = load_config(types)
            break
        except (ConfigError, RcloneError) as e:
            update_status("config", {"ok": False, "message": str(e)})
            log("config:", e, "(checking again in 60s)")
            time.sleep(60)
    cfg = _config["cfg"] = cfg_ref[0]
    after_a_restart()
    files_control.serve()
    use_keep()
    accounts, _ = refresh_accounts(cfg)
    publish_accounts(cfg, accounts)
    update_status("config", {"ok": True, "library": cfg["library"], "mirror": cfg["mirror"], "browse": cfg["browse"],
                             "root": cfg["root"], "mirrorHour": cfg["mirrorHour"], "healthDays": cfg["healthDays"]})
    threading.Thread(target=webdav_server, args=(cfg,), daemon=True).start()
    threading.Thread(target=telegram_loop, args=(cfg_ref,), daemon=True).start()
    browser_ok_at = 0.0
    while True:
        state = read_state()
        if time.time() - browser_ok_at > (3600 if browser_ok_at else 120):
            try:
                ensure_browser(cfg)
                browser_ok_at = time.time()
            except Exception as e:  # noqa: BLE001
                update_status("browser", {"ok": False, "checkedAt": iso(), "message": str(e)[:300]})
                log("browser:", e)
        try:
            if state.get("stopped") and not os.path.exists(os.path.join(CONFIG_DIR, ".resume")):
                idle(60)  # until you resume
                continue
            accounts, changed_now = refresh_accounts(cfg)
        except (RcloneError, ValueError, subprocess.TimeoutExpired) as e:
            log("accounts:", e)
            changed_now = False
        if changed_now:
            restart_webdav()
        if changed_now or _accounts_changed.is_set():
            _accounts_changed.clear()
            log("accounts: using", ", ".join(n for n, a in accounts.items() if a["state"] in CONNECTED) or "none")
            if not (read_status().get("mirror") or {}).get("ok"):
                update_state(mirrorAt=None)  # it may work now
            if not (read_status().get("health") or {}).get("ok"):
                update_state(healthAt=None)
        mind_the_pause(state)
        state = read_state()

        serving = has_remote(LIBRARY) and webdav_up()
        if serving:
            if allowed("phone", state) and due_every(state.get("phoneAt"), 1800):
                run_task("phone", task_phone)
            if allowed("organize", state) and due_every(state.get("organizeAt"), cfg["organizeMinutes"] * 60):
                run_task("organize", task_organize, cfg)
            if allowed("server", state) and state.get("serverDirty") and due_every(state.get("serverAt"), 600 if state.get("serverFails") else 0):
                run_task("server", send_server_file)
        # Before any account is served, a sync can only say so: that is worth telling once a day.
        ready = serving or not has_remote(BROWSE)
        if ready:
            syncing(cfg)
        state = read_state()
        # After the first sync: before it, the mirror is bound to differ.
        if ready and allowed("health", state) and due_every(state.get("healthAt"), cfg["healthDays"] * 86400):
            run_task("health", task_health, cfg)
        state = read_state()
        if browser_ok_at and serving and webdav_up() and (allowed("search", state) or state.get("searchWanted")):
            try:
                task_search(cfg)
            except Exception as e:  # noqa: BLE001 - search is a nicety; the files are fine
                log("search:", e)
        # Sooner while the accounts are about to be served, or the search index is being built.
        soon = (has_remote(BROWSE) and not serving) or (read_state().get("search") or {}).get("state") == "building"
        idle(5 if soon else 60)


def one_shot(name):
    cfg = load_config(remote_types())
    if name == "accounts":
        accounts, _ = refresh_accounts(cfg, force=True)
        print("\n".join(account_lines(cfg, accounts)))
        return 0 if all(a["state"] in ("ok", "full") for a in accounts.values()) else 1
    if name == "organize":
        use_keep()
    fn = {"mirror": lambda c: task_mirror(c, by="you", why="you ran it by hand"), "health": task_health, "organize": task_organize}[name]
    with task_lock(name):
        result = fn(cfg)
    if name != "mirror":
        update_state(**{f"{name}At": iso()})
    print(json.dumps(result, indent=2))
    return 0 if result.get("ok", True) else 1


def account_lines(cfg, accounts):
    lines = []
    for group, name in account_groups(cfg):
        a = accounts.get(name) or {"state": "not checked yet"}
        good = a["state"] in ("ok", "full")
        text = f"{human(a['free'])} free of {human(a['total'])}" if good and "free" in a and "total" in a else a.get("error") or a["state"]
        if a["state"] == "full":
            text += " (full: no new files go here)"
        lines.append(f"{'✓' if good else '✗'} {name} ({group}): {text}")
    return lines


def main(argv):
    cmd = argv[1] if len(argv) > 1 else "run"
    if cmd == "run":
        serve()
    elif cmd in ("accounts", "mirror", "health", "organize"):
        return one_shot(cmd)
    elif cmd in ("sync", "check", "pause", "stop", "resume"):
        print(command(" ".join([cmd, *argv[2:]]), by="the command line"))
    elif cmd == "status":
        print(json.dumps(read_status(), indent=2))
    elif cmd == "phone-config":
        cfg = load_config(remote_types())
        accounts = read_state().get("accounts")
        try:
            print(phone_config(cfg, accounts))
        except ConfigError as e:
            print(e, file=sys.stderr)
            return 1
        left_out = [r for r in cfg["library"] if accounts and accounts.get(r, {}).get("state") not in ("ok", "full")]
        if left_out:
            print(f"left out, not connected: {', '.join(left_out)}. Once connected, make the phone's files again.", file=sys.stderr)
    elif cmd == "check-config":
        try:
            cfg = load_config(remote_types())
        except (ConfigError, RcloneError) as e:
            print(f"✗ {e}")
            return 1
        print(f"✓ library (group A): {', '.join(cfg['library'])}")
        print(f"✓ mirror (group B): {', '.join(cfg['mirror']) or 'none: the library has no second copy'}")
        if cfg["browse"]:
            print(f"✓ browse only: {', '.join(cfg['browse'])}")
        print("\n".join(account_lines(cfg, read_state().get("accounts") or {})))
    else:
        print(__doc__)
        return 2
    return 0


# These two use this module, so they come once it's complete.
import files_control  # noqa: E402
import sync_engine  # noqa: E402

if __name__ == "__main__":
    import dragonfly_files  # the same module the other two use, not a second copy of it

    try:
        sys.exit(dragonfly_files.main(sys.argv))
    except (dragonfly_files.ConfigError, dragonfly_files.RcloneError, dragonfly_files.Busy) as err:
        sys.exit(f"✗ {err}")
