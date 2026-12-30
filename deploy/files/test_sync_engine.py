"""Tests for syncing, its controls and what the Files page shows (see test_dragonfly_files.py)."""

import http.client
import json
import os
import re
import shutil
import subprocess
import threading
import time
import unittest
import urllib.error
import urllib.request
from datetime import datetime, timedelta
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from unittest import mock

import dragonfly_files as df
import files_control as control
import sync_engine as engine
from test_dragonfly_files import Accounts, free_port


class Files(Accounts):
    def library(self, path, account="a1"):
        return os.path.join(self.accounts[account], "Dragonfly", path)

    def write(self, path, data=b"x", account="a1", age=0):
        full = self.library(path, account)
        os.makedirs(os.path.dirname(full), exist_ok=True)
        with open(full, "wb") as f:
            f.write(data)
        if age:
            os.utime(full, (time.time() - age,) * 2)

    def move(self, old, new, account="a1"):
        os.makedirs(os.path.dirname(self.library(new, account)), exist_ok=True)
        os.rename(self.library(old, account), self.library(new, account))

    def sync(self, **kw):
        r = df.task_mirror(self.cfg, **kw)
        return r

    def trashed(self):
        return sorted(p.split("/", 2)[2] for p in self.under("mirror") if p.startswith(".trash/"))

    def mirrored(self):
        return sorted(p for p in self.under("mirror") if not p.startswith(".trash/"))


