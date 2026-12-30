"""The sync engine: what should move where, and doing it.

It uses the rclone that already serves your accounts to the file manager (see
webdav_server), through rclone's control interface on loopback. That process is
signed in to every account, so a sync signs in to nothing.

The rule: the library is the truth, and new files are welcome from either side.
Each account is listed by itself, never through rclone's pooled view: a pool
hides an account that fails, and its files would look deleted.

The manifest (manifest.json in the state folder) remembers every file that is in
both places. It is how a file deleted from the library is told from one added to
the mirror, and how a moved file is recognised, so it's moved, not copied again.

Progress is written to run.json, and requests to pause or stop come through
request.json, so the service, `docker compose exec` and the page share them.
"""

import base64
import hashlib
import json
import os
import re
import time
import urllib.error
import urllib.request
from collections import deque
from datetime import datetime, timedelta

import dragonfly_files as df

RC_ADDR = os.environ.get("FILES_RC_ADDR", "127.0.0.1:5572")
RC_USER = "dragonfly"
AT_ONCE = 2            # files being copied at the same time
GIVE_UP_AFTER = 3      # failed files in a row: it isn't the files
CLOCK_MARGIN = 600     # the phone's clock and the server's may differ
SPECIAL = (".trash", ".health", ".status")
GONE_RE = re.compile(r"(object|directory|file) not found|no such file or directory", re.I)
# An account refusing, rather than one odd file.
ACCOUNT_RE = re.compile(r"\b(401|403|429)\b|unauthori[sz]ed|forbidden|suspended|locked|blocked", re.I)


class Problem(df.RcloneError):
    """Something for you to know, in our own words; not an answer from a provider."""


class Gone(df.RcloneError):
    """It isn't there any more: you moved or deleted it meanwhile."""


class Offline(df.RcloneError):
    """The signed-in rclone doesn't answer."""


class Halted(Exception):
    """You asked for a pause or a stop."""


# ── the signed-in rclone ───────────────────────────────────────────


def rc_password():
    return os.environ.get("FILES_WEBDAV_PASSWORD", "") or "local"


def problem(message):
    return (Gone if GONE_RE.search(message) else df.RcloneError)(message[:500])


def rc(path, timeout=60, **params):
    req = urllib.request.Request(f"http://{RC_ADDR}/{path}", json.dumps(params).encode(), {
        "Content-Type": "application/json",
        "Authorization": "Basic " + base64.b64encode(f"{RC_USER}:{rc_password()}".encode()).decode(),
    })
    try:
        with urllib.request.urlopen(req, timeout=timeout) as r:
            return json.load(r)
    except urllib.error.HTTPError as e:
        with e:
            try:
                message = str(json.load(e).get("error") or e)
            except ValueError:
                message = str(e)
        raise problem(message)
    except (urllib.error.URLError, OSError) as e:
        raise Offline(f"the connection to your accounts isn't up: {getattr(e, 'reason', e)} (connection refused)")


def up():
    try:
        rc("rc/noop", timeout=3)
        return True
    except df.RcloneError:
        return False


def wait_up(seconds=90):
    deadline = time.monotonic() + seconds
    while not up():
        if time.monotonic() > deadline:
            raise Offline("the connection to your accounts isn't up (connection refused)")
        time.sleep(1)


def finished(jobid):
    """None while it runs, its output when done; raises what it failed with."""
    r = rc("job/status", jobid=jobid)
    if not r.get("finished"):
        return None
    if r.get("success"):
        return r.get("output") or {}
    raise problem(r.get("error") or "rclone gave no reason")


def do(path, timeout=3600, **params):
    """Run something that may take long, without one long request."""
    jobid = rc(path, _async=True, **params)["jobid"]
    deadline, pause = time.monotonic() + timeout, 0.02
    while True:
        out = finished(jobid)
        if out is not None:
            return out
        if time.monotonic() > deadline:
            rc("job/stop", jobid=jobid)
            raise df.RcloneError(f"{path}: timed out")
        time.sleep(pause)
        pause = min(pause * 2, 1)


def about(name):
    data = do("operations/about", timeout=180, fs=f"{name}:")
    return {k: data[k] for k in ("total", "used", "free") if isinstance(data.get(k), (int, float))}


def when(text):
    t = df.parse_iso(text)
    return int(t.timestamp()) if t else None


def listing(name, root):
    """{path: {size, mtime}} of one account's Dragonfly folder."""
    exclude = [f"/{root}/{s}/**" for s in SPECIAL]
    try:
        out = do("operations/list", fs=f"{name}:", remote=root, opt={"recurse": True, "filesOnly": True, "noMimeType": True},
                 _filter={"ExcludeRule": exclude})
    except Gone:
        return {}  # nothing was ever saved there
    files = {}
    for i in out.get("list") or []:
        path = i["Path"][len(root) + 1:]
        if path.split("/", 1)[0] not in SPECIAL:
            files[path] = {"size": i.get("Size", -1), "mtime": when(i.get("ModTime", ""))}
    return files


def stat(name, remote):
    try:
        return do("operations/stat", timeout=300, fs=f"{name}:", remote=remote).get("item")
    except Gone:
        return None


