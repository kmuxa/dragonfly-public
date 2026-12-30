"""Tests for Dragonfly Files. Run in the files-sync image (it has rclone):

    docker build -t dragonfly-files:test deploy/files
    docker run --rm -v "$PWD/deploy/files":/src -w /src --entrypoint python3 dragonfly-files:test -m unittest -v

The end-to-end tests use rclone's local backend: folders stand in for cloud
accounts, so the real union, sync, check and move code paths run.
"""

import io
import json
import os
import shutil
import socket
import subprocess
import tempfile
import time
import unittest
import zipfile
from datetime import datetime
from unittest import mock

import dragonfly_files as df
import sync_engine as engine
import whatsapp_export as wa

ANDROID_CHAT = """29/12/2026, 10:15 - Messages and calls are end-to-end encrypted.
29/12/2026, 10:16 - Ama: Good morning
see you at https://example.com/place soon
29/12/2026, 10:17 - Kofi: IMG-20261229-WA0001.jpg (file attached)
the view
30/12/2026, 08:00 - Ama: PTT-20261230-WA0002.opus (file attached)
30/12/2026, 08:01 - Ama: <b>not html</b>
"""

US_CHAT = "12/29/26, 9:05\u202fAM - Ama: hi\n12/29/26, 9:06\u202fPM - Kofi: hello\n"
IOS_CHAT = "[29/12/2026, 10:15:01] Ama: hi\n[29/12/2026, 10:15:09] Kofi: <attached: 00000012-PHOTO-2026-12-29.jpg>\n"


class WhatsAppTest(unittest.TestCase):
    def test_chat_name(self):
        self.assertEqual(wa.chat_name_from("WhatsApp Chat with Mom.zip"), "Mom")
        self.assertEqual(wa.chat_name_from("WhatsApp Chat - Family group (2).zip"), "Family group")
        self.assertIsNone(wa.chat_name_from("holiday.zip"))

    def test_parse_android(self):
        msgs = wa.parse(ANDROID_CHAT)
        self.assertEqual(len(msgs), 5)
        self.assertEqual(msgs[0]["sender"], "")  # system line
        self.assertEqual(msgs[1]["sender"], "Ama")
        self.assertIn("https://example.com/place", msgs[1]["text"])  # continued line
        self.assertEqual(msgs[2]["text"], "IMG-20261229-WA0001.jpg (file attached)\nthe view")

    def test_parse_us_and_ios(self):
        us = wa.parse(US_CHAT)
        self.assertEqual([m["sender"] for m in us], ["Ama", "Kofi"])
        self.assertEqual(us[1]["time"], "9:06 PM")
        ios = wa.parse(IOS_CHAT)
        self.assertEqual(ios[1]["sender"], "Kofi")
        self.assertEqual(wa.attachment(ios[1]["text"], {"00000012-PHOTO-2026-12-29.jpg"})[0], "00000012-PHOTO-2026-12-29.jpg")

    def test_convert(self):
        with tempfile.TemporaryDirectory() as tmp:
            zpath = os.path.join(tmp, "WhatsApp Chat with Ama.zip")
            with zipfile.ZipFile(zpath, "w") as z:
                z.writestr("WhatsApp Chat with Ama.txt", ANDROID_CHAT)
                z.writestr("IMG-20261229-WA0001.jpg", b"\xff\xd8jpeg")
                z.writestr("PTT-20261230-WA0002.opus", b"OggS")
                z.writestr("../../escape.txt", b"nope")  # stays inside media/
            out = os.path.join(tmp, "page")
            info = wa.convert(zpath, out, "Ama")
            self.assertEqual(info, {"messages": 5, "media": 3})
            with open(os.path.join(out, "index.html"), encoding="utf-8") as f:
                page = f.read()
            self.assertIn('<img src="media/IMG-20261229-WA0001.jpg"', page)
            self.assertIn('<audio src="media/PTT-20261230-WA0002.opus"', page)
            self.assertIn("&lt;b&gt;not html&lt;/b&gt;", page)
            self.assertIn('href="https://example.com/place"', page)
            self.assertTrue(os.path.exists(os.path.join(out, "media", "escape.txt")))
            self.assertFalse(os.path.exists(os.path.join(tmp, "escape.txt")))