class RuleTest(Files):
    """Each row of "how it behaves" in docs/files.md."""

    def test_a_moved_file_is_moved_not_copied(self):
        for i in range(30):
            self.write(f"Camera/2026/12/p{i}.jpg", b"photo %d" % i, age=1000 + i)
        self.assertEqual(self.sync()["copied"], 30)
        inodes = {os.stat(self.library(p, a)).st_ino for p, a in self.under("mirror").items()}
        for i in range(29):
            self.move(f"Camera/2026/12/p{i}.jpg", f"Trips/Cape Coast/p{i}.jpg")
        self.move("Camera/2026/12/p29.jpg", "Trips/the best one.jpg")  # renamed too
        r = self.sync()
        self.assertEqual((r["ok"], r["moved"], r["copied"], r["deleted"]), (True, 30, 0, 0), r)
        self.assertEqual(self.mirrored(), sorted(self.under("library")))
        self.assertEqual({os.stat(self.library(p, a)).st_ino for p, a in self.under("mirror").items()}, inodes)  # the same files
        self.assertEqual(self.sync()["moved"], 0)

    def test_moves_are_not_deletions(self):
        for i in range(12):
            self.write(f"Camera/p{i}.jpg", b"photo %d" % i, age=1000 + i)
        cfg = self.cfg = {**self.cfg, "maxDelete": 5}
        self.sync()
        for i in range(12):
            self.move(f"Camera/p{i}.jpg", f"Sorted/p{i}.jpg")
        r = df.task_mirror(cfg)
        self.assertEqual((r["ok"], r["moved"], r["needs"]), (True, 12, []), r)

    def test_look_alikes_are_copied_not_moved(self):
        self.write("Notes/a.txt", b"one", age=1000)
        self.write("Notes/b.txt", b"two", age=1000)
        os.utime(self.library("Notes/b.txt"), (1, os.stat(self.library("Notes/a.txt")).st_mtime))
        self.sync()
        self.move("Notes/a.txt", "Old/c.txt")
        self.move("Notes/b.txt", "Old/d.txt")
        r = self.sync()
        self.assertEqual((r["moved"], r["copied"], r["deleted"]), (0, 2, 2), r)
        with open(self.library("Old/c.txt", self.under("mirror")["Old/c.txt"]), "rb") as f:
            self.assertEqual(f.read(), b"one")

    def test_a_changed_file_replaces_its_copy(self):
        self.write("Notes/a.txt", b"one", age=1000)
        self.sync()
        self.write("Notes/a.txt", b"two")  # the same size
        r = self.sync()
        self.assertEqual((r["ok"], r["copied"]), (True, 1), r)
        with open(self.library("Notes/a.txt", self.under("mirror")["Notes/a.txt"]), "rb") as f:
            self.assertEqual(f.read(), b"two")
        self.assertEqual(self.trashed(), ["Notes/a.txt"])

    def test_added_to_a_mirror_comes_into_the_library(self):
        self.write("Camera/a.jpg", b"a")
        self.sync()
        self.write("Music/song.mp3", b"song", account="b2")
        r = self.sync()
        self.assertEqual((r["ok"], r["adopted"], r["deleted"]), (True, 1, 0), r)
        self.assertIn("Music/song.mp3", self.under("library"))
        self.assertIn("Music/song.mp3", self.mirrored())
        r = self.sync()
        self.assertEqual((r["adopted"], r["copied"], r["deleted"]), (0, 0, 0), r)
        os.unlink(self.library("Music/song.mp3", self.under("library")["Music/song.mp3"]))  # and deleting it counts
        self.assertEqual(self.sync()["deleted"], 1)
        self.assertEqual(self.trashed(), ["Music/song.mp3"])

    def test_a_mirror_is_repaired(self):
        for n in ("deleted", "edited", "moved"):
            self.write(f"Docs/{n}.txt", b"right", age=1000)
        self.sync()
        where = self.under("mirror")
        os.unlink(self.library("Docs/deleted.txt", where["Docs/deleted.txt"]))
        self.write("Docs/edited.txt", b"wrong", account=where["Docs/edited.txt"])
        self.move("Docs/moved.txt", "Docs/elsewhere.txt", account=where["Docs/moved.txt"])
        r = self.sync()
        self.assertTrue(r["ok"], r)
        self.assertTrue({"Docs/deleted.txt", "Docs/edited.txt", "Docs/moved.txt"} <= set(self.mirrored()))
        with open(self.library("Docs/edited.txt", self.under("mirror")["Docs/edited.txt"]), "rb") as f:
            self.assertEqual(f.read(), b"right")
        self.assertIn("Docs/edited.txt", self.trashed())

    def test_a_provider_that_changes_times_is_not_fought(self):
        self.write("Docs/a.txt", b"right", age=1000)
        self.sync()
        copies = []
        for i in range(4):
            os.utime(self.library("Docs/a.txt", self.under("mirror")["Docs/a.txt"]), (1, 1000 + i * 1000))
            copies.append(self.sync()["copied"])
        self.assertEqual(copies, [1, 0, 0, 0])

    def test_a_google_document_stays_the_original(self):
        """rclone lists Google documents without a size and exports them when copied."""
        self.write("Camera/a.jpg", b"a", age=1000)
        self.sync()
        self.write("Docs/plan.docx", b"exported", account="b1", age=1000)
        self.write("Docs/old.docx", b"exported too", account="b1", age=1000)
        real = engine.listing

        def listing(name, root):
            out = real(name, root)
            return {p: {**f, "size": -1} if name == "b1" and p.endswith(".docx") else f for p, f in out.items()}
        with mock.patch.object(engine, "listing", listing):
            self.assertEqual(self.sync()["adopted"], 2)
            for _ in range(2):  # its export has another size than it: nothing to do about that
                r = self.sync()
                self.assertEqual((r["copied"], r["adopted"], r["deleted"]), (0, 0, 0), r)
            self.write("Docs/plan.docx", b"exported, edited in Drive", account="b1")
            r = self.sync()
            self.assertEqual((r["copied"], r["adopted"], r["deleted"]), (0, 1, 0), r)
            where = self.under("library")["Docs/plan.docx"]
            with open(self.library("Docs/plan.docx", where), "rb") as f:
                self.assertEqual(f.read(), b"exported, edited in Drive")
            self.assertEqual(self.sync()["adopted"], 0)
            self.move("Docs/plan.docx", "Trips/plan.docx", account=where)  # it's moved in Drive, not replaced
            r = self.sync()
            self.assertEqual((r["moved"], r["copied"], r["deleted"], self.trashed()), (1, 0, 0, []), r)
            self.assertEqual(self.under("mirror")["Trips/plan.docx"], "b1")
            self.write("Trips/plan.docx", b"your own version", account=where)  # edited in the library: that counts
            r = self.sync()
            self.assertEqual((r["copied"], self.trashed()), (1, ["Trips/plan.docx"]), r)

    def test_files_elsewhere_are_left_alone(self):
        for n in ("a1", "b1"):
            with open(os.path.join(self.accounts[n], "mine.txt"), "w") as f:
                f.write(n)
        self.write("Camera/a.jpg")
        self.sync()
        for n, others in (("a1", ("a2", "b1", "b2")), ("b1", ("a1", "a2", "b2"))):
            self.assertTrue(os.path.exists(os.path.join(self.accounts[n], "mine.txt")))
        self.assertFalse(os.path.exists(os.path.join(self.accounts["b2"], "mine.txt")))

    def test_an_account_that_cannot_be_listed_loses_nothing(self):
        """It answers its check, then fails in the middle of the sync."""
        for i in range(4):
            self.write(f"Camera/p{i}.jpg", b"%d" % i)
            self.write(f"Camera/q{i}.jpg", b"%d" % i, account="a2")
        self.sync()
        os.unlink(self.library("Camera/p0.jpg"))
        real = engine.listing

        def listing(name, root):
            if name == "a2":
                raise df.RcloneError("HTTP error 403 something odd")
            return real(name, root)
        with mock.patch.object(engine, "listing", listing):
            r = self.sync()
        self.assertEqual((r["ok"], r["deleted"]), (True, 1), r)  # a1's deletion still counts
        self.assertEqual(self.trashed(), ["Camera/p0.jpg"])
        self.assertEqual(self.states()["a2"], "paused")
        self.assertEqual(len([m for m in self.sent if "a2 is paused" in m]), 1)

    def test_what_arrives_during_a_sync_is_not_called_safe(self):
        self.write("Camera/a.jpg")
        before = time.time()
        self.sync()
        self.assertLess(df.read_state()["server"]["mirrorAt"], before)
        # Something not copied: the phone isn't told anything new.
        stamp = df.read_state()["server"]["mirrorAt"]
        self.write("Camera/b.jpg", b"b")
        with mock.patch.object(engine, "CLOCK_MARGIN", -1000), mock.patch.object(df.time, "sleep"):
            real = engine.rc

            def rc(path, *a, **kw):
                if path == "operations/copyfile":
                    os.unlink(self.library("Camera/b.jpg"))  # moved away just before its turn
                return real(path, *a, **kw)
            with mock.patch.object(engine, "rc", rc):
                r = self.sync()
        self.assertEqual((r["ok"], r["skipped"]), (True, 1), r)
        self.assertFalse(df.read_state().get("mirrorPaused"))  # not taken for a refusal
        self.assertEqual(df.read_state()["server"]["mirrorAt"], stamp)


