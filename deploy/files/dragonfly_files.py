#!/usr/bin/env python3
"""Dragonfly Files: the server side of phone backup and the cloud file browser.

It runs in the files-sync container (deploy/server/compose.yml, profile
"files") with rclone, and keeps no files of its own: everything lives in your
cloud accounts. Settings are in FILES_CONFIG_DIR: rclone.conf (your accounts,
made with `rclone config`) and files.json (which account is in which group).

    run            the service: everything below on a schedule, plus
                   rclone's WebDAV server for the file browser and the
                   Telegram inbox
    mirror         copy the library (group A) to the mirror (group B) now
    health         check every account now (sign in, quota, write and read back)
    organize       sort Keep/_Inbox now (and turn WhatsApp exports into pages)
    status         print the status Dragonfly shows
    phone-config   print an rclone.conf for the phone (group A only)
    check-config   say what's wrong with files.json, if anything

Group A is "the library": rclone pools its accounts into one drive
(dflibrary:) under the folder files.json names as root. The phone uploads
there. Group B pools the others (dfmirror:) and receives a copy of the
library every night; what you delete from the library is kept in the
mirror's .trash/<date>/ for trashDays. The phone deletes a file only after
it was verified in the library and a later mirror run succeeded, which it
learns from .status/server.json in the library.

Only the Python standard library is used.
"""

import fcntl
import json
import os
import re
import secrets
import shutil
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


@contextmanager
def task_lock(name):
    """Tasks never overlap, even when one is started by hand."""
    os.makedirs(STATE_DIR, exist_ok=True)
    with open(os.path.join(STATE_DIR, f".task-{name}.lock"), "a") as f:
        try:
            fcntl.flock(f, fcntl.LOCK_EX | fcntl.LOCK_NB)
        except BlockingIOError:
            raise RuntimeError(f"{name} is already running")
        try:
            yield
        finally:
            fcntl.flock(f, fcntl.LOCK_UN)


# ── configuration ──────────────────────────────────────────────────


class ConfigError(Exception):
    pass


NAME_RE = re.compile(r"^[A-Za-z0-9][A-Za-z0-9_. -]{0,62}$")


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
    if not cfg["library"]:
        raise ConfigError('files.json names no "library" accounts (group A)')
    seen = {}
    for key in ("library", "mirror", "browse"):
        for r in cfg[key]:
            if r in seen:
                raise ConfigError(f'remote "{r}" is in both "{seen[r]}" and "{key}"')
            seen[r] = key
            if r.lower() in (LIBRARY, MIRROR, BROWSE):
                raise ConfigError(f'"{r}" is a name Dragonfly uses itself; rename that remote')
    if not isinstance(cfg["root"], str) or not re.match(r"^[A-Za-z0-9][A-Za-z0-9_. -]{0,62}$", cfg["root"]):
        raise ConfigError('"root" must be a plain folder name, such as "Dragonfly"')
    for key in ("mirrorHour", "healthDays", "trashDays", "maxDelete", "organizeMinutes", "maxConvertMB"):
        if not isinstance(cfg[key], int) or cfg[key] < 0:
            raise ConfigError(f'"{key}" must be a whole number')
    if not 0 <= cfg["mirrorHour"] <= 23:
        raise ConfigError('"mirrorHour" must be 0 to 23')
    if remotes is not None:
        missing = [r for r in seen if r not in remotes]
        if missing:
            raise ConfigError(f"not in rclone.conf: {', '.join(missing)} (add them with rclone config)")
    return cfg


def group_remote(upstreams, root, policy):
    """The options of a group's remote: a union, or an alias when it has one account
    (rclone refuses a union of one)."""
    if len(upstreams) == 1:
        return {"type": "alias", "remote": f"{upstreams[0]}:{root}"}
    return {
        "type": "union",
        "upstreams": " ".join(f"{r}:{root}" for r in upstreams),
        "create_policy": policy,
        "action_policy": "epall",
        "search_policy": "ff",
        "min_free_space": "100Mi",
    }


def union_env(name, upstreams, root, policy):
    """rclone remotes defined by environment variables: nothing is written to rclone.conf."""
    key = f"RCLONE_CONFIG_{name.upper()}_"
    return {key + k.upper(): v for k, v in group_remote(upstreams, root, policy).items()}