def move_file(name, src, dst):
    do("operations/movefile", srcFs=f"{name}:", srcRemote=src, dstFs=f"{name}:", dstRemote=dst)


def forget_cache():
    """The file manager's rclone remembers folders for a few minutes: show the new state."""
    try:
        rc("vfs/forget")
    except df.RcloneError:
        pass


# ── what is running, and what you asked of it ──────────────────────


def _path(name):
    return os.path.join(df.STATE_DIR, name)


def read_run():
    return df._read_json(_path("run.json"), {})


def ask(want):
    """Ask the sync that is running to pause (after the files in progress) or stop now."""
    df._write_json(_path("request.json"), {"want": want, "at": time.time()})


def asked():
    return df._read_json(_path("request.json"), {}).get("want")


def forget_request():
    try:
        os.unlink(_path("request.json"))
    except OSError:
        pass


class Run:
    """The sync that is running, as the page shows it."""

    def __init__(self, mode, by, why):
        self.doc = {"state": "running", "mode": mode, "step": "starting", "by": by, "why": why, "startedAt": df.iso(),
                    "files": 0, "totalFiles": 0, "bytes": 0, "totalBytes": 0, "speed": 0, "eta": None, "active": [], "recent": []}
        self.saved = 0.0
        self.files = []  # everything it did, for the activity list
        self.work = None
        self.refused = []  # the accounts of the file that was refused
        self.save(True)

    def save(self, now=False):
        if now or time.monotonic() - self.saved >= 1:
            self.saved = time.monotonic()
            df._write_json(_path("run.json"), {**self.doc, "updatedAt": df.iso()})

    def step(self, name, detail=""):
        if asked() in ("pause", "stop"):
            raise Halted(asked())
        self.doc.update(step=name, detail=detail)
        self.save(True)

    def did(self, what, path, src="", dst="", size=0, **more):
        entry = {"do": what, "path": path, "from": src, "to": dst, "size": size, "at": df.iso(), **more}
        self.files.append(entry)
        self.doc["recent"] = (self.doc["recent"] + [entry])[-12:]
        if "error" not in more:
            self.doc["files"] += 1
        self.save()

    def end(self, state):
        self.doc.update(state=state, active=[], speed=0, eta=None, endedAt=df.iso())
        self.save(True)


# ── the manifest ───────────────────────────────────────────────────


def read_manifest():
    """{"files": {path: {size, mtime, from, to, mt}}, "unknown": [...]}, or None before the first sync."""
    doc = df._read_json(_path("manifest.json"), None)
    return doc if isinstance(doc, dict) and isinstance(doc.get("files"), dict) else None


def write_manifest(doc):
    tmp = _path(".manifest.tmp")
    with open(os.open(tmp, os.O_WRONLY | os.O_CREAT | os.O_TRUNC, 0o600), "w", encoding="utf-8") as f:
        json.dump({**doc, "at": df.iso()}, f, separators=(",", ":"))
    os.replace(tmp, _path("manifest.json"))


# ── what should happen ─────────────────────────────────────────────


def survey(cfg, accounts, run=None):
    """List every connected account. One that can't be listed is set aside and left out:
    none of its files count as deleted."""
    sides = {}
    todo = [(g, n) for g in ("library", "mirror") for n in df.in_state(cfg, accounts, g, ("ok", "full"))]
    for i, (group, name) in enumerate(todo):
        if run:
            run.step("checking", f"{name} ({i + 1} of {len(todo)})")
        try:
            sides[name] = listing(name, cfg["root"])
        except Offline:
            raise
        except df.RcloneError as e:
            df.log(f"sync: couldn't list {name}: {e}")
            df.set_aside(cfg, name, str(e))
    return sides


def signature(paths):
    return hashlib.sha256("\n".join(sorted(paths)).encode()).hexdigest()[:16]


def differs(a, b):
    """Two times of a file, a moment apart at least; an unknown one differs from nothing."""
    return bool(a and b and abs(a - b) > 2)


def pair_moves(gone, new):
    """Match files that left the library with ones that appeared: [(old path, new path)].
    Only the same size and time count, and only when there is no doubt."""
    pairs = []

    def match(key, need_leaf):
        olds, news = {}, {}
        for p, f in gone.items():
            olds.setdefault(key(p, f), []).append(p)
        for p, f in new.items():
            news.setdefault(key(p, f), []).append(p)
        for k, a in olds.items():
            b = news.get(k)
            if b and (len(a) == len(b) == 1) and (not need_leaf or os.path.basename(a[0]) == os.path.basename(b[0])):
                pairs.append((a[0], b[0]))
                del gone[a[0]], new[b[0]]

    gone = {p: f for p, f in gone.items() if f["size"] > 0 and f["mtime"]}
    new = {p: f for p, f in new.items() if f["size"] > 0 and f["mtime"]}
    match(lambda p, f: (f["from"], f["size"], f["mtime"], os.path.basename(p)), True)
    match(lambda p, f: (f["from"], f["size"], f["mtime"]), False)          # renamed
    match(lambda p, f: (f["size"], f["mtime"], os.path.basename(p)), True)  # to another library account
    return pairs


