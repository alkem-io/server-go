import hashlib
import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest


HELPER = Path(__file__).with_name("coverage-diagnostics.py")


class CoverageDiagnosticsTests(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory()
        self.addCleanup(self.temp.cleanup)
        self.root = Path(self.temp.name)
        self.cache = self.root / ".cache"
        self.cache.mkdir()
        self.summary = self.root / "summary.md"

    def write_events(self, name, events):
        path = self.cache / name
        path.write_text("".join(json.dumps(event) + "\n" for event in events))
        return path

    def run_helper(self, coverage="failure"):
        result = subprocess.run(
            [sys.executable, "-B", str(HELPER), "--cache", str(self.cache),
             "--coverage-outcome", coverage],
            env={**os.environ, "GITHUB_STEP_SUMMARY": str(self.summary)},
            capture_output=True, text=True, check=False,
        )
        self.assertEqual(result.stderr, "")
        return result

    def names(self):
        return (self.cache / "failed-test-names.txt").read_text()

    def test_failures_include_subtests_and_packages_but_not_passing_output(self):
        self.write_events("default-cover.json", [
            {"Action": "output", "Package": "p", "Test": "TestA/case", "Output": "expected read denial\n"},
            {"Action": "output", "Package": "p", "Test": "TestPass", "Output": "passing noise\n"},
            {"Action": "fail", "Package": "p", "Test": "TestA/case"},
            {"Action": "fail", "Package": "p", "Test": "TestA"},
            {"Action": "fail", "Package": "p"},
        ])
        self.write_events("vips-cover.json", [
            {"Action": "output", "Package": "build", "Output": "undefined symbol\n"},
            {"Action": "fail", "Package": "build"},
            {"Action": "fail", "Package": "p", "Test": "TestA/case"},
        ])
        result = self.run_helper()
        self.assertEqual(result.returncode, 0)
        self.assertEqual(self.names().splitlines(), ["build [package]", "p [package]", "p TestA", "p TestA/case"])
        self.assertIn("expected read denial", result.stdout)
        self.assertIn("undefined symbol", result.stdout)
        self.assertNotIn("passing noise", result.stdout)

    def test_malformed_json_is_reported_without_losing_later_failures_or_inputs(self):
        raw = b'{"Action": "output"\nnull\n{"Action":"fail","Package":"p","Test":"TestLater"}\n'
        path = self.cache / "default-cover.json"
        path.write_bytes(raw)
        error = self.cache / "default-cover.err"
        error.write_bytes(b"compiler diagnostics\n")
        before = {p.name: hashlib.sha256(p.read_bytes()).hexdigest() for p in (path, error)}
        result = self.run_helper()
        self.assertEqual(result.returncode, 1)
        self.assertIn("INCOMPLETE JSON", result.stdout)
        self.assertIn("default-cover.json:1:", result.stdout)
        self.assertIn("default-cover.json:2:", result.stdout)
        self.assertIn("compiler diagnostics", result.stdout)
        self.assertEqual(self.names(), "p TestLater\n")
        self.assertEqual(before, {p.name: hashlib.sha256(p.read_bytes()).hexdigest() for p in (path, error)})

    def test_missing_coverage_run_does_not_invent_events_or_names(self):
        result = self.run_helper(coverage="skipped")
        self.assertEqual(result.returncode, 0)
        self.assertIn("make check-coverage outcome: skipped", result.stdout)
        self.assertIn("No coverage JSON event artifact found", result.stdout)
        self.assertIn("original step log", result.stdout)
        self.assertIn("names unavailable", self.names())
        self.assertEqual(list(self.cache.glob("*-cover.json")), [])
        self.assertEqual(list(self.cache.glob("*-cover.err")), [])

    def test_empty_or_no_fail_stream_does_not_claim_success(self):
        for events in ([], [{"Action": "pass", "Package": "p", "Test": "TestA"}]):
            with self.subTest(events=events):
                self.write_events("default-cover.json", events)
                result = self.run_helper()
                self.assertEqual(result.returncode, 0)
                self.assertIn("No fail events recorded", result.stdout)
                self.assertIn("not proof of success", result.stdout)

    def test_public_output_is_bounded_escaped_and_not_a_workflow_command(self):
        events = [{"Action": "fail", "Package": "p", "Test": f"Test{i:03}"} for i in range(100)]
        events += [{"Action": "output", "Package": "p", "Test": "Test000",
                    "Output": "\n".join(["::error::<script>" + "x" * 1000] * 100)}]
        self.write_events("default-cover.json", events)
        (self.cache / "default-cover.err").write_text("\n".join(f"stderr{i}" for i in range(50)))
        result = self.run_helper()
        self.assertEqual(result.returncode, 0)
        self.assertEqual(len(self.names().splitlines()), 100)
        self.assertIn("showing at most 40", result.stdout)
        self.assertIn("truncated", result.stdout)
        self.assertNotIn("stderr29", result.stdout)
        self.assertIn("stderr49", result.stdout)
        self.assertLess(len(result.stdout), 20000)
        self.assertTrue(all(line.startswith("coverage diagnostics: ") for line in result.stdout.splitlines()))
        summary = self.summary.read_text()
        self.assertNotIn("<script>", summary)
        self.assertIn("&lt;script&gt;", summary)
        self.assertEqual(summary, (self.cache / "coverage-diagnostics.md").read_text())


if __name__ == "__main__":
    unittest.main()