class HelpersTest(unittest.TestCase):
    def test_categories(self):
        self.assertEqual(df.category_of("a.JPG"), "Images")
        self.assertEqual(df.category_of("talk.opus"), "Audio")
        self.assertEqual(df.category_of("cv.pdf"), "Documents")
        self.assertEqual(df.category_of("2026-12-29 101500.link.md"), "Links")
        self.assertEqual(df.category_of("2026-12-29 101500.note.md"), "Notes")
        self.assertEqual(df.category_of("thing.xyz"), "Other")

    def test_month_of(self):
        self.assertEqual(df.month_of({"Path": "2026-11/sub/a.pdf", "ModTime": "2026-12-01T00:00:00Z"}), "2026-11")
        self.assertEqual(df.month_of({"Path": "a.pdf", "ModTime": "2025-03-04T10:00:00.5+00:00"}), "2025-03")

    def test_due_daily(self):
        now = datetime(2026, 12, 29, 4, 0)
        self.assertTrue(df.due_daily(None, 3, now))
        self.assertFalse(df.due_daily(datetime(2026, 12, 29, 3, 30).astimezone().isoformat(), 3, now))
        self.assertTrue(df.due_daily(datetime(2026, 12, 28, 3, 30).astimezone().isoformat(), 3, now))
        early = datetime(2026, 12, 29, 2, 0)  # before today's slot: yesterday's counts
        self.assertFalse(df.due_daily(datetime(2026, 12, 28, 3, 30).astimezone().isoformat(), 3, early))

    def test_due_every(self):
        self.assertTrue(df.due_every(None, 60))
        self.assertFalse(df.due_every(df.iso(), 60))

    def test_safe_name(self):
        self.assertEqual(df.safe_name('a/b:c*?"<>|.'), "a_b_c______")
        self.assertEqual(df.safe_name("  "), "untitled")

    def test_rclone_reason(self):
        text = "2026/12/29 10:00:00 ERROR : photo.jpg: Failed to copy: quota exceeded\n"
        self.assertEqual(df.rclone_reason(text, 1), "photo.jpg: Failed to copy: quota exceeded")
        js = '{"level":"info","msg":"Copied (new)"}\n{"level":"error","msg":"Failed to copy: quota exceeded","object":"a.jpg"}\n'
        self.assertEqual(df.rclone_reason(js, 1), "a.jpg: Failed to copy: quota exceeded")
        self.assertEqual(df.rclone_reason("", 3), "rclone exited with code 3")


class ExplainTest(unittest.TestCase):
    def test_what_providers_say(self):
        login = 'Failed to create file system for "mega:": couldn\'t login: '
        for kind, error, state, words in (
            ("mega", login + "The upload failed. Please restart it from scratch", "signin", "2FA code"),
            ("mega", login + "Too many concurrent IP addresses are accessing this upload target URL", "paused", "too many"),
            ("koofr", "HTTP error 403 (403 Forbidden)", "paused", "403"),
            ("drive", "googleapi: Error 403: User Rate Limit Exceeded, userRateLimitExceeded", "paused", "too many"),
            ("mega", login + "Multi-factor authentication required", "signin", "2FA code"),
            ("mega", login + "Object (typically, node or user) not found", "signin", "email and password"),
            ("mega", "login with previous auth keys failed: Invalid or expired user session, please relogin", "signin", "session"),
            ("pcloud", "about call failed: pcloud error: Invalid 'access_token' provided. (2094)", "signin", "sign-in"),
            ("drive", "couldn't fetch token: invalid_grant: maybe token expired?", "signin", "sign-in"),
            ("filen", "response error: Maximum storage reached. max_storage_reached", "full", "full"),
            ("koofr", "dial tcp: i/o timeout", "down", "i/o timeout"),
        ):
            got = df.explain(kind, error)
            self.assertEqual(got[0], state, error)
            self.assertIn(words, got[1])

    def test_unfinished_signin(self):
        self.assertIsNone(df.unfinished_signin({"type": "mega", "2fa": "123456", "session_id": "s"}))
        self.assertIsNone(df.unfinished_signin({"type": "mega"}))
        self.assertIn("2FA", df.unfinished_signin({"type": "mega", "2fa": "123456", "session_id": ""}))
        self.assertIn("token", df.unfinished_signin({"type": "pcloud"}))
        self.assertIsNone(df.unfinished_signin({"type": "drive", "service_account_file": "x"}))
        self.assertIsNone(df.unfinished_signin({"type": "koofr"}))