def make_plan(cfg, accounts, sides, manifest, decisions=None, skip=None):
    """Compare both sides. Nothing is changed here."""
    decisions, skip = decisions or {}, skip or {}
    known = (manifest or {}).get("files", {})
    unknown_before = set((manifest or {}).get("unknown", []))
    lib, mir = {}, {}
    for group, side in (("library", lib), ("mirror", mir)):
        for name in cfg[group]:
            for path, f in sides.get(name, {}).items():
                side.setdefault(path, {**f, "account": name})
    # Accounts that aren't here now but hold (or held) files: those can't be judged.
    away = [n for g in ("library", "mirror") for n in cfg[g] if n not in sides and
            (accounts.get(n, {}).get("everOk") or any(m.get("from") == n or m.get("to") == n for m in known.values()))]
    plan = {"moves": [], "copies": [], "adopt": [], "trash": [], "nofit": [], "bad": [], "away": away, "unseen": 0,
            "inBoth": 0, "libraryFiles": len(lib), "mirrorFiles": len(mir)}
    keep = {}  # the manifest as it stands before anything is done
    new, gone, unknown = {}, {}, []
    for path, f in lib.items():
        copy, m, again = mir.get(path), known.get(path), False
        if copy is None:
            if m and m.get("to") in away:
                keep[path] = m  # its copy is in an account that isn't here now
                plan["unseen"] += 1
            else:
                new[path] = {**f, "from": f["account"]}
            continue
        if copy["size"] < 0:
            # A Google document: it has no size, and the one in Drive is the original (the library
            # holds an export of it). It's never replaced because its size "differs"; edited there,
            # it's brought in again. Only a library file you changed yourself takes its place.
            yours = m and (differs(m.get("mtime"), f["mtime"]) or m["size"] > 0 and f["size"] != m["size"])
            if yours:
                plan["copies"].append({"path": path, "from": f["account"], "size": max(0, f["size"]), "mtime": f["mtime"], "old": copy["account"]})
                continue
            if m and differs(m.get("mt"), copy["mtime"]) and accounts.get(f["account"], {}).get("state") == "ok":
                plan["adopt"].append({"path": path, "from": copy["account"], "size": 0, "mt": copy["mtime"], "over": f["account"]})
            keep[path] = {"size": f["size"], "mtime": f["mtime"], "from": f["account"], "to": copy["account"], "mt": m.get("mt") if m else copy["mtime"]}
            plan["inBoth"] += 1
            continue
        changed = f["size"] >= 0 and f["size"] != copy["size"]
        if m and not changed:
            changed = differs(m.get("mtime"), f["mtime"])
            # An edited copy is replaced; once, in case it's the provider that changes the time.
            again = not changed and differs(m.get("mt"), copy["mtime"]) and not m.get("again")
        if changed or again:
            plan["copies"].append({"path": path, "from": f["account"], "size": max(0, f["size"]), "mtime": f["mtime"], "old": copy["account"], "again": again})
        else:
            keep[path] = {"size": f["size"], "mtime": f["mtime"], "from": f["account"], "to": copy["account"], "mt": copy["mtime"], **({"again": True} if m and m.get("again") else {})}
            plan["inBoth"] += 1
    for path, copy in mir.items():
        if path in lib:
            continue
        m = known.get(path)
        if m and m.get("from") in away:
            keep[path] = m
            plan["unseen"] += 1
        elif m:
            gone[path] = {**copy, "mtime": m.get("mtime"), "from": m.get("from"), "size": m["size"] if copy["size"] in (m["size"], -1) else -1}
        elif manifest is None or path in unknown_before:
            unknown.append(path)
        else:
            plan["adopt"].append({"path": path, "from": copy["account"], "size": max(0, copy["size"]), "mt": copy["mtime"]})
    for path, m in known.items():  # neither side shows it, but an account is away
        if path not in lib and path not in mir and (m.get("from") in away or m.get("to") in away):
            keep[path] = m
    for old, to in pair_moves(gone, new):
        plan["moves"].append({"path": old, "newPath": to, "account": gone[old]["account"], "size": gone[old]["size"], "mtime": new[to]["mtime"], "from": new[to]["from"], "mt": mir[old]["mtime"]})
        del gone[old], new[to]
    for path, f in new.items():
        s = skip.get(path)
        if s and s[:2] == [max(0, f["size"]), f["mtime"]]:
            plan["bad"].append({"path": path, "from": f["from"], "size": max(0, f["size"]), "error": s[2]})
        else:
            plan["copies"].append({"path": path, "from": f["from"], "size": max(0, f["size"]), "mtime": f["mtime"], "old": None})
    trash = [{"path": p, "account": mir[p]["account"], "size": max(0, mir[p]["size"])} for p in gone]
    needs = []
    # Many removals, or an account that suddenly shows nothing: ask first.
    emptied = [n for n in cfg["library"] if n in sides and not sides[n] and sum(m.get("from") == n for m in known.values()) >= 20]
    if trash and (len(trash) > cfg["maxDelete"] or emptied):
        choice = _choice(needs, decisions, "removals", trash,
                         f"{', '.join(emptied)} shows none of its files any more" if emptied else f"more than {cfg['maxDelete']} at once")
        if choice != "remove":
            if choice == "keep":
                plan["adopt"] += [{"path": t["path"], "from": t["account"], "size": t["size"], "mt": mir[t["path"]]["mtime"]} for t in trash]
            else:
                keep.update({t["path"]: known[t["path"]] for t in trash})
            trash = []
    left = []
    if unknown:
        items = [{"path": p, "account": mir[p]["account"], "size": max(0, mir[p]["size"])} for p in unknown]
        choice = _choice(needs, decisions, "unknown", items, "they are only in the mirror, and it isn't known why")
        if choice == "remove":
            trash += items
        elif choice == "keep":
            plan["adopt"] += [{"path": t["path"], "from": t["account"], "size": t["size"], "mt": mir[t["path"]]["mtime"]} for t in items]
        else:
            left = unknown
    plan["trash"] = trash
    plan["needs"] = needs
    # Where each file goes: the account with the most room.
    plan["copyBytes"] = sum(c["size"] for c in plan["copies"])
    plan["mirrorRoom"], plan["libraryRoom"] = df.room(cfg, accounts, "mirror"), df.room(cfg, accounts, "library")
    for key, group in (("copies", "mirror"), ("adopt", "library")):
        plan[key].sort(key=lambda c: c["path"])
        free = free_space(cfg, accounts, group, sides)
        fits = []
        for c in plan[key]:
            c["to"] = c.get("over") or pick(free, c["size"], c.get("old"))
            if c["to"]:
                fits.append(c)
            else:
                plan["nofit"].append({**c, "group": group})
        plan[key] = fits
    return plan, {"files": keep, "unknown": left}


