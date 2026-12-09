import contextlib
import io
from pathlib import Path
import sys
import tempfile
import unittest
from unittest.mock import patch

from tools.gates import evaluator_pending as gate


class EvaluatorPendingTest(unittest.TestCase):
    def test_only_exact_failed_subtest_with_signature_is_admitted(self):
        events = [
            {"Action": "start", "Package": "pkg"},
            {"Action": "output", "Package": "pkg", "Test": "Test/child", "Output": "SQLSTATE 22P03"},
            {"Action": "fail", "Package": "pkg", "Test": "Test/child"},
            {"Action": "output", "Package": "pkg", "Test": "Test", "Output": "--- FAIL: Test"},
            {"Action": "fail", "Package": "pkg", "Test": "Test"},
            {"Action": "fail", "Package": "pkg"},
        ]
        failures = gate.go_failures(events, 1)
        with contextlib.redirect_stdout(io.StringIO()):
            pending = {"pkg Test/child": ""}
            self.assertFalse(gate.compare(pending, failures))
            self.assertTrue(gate.compare({"pkg Test": ""}, failures))
            self.assertTrue(gate.compare(pending, {"pkg Test/child": "retired stream head"}))
            self.assertTrue(gate.compare(pending, {"pkg Test/child": "22P03\nWARNING: DATA RACE"}))
            self.assertTrue(gate.compare(pending, {"pkg": "build failed"}))
            self.assertTrue(gate.compare(pending, {}))
            self.assertTrue(gate.compare(pending, gate.go_failures(events[:-1], 1)))

    def test_native_sync_admits_only_the_exact_error_line(self):
        test = "pkg TestNativeSyncSnapshot"
        message = "native sync head: no rows in result set"
        pending = {test: message}
        with contextlib.redirect_stdout(io.StringIO()):
            self.assertFalse(gate.compare(pending, {test: "\t" + message + "\n"}))
            self.assertTrue(gate.compare(pending, {test: "not found: " + message}))
            self.assertTrue(gate.compare(pending, {test: "SQLSTATE 22P03"}))

    def test_guard_statement_errors_do_not_cover_unrun_assertions(self):
        sql = """DO $guard$ BEGIN
          RAISE NOTICE 'ok first';
        END $guard$;
        SELECT assert_ok('second', false);
        SELECT assert_ok('third', true);
        -- a semicolon; inside a comment
        SELECT assert_ok('missed', true);"""
        output = """psql:<stdin>:3: NOTICE:  00000: ok first
psql:<stdin>:4: ERROR:  0A000: unsupported authorization input: incomplete model
psql:<stdin>:5: NOTICE:  00000: ok third"""
        with contextlib.redirect_stdout(io.StringIO()):
            self.assertFalse(gate.compare({"second": ""}, gate.guard_failures(sql.rsplit("\n", 1)[0], output, 0)))
            self.assertTrue(gate.compare({"second": "", "missed": ""}, gate.guard_failures(sql, output, 0)))
            self.assertTrue(gate.compare({"second": ""}, gate.guard_failures(sql, output, 0)))

    def test_guard_diagnostics_survive_interleaved_query_results(self):
        psql = """import sys
print('query result', end='', flush=True)
print('psql:<stdin>:1: NOTICE:  00000: ok first', file=sys.stderr, flush=True)
print(' complete', flush=True)
print('psql:<stdin>:2: ERROR:  22P03: invalid internal value for enum: 0', file=sys.stderr, flush=True)
"""
        with tempfile.TemporaryDirectory() as directory, \
             patch.object(gate, "waiting", return_value={"second": ""}), \
             contextlib.redirect_stdout(io.StringIO()) as report:
            guards = Path(directory) / "guards.sql"
            guards.write_text("SELECT assert_ok('first', true);\nSELECT assert_ok('second', true);\n")
            self.assertEqual(gate.main("guard", str(guards), sys.executable, "-c", psql), 0, report.getvalue())
            self.assertIn("schema-check: 1 guard assertions passed", report.getvalue())
            self.assertIn("waiting list waiting: second", report.getvalue())

    def test_first_list_or_removals_only(self):
        header = "\t".join(gate.HEADER) + "\n"
        current = header + "guard\tpending\tCAP-TYPE\t\tbasis\n"
        declarations = "capability\tbasis\nCAP-TYPE\ta capability\n"
        with patch.object(gate.Path, "read_text", side_effect=[current, declarations] * 4), \
             patch.object(gate.subprocess, "run"), \
             patch.object(gate.subprocess, "check_output", side_effect=["", "blob", current, "blob", header]):
            self.assertEqual(gate.waiting("guard"), {"pending": ""})
            self.assertEqual(gate.waiting("guard"), {"pending": ""})
            with self.assertRaisesRegex(ValueError, "only shrink"):
                gate.waiting("guard")
