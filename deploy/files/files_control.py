"""What you can ask of Dragonfly Files, and what it tells you.

The Files page (through Dragonfly's gateway), the Telegram bot and the command
line all use the functions here. The page reaches them over a small HTTP API on
the internal "files" network, with FILES_CONTROL_TOKEN; without the token there
is no API. Answering it never contacts a provider, except for the trash list,
which you ask for with a button.
"""

import hmac
import json
import os
import re
import threading
import time
from datetime import datetime, timedelta
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

import dragonfly_files as df
import sync_engine as engine

ADDR = os.environ.get("FILES_CONTROL_ADDR", ":8081")
MAX_BODY = 256 * 1024


class Refusal(Exception):
    """It can't be done now; the message says why."""


# ── what you can ask ───────────────────────────────────────────────


def running():
    return engine.read_run().get("state") == "running"


def _ready():
    """Why nothing may start now, if so."""
    state = df.read_state()
    if state.get("stopped"):
        raise Refusal(f"Everything is paused to protect your accounts: {state['stopped']}. Deal with the reason, then choose Carry on")
    if state.get("mirrorPaused"):
        raise Refusal(f"Paused to protect your accounts: {state['mirrorPaused']}. Deal with the reason, then choose Carry on")
    if running():
        raise Refusal("A sync is running already")
    return state


def sync(by="you"):
    if _ready().get("hold"):
        raise Refusal("Syncing is paused. Resume it first")
    df.update_state(syncWanted={"by": by, "why": "you pressed Sync now", "at": time.time()})
    df.wake()
    return "Sync starting"


def check(by="you"):
    _ready()
    df.update_state(checkWanted={"by": by, "at": time.time()})
    df.wake()
    return "Checking what the next sync would do; nothing is changed"


def stop(by="you"):
    state = df.read_state()
    if not running():
        if state.get("syncWanted"):
            df.update_state(syncWanted=None)
            return "The sync that was about to start is cancelled"
        raise Refusal("No sync is running")
    engine.ask("stop")
    return "Stopping now. Finished files stay; the schedule goes on"


def parse_until(text, cfg, now=None):
    """When a pause ends: None (until you resume) or a time."""
    now = now or datetime.now()
    text = (text or "").strip().lower()
    if text in ("", "resume"):
        return None
    if text == "tonight":  # so tonight's sync runs
        return engine.nightly(cfg, now).timestamp()
    if text == "tomorrow":
        return (now + timedelta(days=1)).replace(hour=8, minute=0, second=0, microsecond=0).timestamp()
    m = re.fullmatch(r"(\d{1,3})\s*(m|h|d)", text)
    if not m or not int(m.group(1)):
        raise Refusal("Pause for how long? For example 30m, 1h, tonight, tomorrow, or nothing for until you resume")
    return (now + timedelta(minutes=int(m.group(1)) * {"m": 1, "h": 60, "d": 1440}[m.group(2)])).timestamp()


def pause(text="", by="you", cfg=None):
    until = parse_until(text, cfg or df.config())
    was = running()
    df.update_state(hold={"since": time.time(), "until": until, "by": by, "reminded": None})
    if was:
        engine.ask("pause")
    df.server_file(now=False, hold=True, holdUntil=int(until or 0))
    end = f"until {datetime.fromtimestamp(until).strftime('%a %H:%M')}" if until else "until you resume"
    df.activity("pause", f"Paused {end}", by=by, action="pause")
    df.wake()
    return f"Paused {end}." + (" The files in progress finish first." if was else "") + " Nothing is synced, sorted or taken from the phone meanwhile; the file manager keeps working"


def resume(by="you"):
    """End your own pause. One made to protect an account is not touched: see carry_on."""
    state = df.read_state()
    if not state.get("hold"):
        raise Refusal("It isn't paused")
    changes = {"hold": None}
    if engine.asked() == "pause" and running():  # it hadn't stopped yet: let it go on
        engine.forget_request()
    elif state.get("interrupted"):
        changes.update(interrupted=False, syncWanted={"by": by, "why": "carrying on after the pause", "at": time.time()})
    df.update_state(**changes)
    df.server_file(now=False, hold=False, holdUntil=0)
    df.activity("pause", "Resumed" if by != "schedule" else "The pause ended", by=by, action="resume")
    df.wake()
    left = protected(df.read_state())
    return "Resumed" + (". Still paused to protect your accounts: " + "; ".join(left) if left else "")


