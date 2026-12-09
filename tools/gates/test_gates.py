"""Seeded-violation probes for the gates: each gate fails its violation and passes the clean change.

A fixture repository holds the gate code and a miniature schema; `develop` is the base and each probe commits on a
branch, then runs gates.py there exactly as `make check-gates` does.
"""
import atexit
import importlib.util
import json
import os
import shutil
import subprocess
import sys
import tempfile
import textwrap
import unittest
from pathlib import Path
from unittest.mock import patch

HERE = Path(__file__).resolve().parent
REPO = HERE.parents[1]
SCHEMA = 'db/schema.sql'
NATIVE_SQL = 'integration/authz/native/authz_v01_native--0.1.sql'

SCHEMA_SQL = textwrap.dedent("""\
    CREATE TYPE public.authz_privilege AS ENUM ('READ','UPDATE');
    CREATE TABLE entity (
      id         uuid PRIMARY KEY,
      status     text,
      parent_id  uuid REFERENCES entity(id),
      note       text
    );
    CREATE TABLE grant_rule (
      id         uuid PRIMARY KEY,
      target_id  uuid,
      privilege  public.authz_privilege NOT NULL
    );
    CREATE TABLE link (
      id         uuid PRIMARY KEY,
      owner_id   uuid NOT NULL REFERENCES entity(id),
      title      text
    );
    INSERT INTO entity(id, status, parent_id, note) VALUES ('00000000-0000-0000-0000-0000000000e1', 'active', NULL, 'root');
    INSERT INTO grant_rule(id,privilege) VALUES
      ('00000000-0000-0000-0000-000000000001','READ');
    CREATE FUNCTION public.authz_evaluate(p_target uuid) RETURNS boolean LANGUAGE sql STABLE AS $$
      SELECT EXISTS (SELECT FROM entity e WHERE e.id=p_target AND e.parent_id IS NOT NULL)
    $$;
    CREATE FUNCTION public.make_entity(p uuid) RETURNS void LANGUAGE plpgsql AS $$
    BEGIN
      PERFORM 1;
      INSERT INTO entity(id, parent_id, note)
        VALUES (p, NULL, 'x');
    END $$;
    CREATE FUNCTION public.entity_touch() RETURNS trigger LANGUAGE plpgsql AS $$
    BEGIN
      NEW.note := 'touched';
      RETURN NEW;
    END $$;
    CREATE TRIGGER entity_touch BEFORE INSERT ON entity FOR EACH ROW EXECUTE FUNCTION public.entity_touch();
    """)

