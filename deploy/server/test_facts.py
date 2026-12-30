"""Run from this folder: python3 -m unittest test_facts"""

import json
import os
import tempfile
import time
import unittest
from unittest import mock

import facts

SERVICE = {
    "ControlGroup": "/user.slice/bot.service", "MemoryCurrent": "188166144", "MemoryMax": "2147483648", "CPUUsageNSec": "5000000000",
    "TasksCurrent": "24", "NRestarts": "1", "ActiveEnterTimestampMonotonic": "1000000",
}


class FactsTest(unittest.TestCase):
    def setUp(self):
        self.dir = tempfile.TemporaryDirectory()
        self.addCleanup(self.dir.cleanup)

    def path(self, *parts):
        p = os.path.join(self.dir.name, *parts)
        os.makedirs(os.path.dirname(p), exist_ok=True)
        return p

    def write(self, text, *parts):
        with open(self.path(*parts), "w", encoding="utf-8") as f:
            f.write(text)

    def test_usage_is_like_docker_stats(self):
        self.write("anon 1\ninactive_file 26406912\n", "cg", "user.slice", "bot.service", "memory.stat")
        with mock.patch.object(facts, "CGROUPS", os.path.join(self.dir.name, "cg")), mock.patch.object(facts, "show", return_value=SERVICE):
            got = facts.usage("user:bot.service", {"cpuNsec": 2_000_000_000}, 60)
            self.assertEqual((got["memory"], got["memoryMax"], got["cpuPercent"], got["tasks"], got["restarts"]), (161759232, 2147483648, 5.0, 24, 1))
            self.assertRegex(got["since"], r"^\d{4}-\d\d-\d\dT")
            # Restarted, first seen, or long ago: no CPU share rather than a wrong one.
            for before, elapsed in (({"cpuNsec": 9_000_000_000}, 60), ({}, 60), ({"cpuNsec": 1}, 7200)):
                self.assertNotIn("cpuPercent", facts.usage("user:bot.service", before, elapsed))

    def test_unset_values_are_left_out(self):
        unset = {"MemoryCurrent": "[not set]", "CPUUsageNSec": "[not set]", "TasksCurrent": "18446744073709551615", "ActiveEnterTimestampMonotonic": "0"}
        with mock.patch.object(facts, "show", return_value=unset):
            self.assertEqual(facts.usage("system:x.service", {}, 60), {"since": ""})
        with mock.patch.object(facts, "show", return_value={**SERVICE, "MemoryMax": "infinity"}):
            self.assertEqual(facts.usage("user:bot.service", {}, 60)["memoryMax"], 0)

    def test_a_timer_reports_its_job(self):
        def show(scope, name):
            return {"Unit": "job.service"} if name == "x.timer" else {"job.service": {"ExecMainStartTimestampMonotonic": "5000000", "Result": "exit-code"}}[name]

        with mock.patch.object(facts, "show", side_effect=show):
            got = facts.usage("user:x.timer", {}, 60)
        self.assertEqual(got["lastResult"], "exit-code")
        self.assertTrue(got["lastRun"])

    def test_a_folder_is_measured_once_a_day(self):
        self.write("x" * 5000, "app", "sub", "file")
        folder = os.path.join(self.dir.name, "app")
        first = facts.size_of(folder, {})
        self.assertGreaterEqual(first["size"], 4096)
        with mock.patch.object(facts, "folder_size") as walk:
            self.assertEqual(facts.size_of(folder, first), first)
            walk.assert_not_called()
            facts.size_of(folder, {**first, "sizeAt": time.time() - facts.SIZE_EVERY - 1})
            walk.assert_called_once()
        self.assertEqual(facts.size_of("/no/such/folder", {}), {})
        self.assertEqual(facts.size_of("relative", {}), {})

    def test_main_reads_what_it_wrote(self):
        self.write(json.dumps({"schema": 1, "id": "libs", "path": self.dir.name}), "services", "libs.json")
        self.write("{broken", "out", "facts.json")
        env = {"SERVICES_DIR": os.path.join(self.dir.name, "services"), "FACTS_FILE": self.path("out", "facts.json")}
        with mock.patch.dict(os.environ, env):
            for _ in range(2):
                self.assertEqual(facts.main(), 0)
        with open(env["FACTS_FILE"], encoding="utf-8") as f:
            doc = json.load(f)
        self.assertGreater(doc["services"]["libs"]["size"], 0)
        self.assertGreater(doc["measuredAt"], 0)


if __name__ == "__main__":
    unittest.main()