def _choice(needs, decisions, kind, items, why):
    sig = signature(i["path"] for i in items)
    choice = decisions.get(sig)
    if not choice:
        needs.append({"kind": kind, "sig": sig, "count": len(items), "bytes": sum(i["size"] for i in items), "why": why,
                      "sample": [i["path"] for i in items[:200]]})
    return choice


def free_space(cfg, accounts, group, sides=None):
    reserve = cfg["keepFreeMB"] * 1024 * 1024
    names = [n for n in df.in_state(cfg, accounts, group, ("ok",)) if sides is None or n in sides]
    return {n: (accounts[n]["free"] - reserve if "free" in accounts[n] else float("inf")) for n in names}


def pick(free, size, prefer=None):
    name = prefer if prefer in free and size <= free[prefer] else max(free, key=free.get, default=None)
    if name is None or size > free[name]:
        return None
    free[name] -= size
    return name


# ── doing it ───────────────────────────────────────────────────────


class Work:
    def __init__(self, cfg, run, manifest, free):
        self.cfg, self.run, self.manifest, self.free = cfg, run, manifest, free
        self.root = cfg["root"]
        self.count = {"copied": 0, "moved": 0, "adopted": 0, "deleted": 0, "skipped": 0, "failed": 0}
        self.nofit, self.bad = [], {}
        self.row = 0  # failures in a row
        self.saved = time.monotonic()

    def remember(self, path, entry, now=False):
        if path:
            self.manifest["files"][path] = entry
        if now or time.monotonic() - self.saved > 20:
            self.saved = time.monotonic()
            write_manifest(self.manifest)

    def failed(self, what, path, e, src="", dst="", size=0, meta=None):
        """One file failed: skip it, or end the sync when it isn't about the file."""
        if isinstance(e, Gone):
            self.count["skipped"] += 1
            self.run.did(what, path, src, dst, size, error="moved or deleted meanwhile; looked at again next time")
            return
        if isinstance(e, Offline):
            raise e
        state, why = df.explain("", str(e))
        self.count["failed"] += 1
        self.run.did(what, path, src, dst, size, error=why)
        if state == "full" and what in ("copy", "adopt"):
            self.free.pop(dst, None)  # no more there in this sync
            return
        if state != "down":
            if meta and state == "paused" and not ACCOUNT_RE.search(str(e)) and not df.LIMIT_RE.search(str(e)):
                self.bad[path] = [meta["size"], meta.get("mtime"), why[:200]]
            # A refusal, or an answer we don't know: never press on.
            self.run.refused = [n for n in {src, dst} if n]
            raise df.RcloneError(f"{path} ({src or dst}{' → ' + dst if src and dst else ''}): {e}")
        self.row += 1
        if self.row >= GIVE_UP_AFTER:
            raise e

    def to_trash(self, account, path):
        base = f"{self.root}/.trash/{datetime.now().strftime('%Y-%m-%d')}/{path}"
        dst = base
        if stat(account, dst):
            stem, ext = os.path.splitext(base)
            dst = f"{stem} ({datetime.now().strftime('%H%M%S')}){ext}"
        move_file(account, f"{self.root}/{path}", dst)

    def moves(self, items):
        for m in items:
            self.run.step("moving", m["newPath"])
            try:
                move_file(m["account"], f"{self.root}/{m['path']}", f"{self.root}/{m['newPath']}")
            except df.RcloneError as e:
                self.failed("move", m["newPath"], e, m["account"])
                self.remember(m["path"], {"size": m["size"], "mtime": m["mtime"], "from": m["from"], "to": m["account"]})
                continue
            self.row = 0
            self.count["moved"] += 1
            self.run.did("move", m["newPath"], m["account"], m["account"], m["size"], old=m["path"])
            self.remember(m["newPath"], {"size": m["size"], "mtime": m["mtime"], "from": m["from"], "to": m["account"]})

    def trash(self, items):
        for t in items:
            self.run.step("removing", t["path"])
            try:
                self.to_trash(t["account"], t["path"])
            except df.RcloneError as e:
                self.failed("trash", t["path"], e, t["account"])
                continue
            self.row = 0
            self.count["deleted"] += 1
            self.run.did("trash", t["path"], t["account"], t["account"], t["size"])

    def copies(self, items):
        """AT_ONCE files at a time, each its own job, so a pause can wait for just these."""
        queue, active, done = deque(items), {}, []
        doc = self.run.doc
        self.run.step("copying")
        finished_bytes = doc["bytes"]
        number = 0
        try:
            while queue or active:
                want = asked()
                if want == "stop" or (want == "pause" and not active):
                    raise Halted(want)
                doc["pausing"] = want == "pause"
                while queue and len(active) < AT_ONCE and not want:
                    c = queue.popleft()
                    if c["to"] not in self.free:  # it filled up meanwhile
                        c["to"] = pick(self.free, c["size"])
                        if not c["to"]:
                            self.nofit.append(c)
                            continue
                    number += 1
                    remote = f"{self.root}/{c['path']}"
                    try:
                        if c.get("old"):
                            self.to_trash(c["old"], c["path"])
                            self.manifest["files"].pop(c["path"], None)
                        group = f"sync/{doc['startedAt']}/{number}"
                        job = rc("operations/copyfile", srcFs=f"{c['from']}:", srcRemote=remote, dstFs=f"{c['to']}:", dstRemote=remote, _async=True, _group=group)["jobid"]
                    except df.RcloneError as e:
                        self.failed(c["do"], c["path"], e, c["from"], c["to"], c["size"], c)
                        continue
                    active[job] = (c, group)
                shown, moving, speed = [], 0, 0
                for job, (c, group) in list(active.items()):
                    try:
                        out = finished(job)
                    except df.RcloneError as e:
                        del active[job]
                        self.failed(c["do"], c["path"], e, c["from"], c["to"], c["size"], c)
                        continue
                    if out is None:
                        s = (rc("core/stats", group=group).get("transferring") or [{}])[0]
                        shown.append({"path": c["path"], "do": c["do"], "from": c["from"], "to": c["to"], "size": c["size"], "bytes": s.get("bytes", 0),
                                      "percent": s.get("percentage", 0), "speed": s.get("speedAvg", 0)})
                        moving += s.get("bytes", 0)
                        speed += s.get("speedAvg") or 0
                        continue
                    del active[job]
                    self.arrived(c)
                    done.append(c)
                    finished_bytes += c["size"]
                    rc("core/stats-delete", group=group)
                doc.update(active=shown, bytes=finished_bytes + moving, speed=speed,
                           eta=int((doc["totalBytes"] - finished_bytes - moving) / speed) if speed else None)
                self.run.save()
                if active:
                    time.sleep(0.05 if doc["files"] < 20 and not shown else 0.5)
        except BaseException:
            self.drop(active, done)
            raise
        finally:
            doc.update(active=[], speed=0, eta=None, pausing=False)
            self.remember(None, None, now=True)
        self.confirm(done)

    def drop(self, active, done):
        """Stop the files in progress. rclone removes what it had written of them."""
        for job in active:
            try:
                rc("job/stop", jobid=job)
            except df.RcloneError:
                pass
        deadline = time.monotonic() + 10
        for job, (c, _) in active.items():
            while time.monotonic() < deadline:
                try:
                    if finished(job) is None:
                        time.sleep(0.1)
                        continue
                    self.arrived(c)  # it was just done
                    done.append(c)
                except df.RcloneError:
                    pass
                break

    def arrived(self, c):
        self.row = 0
        mirror, library = (c["to"], c["from"]) if c["do"] == "copy" else (c["from"], c["to"])
        self.count["copied" if c["do"] == "copy" else "adopted"] += 1
        self.run.did(c["do"], c["path"], c["from"], c["to"], c["size"])
        # An adopted file's time in its new account isn't known yet: the next sync fills it in.
        self.remember(c["path"], {"size": c["size"], "mtime": c.get("mtime"), "from": library, "to": mirror, "mt": c.get("mt"), **({"again": True} if c.get("again") else {})})

    def confirm(self, done):
        """Look again at what was copied: it must be there, whole."""
        by = {}
        for c in done:
            by.setdefault(c["to"], []).append(c)
        for name, items in by.items():
            self.run.step("confirming", name)
            there = listing(name, self.root) if len(items) > 10 else None
            for c in items:
                if there is None:
                    i = stat(name, f"{self.root}/{c['path']}")
                    f = {"size": i.get("Size", -1), "mtime": when(i.get("ModTime", ""))} if i else None
                else:
                    f = there.get(c["path"])
                if f is None or (f["size"] >= 0 and c["size"] and f["size"] != c["size"]):
                    self.manifest["files"].pop(c["path"], None)
                    self.count["copied" if c["do"] == "copy" else "adopted"] -= 1
                    self.count["failed"] += 1
                    self.run.did(c["do"], c["path"], c["from"], name, c["size"], error="it isn't there after copying; tried again next time")
                    continue
                entry = self.manifest["files"][c["path"]]
                entry["mt" if c["do"] == "copy" else "mtime"] = f["mtime"]
                if not c["size"]:  # a Google document's size is known once it's exported
                    entry["size"] = max(0, f["size"])
        self.remember(None, None, now=True)


