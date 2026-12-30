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
import subprocess
import tempfile
import unittest
import zipfile
from datetime import datetime
from unittest import mock

import dragonfly_files as df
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


@unittest.skipUnless(shutil.which("rclone"), "needs rclone")
class EndToEndTest(unittest.TestCase):
    """Four local folders as accounts: a1 + a2 the library, b1 + b2 the mirror."""

    def setUp(self):
        self.tmp = tempfile.mkdtemp()
        self.accounts = {n: os.path.join(self.tmp, n) for n in ("a1", "a2", "b1", "b2")}
        conf = os.path.join(self.tmp, "rclone.conf")
        with open(conf, "w") as f:
            for name, path in self.accounts.items():
                os.makedirs(path)
                f.write(f"[{name}]\ntype = alias\nremote = {path}\n\n")
        state = os.path.join(self.tmp, "state")
        self.patches = [
            mock.patch.object(df, "RCLONE_CONF", conf),
            mock.patch.object(df, "STATE_DIR", state),
            mock.patch.object(df, "STATUS_FILE", os.path.join(state, "status.json")),
            mock.patch.object(df, "STATE_FILE", os.path.join(state, "state.json")),
            mock.patch.object(df, "LOCK_FILE", os.path.join(state, ".lock")),
            mock.patch.object(df, "CONFIG_FILE", os.path.join(self.tmp, "files.json")),
            mock.patch.object(df, "index_browser", lambda token=None: None),
            mock.patch.object(df, "notify", lambda text: None),
            mock.patch.dict(df._ENV, {}, clear=False),
        ]
        for p in self.patches:
            p.start()
        with open(df.CONFIG_FILE, "w") as f:
            # "lus" spreads files over the local folders, which share one disk.
            json.dump({"library": ["a1", "a2"], "mirror": ["b1", "b2"], "createPolicy": "lus"}, f)
        self.cfg = df.load_config(df.remote_types())
        df._ENV.update(df.remote_env(self.cfg))

    def tearDown(self):
        for p in reversed(self.patches):
            p.stop()
        shutil.rmtree(self.tmp)

    def put(self, path, data=b"x"):
        df.rcat(f"{df.LIBRARY}:{path}", data)

    def find(self, rel):
        """Which library or mirror folders hold Dragonfly/<rel>."""
        return [n for n, p in self.accounts.items() if os.path.exists(os.path.join(p, "Dragonfly", rel))]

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
        df.rclone("mkdir", f"{df.MIRROR}:.trash/2000-01-01")
        df.rcat(f"{df.MIRROR}:.trash/2000-01-01/old.jpg", b"old")
        df.prune_trash(self.cfg)
        self.assertEqual([d["Name"] for d in df.lsjson(f"{df.MIRROR}:.trash", "--dirs-only")], [datetime.now().strftime("%Y-%m-%d")])

    def test_mirror_refuses_mass_deletion(self):
        for i in range(5):
            self.put(f"Camera/p{i}.jpg", b"x")
        self.assertTrue(df.task_mirror(self.cfg)["ok"])
        for i in range(5):
            df.rclone("deletefile", f"{df.LIBRARY}:Camera/p{i}.jpg")
        cfg = dict(self.cfg, maxDelete=2)
        r = df.task_mirror(cfg)
        self.assertFalse(r["ok"], r)
        self.assertIn("more than 2 files", r["message"])
        self.assertEqual(df.read_status()["mirror"]["ok"], False)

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