def remote_env(cfg):
    env = union_env(LIBRARY, cfg["library"], cfg["root"], cfg["createPolicy"])
    if cfg["mirror"]:
        env.update(union_env(MIRROR, cfg["mirror"], cfg["root"], cfg["createPolicy"]))
    # The browser's one tree: the library first, then every account as it is.
    dirs = [f"Library={LIBRARY}:"] + [f"{r}={r}:" for r in cfg["library"] + cfg["mirror"] + cfg["browse"]]
    key = f"RCLONE_CONFIG_{BROWSE.upper()}_"
    env.update({key + "TYPE": "combine", key + "UPSTREAMS": " ".join(f'"{d}"' if " " in d else d for d in dirs)})
    return env


def phone_config(cfg):
    """An rclone.conf with only group A and the library, for the phone."""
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
    for r in cfg["library"]:
        lines += [f"[{r}]", *sections.get(r, []), ""]
    lines += [f"[{LIBRARY}]", *(f"{k} = {v}" for k, v in group_remote(cfg["library"], cfg["root"], cfg["createPolicy"]).items()), ""]
    return "\n".join(lines)


# ── rclone ─────────────────────────────────────────────────────────

_ENV = dict(os.environ)


class RcloneError(Exception):
    def __init__(self, message, stderr=""):
        super().__init__(message)
        self.stderr = stderr


def rclone(*args, data=None, timeout=None, ok_codes=(0,)):
    cmd = ["rclone", "--config", RCLONE_CONF, *args]
    p = subprocess.run(cmd, input=data, capture_output=True, timeout=timeout, env=_ENV)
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


def notify(text):
    """A message to your Telegram, if alerts are set up. Never fails the caller."""
    if not (tg_token() and tg_chat()):
        return
    try:
        tg_api("sendMessage", {"chat_id": tg_chat(), "text": text[:4000], "disable_web_page_preview": "true"})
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
    inbox = f"{LIBRARY}:Keep/_Inbox"
    items = [i for i in lsjson(inbox, "-R", "--files-only") if not i["Name"].startswith(".")]
    sorted_count = converted = 0
    errors = []
    for item in items:
        src = f"{inbox}/{item['Path']}"
        try:
            chat = whatsapp_export.chat_name_from(item["Name"]) if item["Name"].lower().endswith(".zip") else None
            if chat:
                convert_whatsapp(cfg, src, item, chat)
                converted += 1
            else:
                move_unique(src, f"{LIBRARY}:Keep/{category_of(item['Name'])}/{month_of(item)}", item["Name"])
                sorted_count += 1
        except Exception as e:  # noqa: BLE001 - one bad file mustn't stop the rest
            errors.append(f"{item['Name']}: {e}")
            log("organize:", item["Name"], e)
    rclone("rmdirs", inbox, "--leave-root", timeout=600, ok_codes=(0, 3))
    result = {"lastRun": iso(), "ok": not errors, "sorted": sorted_count, "converted": converted}
    if errors:
        result["message"] = "; ".join(errors[:3])
    update_status("inbox", result)
    if sorted_count or converted:
        log(f"organize: sorted {sorted_count}, turned {converted} WhatsApp export(s) into pages")
    return result


def convert_whatsapp(cfg, src, item, chat):
    if item.get("Size", 0) > cfg["maxConvertMB"] * 1024 * 1024:
        raise RuntimeError(f"bigger than maxConvertMB ({cfg['maxConvertMB']} MB); left in the inbox")
    day = (parse_iso(item.get("ModTime", "")) or utcnow()).strftime("%Y-%m-%d")
    base = f"{LIBRARY}:Keep/WhatsApp/{safe_name(chat)}"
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


