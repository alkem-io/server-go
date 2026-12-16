import os
import sys
import tempfile
import subprocess
import unittest
from unittest import mock

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))

import coverage_carry  # noqa: E402
from select_tests import MODULE, SHARDS  # noqa: E402


def profile(directory, shard, *lines):
    os.makedirs(directory, exist_ok=True)
    with open(os.path.join(directory, f"{shard}-cover.out"), "w", encoding="utf-8") as out:
        out.write("mode: atomic\n" + "".join(f"{MODULE}{line}\n" for line in lines))


class CoverageCarry(unittest.TestCase):
    def setUp(self):
        self.root = tempfile.TemporaryDirectory()
        self.addCleanup(self.root.cleanup)
        self.fresh = os.path.join(self.root.name, "fresh")
        self.stored = os.path.join(self.root.name, "stored")
        os.makedirs(self.fresh)
        for shard in SHARDS:
            profile(self.stored, shard, "internal/a/a.go:1.1,2.2 3 1", "internal/b/b.go:1.1,2.2 2 1")

    def lines(self, shard):
        with open(os.path.join(self.fresh, f"{shard}-cover.out"), encoding="utf-8") as profile_file:
            return profile_file.read().splitlines()

    def test_a_shard_that_did_not_run_gets_the_stored_profile_without_changed_files(self):
        profile(self.fresh, "rest", "internal/a/a.go:1.1,9.9 4 1")
        coverage_carry.complete(self.fresh, ["rest"], self.stored, {"internal/a/a.go"})
        self.assertEqual(self.lines("core-1"), ["mode: atomic", MODULE + "internal/b/b.go:1.1,2.2 2 1"])
        self.assertEqual(self.lines("rest"), ["mode: atomic", MODULE + "internal/a/a.go:1.1,9.9 4 1"])
        self.assertEqual(sorted(os.listdir(self.fresh)), sorted(f"{shard}-cover.out" for shard in SHARDS))

    def test_a_block_measured_by_several_binaries_is_one_line_covered_when_any_covers_it(self):
        for shard in SHARDS:
            profile(self.fresh, shard, "internal/a/a.go:1.1,2.2 3 0", "internal/a/a.go:1.1,2.2 3 5",
                    "internal/b/b.go:1.1,2.2 2 4", "internal/b/b.go:1.1,2.2 2 0")
        coverage_carry.complete(self.fresh, list(SHARDS), None, set())
        self.assertEqual(self.lines("rest"), ["mode: atomic", MODULE + "internal/a/a.go:1.1,2.2 3 5",
                                              MODULE + "internal/b/b.go:1.1,2.2 2 4"])

    def test_the_command_leaves_out_the_files_git_reports_changed_since_the_base(self):
        profile(self.fresh, "rest", "internal/a/a.go:1.1,9.9 4 1")
        asked = []

        def diff(command, **kwargs):
            asked.append(command)
            return b"internal/a/a.go\0docs/x.md\0"
        with mock.patch.object(subprocess, "check_output", diff):
            self.assertEqual(coverage_carry.main([self.fresh, '["rest"]', self.stored, "0" * 40]), 0)
        self.assertEqual(asked, [["git", "diff", "--name-only", "-z", "--no-renames", "0" * 40, "HEAD"]])
        self.assertEqual(self.lines("core-1"), ["mode: atomic", MODULE + "internal/b/b.go:1.1,2.2 2 1"])
        self.assertEqual(self.lines("rest"), ["mode: atomic", MODULE + "internal/a/a.go:1.1,9.9 4 1"])

    def test_the_command_fails_without_writing_when_the_diff_or_a_profile_cannot_be_read(self):
        profile(self.fresh, "rest", "internal/a/a.go:1.1,9.9 4 1")
        with mock.patch.object(subprocess, "check_output", mock.Mock(side_effect=subprocess.CalledProcessError(1, "git"))):
            self.assertEqual(coverage_carry.main([self.fresh, '["rest"]', self.stored, "0" * 40]), 1)
        self.assertEqual(coverage_carry.main([self.fresh, '["rest"]']), 1)  # three shards did not run, nothing stored
        self.assertEqual(coverage_carry.main([self.fresh]), 2)
        self.assertEqual(os.listdir(self.fresh), ["rest-cover.out"])

    def test_a_missing_or_unexpected_result_fails(self):
        with self.assertRaisesRegex(OSError, "rest-cover.out"):  # selected, no profile
            coverage_carry.complete(self.fresh, ["rest"], self.stored, set())
        profile(self.fresh, "rest", "internal/a/a.go:1.1,2.2 3 1")
        with self.assertRaisesRegex(ValueError, "not selected but has a profile"):
            coverage_carry.complete(self.fresh, [], self.stored, set())
        with self.assertRaisesRegex(ValueError, "no stored run"):
            coverage_carry.complete(self.fresh, ["rest"], None, set())
        os.remove(os.path.join(self.stored, "core-2-cover.out"))
        with self.assertRaisesRegex(OSError, "core-2-cover.out"):
            coverage_carry.complete(self.fresh, ["rest"], self.stored, set())
        with self.assertRaisesRegex(ValueError, "unknown shards"):
            coverage_carry.complete(self.fresh, ["rest", "other"], self.stored, set())


if __name__ == "__main__":
    unittest.main()