def protected(state):
    """What was paused because a provider refused, or something looked wrong."""
    out = [v for k, v in state.items() if v and (k == "stopped" or k.endswith("Paused"))]
    return out + [f"{n}: {a.get('error', '')}" for n, a in (state.get("accounts") or {}).items() if a.get("state") == "paused"]


def carry_on(name=None):
    """You dealt with why a provider refused."""
    text = df.resume(name)
    df.wake()
    return text


def decide(sig, choice, by="you"):
    """Your answer about files that would leave the mirror: remove or keep."""
    if choice not in ("remove", "keep"):
        raise Refusal("Choose remove or keep")
    need = next((n for n in engine.read_plan().get("needs") or [] if n["sig"] == sig), None)
    if not need:
        raise Refusal("That question is no longer open: the files have changed since. Check again to see what would happen now")
    df.update_state(decisions={**(df.read_state().get("decisions") or {}), sig: choice})
    text = f"{need['count']} file(s): " + ("moved to the mirror's trash" if choice == "remove" else "kept, and brought into the library")
    df.activity("you", f"You chose for {text}", by=by)
    try:
        return f"{text} by the sync that starts now" if sync(by) else ""
    except Refusal as e:
        return f"{text} at the next sync. ({e})"


def restore(files, by="you"):
    _ready()
    ok = [{"account": str(f["account"]), "path": str(f["path"]), "size": int(f.get("size") or 0)} for f in files or []
          if isinstance(f, dict) and f.get("account") in df.config()["mirror"] and re.match(r"^\d{4}-\d{2}-\d{2}/.", str(f.get("path", "")))
          and ".." not in str(f["path"]).split("/")]
    if not ok:
        raise Refusal("Choose at least one file to restore")
    df.update_state(restoreWanted={"by": by, "files": ok[:500]})
    df.wake()
    return f"Restoring {len(ok[:500])} file(s) to where they were in the library"


def rebuild_search():
    df.update_state(searchWanted=True, searchFails=0, searchRetryAt=None)
    df.wake()
    return "Rebuilding the search index"


FILE_ACTIONS = {"upload": "uploaded", "mkdir": "made the folder", "rename": "renamed", "move": "moved", "copy": "copied", "remove": "deleted"}


def file_event(event, by="you"):
    """The gateway saw you change something in the file manager."""
    action = event.get("action")
    if action not in FILE_ACTIONS:
        raise Refusal("unknown action")
    src, dst = str(event.get("from") or "")[:1000], str(event.get("to") or "")[:1000]
    names = [str(n)[:300] for n in event.get("names") or []][:100]
    count = max(len(names), int(event.get("count") or 0))
    what = names[0] if count == 1 and names else f"{count} items"
    text = f"You {FILE_ACTIONS[action]} {what}"
    if action == "rename":
        text += f" to {event.get('newName') or 'new names'}"[:300]
    text += {"move": f" from {src} to {dst}", "copy": f" from {src} to {dst}", "upload": f" to {dst}", "mkdir": f" in {dst}"}.get(action, f" in {src}")
    df.activity("you", text, by=by, names=names, action=action, count=count, newName=str(event.get("newName") or "")[:300], **{"from": src, "to": dst})
    cfg = df.config()
    shared = ["/Library/"] + [f"/{n}/{cfg['root']}/" for n in cfg["library"] + cfg["mirror"]]
    folders = {p for p in (src, dst) if p}
    if action != "mkdir" and any((p.rstrip("/") + "/").startswith(s) for p in folders for s in shared):
        df.changed("changes in the file manager")
    df.search_touched(folders)
    return "ok"


# ── what it tells you ──────────────────────────────────────────────


def needs(state, plan):
    """What waits for you, each with its next step and, where it helps, a button."""
    out = []
    for key in ("stopped", *[k for k in state if k.endswith("Paused")]):
        if state.get(key):
            out.append({"title": "Paused to protect your accounts", "text": state[key], "step": "Deal with the reason first; then carry on.",
                        "actions": [{"label": "Carry on", "do": "carry-on", "body": {}}]})
    for name, a in (state.get("accounts") or {}).items():
        if a.get("state") in ("signin", "paused", "held"):
            title = {"signin": "Sign in again", "paused": "Paused after a refusal", "held": "Not used"}[a["state"]]
            item = {"title": title, "account": name, "type": a.get("type", ""), "text": a.get("error", a["state"]), "step": df.next_step(a) if a["state"] == "paused" else "",
                    "actions": []}
            if a["state"] == "paused" and time.time() >= a.get("notBefore", 0):
                item["actions"] = [{"label": "Try once more", "do": "carry-on", "body": {"account": name}}]
            out.append(item)
    for n in plan.get("needs") or []:
        files = f"{n['count']} file{'s' if n['count'] != 1 else ''} ({df.human(n['bytes'])})"
        gone = n["kind"] == "removals"
        out.append({"title": f"{files} left the library" if gone else f"{files} only in the mirror",
                    "text": f"They would go to the mirror's trash: {n['why']}." if gone else "They were there before Dragonfly kept a record.",
                    "step": "Nothing happens to them until you choose.", "sample": n["sample"][:50], "actions": [
                        {"label": "Keep in the library", "do": "decide", "body": {"sig": n["sig"], "choice": "keep"}},
                        {"label": "Move to trash", "do": "decide", "body": {"sig": n["sig"], "choice": "remove"}, "danger": True}]})
    return out


