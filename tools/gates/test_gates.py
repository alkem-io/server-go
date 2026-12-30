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


class ReleasedMigrationProbes(Fixture):
    def test_release_files_may_only_be_extended(self):
        first = 'migrations/0001_initial.up.sql'
        down = 'migrations/0001_initial.down.sql'
        self.write(first, 'SELECT 1;\n')
        self.write(down, 'SELECT 0;\n')
        self.commit('release')
        self.git('tag', 'v1.2.0')
        self.branch('candidate')
        self.write('migrations/0002_next.up.sql', 'SELECT 2;\n')
        self.gates('released-migrations', ok=True)
        self.write(first, 'SELECT 1;\r\n')
        (self.root / down).unlink()
        reused = 'migrations/0001_.up.sql'
        self.write(reused, 'SELECT 3;\n')
        result = self.gates('released-migrations', ok=False)
        for path in (first, down, reused):
            self.assertIn(path, result)

    def test_new_versions_are_consecutive_and_use_the_current_target(self):
        self.write('migrations/0001_initial.up.sql', 'SELECT 1;\n')
        self.commit('release')
        self.git('tag', 'v1.2.0')
        self.branch('candidate')
        self.git('checkout', '-q', 'develop')
        self.write('migrations/0002_moved_base.up.sql', 'SELECT 2;\n')
        self.commit('base advanced')
        self.git('checkout', '-q', 'candidate')
        for files, failure in (
                (('0003_next.up.sql',), ''),
                (('0003_next.up.sql', '0004_following.up.sql'), ''),
                (('0003_a.up.sql', '0003_b.up.sql'), 'duplicates version 0003'),
                (('0004_gap.up.sql',), 'leaves a gap: expected 0003'),
                (('0002_collision.up.sql',), 'migration 0002_collision collides: develop already has 0002; renumber to 0003'),
                (('0001_old.up.sql',), 'migration 0001_old collides'),
                (('3_bad.up.sql',), 'new migration files must use NNNN_name.up.sql'),
                (('0003_bad.down.sql',), 'new migration files must use NNNN_name.up.sql')):
            with self.subTest(files=files):
                for name in files:
                    self.write(f'migrations/{name}', 'SELECT 1;\n')
                out = self.gates('released-migrations', ok=not failure)
                self.assertIn(failure or 'PASS released-migrations', out)
                for name in files:
                    (self.root / 'migrations' / name).unlink()

    def test_existing_unreleased_up_migration_cannot_be_renumbered(self):
        self.write('migrations/0001_initial.up.sql', 'SELECT 1;\n')
        self.commit('release')
        self.git('tag', 'v1.2.0')
        second = 'migrations/0002_next.up.sql'
        third = 'migrations/0003_after.up.sql'
        self.write(second, 'SELECT 2;\n')
        self.commit('unreleased migration')
        self.branch('candidate')
        self.git('mv', second, third)
        out = self.gates('released-migrations', ok=False, snapshot='index')
        self.assertIn(f'{second}: cannot remove an existing up migration', out)
        self.git('mv', third, second)
        self.write(third, 'SELECT 3;\n')
        self.gates('released-migrations', ok=True)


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