class AskFirstTest(Files):
    def test_many_removals_wait_for_an_answer(self):
        self.cfg = df._config["cfg"] = {**self.cfg, "maxDelete": 2}
        self.addCleanup(df._config.update, cfg=None)
        for i in range(5):
            self.write(f"Camera/p{i}.jpg", b"%d" % i)
        self.sync()
        for i in range(5):
            os.unlink(self.library(f"Camera/p{i}.jpg"))
        self.write("Camera/new.jpg", b"new")
        r = self.sync()
        self.assertEqual((r["ok"], r["copied"], r["deleted"]), (True, 1, 0), r)  # everything else goes on
        need = engine.read_plan()["needs"][0]
        self.assertEqual((need["kind"], need["count"]), ("removals", 5))
        self.sync()
        self.assertEqual(len([m for m in self.sent if "needs your answer" in m]), 1)  # asked once
        with self.assertRaises(control.Refusal):
            control.decide("0" * 16, "remove")
        self.assertIn("trash", control.decide(need["sig"], "remove"))
        r = self.sync()
        self.assertEqual((r["deleted"], engine.read_plan()["needs"]), (5, []), r)

    def test_keeping_them_brings_them_back(self):
        self.cfg = df._config["cfg"] = {**self.cfg, "maxDelete": 2}
        self.addCleanup(df._config.update, cfg=None)
        for i in range(5):
            self.write(f"Camera/p{i}.jpg", b"%d" % i)
        self.sync()
        for i in range(5):
            os.unlink(self.library(f"Camera/p{i}.jpg"))
        self.sync()
        control.decide(engine.read_plan()["needs"][0]["sig"], "keep")
        r = self.sync()
        self.assertEqual((r["adopted"], r["deleted"]), (5, 0), r)
        self.assertEqual(len(self.under("library")), 5)

    def test_an_account_that_shows_nothing_is_not_believed(self):
        for i in range(25):
            self.write(f"Camera/p{i}.jpg", b"%d" % i)
        self.sync()
        shutil.rmtree(os.path.join(self.accounts["a1"], "Dragonfly"))
        r = self.sync()
        self.assertEqual(r["deleted"], 0, r)
        self.assertIn("a1 shows none", r["needs"][0]["why"])

    def test_before_there_is_a_record_nothing_is_removed(self):
        self.write("Camera/a.jpg", b"a")
        self.write("Camera/a.jpg", b"a", account="b1")
        self.write("Old/only here.jpg", b"o", account="b1")
        r = self.sync()
        self.assertEqual((r["ok"], r["copied"], r["adopted"], r["deleted"]), (True, 0, 0, 0), r)
        self.assertEqual(r["needs"][0]["kind"], "unknown")
        r = self.sync()  # it stays a question
        self.assertEqual((r["adopted"], r["deleted"], r["needs"][0]["count"]), (0, 0, 1), r)

    def test_a_check_changes_nothing(self):
        self.write("Camera/a.jpg", b"a")
        r = engine.task_sync(self.cfg, mode="check", by="you")
        self.assertTrue(r["ok"], r)
        self.assertEqual(self.under("mirror"), {})
        plan = engine.read_plan()
        self.assertEqual((plan["copies"]["count"], plan["copies"]["sample"][0]["from"]), (1, "a1"))
        self.assertIsNone(df.read_state().get("mirrorAt"))
        self.assertEqual(engine.read_manifest()["files"], {})  # only that the mirror was empty

    def test_added_to_an_empty_mirror_after_a_check_needs_no_question(self):
        engine.task_sync(self.cfg, mode="check", by="you")
        self.write("Trips/a.jpg", b"a", account="b1")
        r = self.sync()
        self.assertEqual((r["ok"], r["adopted"], r["needs"]), (True, 1, []), r)
        # With something there already, a check records nothing: it stays a question.
        os.unlink(os.path.join(df.STATE_DIR, "manifest.json"))
        self.write("Old/b.jpg", b"b", account="b1")
        engine.task_sync(self.cfg, mode="check", by="you")
        self.assertIsNone(engine.read_manifest())