def task_sync(cfg, mode="sync", by="schedule", why="", files=None):
    """mode: sync; check (only say what a sync would do); restore (files from the mirror's trash)."""
    started, state = time.time(), df.read_state()
    forget_request()
    run = Run(mode, by, why)
    result = {"lastRun": df.iso(), "ok": False, "by": by, "why": why, "copied": 0, "moved": 0, "adopted": 0, "deleted": 0}
    halted, touched = None, set()
    try:
        if not cfg["mirror"]:
            raise Problem('no "mirror" accounts in files.json: the library has no second copy')
        accounts, changed = df.refresh_accounts(cfg, force=True)  # their free space now
        if changed:
            df.restart_webdav()
        for group, name, use in (("library", "group A", "nothing to copy"), ("mirror", "group B", "nowhere to copy to")):
            if not df.in_state(cfg, accounts, group, ("ok", "full")):
                raise Problem(f"no {group} account ({name}) is connected, so there is {use}")
        wait_up()
        if mode == "restore":
            work = run.work = Work(cfg, run, read_manifest() or {"files": {}, "unknown": []}, free_space(cfg, accounts, "library"))
            restore(work, files or [])
            result["ok"] = not work.nofit and not work.count["failed"]
            if work.nofit:
                result["message"] = "the library has no room for them; they are back in the mirror and come over once there is"
        else:
            sync(cfg, run, accounts, state, result, mode, by)
    except Halted as e:
        halted = str(e)
        result["message"] = "paused before it was finished; it carries on when you resume" if halted == "pause" else "stopped before it was finished"
    except (df.RcloneError, ValueError, KeyError) as e:
        failed(e, result, mode, run)
    if run.work:
        write_manifest(run.work.manifest)
        result.update(run.work.count)
        touched = {os.path.dirname(f["path"]) for f in run.files if f["do"] == "adopt" and "error" not in f}
        if any("error" not in f for f in run.files):
            forget_cache()
    result["seconds"] = int(time.time() - started)
    finish(run, result, state, started, mode, halted, touched)
    return result