class ConfigTest(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.mkdtemp()
        self.patch = mock.patch.object(df, "CONFIG_FILE", os.path.join(self.tmp, "files.json"))
        self.patch.start()

    def tearDown(self):
        self.patch.stop()
        shutil.rmtree(self.tmp)

    def write(self, data):
        with open(df.CONFIG_FILE, "w") as f:
            json.dump(data, f)

    def test_missing(self):
        with self.assertRaises(df.ConfigError):
            df.load_config()

    def test_valid(self):
        self.write({"library": ["mega", "koofr"], "mirror": ["gdrive"], "mirrorHour": 2, "unknown": 1})
        cfg = df.load_config({"mega": "mega", "koofr": "koofr", "gdrive": "drive"})
        self.assertEqual(cfg["mirrorHour"], 2)
        self.assertEqual(cfg["root"], "Dragonfly")
        self.assertNotIn("unknown", cfg)
        env = df.remote_env(cfg)
        self.assertEqual(env["RCLONE_CONFIG_DFLIBRARY_UPSTREAMS"], "mega:Dragonfly koofr:Dragonfly")
        # One account: an alias, since rclone refuses a union of one.
        self.assertEqual((env["RCLONE_CONFIG_DFMIRROR_TYPE"], env["RCLONE_CONFIG_DFMIRROR_REMOTE"]), ("alias", "gdrive:Dragonfly"))
        self.assertEqual(env["RCLONE_CONFIG_DFBROWSE_UPSTREAMS"], "Library=dflibrary: mega=mega: koofr=koofr: gdrive=gdrive:")

    def test_errors(self):
        for data, remotes in (
            ({"library": []}, None),
            ({"library": ["mega"], "mirror": ["mega"]}, None),
            ({"library": ["mega"]}, {"other": "x"}),
            ({"library": ["mega"], "mirrorHour": 25}, None),
            ({"library": ["mega"], "root": "../x"}, None),
            ({"library": ["dflibrary"]}, None),
            ({"library": "mega"}, None),
        ):
            self.write(data)
            with self.assertRaises(df.ConfigError, msg=str(data)):
                df.load_config(remotes)


def free_port():
    with socket.socket() as s:
        s.bind(("127.0.0.1", 0))
        return s.getsockname()[1]


@unittest.skipUnless(shutil.which("rclone"), "needs rclone")
class Accounts(unittest.TestCase):
    """Four local folders as accounts: a1 + a2 the library, b1 + b2 the mirror, and
    an rclone that has them open, like the one that serves the file manager."""

    def setUp(self):
        self.tmp, self.sent = tempfile.mkdtemp(), []
        self.accounts = {n: os.path.join(self.tmp, n) for n in ("a1", "a2", "b1", "b2")}
        conf = os.path.join(self.tmp, "rclone.conf")
        with open(conf, "w") as f:
            for name, path in self.accounts.items():
                os.makedirs(path)
                f.write(f"[{name}]\ntype = alias\nremote = {path}\n\n")
        state = os.path.join(self.tmp, "state")
        self.rcd = None
        self.patches = [
            mock.patch.object(engine, "RC_ADDR", f"127.0.0.1:{free_port()}"),
            mock.patch.object(df, "restart_webdav", self.serve),
            mock.patch.object(df, "RCLONE_CONF", conf),
            mock.patch.object(df, "STATE_DIR", state),
            mock.patch.object(df, "STATUS_FILE", os.path.join(state, "status.json")),
            mock.patch.object(df, "STATE_FILE", os.path.join(state, "state.json")),
            mock.patch.object(df, "LOCK_FILE", os.path.join(state, ".lock")),
            mock.patch.object(df, "CONFIG_FILE", os.path.join(self.tmp, "files.json")),
            mock.patch.object(df, "notify", lambda text, buttons=None: self.sent.append(text)),
            mock.patch.object(df, "CONFIG_DIR", self.tmp),
            mock.patch.object(df, "KEEP", df.LIBRARY),  # no server here: straight to the library
            mock.patch.object(df, "webdav_up", lambda: True),
            mock.patch.object(df, "SPACING", 0),
            mock.patch.dict(df._ENV, {}, clear=False),
        ]
        for p in self.patches:
            p.start()
        with open(df.CONFIG_FILE, "w") as f:
            # "lus" spreads files over the local folders, which share one disk.
            json.dump({"library": ["a1", "a2"], "mirror": ["b1", "b2"], "createPolicy": "lus"}, f)
        self.cfg = df.load_config(df.remote_types())
        df._ENV.update(df.remote_env(self.cfg))
        self.serve()

    def serve(self):
        if self.rcd:
            self.rcd.kill()
            self.rcd.wait()
        self.rcd = subprocess.Popen(["rclone", "--config", df.RCLONE_CONF, "rcd", "--rc-addr", engine.RC_ADDR, "--rc-user", engine.RC_USER, "--rc-pass", engine.rc_password()],
                                    env=self.rcd_env(), stderr=subprocess.DEVNULL)
        engine.wait_up(20)

    def rcd_env(self):
        return {**df.rclone_env(), "RCLONE_TPSLIMIT": "0"}  # local folders needn't be spared

    def tearDown(self):
        self.rcd.kill()
        self.rcd.wait()
        for p in reversed(self.patches):
            p.stop()
        shutil.rmtree(self.tmp)

    def put(self, path, data=b"x"):
        df.rcat(f"{df.LIBRARY}:{path}", data)

    def find(self, rel):
        """Which library or mirror folders hold Dragonfly/<rel>."""
        return [n for n, p in self.accounts.items() if os.path.exists(os.path.join(p, "Dragonfly", rel))]

    def under(self, folder):
        """{path: account} of what a group's folders hold, without Dragonfly's own."""
        out = {}
        for n in ("a1", "a2") if folder == "library" else ("b1", "b2"):
            top = os.path.join(self.accounts[n], "Dragonfly")
            for d, _, names in os.walk(top):
                for f in names:
                    rel = os.path.relpath(os.path.join(d, f), top)
                    if not rel.startswith((".status", ".health")):
                        out[rel] = n
        return out

    def recheck(self):
        """Every connected account again, as if a day had passed."""
        accounts = df.read_state().get("accounts") or {}
        df.update_state(accounts={n: {**a, "nextCheck": 0, "checked": 0} for n, a in accounts.items()})
        return df.refresh_accounts(self.cfg)

    def states(self):
        return {n: a["state"] for n, a in df.read_state()["accounts"].items()}


class EndToEndTest(Accounts):
    def test_organize_sorts_and_converts(self):
        self.put("Keep/_Inbox/2026-11/receipt.pdf", b"%PDF")
        self.put("Keep/_Inbox/2026-11/sub/song.mp3", b"ID3")
        self.put("Keep/_Inbox/2026-12/2026-12-29 101500.link.md", b"# link")
        buf = io.BytesIO()
        with zipfile.ZipFile(buf, "w") as z:
            z.writestr("WhatsApp Chat with Ama.txt", ANDROID_CHAT)
            z.writestr("IMG-20261229-WA0001.jpg", b"jpeg")
        self.put("Keep/_Inbox/2026-12/WhatsApp Chat with Ama.zip", buf.getvalue())
        self.put("Keep/Documents/2026-11/receipt.pdf", b"older")  # taken: the new one becomes "(2)"
        result = df.task_organize(self.cfg)
        self.assertEqual((result["ok"], result["sorted"], result["converted"]), (True, 3, 1), result)
        self.assertTrue(self.find("Keep/Documents/2026-11/receipt (2).pdf"))
        self.assertTrue(self.find("Keep/Audio/2026-11/song.mp3"))
        self.assertTrue(self.find("Keep/Links/2026-12/2026-12-29 101500.link.md"))
        chats = df.lsjson(f"{df.LIBRARY}:Keep/WhatsApp/Ama", "-R", "--files-only")
        names = sorted(os.path.basename(i["Path"]) for i in chats)
        self.assertEqual(names, ["IMG-20261229-WA0001.jpg", "chat.txt", "export.zip", "index.html"])
        self.assertEqual(df.lsjson(f"{df.LIBRARY}:Keep/_Inbox", "-R", "--files-only"), [])
        self.assertEqual(df.read_status()["inbox"]["converted"], 1)

    def test_mirror_trash_and_server_file(self):
        self.put("Camera/2026/12/PXL_1.jpg", b"one")
        self.put("Camera/2026/12/PXL_2.jpg", b"two")
        r = df.task_mirror(self.cfg)
        self.assertTrue(r["ok"], r)
        self.assertEqual(r["copied"], 2)
        mirrored = df.lsjson(f"{df.MIRROR}:Camera", "-R", "--files-only")
        self.assertEqual(sorted(i["Name"] for i in mirrored), ["PXL_1.jpg", "PXL_2.jpg"])
        server = json.loads(df.cat(f"{df.LIBRARY}:.status/server.json"))
        self.assertGreater(server["mirrorAt"], 0)
        # A deletion in the library goes to the mirror's trash, not away.
        df.rclone("deletefile", f"{df.LIBRARY}:Camera/2026/12/PXL_1.jpg")
        r = df.task_mirror(self.cfg)
        self.assertTrue(r["ok"], r)
        self.assertEqual(r["deleted"], 1)
        trash = df.lsjson(f"{df.MIRROR}:.trash", "-R", "--files-only")
        self.assertEqual([os.path.basename(i["Path"]) for i in trash], ["PXL_1.jpg"])
        # Old trash is emptied.
        df.rcat(f"{df.MIRROR}:.trash/2000-01-01/old.jpg", b"old")
        df.prune_trash(self.cfg)
        self.assertEqual([d["Name"] for d in df.lsjson(f"{df.MIRROR}:.trash", "--dirs-only")], [datetime.now().strftime("%Y-%m-%d")])

    def test_health(self):
        self.put("Camera/a.jpg", b"a")
        df.task_mirror(self.cfg)
        r = df.task_health(self.cfg)
        self.assertTrue(r["ok"], r)
        self.assertEqual([a["name"] for a in r["accounts"]], ["a1", "a2", "b1", "b2"])
        self.assertEqual((r["mirrorMissing"], r["mirrorDiffer"]), (0, 0))
        self.put("Camera/b.jpg", b"b")  # not mirrored yet
        r = df.task_health(self.cfg)
        self.assertFalse(r["ok"])
        self.assertEqual(r["mirrorMissing"], 1)

    def add_remote(self, text, **groups):
        """Add accounts to rclone.conf and files.json."""
        with open(df.RCLONE_CONF, "a") as f:
            f.write(text)
        with open(df.CONFIG_FILE) as f:
            data = json.load(f)
        for group, names in groups.items():
            data[group] = data.get(group, []) + names
        with open(df.CONFIG_FILE, "w") as f:
            json.dump(data, f)
        self.cfg = df.load_config(df.remote_types())

    def test_an_unconnected_account_stops_nothing(self):
        # Mega with a spent 2FA code, pCloud without a token and one that fails.
        self.add_remote(
            "[mega]\ntype = mega\nuser = a@example.com\npass = x\n2fa = 123456\n\n[pcloud]\ntype = pcloud\n\n"
            "[gone]\ntype = alias\nremote = nowhere:\n\n", library=["mega"], mirror=["pcloud", "gone"])
        self.put("Camera/a.jpg", b"a")
        with mock.patch.object(df, "about", wraps=df.about) as about:
            r = df.task_mirror(self.cfg)
        self.assertNotIn(mock.call("mega"), about.mock_calls)  # a spent code is never sent
        self.assertNotIn(mock.call("pcloud"), about.mock_calls)
        self.assertTrue(r["ok"], r)
        self.assertEqual(self.states(), {"a1": "ok", "a2": "ok", "b1": "ok", "b2": "ok", "mega": "signin", "pcloud": "signin", "gone": "paused"})
        self.assertTrue([n for n in self.find("Camera/a.jpg") if n.startswith("b")])
        # The file browser shows the ones that work, and only those.
        shown = df.rclone("lsf", f"{df.BROWSE}:").stdout.decode().split()
        self.assertEqual(sorted(shown), ["Library/", "a1/", "a2/", "b1/", "b2/"])
        # Accounts that never connected hold nothing, so they hold nothing up.
        self.assertNotIn("note", r)
        self.assertTrue(df.exists(f"{df.LIBRARY}:.status/server.json"))
        self.assertNotIn("[mega]", df.phone_config(self.cfg, df.read_state()["accounts"]))
        # Not due yet: not tried again until rclone.conf changes.
        with mock.patch.object(df, "check_account") as check:
            df.refresh_accounts(self.cfg)
            check.assert_not_called()
        with open(df.RCLONE_CONF) as f:
            conf = f.read()
        with open(df.RCLONE_CONF, "w") as f:
            f.write(conf.replace("remote = nowhere:", f"remote = {self.tmp}"))
        accounts, changed = df.refresh_accounts(self.cfg)
        self.assertEqual((accounts["gone"]["state"], changed), ("ok", True))

    def test_a_missing_library_account_deletes_nothing(self):
        for i in range(4):
            self.put(f"Camera/p{i}.jpg", b"x")
        self.assertTrue(df.task_mirror(self.cfg)["ok"])
        stamp = df.read_state()["server"]["mirrorAt"]
        mirrored = sorted(i["Path"] for i in df.lsjson(f"{df.MIRROR}:Camera", "-R", "--files-only"))
        real = df.about
        with mock.patch.object(df, "about", side_effect=lambda n: real("nowhere" if n == "a1" else n)):
            self.recheck()
            r = df.task_mirror(self.cfg)
        self.assertEqual(self.states()["a1"], "paused")
        self.assertEqual((r["ok"], r["deleted"]), (True, 0), r)
        self.assertEqual(sorted(i["Path"] for i in df.lsjson(f"{df.MIRROR}:Camera", "-R", "--files-only")), mirrored)
        df.use_accounts(self.cfg, None)
        self.assertEqual(df.read_state()["server"]["mirrorAt"], stamp)  # the phone keeps its files
        self.assertIn("a1", r["note"])

    def test_a_missing_mirror_account_is_not_copied_twice(self):
        for i in range(6):
            self.put(f"Camera/p{i}.jpg", b"x%d" % i)
        self.assertTrue(df.task_mirror(self.cfg)["ok"])
        self.put("Camera/new.jpg", b"new")
        there = self.under("mirror")
        self.assertEqual(set(there.values()), {"b1"})  # one disk, so one account always has the most room
        real = df.about
        with mock.patch.object(df, "about", side_effect=lambda n: real("nowhere" if n == "b1" else n)):
            self.recheck()
            r = df.task_mirror(self.cfg)
            self.assertEqual((r["ok"], r["copied"]), (True, 1), r)
            self.assertEqual(self.under("mirror"), {**there, "Camera/new.jpg": "b2"})
            self.assertIn("b1", r["note"])
            # Without a record of what is where, it waits instead.
            os.unlink(os.path.join(df.STATE_DIR, "manifest.json"))
            self.assertIn("waiting for b1", df.task_mirror(self.cfg)["message"])

    def test_offline_keeps_the_accounts(self):
        df.refresh_accounts(self.cfg)
        with mock.patch.object(df, "about", side_effect=df.RcloneError("dial tcp: no route to host")):
            accounts, changed = self.recheck()
        self.assertEqual(({a["state"] for a in accounts.values()}, changed), ({"ok"}, False))

    def test_free_space_is_checked_first(self):
        mb = 1024 * 1024
        sizes = {"a1": 10**12, "a2": 10**12, "b1": 100 * mb, "b2": 205 * mb}  # 200 MB stays free: b1 is full
        self.put("Camera/big.mp4", b"x" * (6 * mb))
        self.put("Camera/small.jpg", b"x" * mb)
        with mock.patch.object(df, "about", side_effect=lambda n: {"total": 10**12, "used": 1, "free": sizes[n]}):
            r = df.task_mirror(self.cfg)
            self.assertEqual(self.states()["b1"], "full")
            self.assertEqual((r["ok"], r["copied"]), (False, 1), r)  # what fits is copied
            self.assertIn("7.0 MB to copy, 5.0 MB free", r["message"])
            self.assertEqual([n for n in self.find("Camera/small.jpg") if n.startswith("b")], ["b2"])
            self.assertFalse([n for n in self.find("Camera/big.mp4") if n.startswith("b")])
            sizes["b2"] = 10**12  # room again
            self.recheck()
            r = df.task_mirror(self.cfg)
            self.assertTrue(r["ok"], r)
            self.assertEqual([n for n in self.find("Camera/big.mp4") if n.startswith("b")], ["b2"])  # never the full one
            sizes.update(a1=0, a2=0)
            self.recheck()
        note = {"date": 1798538400, "chat": {"id": 1}, "text": "remember this"}
        self.assertIn("full", df.save_message(self.cfg, note))

    def test_an_account_without_any_storage(self):
        real = df.about
        with mock.patch.object(df, "about", side_effect=lambda n: {"total": 0, "used": 0, "free": 0} if n == "b2" else real(n)):
            r = df.task_mirror(self.cfg)
        self.assertTrue(r["ok"], r)
        self.assertEqual(self.states()["b2"], "nospace")
        self.assertIn("gives this account no storage", df.read_status()["accounts"]["list"][3]["error"])

    def test_a_refused_task_is_paused(self):
        calls = []

        def refused():
            calls.append(1)
            raise df.RcloneError("Failed to lsjson: 429 Too Many Requests")
        df.run_task("mirror", refused)
        self.assertIn("too many requests", df.read_state()["mirrorPaused"])
        self.assertIn("/files_resume", self.sent[-1])
        df.resume()
        self.assertFalse(df.read_state()["mirrorPaused"])

        def offline():
            raise df.RcloneError("dial tcp: no route to host")
        for paused in (False, False, True):  # its own schedule twice more, then it's yours
            df.run_task("organize", offline)
            self.assertEqual(bool(df.read_state().get("organizePaused")), paused)

    def simulate(self, days, answer):
        """The accounts' checks, minute by minute for days; the times a1 was contacted."""
        clock, contacts = [df.time.time()], []

        def about(name):
            if name == "a1":
                contacts.append(round((clock[0] - start) / 3600, 1))
                raise df.RcloneError(answer)
            return {"total": 10**12, "used": 1, "free": 10**12}
        start = clock[0]
        conf = df.remote_sections()
        with mock.patch.object(df, "about", side_effect=about), mock.patch.object(df, "canary"), \
                mock.patch.object(df, "remote_sections", lambda: conf), mock.patch.object(df.time, "time", lambda: clock[0]):
            while clock[0] < start + days * 86400:
                df.refresh_accounts(self.cfg)
                clock[0] += 600
        return contacts

    def test_a_refusal_is_never_retried(self):
        for error in ("couldn't fetch token: invalid_grant", "HTTP error 403 account suspended", "429 Too Many Requests", "something new"):
            df.update_state(accounts={})
            self.sent.clear()
            self.assertEqual(self.simulate(14, error), [0.0], error)
            about_a1 = [m for m in self.sent if "a1 is paused" in m]
            self.assertEqual(len(about_a1), 1, self.sent)  # told once, with what to do
            self.assertIn("Next:", about_a1[0])

    def test_no_answer_gets_three_more_tries(self):
        contacts = self.simulate(14, "dial tcp: i/o timeout")
        self.assertEqual(len(contacts), 4, contacts)
        self.assertEqual(self.states()["a1"], "paused")

    def test_resume(self):
        self.simulate(1, "HTTP error 403")
        self.assertIn("a1: tried once more", df.save_message(self.cfg, {"date": 1, "chat": {"id": 1}, "text": "/files_resume a1"}))
        accounts, _ = df.refresh_accounts(self.cfg)
        self.assertEqual(accounts["a1"]["state"], "ok")
        # Mega's lock isn't tried early, even when asked.
        accounts["a1"].update(state="paused", error=df.MEGA_LOCKED, notBefore=df.time.time() + 3600)
        df.update_state(accounts=accounts)
        self.assertIn("not yet", df.resume("a1"))
        self.assertEqual(self.states()["a1"], "paused")

    def test_second_account_at_one_provider_is_held(self):
        self.add_remote("[k1]\ntype = koofr\nuser = a\n\n[k2]\ntype = koofr\nuser = b\n\n", browse=["k1", "k2"])
        real = df.about
        with mock.patch.object(df, "about", side_effect=lambda n: {"total": 9**12, "used": 0, "free": 9**12} if n[0] == "k" else real(n)) as about, \
                mock.patch.object(df, "canary"):
            df.refresh_accounts(self.cfg)
            self.assertEqual((self.states()["k1"], self.states()["k2"]), ("ok", "held"))
            self.assertNotIn(mock.call("k2"), about.mock_calls)
            self.assertIn("k2 is not being used", self.sent[-1])
            df.refresh_accounts({**self.cfg, "severalAllowed": ["koofr"]})
        self.assertEqual(self.states()["k2"], "ok")

    def test_sign_ins_are_spaced_and_limited(self):
        with mock.patch.object(df, "SPACING", 3), mock.patch.object(df.time, "sleep") as sleep:
            df.pace()
            df.pace()
            self.assertAlmostEqual(sleep.call_args[0][0], 3, delta=0.5)
        with self.assertRaises(df.Refused):
            for _ in range(100):
                df.pace()
        self.assertEqual(len([m for m in self.sent if "more sign-ins than expected" in m]), 1)
        with self.assertRaises(df.Refused):  # and it doesn't blame the accounts
            self.recheck() if df.read_state().get("accounts") else df.refresh_accounts(self.cfg)

    def test_phone_status(self):
        df.task_phone()
        self.assertEqual(df.read_status()["phone"], {"seen": False})
        self.put(".status/phone.json", json.dumps({"updatedAt": "2026-12-29T10:00:00Z", "uploaded": 3}).encode())
        df.task_phone()
        self.assertEqual(df.read_status()["phone"]["uploaded"], 3)

    def test_phone_config(self):
        text = df.phone_config(self.cfg)
        self.assertIn("[a1]", text)
        self.assertNotIn("[b1]", text)  # the phone only gets group A
        self.assertIn("upstreams = a1:Dragonfly a2:Dragonfly", text)

    def test_telegram_saves(self):
        sent = {"date": 1798538400, "chat": {"id": 1}, "message_id": 5, "text": "https://example.com/a-good-read"}
        self.assertIn("Keep/Links/", df.save_message(self.cfg, sent))
        note = dict(sent, text="Remember the plumber\nTuesday 10am", forward_origin={"type": "user", "sender_user": {"first_name": "Ama"}})
        reply = df.save_message(self.cfg, note)
        self.assertIn("Keep/Notes/", reply)
        notes = df.lsjson(f"{df.LIBRARY}:Keep/Notes", "-R", "--files-only")
        body = df.cat(f"{df.LIBRARY}:Keep/Notes/{notes[0]['Path']}").decode()
        self.assertIn("forwarded from Ama", body)
        big = dict(sent, text="", document={"file_id": "x", "file_name": "film.mkv", "file_size": 50 * 1024 * 1024})
        self.assertIn("over 20 MB", df.save_message(self.cfg, big))
        self.assertIn("Nothing to keep", df.save_message(self.cfg, {"date": 1, "chat": {"id": 1}, "sticker": {}}))


if __name__ == "__main__":
    unittest.main()