class ControlTest(Files):
    def setUp(self):
        super().setUp()
        df._config["cfg"] = self.cfg
        self.addCleanup(df._config.update, cfg=None)

    def slow(self):
        """1 MB/s, and files that take a few seconds."""
        engine.rc("core/bwlimit", rate="1M")
        for i in range(4):
            self.write(f"Camera/v{i}.mp4", os.urandom(1500_000))

    def start(self):
        out = []
        t = threading.Thread(target=lambda: out.append(self.sync(by="you")))
        t.start()
        self.addCleanup(t.join)
        deadline = time.time() + 20
        while not engine.read_run().get("active"):
            self.assertLess(time.time(), deadline)
            time.sleep(0.05)
        return t, out

    def test_live_progress_then_stop(self):
        self.slow()
        t, out = self.start()
        time.sleep(1.2)
        run = control.view(self.cfg)["run"]
        a = run["active"][0]
        self.assertEqual((run["step"], run["totalFiles"], a["from"], a["to"][0]), ("copying", 4, "a1", "b"))
        self.assertGreater(a["bytes"], 0)
        self.assertEqual(run["totalBytes"], 6_000_000)
        began = time.time()
        control.stop()
        t.join(10)
        self.assertLess(time.time() - began, 5)
        self.assertEqual((out[0]["ok"], out[0]["halted"]), (False, "stop"), out)
        self.assertFalse([m for m in self.sent if "attention" in m])  # your own doing isn't an error
        self.assertFalse([p for p in self.under("mirror") if ".partial" in p])
        engine.rc("core/bwlimit", rate="off")
        self.assertTrue(self.sync()["ok"])
        self.assertEqual(len(self.mirrored()), 4)

    def test_pause_finishes_the_files_in_progress(self):
        self.slow()
        t, out = self.start()
        self.assertIn("finish first", control.pause("1h"))
        t.join(20)
        self.assertEqual((out[0]["halted"], out[0]["copied"]), ("pause", 2), out)
        self.assertEqual(engine.read_plan()["copies"]["count"], 2)  # what is left
        state = df.read_state()
        self.assertEqual(engine.next_sync(self.cfg, state)[0], None)
        self.assertEqual(state["server"]["hold"], True)
        with self.assertRaises(control.Refusal):
            control.sync()
        control.resume()
        self.assertIn("carrying on", engine.next_sync(self.cfg, df.read_state())[1])
        engine.rc("core/bwlimit", rate="off")
        self.assertEqual(self.sync()["copied"], 2)

    def test_a_restart_carries_on_once(self):
        with mock.patch.object(engine, "finish", side_effect=KeyboardInterrupt), self.assertRaises(KeyboardInterrupt):
            self.sync()  # killed
        self.assertTrue(control.running())
        df.after_a_restart()
        self.assertFalse(control.running())
        self.assertIn("restart", df.read_state()["syncWanted"]["why"])
        df._write_json(os.path.join(df.STATE_DIR, "run.json"), {"state": "running", "mode": "sync"})
        df.after_a_restart()
        self.assertIsNone(df.read_state()["syncWanted"])
        self.assertGreater(engine.next_sync(self.cfg, df.read_state())[0], time.time() + 1)

    def test_resume_never_clears_a_refusal(self):
        df.update_state(accounts={"a1": {"state": "paused", "error": "403"}}, mirrorPaused="syncing: 403")
        control.pause()
        self.assertIn("Still paused to protect", df.command("resume"))
        state = df.read_state()
        self.assertEqual((state["hold"], state["mirrorPaused"], state["accounts"]["a1"]["state"]), (None, "syncing: 403", "paused"))
        with self.assertRaises(control.Refusal):
            control.sync()
        self.assertIn("a1: tried once more", df.command("resume"))  # the second, deliberate one

    def test_pause_until(self):
        now = datetime(2026, 12, 30, 17, 0)
        at = lambda text: control.parse_until(text, self.cfg, now)  # noqa: E731
        self.assertIsNone(at(""))
        self.assertEqual(at("90m"), (now + timedelta(minutes=90)).timestamp())
        self.assertEqual(at("tonight"), datetime(2026, 12, 31, 3, 0).timestamp())
        self.assertEqual(at("tomorrow"), datetime(2026, 12, 31, 8, 0).timestamp())
        for bad in ("soon", "0h", "-1h", "9999h"):
            with self.assertRaises(control.Refusal):
                at(bad)

    def test_a_pause_ends_by_itself_and_reminds(self):
        control.pause("1h")
        df.mind_the_pause(df.read_state())
        self.assertTrue(df.read_state()["hold"])
        df.update_state(hold={"since": 1, "until": time.time() - 1})
        df.mind_the_pause(df.read_state())
        self.assertIsNone(df.read_state()["hold"])
        df.update_state(hold={"since": time.time() - 4 * 86400, "until": None, "reminded": None})
        df.mind_the_pause(df.read_state())
        df.mind_the_pause(df.read_state())
        self.assertEqual(len([m for m in self.sent if "has been paused for 4 days" in m]), 1)

    def test_when_the_next_sync_is(self):
        now = datetime(2026, 12, 30, 17, 0)
        ts = lambda h, m=0: now.replace(hour=h, minute=m)  # noqa: E731
        done = {"mirrorAt": df.iso(ts(10).astimezone(df.timezone.utc))}
        self.assertEqual(engine.next_sync(self.cfg, done, now), (datetime(2026, 12, 31, 3).timestamp(), "the nightly sync"))
        busy = {**done, "changedAt": ts(16, 50).timestamp(), "changedWhat": "new things"}
        self.assertEqual(engine.next_sync(self.cfg, busy, now), (ts(17, 20).timestamp(), "new things"))  # quiet for 30 minutes
        recent = {**busy, "mirrorAt": df.iso(ts(16).astimezone(df.timezone.utc))}
        self.assertEqual(engine.next_sync(self.cfg, recent, now)[0], ts(19).timestamp())  # at most every 3 hours
        self.assertEqual(engine.next_sync({**self.cfg, "syncAfterMinutes": 0}, busy, now)[1], "the nightly sync")
        self.assertEqual(engine.next_sync(self.cfg, {}, now)[0], now.timestamp())

    def test_restore(self):
        self.write("Camera/a.jpg", b"precious")
        self.sync()
        os.unlink(self.library("Camera/a.jpg"))
        self.sync()
        files = control.trash(self.cfg)["files"]
        self.assertEqual([(f["name"], f["daysLeft"]) for f in files], [("Camera/a.jpg", 30)])
        control.restore(files)
        df.syncing({**self.cfg, "mirrorHour": 3})
        self.assertEqual(list(self.under("library")), ["Camera/a.jpg"])
        self.assertEqual(self.mirrored(), ["Camera/a.jpg"])
        self.assertEqual(control.trash(self.cfg)["files"], [])
        for bad in ([], [{"account": "a1", "path": "2026-12-30/x"}], [{"account": "b1", "path": "2026-12-30/../../x"}], [{"account": "b1", "path": "x"}]):
            with self.assertRaises(control.Refusal):
                control.restore(bad)

    def test_telegram_buttons(self):
        sent = []
        with mock.patch.dict(os.environ, {"TELEGRAM_CHAT_ID": "1"}), mock.patch.object(df, "tg_api", lambda *a, **k: sent.append(a)):
            df.pressed({"id": "q", "data": "pause", "message": {"chat": {"id": 2}}})  # someone else
            self.assertEqual((sent, df.read_state().get("hold")), ([], None))
            df.pressed({"id": "q", "data": "pause 1h", "message": {"chat": {"id": 1}}})
        self.assertTrue(df.read_state()["hold"]["until"])
        self.assertIn("Resume", sent[1][1]["reply_markup"])
        self.assertIn("Files: Paused", sent[1][1]["text"])

    def test_telegram_commands_say_they_are_about_files(self):
        say = lambda text: df.save_message(self.cfg, {"date": 1, "chat": {"id": 1}, "text": text})  # noqa: E731
        self.assertIn("Files: Paused until", say("/files_pause 1h"))
        self.assertIn("Files: Resumed", say("/files_resume@my_server_bot"))
        self.assertIn("Dragonfly Files", say("/files"))
        for name in df.COMMANDS:
            self.assertIn(name, say("/help"))
        self.assertIn("is now /files_pause", say("/pause"))  # the names of 2.4 do nothing by themselves
        self.assertIn("don't know /filesync", say("/filesync"))
        self.assertIsNone(df.read_state()["hold"])

    def test_telegram_menu_keeps_other_commands(self):
        have, sent = [{"command": "uptime", "description": "Yours"}, {"command": "files_old", "description": "Gone"}], []

        def api(method, params=None, **k):
            sent.append(method)
            if method == "setMyCommands":
                have[:] = json.loads(params["commands"])
            return list(have)
        with mock.patch.object(df, "tg_api", api):
            df.offer_commands()
            df.offer_commands()  # nothing new: nothing sent
        self.assertEqual(sent, ["getMyCommands", "setMyCommands", "getMyCommands"])
        self.assertEqual([c["command"] for c in have], ["uptime", *[n[1:] for n in df.COMMANDS]])
        self.assertTrue(all(1 <= len(c["description"]) <= 256 for c in have))
        with mock.patch.object(df, "tg_api", side_effect=OSError("no")) as refused:
            df.offer_commands()
        self.assertEqual(refused.call_count, 1)

    def test_who_paused(self):
        for run, by in ((lambda: df.main(["x", "pause", "1h"]), "the command line"), (lambda: df.command("pause"), "Telegram"), (control.pause, "you")):
            run()
            self.assertEqual((df.read_state()["hold"]["by"], df.read_activity("limit=1")["entries"][0]["by"]), (by, by))

    def test_the_api(self):
        port = free_port()
        self.assertIsNone(control.serve(f"127.0.0.1:{port}"))  # no token, no API
        with mock.patch.dict(os.environ, {"FILES_CONTROL_TOKEN": "t0ken"}):
            server = control.serve(f"127.0.0.1:{port}")
        self.addCleanup(server.server_close)
        self.addCleanup(server.shutdown)

        def call(path, body=None, token="t0ken"):
            req = urllib.request.Request(f"http://127.0.0.1:{port}{path}", None if body is None else json.dumps(body).encode(), {"Authorization": f"Bearer {token}"})
            try:
                with urllib.request.urlopen(req) as r:
                    return r.status, json.load(r)
            except urllib.error.HTTPError as e:
                return e.code, json.load(e)
        for token in ("", "wrong"):
            self.assertEqual(call("/state", token=token)[0], 401)
            self.assertEqual(call("/pause", {}, token=token)[0], 401)
        with mock.patch.object(engine, "rc", side_effect=AssertionError("showing the page contacted an account")):
            code, state = call("/state")
            self.assertEqual((code, state["running"], state["hold"]), (200, False, None))
            self.assertEqual(call("/pause", {"for": "1h"})[0], 200)
            self.assertTrue(call("/state")[1]["hold"]["until"])
            self.assertEqual(call("/sync", {})[0], 409)
            self.assertEqual(call("/resume", {})[0], 200)
            self.assertEqual(call("/sync", {})[0], 200)
            self.assertEqual(call("/event", {"action": "move", "from": "/Library/Camera", "to": "/Library/Trips", "names": ["a.jpg"]})[0], 200)
            self.assertEqual(call("/nope", {})[0], 404)
        self.assertTrue(df.read_state()["changedAt"])
        self.assertIn("You moved a.jpg from /Library/Camera to /Library/Trips", [e["text"] for e in call("/activity?kind=you")[1]["entries"]])
        df.update_state(changedAt=None)
        call("/event", {"action": "remove", "from": "/gdrive/Private", "names": ["x"]})  # not part of the library or mirror
        self.assertIsNone(df.read_state()["changedAt"])