def sync(cfg, run, accounts, state, result, mode, by):
    manifest = read_manifest()
    before = (manifest or {}).get("files", {})
    mirror_away = [r for r in df.in_state(cfg, accounts, "mirror", df.AWAY) if accounts[r].get("everOk")]
    if manifest is None and mirror_away:
        raise Problem(f"waiting for {', '.join(mirror_away)}, which holds part of the mirror: without it, its files would be "
                      "copied twice. Sign in to it again, or take it out of files.json if it's gone for good")
    listed_at = time.time()
    sides = survey(cfg, accounts, run)
    accounts = df.read_state().get("accounts") or accounts  # one may have been set aside
    skip = {} if by == "you" else state.get("mirrorSkip") or {}
    plan, manifest = make_plan(cfg, accounts, sides, manifest, state.get("decisions"), skip)
    save_plan(plan)
    result["needs"] = [{k: n[k] for k in ("kind", "sig", "count", "why")} for n in plan["needs"]]
    if mode == "check":
        # Nothing in the mirror yet: remember that, so what you add to it from now on is
        # known to be new, and is brought into the library without asking.
        if not before and not plan["mirrorFiles"] and all(r in sides for r in df.in_state(cfg, accounts, "mirror", ("ok", "full", *df.AWAY)) if accounts[r].get("everOk")):
            write_manifest(manifest)
        result["ok"] = True
        return
    work = run.work = Work(cfg, run, manifest, {**free_space(cfg, accounts, "mirror", sides), **free_space(cfg, accounts, "library", sides)})
    # The room was already shared out in the plan; what is left decides for files that must go elsewhere.
    for c in plan["copies"] + plan["adopt"]:
        work.free[c["to"]] -= c["size"]
    items = [{**c, "do": "copy"} for c in plan["copies"]] + [{**c, "do": "adopt"} for c in plan["adopt"]]
    run.doc.update(totalFiles=len(plan["moves"]) + len(items) + len(plan["trash"]), totalBytes=sum(c["size"] for c in items))
    # Kept in the manifest until it's done, so a sync cut short still knows them.
    for t in plan["trash"]:
        manifest["files"][t["path"]] = before.get(t["path"]) or {"size": t["size"], "mtime": None, "from": None, "to": t["account"]}
    for i in plan["moves"] + plan["copies"]:
        if i["path"] in before:
            manifest["files"][i["path"]] = before[i["path"]]
    try:
        work.moves(plan["moves"])
        if items:
            work.copies(items)
        work.trash(plan["trash"])
    finally:
        for f in run.files:
            if "error" not in f and f["do"] in ("move", "trash"):
                manifest["files"].pop(f.get("old") or f["path"], None)
        df.update_state(mirrorSkip={**{b["path"]: skip[b["path"]] for b in plan["bad"]}, **work.bad}, decisions={})
    nofit = plan["nofit"] + [{**c, "group": "mirror"} for c in work.nofit]
    short = [c for c in nofit if c["group"] == "mirror"]
    if short:
        raise Problem(f"the mirror (group B) is out of room: {df.human(plan['copyBytes'])} to copy, {df.human(plan['mirrorRoom'] or 0)} free. "
                      f"Add an account to it or free some space ({work.count['copied']} file(s) copied)")
    notes = []
    if plan["away"]:
        notes.append(f"without {', '.join(plan['away'])} (not connected): nothing of theirs is removed, from the mirror or the phone")
    if nofit:
        notes.append(f"the library has no room for {len(nofit)} file(s) added to the mirror")
    if plan["bad"]:
        notes.append(f"{len(plan['bad'])} file(s) left out after an error; Sync now tries them again")
    if work.count["failed"] or work.count["skipped"]:
        notes.append(f"{work.count['failed'] + work.count['skipped']} file(s) not done; looked at again next time")
    if notes:
        result["note"] = "; ".join(notes)
    # Everything the library had when it was listed now has a second copy. The phone
    # deletes only what it had verified before that, never what arrived meanwhile.
    if not (plan["away"] or plan["bad"] or work.count["failed"] or work.count["skipped"]):
        df.server_file(mirrorAt=int(listed_at) - CLOCK_MARGIN)
    if time.time() - (state.get("trashAt") or 0) > 86400:
        df.prune_trash(cfg)
        df.update_state(trashAt=time.time())
    result["ok"] = True