class Fixture(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        self.root = Path(self.tmp.name) / 'repo'
        self.root.mkdir()
        self.git('init', '-q', '-b', 'develop')
        for k, v in (('user.email', 'gate@example.invalid'), ('user.name', 'Gate Probe'), ('commit.gpgsign', 'false'),
                     ('core.hooksPath', '/dev/null')):
            self.git('config', k, v)
        for name in ('gatelib.py', 'gates.py', 'sqlstmt.py', '.gitignore'):
            self.write(f'tools/gates/{name}', (HERE / name).read_text())
        self.write(SCHEMA, SCHEMA_SQL)
        self.commit('base')

    def git(self, *args, check=True):
        return subprocess.run(['git', '-C', str(self.root), *args], text=True, capture_output=True, check=check)

    def write(self, path, text):
        p = self.root / path
        p.parent.mkdir(parents=True, exist_ok=True)
        p.write_text(text)

    def edit(self, path, old, new):
        p = self.root / path
        text = p.read_text()
        self.assertIn(old, text)
        p.write_text(text.replace(old, new, 1))

    def commit(self, message):
        self.git('add', '-A')
        self.git('commit', '-q', '-m', message)

    def branch(self, name):
        self.git('checkout', '-q', '-b', name)

    def append(self, sql):
        with open(self.root / SCHEMA, 'a') as f:
            f.write(sql + '\n')

    def change_link_title(self):
        self.edit(SCHEMA, '  title      text\n', '  title      text NOT NULL\n')

    def gates(self, *names, ok, base='develop', snapshot='worktree'):
        env = {**os.environ, 'GATE_BASE': base, 'PYTHONDONTWRITEBYTECODE': '1', 'GATE_SNAPSHOT': snapshot}
        for k in ('GATE_BRANCH', 'GITHUB_HEAD_REF', 'GITHUB_REF_NAME', 'PENDING_BASE'):
            env.pop(k, None)
        entry = [str(self.root / 'tools/gates/gates.py')]
        run = subprocess.run([sys.executable, *entry, *names], cwd=self.root,
                             text=True, capture_output=True, env=env)
        out = run.stdout + run.stderr
        if ok:
            self.assertEqual(run.returncode, 0, out)
        else:
            self.assertEqual(run.returncode, 1, out)
        return out


class SQLPlanBaselineProbes(Fixture):
    def test_existing_baseline_may_only_shrink(self):
        baseline = 'internal/adapter/postgres/sql-plan-baseline.tsv'
        first = 'ReadOne\tSeq Scan\tentity\n'
        second = 'ReadMany\tCTE Scan\tids\n'
        self.write(baseline, first + second)
        self.commit('Capture the initial plan exceptions')
        self.branch('t1.1-probe')
        self.write(baseline, first)
        self.gates('sql-plan-baseline', ok=True)
        self.write(baseline, first.rstrip('\n') + '\tstartup-only\n')
        self.gates('sql-plan-baseline', ok=True)
        self.write(baseline, first + 'ReadOther\tSeq Scan\tprofile\tstartup-only\n')
        self.assertIn('added or widened exception', self.gates('sql-plan-baseline', ok=False))
        self.write(baseline, second)
        self.gates('sql-plan-baseline', ok=True)
        (self.root / baseline).unlink()
        self.gates('sql-plan-baseline', ok=True)

    def test_removed_baseline_cannot_be_restored(self):
        self.branch('t1.1-probe')
        self.write('internal/adapter/postgres/sql-plan-baseline.tsv', 'ReadOne\tSeq Scan\tentity\n')
        self.assertIn('added or widened exception', self.gates('sql-plan-baseline', ok=False))

    def test_startup_exception_cannot_cover_requests(self):
        baseline = 'internal/adapter/postgres/sql-plan-baseline.tsv'
        exception = 'LoadRegistryTypeOptions\tSeq Scan\tentity_type_config'
        self.write(baseline, exception + '\tstartup-only\n')
        self.commit('Capture a startup exception')
        self.branch('t1.1-probe')
        self.write(baseline, exception + '\n')
        self.assertIn('added or widened exception', self.gates('sql-plan-baseline', ok=False))


class SQLObjectsProbes(Fixture):
    def test_replacement_with_no_count_growth(self):
        self.branch('t1.1-probe')
        self.edit(SCHEMA, 'FUNCTION public.make_entity(', 'FUNCTION public.replacement(')
        self.gates('sql-objects', ok=True)

    def test_native_addition_counts_on_both_snapshots(self):
        declaration = "CREATE FUNCTION public.native_control() RETURNS integer LANGUAGE c AS 'MODULE_PATHNAME';"
        self.write(NATIVE_SQL, declaration + '\n')
        self.commit('One installed native declaration')
        self.branch('t1.1-probe')
        self.write(NATIVE_SQL, declaration + '\n' + declaration.replace('native_control', 'native_probe') + '\n')
        out = self.gates('sql-objects', ok=False)
        self.assertIn('SQL objects grow from merge base (4, 1, 15) to (5, 1, 16)', out)
        text = (self.root / SCHEMA).read_text()
        start = text.index('CREATE FUNCTION public.make_entity(')
        end = text.index('$$;', text.index('AS $$', start) + 5) + len('$$;\n')
        self.write(SCHEMA, text[:start] + text[end:])
        self.gates('sql-objects', ok=True)

    def test_an_extra_overload_grows_function_count(self):
        self.branch('t1.1-probe')
        self.append('CREATE FUNCTION public.make_entity(p text) RETURNS text LANGUAGE sql AS $$ SELECT p $$;')
        out = self.gates('sql-objects', ok=False)
        self.assertIn('grow from merge base', out)
        self.assertNotIn('new SQL function name', out)

    def test_lowercase_indented_overload_still_grows_function_count(self):
        self.branch('t1.1-probe')
        self.append('\tcreate function public.make_entity(p text) RETURNS text LANGUAGE sql AS $$ SELECT p $$;')
        self.assertIn('grow from merge base', self.gates('sql-objects', ok=False))

    def test_body_counter_keeps_case_sensitive_dollar_tags(self):
        self.branch('t1.1-probe')
        self.edit(SCHEMA, 'AS $$\nBEGIN\n  PERFORM 1;', "AS $plan$\nBEGIN\n  PERFORM '$PLAN$';")
        self.edit(SCHEMA, 'END $$;', 'END $plan$;')
        self.gates('sql-objects', ok=True)

    def test_trigger_growth_fails(self):
        self.branch('t1.1-probe')
        self.append('CREATE TRIGGER another BEFORE UPDATE ON entity FOR EACH ROW EXECUTE FUNCTION public.entity_touch();')
        self.assertIn('grow from merge base', self.gates('sql-objects', ok=False))

    def test_body_growth_fails(self):
        self.branch('t1.1-probe')
        self.edit(SCHEMA, '  PERFORM 1;\n', '  PERFORM 1;\n  PERFORM 2;\n')
        self.assertIn('grow from merge base', self.gates('sql-objects', ok=False))

if __name__ == '__main__':
    unittest.main()