class Provider(BaseHTTPRequestHandler):
    """A cloud account that can start refusing, in front of rclone's own WebDAV server."""
    protocol_version = "HTTP/1.1"
    upstream, refuse, contacts = 0, None, []

    def log_message(self, *a):
        pass

    def any(self):
        cls = type(self)
        cls.contacts.append(self.command)
        body = self.rfile.read(int(self.headers.get("Content-Length") or 0))
        if cls.refuse and self.command in cls.refuse[1]:
            self.send_response(cls.refuse[0])
            self.send_header("Content-Length", "0")
            self.end_headers()
            return
        c = http.client.HTTPConnection("127.0.0.1", cls.upstream)
        c.request(self.command, self.path, body, {k: v for k, v in self.headers.items() if k.lower() not in ("host", "transfer-encoding")})
        r = c.getresponse()
        data = r.read()
        c.close()
        self.send_response(r.status)
        for k, v in r.getheaders():
            if k.lower() not in ("content-length", "transfer-encoding", "connection"):
                self.send_header(k, v)
        self.send_header("Content-Length", str(len(data)))
        self.end_headers()
        self.wfile.write(data)

    do_GET = do_PUT = do_PROPFIND = do_MKCOL = do_MOVE = do_DELETE = do_HEAD = do_OPTIONS = do_PROPPATCH = any