def restore(work, files):
    """Take files out of the mirror's trash and bring them into the library."""
    items = []
    run, root = work.run, work.root
    for f in files:
        m = re.match(r"^(\d{4}-\d{2}-\d{2})/(.+)$", f["path"])
        if not m or ".." in f["path"].split("/"):
            continue
        run.step("restoring", m.group(2))
        path = m.group(2)
        stem, ext = os.path.splitext(path)
        names = [n for g in ("library", "mirror") for n in df.in_state(work.cfg, df.read_state().get("accounts") or {}, g, ("ok", "full"))]
        if any(stat(n, f"{root}/{path}") for n in names):
            path = f"{stem} (restored {datetime.now().strftime('%Y-%m-%d %H%M%S')}){ext}"
        try:
            move_file(f["account"], f"{root}/.trash/{f['path']}", f"{root}/{path}")
        except df.RcloneError as e:
            work.failed("restore", path, e, f["account"])
            continue
        run.did("restore", path, f["account"], f["account"], f.get("size", 0))
        items.append({"do": "adopt", "path": path, "from": f["account"], "size": f.get("size", 0), "to": pick(work.free, f.get("size", 0))})
    work.nofit = [i for i in items if not i["to"]]
    items = [i for i in items if i["to"]]
    run.doc.update(totalFiles=len(files) + len(items), totalBytes=sum(i["size"] for i in items))
    if items:
        work.copies(items)


def failed(e, result, mode, run):
    """What a sync that couldn't finish means: tell you, try later, or pause."""
    message = str(e)
    result["message"] = message
    df.log("sync: failed:", message)
    if isinstance(e, (Problem, df.Refused)):
        return
    state, why = df.explain("", message)
    if state == "down" and mode != "sync":
        return  # you can ask again
    if state == "down":
        # Only silence is tried again, a few times and further apart. The count is kept.
        fails = df.read_state().get("mirrorFails", 0) + 1
        if fails <= len(df.NETWORK_TRIES):
            df.update_state(mirrorFails=fails, mirrorRetryAt=time.time() + df.NETWORK_TRIES[fails - 1])
            return
        why = f"no answer in {fails} tries over several hours: {why}"
    # Which of the two refused isn't always said: both are left alone until you act.
    df.update_state(mirrorPaused=f"syncing: {why}", mirrorRetryAt=None, refusedBy=run.refused)
    result["message"] = f"paused: {why}"
    df.report("syncing", why, "check that the accounts still work on their websites")