def stamp(value):
    """A state time (a number or ISO text) as ISO text, or None."""
    if isinstance(value, (int, float)):
        return datetime.fromtimestamp(value).astimezone().replace(microsecond=0).isoformat()
    return value or None


def after(last, seconds):
    t = df.parse_iso(last) if isinstance(last, str) else None
    return stamp(max(time.time(), t.timestamp() + seconds)) if t else None


def schedule(cfg, state, status):
    at, why = (None, "running now") if running() else engine.next_sync(cfg, state)
    held = "waits while paused" if state.get("hold") else ""
    phone = status.get("phone") or {}
    search = state.get("search") or {}
    accounts = [a.get("nextCheck") for a in (state.get("accounts") or {}).values() if a.get("state") in df.CONNECTED and a.get("nextCheck")]
    rule = f"nightly at {cfg['mirrorHour']:02d}:00"
    if cfg["syncAfterMinutes"]:
        rule += f", and {cfg['syncAfterMinutes']} min after changes"
    return [
        {"id": "sync", "name": "Sync", "last": stamp(state.get("mirrorAt")), "next": stamp(at), "why": why, "rule": rule},
        {"id": "inbox", "name": "Sort the Keep inbox", "last": stamp(state.get("organizeAt")), "next": None if held else after(state.get("organizeAt"), cfg["organizeMinutes"] * 60),
         "why": held, "rule": f"every {cfg['organizeMinutes']} minutes"},
        {"id": "phone", "name": "Phone backup", "last": phone.get("updatedAt"), "next": None, "why": held or ("" if phone.get("updatedAt") else "not set up yet"),
         "rule": "hourly while on Wi-Fi"},
        {"id": "space", "name": "Free space", "last": ((status.get("accounts") or {}).get("checkedAt")), "next": stamp(min(accounts)) if accounts else None, "why": "", "rule": "daily, and before a sync"},
        {"id": "health", "name": "Account check", "last": stamp(state.get("healthAt")), "next": None if held else after(state.get("healthAt"), cfg["healthDays"] * 86400), "why": held, "rule": f"every {cfg['healthDays']} days"},
        {"id": "search", "name": "Search index", "last": stamp(search.get("builtAt")), "next": None, "why": "", "rule": "after changes, and weekly"},
    ]


def view(cfg):
    """Everything the Files page shows, from what is already known here."""
    state, status, plan = df.read_state(), df.read_status(), engine.read_plan()
    at, why = engine.next_sync(cfg, state)
    run = engine.read_run()
    hold = state.get("hold")
    changed = state.get("changedAt")
    seen = df.parse_iso(plan.get("at"))
    return {
        "now": df.iso(), "run": run, "running": run.get("state") == "running",
        "starting": bool(state.get("syncWanted") or state.get("checkWanted") or state.get("restoreWanted")) and run.get("state") != "running" and not (hold and not state.get("checkWanted")),
        "hold": {"since": stamp(hold["since"]), "until": stamp(hold.get("until")), "by": hold.get("by")} if hold else None,
        "protected": bool(state.get("stopped") or state.get("mirrorPaused")),
        "next": {"at": stamp(at), "why": why}, "schedule": schedule(cfg, state, status), "needs": needs(state, plan),
        "plan": {k: {"count": v.get("count", 0), "bytes": v.get("bytes", 0), "sample": v.get("sample", [])[:50]} if isinstance(v, dict) else v for k, v in plan.items() if k != "needs"},
        "changedSincePlan": bool(changed and (not seen or changed > seen.timestamp())),
        "status": status, "search": state.get("search") or {"state": "waiting"}, "nightlyHour": cfg["mirrorHour"], "trashDays": cfg["trashDays"], "webdav": df.webdav_up(),
    }


_trash = {"at": 0.0, "files": []}
_trash_lock = threading.Lock()