class RefusalTest(Files):
    """AGENTS.md: a refusal is final. b1 is a provider that counts every contact."""

    def setUp(self):
        super().setUp()
        store, port, front = os.path.join(self.tmp, "cloud"), free_port(), free_port()
        os.makedirs(store)
        self.cloud = subprocess.Popen(["rclone", "serve", "webdav", store, "--addr", f"127.0.0.1:{port}"], stderr=subprocess.DEVNULL)
        self.addCleanup(self.cloud.wait)
        self.addCleanup(self.cloud.kill)
        self.provider = type("P", (Provider,), {"upstream": port, "contacts": [], "refuse": None})
        server = ThreadingHTTPServer(("127.0.0.1", front), self.provider)
        server.daemon_threads = True
        threading.Thread(target=server.serve_forever, daemon=True).start()
        self.addCleanup(server.server_close)
        self.addCleanup(server.shutdown)
        with open(df.RCLONE_CONF) as f:
            conf = re.sub(r"\[b1\]\n.*\n.*\n", f"[b1]\ntype = webdav\nurl = http://127.0.0.1:{front}\nvendor = rclone\n", f.read())
        with open(df.RCLONE_CONF, "w") as f:
            f.write(conf)
        with open(df.CONFIG_FILE, "w") as f:
            json.dump({"library": ["a1", "a2"], "mirror": ["b1"]}, f)
        self.cfg = df._config["cfg"] = df.load_config(df.remote_types())
        self.addCleanup(df._config.update, cfg=None)
        self.serve()
        for _ in range(50):
            try:
                http.client.HTTPConnection("127.0.0.1", port).request("GET", "/")
                break
            except OSError:
                time.sleep(0.1)

    def contacts_after(self, code, methods, hours=72):
        """Let the service's clock run on for days after the refusal, and count."""
        self.provider.refuse = (code, methods)
        self.sync()
        self.assertTrue(control.protected(df.read_state()))
        self.provider.contacts.clear()
        real, start = time.time, time.time()
        clock, conf = [start], df.remote_sections()
        with mock.patch.object(df.time, "time", lambda: clock[0]), mock.patch.object(df, "remote_sections", lambda: conf):
            for _ in range(hours * 2):
                clock[0] += 1800
                df.refresh_accounts(self.cfg)
                df.changed("something new")
                df.syncing(self.cfg)
        self.assertGreater(clock[0], real())
        return list(self.provider.contacts)

    def test_a_refused_upload_is_never_retried(self):
        self.write("Camera/a.jpg", b"a")
        self.assertTrue(self.sync()["ok"])
        for i in range(5):
            self.write(f"Camera/n{i}.jpg", b"n")
        self.assertEqual(self.contacts_after(403, ("PUT",)), [])
        self.assertEqual(len([m for m in self.sent if "paused" in m]), 1, self.sent)
        state = df.read_state()
        self.assertFalse([t for t in ("phone", "organize", "server", "health", "search") if df.allowed(t, state)])
        with self.assertRaises(control.Refusal):
            control.sync()
        self.provider.refuse = None  # you dealt with it
        control.carry_on()
        self.assertEqual(self.sync(by="you")["copied"], 5)

    def test_a_refused_listing_is_never_retried(self):
        self.write("Camera/a.jpg", b"a")
        self.assertTrue(self.sync()["ok"])
        self.write("Camera/b.jpg", b"b")
        self.assertEqual(self.contacts_after(429, ("PROPFIND",)), [])
        self.assertEqual(self.states()["b1"], "paused")

    def test_a_refused_upload_ends_the_sync_at_once(self):
        self.write("Camera/a.jpg", b"a")
        self.sync()
        for i in range(20):
            self.write(f"Camera/n{i}.jpg", b"n")
        self.provider.refuse = (401, ("PUT",))
        self.provider.contacts.clear()
        self.sync()
        # The two in progress (rclone's own second try included), and no others.
        self.assertLessEqual(self.provider.contacts.count("PUT"), 2 * engine.AT_ONCE)

    def test_silence_is_tried_a_few_times_then_paused(self):
        self.write("Camera/a.jpg", b"a")
        self.assertTrue(self.sync()["ok"])
        self.provider.refuse = (503, ("PUT",))
        for i in range(5):
            self.write(f"Camera/n{i}.jpg", b"n")
        puts, clock = [], [time.time()]
        with mock.patch.object(df.time, "time", lambda: clock[0]):
            for _ in range(96):
                before = self.provider.contacts.count("PUT")
                df.syncing(self.cfg)
                if self.provider.contacts.count("PUT") > before:
                    puts.append(round((clock[0] - time.monotonic()) / 3600))
                clock[0] += 1800
        self.assertEqual(len(puts), 4, puts)  # the first, and three more
        self.assertIn("no answer in 4 tries", df.read_state()["mirrorPaused"])

    def test_a_sync_signs_in_to_nothing(self):
        self.write("Camera/a.jpg", b"a")
        self.sync()
        self.write("Camera/b.jpg", b"b")
        with mock.patch.object(df, "pace") as pace, mock.patch.object(df, "server_file"):
            self.recheck()
            self.assertTrue(self.sync()["ok"])
        pace.assert_not_called()  # every rclone that would sign in goes through pace