def finish(run, result, state, started, mode, halted, touched):
    previous = df.read_status().get("mirror") or {}
    words = said(run.work.count if run.work else {})
    if mode == "sync":
        now = df.read_state()
        changes = {"mirrorAt": df.iso(), "syncWanted": None, "mirrorRestarts": 0, "interrupted": halted == "pause"}
        if result["ok"]:
            changes.update(mirrorFails=0, mirrorRetryAt=None)
        if not halted and (now.get("changedAt") or 0) <= started:
            changes["changedAt"] = None
        df.update_state(**changes)
        result["lastOk"] = result["lastRun"] if result["ok"] else previous.get("lastOk")
        # A stop or pause was your doing: it isn't an error.
        result["halted"] = halted
        df.update_status("mirror", result)
        if not result["ok"] and not halted and result.get("message") != previous.get("message") and not now.get("mirrorPaused") and not now.get("stopped"):
            df.notify(f"Dragonfly Files: the sync needs attention: {result.get('message')}")
        df.log(f"sync: {'done' if result['ok'] else result.get('message')} in {result['seconds']}s: {words}")
        if result["ok"]:
            save_done()
        elif run.work:
            save_left(run.files)
    new = [n for n in result.get("needs") or [] if n["sig"] != state.get("toldNeeds")]
    if new:
        df.update_state(toldNeeds=new[0]["sig"])
        for n in new:
            what = f"{n['count']} file(s) that left the library would be moved to the mirror's trash" if n["kind"] == "removals" else f"{n['count']} file(s) are only in the mirror"
            df.notify(f"Dragonfly Files needs your answer: {what} ({n['why']}).\n\nNothing happens to them until you choose, here or on the Files page.",
                      buttons=[[("🗑 Move to trash", f"remove {n['sig']}"), ("📥 Keep, bring into the library", f"keep {n['sig']}")]])
    if mode != "check" and (run.files or not result["ok"] or by_you(run)):
        title = {"sync": "Sync", "restore": "Restore"}[mode]
        ended = "finished" if result["ok"] else "paused" if halted == "pause" else "stopped" if halted else "failed"
        text = f"{title} {ended}: {words}" + (f" · {result['message']}" if result.get("message") and not halted else "")
        df.activity("sync", text, by=run.doc["by"], ok=bool(result["ok"] or halted), files=run.files, seconds=result["seconds"],
                    mode=mode, ended=ended, count=run.work.count if run.work else {})
    if touched:
        df.search_touched(f"/Library/{d}".rstrip("/") for d in touched)
    run.doc["message"] = result.get("message") or words
    run.end("done" if result["ok"] else halted or "failed")


def by_you(run):
    return run.doc["by"] != "schedule"


def said(count):
    words = [f"{count[k]} {w}" for k, w in (("copied", "copied"), ("moved", "moved"), ("adopted", "brought into the library"), ("deleted", "to the trash"),
                                            ("skipped", "skipped"), ("failed", "failed")) if count.get(k)]
    return ", ".join(words) or "nothing to do"


# ── the preview, and when the next one is ──────────────────────────


def save_plan(plan):
    doc = {"at": df.iso(), "needs": plan["needs"], "away": plan["away"], "inBoth": plan["inBoth"],
           "libraryFiles": plan["libraryFiles"], "mirrorFiles": plan["mirrorFiles"]}
    for key in ("moves", "copies", "adopt", "trash", "nofit", "bad"):
        doc[key] = {"count": len(plan[key]), "bytes": sum(i["size"] for i in plan[key]), "sample": plan[key][:200]}
    df._write_json(_path("plan.json"), doc)


def save_done():
    """After a sync, nothing is left to do but what waits for you."""
    doc = df._read_json(_path("plan.json"), {})
    for key in ("moves", "copies", "adopt", "trash"):
        doc[key] = {"count": 0, "bytes": 0, "sample": []}
    doc["at"] = df.iso()
    df._write_json(_path("plan.json"), doc)


def save_left(files):
    """A sync that was cut short: take what it did do off the list."""
    doc = df._read_json(_path("plan.json"), {})
    for key, deed in (("moves", "move"), ("copies", "copy"), ("adopt", "adopt"), ("trash", "trash")):
        did = [f for f in files if f["do"] == deed and "error" not in f]
        paths = {f["path"] for f in did}
        part = doc.get(key) or {"count": 0, "bytes": 0, "sample": []}
        doc[key] = {"count": max(0, part["count"] - len(did)), "bytes": max(0, part["bytes"] - sum(f["size"] for f in did)),
                    "sample": [i for i in part["sample"] if i.get("newPath", i["path"]) not in paths]}
    df._write_json(_path("plan.json"), doc)


def read_plan():
    return df._read_json(_path("plan.json"), {})


def nightly(cfg, now):
    slot = now.replace(hour=cfg["mirrorHour"], minute=0, second=0, microsecond=0)
    return slot if slot > now else slot + timedelta(days=1)


def next_sync(cfg, state, now=None):
    """(when, why) of the next sync; when is None while nothing is planned."""
    now = now or datetime.now()
    stamp = now.timestamp()
    if state.get("stopped"):
        return None, state["stopped"]
    if state.get("mirrorPaused"):
        return None, state["mirrorPaused"]
    if state.get("hold"):
        until = state["hold"].get("until")
        return None, "paused by you" + (f" until {datetime.fromtimestamp(until).strftime('%a %H:%M')}" if until else "")
    wanted = state.get("syncWanted")
    if wanted:
        return stamp, wanted.get("why") or "you asked for it"
    if state.get("mirrorRetryAt"):
        return max(stamp, state["mirrorRetryAt"]), "trying again after no answer"
    last = df.parse_iso(state["mirrorAt"]) if isinstance(state.get("mirrorAt"), str) else None
    if df.due_daily(state.get("mirrorAt"), cfg["mirrorHour"], now):
        return stamp, "the first sync" if last is None else "the nightly sync"
    options = [(nightly(cfg, now).timestamp(), "the nightly sync")]
    if state.get("changedAt") and cfg["syncAfterMinutes"]:
        at = max(state["changedAt"] + cfg["syncAfterMinutes"] * 60, (last.timestamp() if last else 0) + cfg["syncEveryHours"] * 3600)
        options.append((max(at, stamp), state.get("changedWhat") or "something changed"))
    return min(options)