def trash(cfg):
    """The mirror's trash, asked for with a button and remembered for ten minutes."""
    with _trash_lock:
        last = df.parse_iso((df.read_status().get("mirror") or {}).get("lastRun"))
        if time.time() - _trash["at"] > 600 or (last and last.timestamp() > _trash["at"]) or df.read_state().get("trashChanged", 0) > _trash["at"]:
            accounts, files = df.read_state().get("accounts") or {}, []
            for name in df.in_state(cfg, accounts, "mirror", ("ok", "full")):
                try:
                    out = engine.do("operations/list", fs=f"{name}:", remote=f"{cfg['root']}/.trash", opt={"recurse": True, "filesOnly": True, "noMimeType": True})
                except engine.Gone:
                    continue
                for i in out.get("list") or []:
                    path = i["Path"].split("/.trash/", 1)[-1]
                    m = re.match(r"^(\d{4}-\d{2}-\d{2})/(.+)$", path)
                    if m:
                        left = (datetime.strptime(m.group(1), "%Y-%m-%d") + timedelta(days=cfg["trashDays"] + 1) - datetime.now()).days
                        files.append({"account": name, "path": path, "name": m.group(2), "deleted": m.group(1), "size": max(0, i.get("Size", 0)), "daysLeft": max(0, left)})
            _trash.update(at=time.time(), files=sorted(files, key=lambda f: (f["deleted"], f["name"]), reverse=True))
        return {"files": _trash["files"][:1000], "total": len(_trash["files"])}


# ── the HTTP API, for Dragonfly's gateway only ─────────────────────


class Handler(BaseHTTPRequestHandler):
    timeout = 30
    token = ""

    def log_message(self, *args):
        pass

    def answer(self, code, body):
        data = json.dumps(body).encode()
        self.send_response(code)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(data)))
        self.end_headers()
        self.wfile.write(data)

    def allowed(self):
        given = self.headers.get("Authorization", "").encode("utf-8", "replace")
        if self.token and hmac.compare_digest(given, f"Bearer {self.token}".encode()):
            return True
        self.answer(401, {"ok": False, "message": "no"})
        return False

    def handle_with(self, fn):
        try:
            self.answer(200, fn())
        except Refusal as e:
            self.answer(409, {"ok": False, "message": str(e)})
        except (df.ConfigError, df.RcloneError) as e:
            self.answer(502, {"ok": False, "message": str(e)[:300]})
        except Exception as e:  # noqa: BLE001 - a bad request mustn't stop the service
            df.log("control:", type(e).__name__, e)
            self.answer(500, {"ok": False, "message": "That didn't work; the files-sync log says why"})

    def do_GET(self):
        if not self.allowed():
            return
        path, _, query = self.path.partition("?")
        routes = {
            "/state": lambda: view(df.config()),
            "/activity": lambda: df.read_activity(query),
            "/trash": lambda: trash(df.config()),
        }
        if path not in routes:
            return self.answer(404, {"ok": False, "message": "not found"})
        self.handle_with(routes[path])

    def do_POST(self):
        if not self.allowed():
            return
        try:
            size = int(self.headers.get("Content-Length") or 0)
            body = json.loads(self.rfile.read(size) or b"{}") if 0 <= size <= MAX_BODY else None
        except ValueError:
            body = None
        if not isinstance(body, dict):
            return self.answer(400, {"ok": False, "message": "bad request"})
        routes = {
            "/sync": sync, "/check": check, "/stop": stop, "/resume": resume, "/index": rebuild_search,
            "/pause": lambda: pause(str(body.get("for") or "")),
            "/carry-on": lambda: carry_on(str(body["account"]) if body.get("account") else None),
            "/decide": lambda: decide(str(body.get("sig")), body.get("choice")),
            "/restore": lambda: restore(body.get("files")),
            "/event": lambda: file_event(body),
        }
        if self.path not in routes:
            return self.answer(404, {"ok": False, "message": "not found"})
        self.handle_with(lambda: {"ok": True, "message": routes[self.path]()})


def serve(addr=None):
    """Start the API in the background; None without a token."""
    token = os.environ.get("FILES_CONTROL_TOKEN", "").strip()
    if not token:
        df.log("control: FILES_CONTROL_TOKEN is not set, so the Files page can't show or control syncing; run ./install.sh")
        return None
    host, port = (addr or ADDR).rsplit(":", 1)
    server = ThreadingHTTPServer((host, int(port)), type("Api", (Handler,), {"token": token}))
    server.daemon_threads = True
    threading.Thread(target=server.serve_forever, daemon=True).start()
    return server