def task_mirror(cfg):
    """Library → mirror. Deletions go to the mirror's .trash/<date>/ first."""
    if not cfg["mirror"]:
        result = {"lastRun": iso(), "ok": False, "message": 'no "mirror" accounts in files.json: the library has no second copy'}
        update_status("mirror", result)
        return result
    started = time.monotonic()
    today = datetime.now().strftime("%Y-%m-%d")
    args = [
        "sync", f"{LIBRARY}:", f"{MIRROR}:",
        "--backup-dir", f"{MIRROR}:.trash/{today}",
        "--exclude", "/.trash/**", "--exclude", "/.health/**",
        "--max-delete", str(cfg["maxDelete"]),
        "--transfers", "4", "--checkers", "8",
        "--use-json-log", "-v", "--stats", "0",
    ]
    result = {"lastRun": iso(), "ok": False}
    try:
        p = rclone(*args, timeout=None)
        copied = deleted = 0
        for line in p.stderr.decode(errors="replace").splitlines():
            try:
                msg = json.loads(line).get("msg", "")
            except ValueError:
                continue
            copied += msg.startswith("Copied")
            deleted += msg == "Moved into backup dir"
        result.update(ok=True, copied=copied, deleted=deleted, seconds=int(time.monotonic() - started))
        prune_trash(cfg)
        # The phone deletes only what was verified before this moment.
        rcat(f"{LIBRARY}:.status/server.json", json.dumps({"mirrorAt": int(time.time()), "at": iso()}).encode())
        log(f"mirror: done in {result['seconds']}s, {copied} copied, {deleted} moved to the mirror's trash")
    except (RcloneError, subprocess.TimeoutExpired) as e:
        result["message"] = str(e)
        if "max-delete threshold" in getattr(e, "stderr", ""):
            result["message"] = (f"stopped: more than {cfg['maxDelete']} files would leave the mirror. If you meant to "
                                 "delete them from the library, raise maxDelete in files.json or run the mirror by hand")
        log("mirror: failed:", result["message"])
        notify(f"Dragonfly Files: the nightly mirror failed: {result['message']}")
    previous = (read_status().get("mirror") or {})
    result["lastOk"] = result["lastRun"] if result["ok"] else previous.get("lastOk")
    update_status("mirror", result)
    if result["ok"]:
        index_browser()
    return result


def prune_trash(cfg):
    cutoff = (datetime.now() - timedelta(days=cfg["trashDays"])).strftime("%Y-%m-%d")
    for d in lsjson(f"{MIRROR}:.trash", "--dirs-only"):
        if re.match(r"^\d{4}-\d{2}-\d{2}$", d["Name"]) and d["Name"] < cutoff:
            rclone("purge", f"{MIRROR}:.trash/{d['Name']}", timeout=3600)
            log("mirror: emptied trash from", d["Name"])


def task_health(cfg):
    """Sign in to every account, read its quota, write a file and read it back."""
    try:
        types = remote_types()
    except RcloneError as e:
        types = {}
        log("health: can't list remotes:", e)
    accounts = []
    groups = [("library", r) for r in cfg["library"]] + [("mirror", r) for r in cfg["mirror"]] + [("browse", r) for r in cfg["browse"]]
    for group, name in groups:
        acct = {"name": name, "group": group, "type": types.get(name, ""), "checkedAt": iso(), "ok": False}
        try:
            acct.update(about(name))
        except (RcloneError, ValueError, subprocess.TimeoutExpired) as e:
            acct["quotaError"] = str(e)
        try:
            path = f"{name}:{cfg['root']}/.health/canary.txt"
            token = f"dragonfly {iso()} {secrets.token_hex(8)}\n".encode()
            rcat(path, token)
            if cat(path) != token:
                raise RcloneError("the file read back differs from the one written")
            acct["ok"] = True
        except (RcloneError, subprocess.TimeoutExpired) as e:
            acct["error"] = str(e)
        accounts.append(acct)
        log(f"health: {name}: {'ok' if acct['ok'] else acct.get('error')}")
    result = {"lastRun": iso(), "accounts": accounts, "ok": all(a["ok"] for a in accounts)}
    if cfg["mirror"]:
        result.update(mirror_check())
        result["ok"] = result["ok"] and result.get("mirrorMissing", 1) == 0 and result.get("mirrorDiffer", 1) == 0
    update_status("health", result)
    lines = ["Dragonfly Files: monthly check"]
    for a in accounts:
        lines.append(f"{'✅' if a['ok'] else '❌'} {a['name']} ({a['group']}){'' if a['ok'] else ': ' + a.get('error', '')}")
    if "mirrorMissing" in result:
        lines.append(f"Mirror: {result['mirrorMissing']} missing, {result['mirrorDiffer']} different")
    elif result.get("mirrorError"):
        lines.append(f"Mirror check failed: {result['mirrorError']}")
    links = sorted({SIGN_IN[a["type"]] for a in accounts if a["type"] in SIGN_IN})
    if links:
        lines += ["", "Some providers only count a web or app sign-in as activity. Sign in to each once this month:", *links]
    notify("\n".join(lines))
    return result