class AuthzSinglePathProbes(Fixture):
    LIST = 'tools/gates/authz-single-path.tsv'
    GUARD = 'internal/app/guard.go'
    ENTRIES = ('path\treason\n'
               f'{GUARD}\tthe guard\n'
               f'{SCHEMA}\tthe evaluator entry points\n'
               'integration/authz/native/\tthe evaluator itself\n')

    def setUp(self):
        super().setUp()
        self.write(self.GUARD, 'package app\n\nfunc (g Guard) check() { g.Access.Decide(ctx, s, t, p) }\n')
        self.write('integration/authz/native/kernel.c', 'Datum\nauthz_native_check(PG_FUNCTION_ARGS)\n')
        self.write(self.LIST, self.ENTRIES)
        self.commit('The guard and the evaluator')
        self.branch('t1.1-probe')

    def test_clean_tree_passes(self):
        self.gates('authz-single-path', ok=True)

    def test_listed_file_may_add_a_call(self):
        self.edit(self.GUARD, '}\n', '}\n\nfunc (g Guard) again() { g.Access.Decide(ctx, s, t, p) }\n')
        self.gates('authz-single-path', ok=True)

    def test_new_query_inside_a_listed_prefix_passes(self):
        queries = 'internal/adapter/postgres/queries/'
        self.git('checkout', '-q', 'develop')
        self.edit(self.LIST, 'integration/', f'{queries}\tauthorized queries\nintegration/')
        self.write(queries + 'first.sql', 'SELECT authz_evaluate(demands, false);\n')
        self.git('add', '-A')
        self.commit('Allow the query directory')
        self.branch('t1.2-probe')
        self.write(queries + 'next.sql', 'SELECT authz_evaluate(demands, false);\n')
        self.git('add', '-A')
        for snapshot in ('worktree', 'index'):
            self.gates('authz-single-path', ok=True, snapshot=snapshot)

    def test_a_migration_repeating_a_schema_definition_calls_nothing(self):
        definition = ('CREATE FUNCTION matrix_media_access(a uuid,m uuid[])\n'
                      'RETURNS SETOF record AS $$ SELECT authz_evaluate(d, false) $$;\n'
                      'REVOKE ALL ON FUNCTION matrix_media_access(uuid,uuid[]) FROM PUBLIC;\n')
        self.write(SCHEMA, definition)
        self.write('migrations/0002_media.up.sql', 'DROP FUNCTION matrix_media_access(uuid,text);\n' + definition)
        self.git('add', '-A')
        self.gates('authz-single-path', ok=True)

    def test_a_migration_may_not_otherwise_call_the_evaluator(self):
        self.write(SCHEMA, 'CREATE FUNCTION matrix_media_access(a uuid) RETURNS SETOF record AS $$ SELECT 1 $$;\n'
                   'SELECT authz_evaluate(d, false);\n')
        self.write('migrations/0002_media.up.sql', 'SELECT authz_evaluate(d, false);\n'
                   'CREATE FUNCTION other() RETURNS SETOF record AS $$ SELECT authz_evaluate(d, false) $$;\n'
                   'CREATE FUNCTION matrix_media_access(a uuid) RETURNS SETOF record AS $$ SELECT 2 $$;\n')
        self.git('add', '-A')
        out = self.gates('authz-single-path', ok=False)
        for line in (1, 2, 3):
            self.assertIn(f'migrations/0002_media.up.sql:{line}: calls the authorization evaluator', out)

    def test_sql_comments_do_not_count(self):
        self.write('queries/example.sql', '-- authz_evaluate(demands, false)\n'
                   '/* authz_holders(target, privilege) */\nSELECT 1;\n')
        self.git('add', '-A')
        self.gates('authz-single-path', ok=True)

    def test_new_file_calling_the_evaluator_fails(self):
        self.write('internal/app/shortcut.go', 'package app\n\n\nfunc f() { repo.Decide(ctx, a, t, p) }\n')
        self.write('internal/adapter/postgres/queries/shortcut.sql',
                   '-- name: Shortcut :one\nSELECT allowed FROM authz_native_check (s, d, false);\n')
        self.write('internal/adapter/postgres/queries/split.sql',
                   '-- name: Split :one\nSELECT allowed\nFROM public.AUTHZ_NATIVE_CHECK\n  (s, d, false);\n')
        self.git('add', '-A')
        for snapshot in ('worktree', 'index'):
            out = self.gates('authz-single-path', ok=False, snapshot=snapshot)
            self.assertIn('internal/app/shortcut.go:4: calls the authorization evaluator', out)
            self.assertIn('internal/adapter/postgres/queries/shortcut.sql:2: calls the authorization evaluator', out)
            self.assertIn('internal/adapter/postgres/queries/split.sql:3: calls the authorization evaluator', out)

    def test_every_sql_entry_point_counts_in_any_file_type(self):
        names = ('authz_evaluate', 'authz_evaluate_bound', 'authz_subtree_batch', 'authz_holders',
                 'authz_file_access', 'matrix_media_access', 'authz_native_check')
        self.write('internal/adapter/postgres/reads/shortcut.sql',
                   '-- name: Shortcut :many\nSELECT a.allowed FROM authz_evaluate(ARRAY[d], false) AS a;\n')
        self.write('scripts/shortcut.sh', ''.join(f'psql -c "SELECT {n}(x)"\n' for n in names))
        self.git('add', '-A')
        out = self.gates('authz-single-path', ok=False)
        self.assertIn('internal/adapter/postgres/reads/shortcut.sql:2: calls the authorization evaluator', out)
        for line in range(1, len(names) + 1):
            self.assertIn(f'scripts/shortcut.sh:{line}: calls the authorization evaluator', out)
        self.assertEqual(out.count('scripts/shortcut.sh:'), len(names))

    def test_go_comments_and_strings_do_not_call(self):
        self.write('internal/app/prose.go', 'package app\n\n'
                   '// repo.Decide(ctx, a, t, p) and authz_evaluate(d, false) are for the guard.\n'
                   '/* repo.Decide(ctx, a, t, p)\n   authz_holders(t, p) */\n'
                   'var msg = "repo.Decide(ctx) // not a comment"\n'
                   "var r = '\"'\n"
                   'func f() string { return `.Decide(` }\n')
        self.write('scripts/decide.sh', 'echo "repo.Decide(ctx, a, t, p)"\n')
        self.git('add', '-A')
        self.gates('authz-single-path', ok=True)
        self.write('internal/adapter/postgres/shortcut.go', 'package postgres\n\n'
                   'const q = `SELECT allowed\n  FROM authz_evaluate($1, false)`\n')
        self.git('add', '-A')
        self.assertIn('internal/adapter/postgres/shortcut.go:4: calls the authorization evaluator',
                      self.gates('authz-single-path', ok=False))

    def test_untracked_files_are_out_of_scope(self):
        self.write('internal/app/scratch.go', 'package app\n\nfunc f() { repo.Decide(ctx, a, t, p) }\n')
        self.gates('authz-single-path', ok=True)

    def test_tests_and_prose_are_out_of_scope(self):
        self.write('internal/app/shortcut_test.go', 'package app\n\nfunc t() { repo.Decide(ctx, a, t, p) }\n')
        self.write('tools/gates/test_probe.py', "SQL = 'SELECT authz_native_check(s, d, false)'\n")
        self.write('docs/authorization.md', '`authz_native_check(subject, demands, proofs)`\n')
        self.git('add', '-A')
        self.gates('authz-single-path', ok=True)
        self.gates('authz-single-path', ok=True, snapshot='index')

    def test_list_may_only_shrink_or_narrow(self):
        shortcut = 'internal/app/shortcut.go'
        self.write(shortcut, 'package app\n\nfunc f() { repo.Decide(ctx, a, t, p) }\n')
        self.edit(self.LIST, 'integration/', f'{shortcut}\ta shortcut\nintegration/')
        self.git('add', '-A')
        for snapshot in ('worktree', 'index'):
            self.assertIn(f'{self.LIST}: added or widened entry {shortcut}',
                          self.gates('authz-single-path', ok=False, snapshot=snapshot))
        self.edit(self.LIST, f'{shortcut}\ta shortcut\n', '')
        self.edit(self.LIST, f'{self.GUARD}\t', 'internal/app/\t')
        self.git('add', '-A')
        for snapshot in ('worktree', 'index'):
            self.assertIn(f'{self.LIST}: added or widened entry internal/app/',
                          self.gates('authz-single-path', ok=False, snapshot=snapshot))
        (self.root / shortcut).unlink()
        self.write(self.LIST, f'path\treason\n{SCHEMA}\tthe evaluator entry points\n'
                              'integration/authz/native/kernel.c\tthe evaluator, narrowed\n')
        self.write(self.GUARD, 'package app\n')
        self.git('add', '-A')
        for snapshot in ('worktree', 'index'):
            self.gates('authz-single-path', ok=True, snapshot=snapshot)

    def test_stale_entry_fails(self):
        self.write(self.GUARD, 'package app\n')
        out = self.gates('authz-single-path', ok=False)
        self.assertIn(f'{self.LIST}: {self.GUARD} no longer calls the evaluator', out)
        (self.root / 'integration/authz/native/kernel.c').unlink()
        self.assertIn('integration/authz/native/ no longer calls', self.gates('authz-single-path', ok=False))

    def test_entry_without_reason_fails(self):
        self.edit(self.LIST, f'{self.GUARD}\tthe guard\n', f'{self.GUARD}\t\n')
        self.assertIn('without a reason', self.gates('authz-single-path', ok=False))


if __name__ == '__main__':
    unittest.main()