class SearchTest(Files):
    """The search index, with a stand-in for OpenList's API."""

    def run_search(self, progress, steps=1):
        calls = []

        def api(method, path, body=None, token=None, timeout=20):
            calls.append((path, body))
            if path == "/api/admin/index/progress":
                return progress
            if path == "/api/fs/list" and "gone" in body["path"]:
                raise RuntimeError("object not found")
            return {}
        with mock.patch.object(df, "ol_call", api), mock.patch.object(df, "ol_login", lambda: "t"):
            for _ in range(steps):
                df.task_search(self.cfg)
        return [c for c in calls if c[0].startswith("/api/admin/index/") and "progress" not in c[0]]

    def test_an_empty_index_is_not_called_ready(self):
        df.refresh_accounts(self.cfg)
        self.assertEqual(len(self.run_search({"is_done": True, "obj_count": 0})), 1)
        self.assertEqual(df.read_state()["search"]["state"], "building")
        self.run_search({"is_done": True, "obj_count": 0, "error": ""})
        self.assertEqual(df.read_state()["search"]["state"], "failed")
        self.assertEqual(self.run_search({"is_done": True, "obj_count": 0}, 3), [])  # not hammered
        df.update_state(searchRetryAt=1)
        self.assertEqual(len(self.run_search({"is_done": True, "obj_count": 0})), 1)
        self.run_search({"is_done": True, "obj_count": 42})
        self.assertEqual((df.read_state()["search"]["state"], df.read_state()["search"]["items"]), ("ok", 42))
        self.assertEqual(self.run_search({"is_done": True, "obj_count": 42}, 3), [])

    def test_a_build_cut_short_by_a_restart_is_done_again(self):
        df.refresh_accounts(self.cfg)
        self.run_search({"is_done": True})
        df.after_a_restart()  # OpenList then calls it done, with only some of the accounts
        self.assertEqual(self.run_search({"is_done": True, "obj_count": 12}), [("/api/admin/index/build", {})])
        self.assertEqual(df.read_state()["search"]["state"], "building")
        self.run_search({"is_done": True, "obj_count": 42})
        df.after_a_restart()
        self.assertEqual(self.run_search({"is_done": True, "obj_count": 42}), [])

    def test_only_what_changed_is_renewed(self):
        df.refresh_accounts(self.cfg)
        self.run_search({"is_done": True})
        self.run_search({"is_done": True, "obj_count": 42})
        df.search_touched(["/Library/Trips", "/Library/Trips/x", "/Library/Camera/gone"])
        self.assertEqual(self.run_search({"is_done": True}), [("/api/admin/index/update", {"paths": ["/Library/Camera", "/Library/Trips"], "max_depth": 20})])
        self.assertEqual(self.run_search({"is_done": True}), [])

    def test_same_settings(self):
        self.assertTrue(df.same_settings('{"b":1,"a":"x","own":true}', '{"a": "x", "b": 1}'))
        self.assertFalse(df.same_settings('{"a":"y"}', '{"a": "x"}'))
        self.assertFalse(df.same_settings("nonsense", '{"a": "x"}'))


class ActivityTest(Files):
    def test_the_list(self):
        self.write("Camera/a.jpg")
        self.sync(by="you")
        self.sync()  # nothing to do: not worth a line
        entries = df.read_activity("")["entries"]
        self.assertEqual([(e["kind"], e["text"]) for e in entries], [("sync", "Sync finished: 1 copied")])
        f = entries[0]["files"][0]
        self.assertEqual((f["path"], f["from"], f["to"]), ("Camera/a.jpg", "a1", "b1"))
        with mock.patch.object(df, "ACTIVITY_MAX", 2000):
            for i in range(50):
                df.activity("you", f"thing {i}")
        self.assertLess(os.path.getsize(os.path.join(df.STATE_DIR, "activity.jsonl")), 2500)
        self.assertEqual(df.read_activity("limit=1")["entries"][0]["text"], "thing 49")


if __name__ == "__main__":
    unittest.main()