def mirror_check():
    with tempfile.TemporaryDirectory() as tmp:
        missing, differ = os.path.join(tmp, "missing"), os.path.join(tmp, "differ")
        try:
            rclone(
                "check", f"{LIBRARY}:", f"{MIRROR}:", "--one-way", "--size-only",
                "--exclude", "/.trash/**", "--exclude", "/.health/**", "--exclude", "/.status/**",
                "--missing-on-dst", missing, "--differ", differ, timeout=None, ok_codes=(0, 1),
            )
        except (RcloneError, subprocess.TimeoutExpired) as e:
            return {"mirrorError": str(e)}

        def count(path):
            try:
                with open(path, encoding="utf-8") as f:
                    return sum(1 for line in f if line.strip())
            except OSError:
                return 0

        return {"mirrorMissing": count(missing), "mirrorDiffer": count(differ)}


def task_phone():
    """The phone writes .status/phone.json into the library after each run."""
    try:
        data = json.loads(cat(f"{LIBRARY}:.status/phone.json"))
    except (RcloneError, ValueError, subprocess.TimeoutExpired):
        data = None
    update_status("phone", data if isinstance(data, dict) else {"seen": False})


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
    elif mine.get("driver") == "WebDav" and "Dragonfly" in (mine.get("remark") or "") and mine.get("addition") != addition:
        mine["addition"] = addition
        ol_call("POST", "/api/admin/storage/update", mine, token=token)
        log("browser: updated the cloud accounts' address")
    # Search by file name from a small local index; the accounts' own copies of
    # the library are left out, so each photo is found once (under Library).
    wanted = {
        "search_index": "database_non_full_text",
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
    if not read_state().get("indexedAt"):
        index_browser(token)
    update_status("browser", {"ok": True, "checkedAt": iso()})


def index_browser(token=None):
    try:
        token = token or ol_login()
        ol_call("POST", "/api/admin/index/build", {}, token=token)
        update_state(indexedAt=iso())
        log("browser: rebuilding the search index")
    except Exception as e:  # noqa: BLE001 - search is a nicety; the files are fine
        log("browser: couldn't rebuild the search index:", e)


# ── Telegram inbox ─────────────────────────────────────────────────


def telegram_loop(cfg_ref):
    """Anything you send the bot from TELEGRAM_CHAT_ID lands in Keep."""
    if not (tg_token() and tg_chat()):
        update_status("telegram", {"enabled": False})
        return
    update_status("telegram", {**(read_status().get("telegram") or {}), "enabled": True})
    offset = read_state().get("telegramOffset", 0)
    backoff = 5
    while True:
        try:
            updates = tg_api("getUpdates", {"offset": offset, "timeout": 50, "allowed_updates": '["message","channel_post"]'}, timeout=70)
            backoff = 5
        except Exception as e:  # noqa: BLE001
            log("telegram: getUpdates failed:", e)
            time.sleep(backoff)
            backoff = min(backoff * 2, 300)
            continue
        for update in updates:
            offset = update["update_id"] + 1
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
                    tg_api("sendMessage", {"chat_id": tg_chat(), "text": reply, "reply_to_message_id": msg.get("message_id", 0), "disable_web_page_preview": "true"})
                except Exception as e:  # noqa: BLE001
                    log("telegram: couldn't reply:", e)
        if updates:
            update_state(telegramOffset=offset)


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
        return ("Send or forward anything here and Dragonfly keeps it in Keep: photos, videos, files, "
                "voice notes, links and notes. WhatsApp: Export chat, share the zip here (up to 20 MB). "
                "/status shows the backup status.")
    if text == "/status":
        return status_text()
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
        dest = f"{LIBRARY}:Keep/_Inbox/{month}/{name}"
        if exists(dest):
            stem, ext = os.path.splitext(name)
            dest = f"{LIBRARY}:Keep/_Inbox/{month}/{stem}_{secrets.token_hex(3)}{ext}"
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
        dest = f"{LIBRARY}:Keep/{folder}/{month}/{stamp} {safe_name(title)}.md"
        rcat(dest, body.encode())
        saved.append(dest.split(":", 1)[1])
    if not saved:
        return "Nothing to keep in that message (stickers, polls and locations aren't saved)."
    status = read_status().get("telegram") or {}
    update_status("telegram", {"enabled": True, "lastSaved": iso(), "saved": int(status.get("saved", 0)) + len(saved)})
    return "Kept: " + ", ".join(saved)


def forwarded_from(msg):
    origin = msg.get("forward_origin") or {}
    for key in ("sender_user", "chat"):
        who = origin.get(key) or {}
        name = " ".join(x for x in (who.get("first_name"), who.get("last_name")) if x) or who.get("title")
        if name:
            return name
    return origin.get("sender_user_name") or (msg.get("forward_from") or {}).get("first_name")


def status_text():
    s = read_status()
    phone, mirror, health = s.get("phone") or {}, s.get("mirror") or {}, s.get("health") or {}
    lines = ["Dragonfly Files"]
    lines.append(f"Phone: last backup {phone.get('updatedAt', 'never')}" + (f", {phone.get('waitingToDelete', 0)} waiting to be removed" if phone.get("updatedAt") else ""))
    lines.append(f"Mirror: {'ok' if mirror.get('ok') else 'failed' if mirror.get('lastRun') else 'not run yet'} {mirror.get('lastRun', '')}")
    lines.append(f"Accounts: {'all ok' if health.get('ok') else 'see Dragonfly'} (checked {health.get('lastRun', 'never')})")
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


def webdav_server():
    """rclone serves every account as one WebDAV tree, for the file browser only."""
    password = os.environ.get("FILES_WEBDAV_PASSWORD", "")
    if not password:
        log("webdav: FILES_WEBDAV_PASSWORD is not set; the file browser can't reach the accounts")
        return
    cache = os.environ.get("FILES_CACHE_SIZE", "2G")
    while True:
        log("webdav: serving every account to the file browser")
        p = subprocess.Popen(
            ["rclone", "--config", RCLONE_CONF, "serve", "webdav", f"{BROWSE}:", "--addr", WEBDAV_ADDR,
             "--user", WEBDAV_USER, "--pass", password, "--dir-cache-time", "2m",
             "--vfs-cache-mode", "writes", "--vfs-cache-max-size", cache, "--vfs-cache-max-age", "6h",
             "--log-level", "NOTICE"],
            env=_ENV,
        )
        p.wait()
        log(f"webdav: rclone exited ({p.returncode}); restarting in 10s")
        time.sleep(10)


def run_task(name, fn, *args):
    try:
        with task_lock(name):
            result = fn(*args)
        update_state(**{f"{name}At": iso()})
        return result
    except Exception as e:  # noqa: BLE001 - the service keeps going
        log(f"{name}: failed:", e)
        return None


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
    cfg = cfg_ref[0]
    _ENV.update(remote_env(cfg))
    update_status("config", {"ok": True, "library": cfg["library"], "mirror": cfg["mirror"], "browse": cfg["browse"],
                             "root": cfg["root"], "mirrorHour": cfg["mirrorHour"], "healthDays": cfg["healthDays"]})
    threading.Thread(target=webdav_server, daemon=True).start()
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
        if due_every(state.get("phoneAt"), 900):
            run_task("phone", task_phone)
        if due_every(state.get("organizeAt"), cfg["organizeMinutes"] * 60):
            run_task("organize", task_organize, cfg)
        if due_daily(state.get("mirrorAt"), cfg["mirrorHour"]):
            run_task("mirror", task_mirror, cfg)
        if due_every(state.get("healthAt"), cfg["healthDays"] * 86400):
            run_task("health", task_health, cfg)
        time.sleep(60)


def one_shot(name):
    cfg = load_config(remote_types())
    _ENV.update(remote_env(cfg))
    fn = {"mirror": task_mirror, "health": task_health, "organize": task_organize}[name]
    with task_lock(name):
        result = fn(cfg)
    update_state(**{f"{name}At": iso()})
    print(json.dumps(result, indent=2))
    return 0 if result.get("ok", True) else 1


def main(argv):
    cmd = argv[1] if len(argv) > 1 else "run"
    if cmd == "run":
        serve()
    elif cmd in ("mirror", "health", "organize"):
        return one_shot(cmd)
    elif cmd == "status":
        print(json.dumps(read_status(), indent=2))
    elif cmd == "phone-config":
        print(phone_config(load_config(remote_types())))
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
    else:
        print(__doc__)
        return 2
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv))
