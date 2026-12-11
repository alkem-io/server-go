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

from sqlstmt import SQLLexError, lex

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
                             text=True, capture_output=True, env=env, timeout=120)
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


class SQLLexerProbes(unittest.TestCase):
    def test_out_of_range_unicode_escape_has_a_source_line(self):
        self.assertEqual(lex(r"U&'\+10FFFF'")[0].v, '\U0010ffff')
        for spelling in (r"U&'\+110000'", r'U&"\+110000"'):
            with self.subTest(spelling=spelling):
                with self.assertRaisesRegex(SQLLexError, r'line 8: invalid Unicode escape') as raised:
                    lex('SELECT 1;\nSELECT ' + spelling, line=7)
                self.assertEqual(raised.exception.line, 8)

    def test_long_line_comment_after_string_is_scanned(self):
        source = "SELECT 'x' -- " + '-' * 100_000 + '\nFROM t;'
        check = ("import sys\n"
                 "from sqlstmt import lex\n"
                 "assert [token.v for token in lex(sys.stdin.read())] == ['select', 'x', 'from', 't', ';']\n")
        run = subprocess.run([sys.executable, '-B', '-c', check], input=source, cwd=HERE,
                             text=True, capture_output=True, timeout=5)
        self.assertEqual(run.returncode, 0, run.stderr)

    def test_escape_string_unicode_surrogate_pairs(self):
        for spelling in (r"E'\uD83D\uDE00'", r"E'\U0000D83D\uDE00'", r"E'\U0001F600'"):
            with self.subTest(spelling=spelling):
                self.assertEqual(lex(spelling)[0].v, '\U0001f600')
        for spelling in (r"E'\uD83D'", r"E'\uDE00'", r"E'\uD83D_\uDE00'"):
            with self.subTest(spelling=spelling), self.assertRaises(SQLLexError):
                lex(spelling)


class AuthzSinglePathProbes(Fixture):
    LIST = 'tools/gates/authz-single-path.tsv'
    GUARD = 'internal/app/guard.go'
    ENTRIES = ('path\treason\n'
               f'{GUARD}\tthe guard\n'
               f'{SCHEMA}\tthe evaluator entry points\n'
               'integration/authz/native/kernel.c\tthe evaluator itself\n')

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

    def test_new_caller_after_bootstrap_with_unchanged_list_fails(self):
        path = 'integration/authz/native/extra.c'
        self.write(path, 'Datum f() { return authz_native_check(a); }\n')
        self.git('add', path)
        self.assertEqual((self.root / self.LIST).read_text(), self.ENTRIES)
        for snapshot in ('worktree', 'index'):
            self.assertIn(f'{path}:1: calls the authorization evaluator',
                          self.gates('authz-single-path', ok=False, snapshot=snapshot))

    def test_unlisted_symlink_fails_in_all_snapshots(self):
        path = 'internal/app/alias.go'
        (self.root / path).symlink_to('guard.go')
        self.commit('Add a caller link')
        for snapshot in ('worktree', 'index'):
            self.assertIn(f'{path}: cannot inspect a tracked symlink',
                          self.gates('authz-single-path', ok=False, snapshot=snapshot))
        self.git('checkout', '-q', 'develop')
        self.git('merge', '-q', '--ff-only', 't1.1-probe')
        self.git('rm', '-q', self.LIST)
        self.git('commit', '-q', '-m', 'No list yet')
        self.branch('t1.2-probe')
        self.git('rm', '-q', path)
        self.write(self.LIST, self.ENTRIES)
        self.assertIn(f'{path}: cannot inspect a tracked symlink', self.gates('authz-single-path', ok=False))

    def test_nul_in_source_fails_but_binary_asset_is_skipped(self):
        asset = 'assets/sample.bin'
        self.write(asset, '\0binary asset')
        self.git('add', asset)
        for snapshot in ('worktree', 'index'):
            self.gates('authz-single-path', ok=True, snapshot=snapshot)
        for path, content in (('queries/utf16.sql.tmpl', 'SELECT 1;'.encode('utf-16')),
                              ('internal/app/nul.go', b'package app\n\0'),
                              ('scripts/late.sh', b'#' + b' ' * 8500 + b'\n\0echo ready\n'),
                              ('scripts/probe', b'#!/bin/sh\n\0echo ready\n')):
            with self.subTest(path=path):
                self.write(path, '')
                (self.root / path).write_bytes(content)
                self.git('add', path)
                for snapshot in ('worktree', 'index'):
                    self.assertIn(f'{path}: source file contains a NUL byte',
                                  self.gates('authz-single-path', ok=False, snapshot=snapshot))
                (self.root / path).unlink()
                self.git('add', path)

    def test_new_file_calling_the_evaluator_fails(self):
        self.write('internal/app/shortcut.go', 'package app\n\n\nfunc f() { repo.Decide(ctx, a, t, p) }\n')
        self.write('internal/adapter/postgres/queries/shortcut.sql',
                   '-- name: Shortcut :one\nSELECT allowed FROM authz_native_check (s, d, false);\n')
        self.write('internal/adapter/postgres/queries/split.sql',
                   '-- name: Split :one\nSELECT allowed\nFROM authz_native_check\n  (s, d, false);\n')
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
            self.assertIn(f'scripts/shortcut.sh:{line}: calls the authorization evaluator in a file the gate does not '
                          'parse', out)
        self.assertEqual(out.count('scripts/shortcut.sh:'), len(names))

    def test_other_file_types_count_every_line_naming_the_evaluator(self):
        """The gate parses Go and SQL only. In any other file a name written as a call counts, comments included, and
        so does a U& literal that can spell one; a long option (--) is not taken for a SQL comment."""
        shell = 'scripts/ops.sh'
        python = 'scripts/ops.py'
        self.write(shell, '#!/bin/sh\npsql --no-psqlrc -c "SELECT authz_evaluate(d, false)"\n'
                          '# authz_holders is for the guard\n'
                          '# psql -c "SELECT authz_holders (t, p)"\n'
                          'psql -c "SELECT \\"Authz_File_Access\\"(f)"\n')
        self.write(python, 'import psycopg\n\n'
                           "Q = 'SELECT U&\"\\\\0061uthz_subtree_batch\"(r)'\n"
                           "E = \"SELECT U&'!0061uthz_evaluate(d)' UESCAPE '!'\"\n"
                           "P = \"U&'plain' and U&''quoted'' spell no escape\"\n"
                           "N = ('authz_native_check', 'matrix_media_access_row(x)')\n")
        self.git('add', '-A')
        for snapshot in ('worktree', 'index'):
            out = self.gates('authz-single-path', ok=False, snapshot=snapshot)
            for path, line in ((shell, 2), (shell, 4), (shell, 5), (python, 3), (python, 4)):
                self.assertIn(f'{path}:{line}: calls the authorization evaluator in a file the gate does not parse',
                              out)
            self.assertEqual(out.count(f'{shell}:') + out.count(f'{python}:'), 5)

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

    def test_nested_comment_before_an_open_parenthesis_counts(self):
        path = 'scripts/ops.sh'
        self.write(path, "psql -c 'SELECT authz_holders /* outer /* inner */ outer */ (t, p)'\n"
                         '# authz_holders /* outer /* inner */ outer */ is the evaluator\n')
        self.git('add', path)
        for snapshot in ('worktree', 'index'):
            out = self.gates('authz-single-path', ok=False, snapshot=snapshot)
            self.assertIn(f'{path}:1: calls the authorization evaluator', out)
            self.assertNotIn(f'{path}:2:', out)

    def test_every_postgresql_spelling_counts(self):
        sql = 'internal/adapter/postgres/reads/spelled.sql'
        self.write(sql, '-- authz_evaluate(d, false) in a comment\n'
                        'SELECT public.AUTHZ_EVALUATE(d, false);\n'
                        'SELECT public."authz_evaluate_bound"(d, false);\n'
                        'SELECT Authz_Holders /* the holders */ (t, p);\n'
                        'SELECT authz_file_access -- the file\n  (f);\n'
                        'SELECT U&"\\0061uthz_subtree_batch"(r);\n'
                        'DO $$ BEGIN PERFORM matrix_media_access(m); END $$;\n'
                        'SELECT "AUTHZ_NATIVE_CHECK"(s, d), \'authz_native_check is not called\';\n'
                        'SELECT public.authz_native_check(s, d, false);\n')
        self.git('add', '-A')
        for snapshot in ('worktree', 'index'):
            out = self.gates('authz-single-path', ok=False, snapshot=snapshot)
            for line in (2, 3, 4, 5, 7, 8, 10):
                self.assertIn(f'{sql}:{line}: calls the authorization evaluator', out)
            self.assertEqual(out.count(f'{sql}:'), 7)

    def test_sql_the_lexer_cannot_read_fails(self):
        """SQL naming an entry point, or holding a U& identifier, that the lexer cannot read is refused outside the
        list: a call in it can be neither found nor ruled out."""
        escaped = 'internal/adapter/postgres/reads/escaped.sql'
        script = 'scripts/probe.sql'
        go = 'internal/adapter/postgres/escaped.go'
        self.write(escaped, '-- name: Escaped :one\nSELECT U&"!0061uthz_evaluate" UESCAPE \'!\'(d, false);\n')
        self.write(script, '\\set ON_ERROR_STOP on\nSELECT U&"\\0061uthz_holders"(t, p);\n')
        self.write(go, 'package postgres\n\nconst q = "SELECT U&\\"!0061uthz_evaluate\\" UESCAPE \'!\'($1)"\n')
        self.git('add', '-A')
        for snapshot in ('worktree', 'index'):
            out = self.gates('authz-single-path', ok=False, snapshot=snapshot)
            for path, line in ((escaped, 2), (script, 1), (go, 3)):
                self.assertIn(f'{path}:{line}: calls the authorization evaluator in SQL the lexer cannot read', out)

    def test_uescape_after_a_comment_is_refused(self):
        """PostgreSQL takes UESCAPE from the token after a U& literal, past blanks and comments."""
        sql = 'internal/adapter/postgres/reads/escaped.sql'
        go = 'internal/adapter/postgres/escaped.go'
        shell = 'scripts/escaped.sh'
        self.write(sql, '-- name: Escaped :one\nSELECT U&"!0061uthz_evaluate" -- the escape\n  UESCAPE \'!\' (d);\n')
        self.write(go, 'package postgres\n\nconst q = `SELECT U&"!0061uthz_evaluate"\n  /* ! */ UESCAPE \'!\'($1)`\n')
        self.write(shell, "psql -c 'SELECT U&\"!0061uthz_evaluate\" /* ! */ UESCAPE ''!''(d)'\n")
        self.git('add', '-A')
        for snapshot in ('worktree', 'index'):
            out = self.gates('authz-single-path', ok=False, snapshot=snapshot)
            for path, line in ((sql, 3), (go, 4)):
                self.assertIn(f'{path}:{line}: calls the authorization evaluator in SQL the lexer cannot read', out)
            self.assertIn(f'{shell}:1: calls the authorization evaluator in a file the gate does not parse', out)
            self.assertEqual(out.count(f'{sql}:') + out.count(f'{go}:') + out.count(f'{shell}:'), 3)

    def test_listed_sql_the_lexer_cannot_read_passes(self):
        self.write(SCHEMA, '\\set ON_ERROR_STOP on\nSELECT authz_evaluate(d, false);\n')
        self.git('add', '-A')
        for snapshot in ('worktree', 'index'):
            self.gates('authz-single-path', ok=True, snapshot=snapshot)

    def test_go_string_constants_are_decoded_and_joined(self):
        path = 'internal/adapter/postgres/spelled.go'
        self.write(path, 'package postgres\n\n'
                         'const a = "SELECT authz_" + "evaluate($1, false)"\n'
                         'const b = ("SELECT authz_" + // the holders\n\t"holders($1)")\n'
                         'const c = "SELECT authz\\u005ffile_access\\x28$1)"\n'
                         'const d = "SELECT AUTHZ_NATIVE_CHECK($1)"\n'
                         'const e = `SELECT x\n  FROM matrix_media_access($1)`\n')
        self.git('add', '-A')
        for snapshot in ('worktree', 'index'):
            out = self.gates('authz-single-path', ok=False, snapshot=snapshot)
            for line in (3, 4, 6, 7, 9):
                self.assertIn(f'{path}:{line}: calls the authorization evaluator', out)
            self.assertEqual(out.count(f'{path}:'), 5)

    def test_go_string_the_lexer_cannot_read_keeps_the_other_calls(self):
        """A Go string the lexer cannot read is refused on its own line; the file's other strings are still read as
        SQL and its comments still do not call."""
        path = 'internal/app/diagnostic.go'
        self.write(path, 'package app\n\n'
                         '// repo.Decide(ctx, a, t, p) is for the guard\n'
                         'var diag = "authz_holders failed (can\'t read)"\n'
                         'const q = "SELECT authz_" + "evaluate($1, false)"\n')
        self.git('add', '-A')
        for snapshot in ('worktree', 'index'):
            out = self.gates('authz-single-path', ok=False, snapshot=snapshot)
            self.assertIn(f'{path}:4: calls the authorization evaluator in SQL the lexer cannot read', out)
            self.assertIn(f'{path}:5: calls the authorization evaluator directly', out)
            self.assertEqual(out.count(f'{path}:'), 2)

    def test_e_strings_are_decoded(self):
        """An E string spells any text through its escapes; its PostgreSQL value is read as SQL."""
        path = 'scripts/escaped.sql'
        self.write(path, '-- a probe\n'
                         "DO $$ BEGIN EXECUTE E'SELECT authz\\x5fevaluate\\x28NULL, false)'; END $$;\n"
                         "SELECT E'SELECT authz_n\\141tive_check\\050s, d)', E'it\\'s authz_holders';\n")
        self.git('add', '-A')
        for snapshot in ('worktree', 'index'):
            out = self.gates('authz-single-path', ok=False, snapshot=snapshot)
            for line in (2, 3):
                self.assertIn(f'{path}:{line}: calls the authorization evaluator directly', out)
            self.assertEqual(out.count(f'{path}:'), 2)

    def test_sql_strings_are_joined_across_newlines_only(self):
        path = 'scripts/continued.sql'
        self.write(path, "SELECT 'SELECT authz_', 'evaluate(NULL, false)';\n"
                         "DO $$ BEGIN EXECUTE 'SELECT authz_' -- continued\n"
                         "  'evaluate(NULL, false)'; END $$;\n")
        self.git('add', path)
        for snapshot in ('worktree', 'index'):
            out = self.gates('authz-single-path', ok=False, snapshot=snapshot)
            self.assertIn(f'{path}:2: calls the authorization evaluator', out)
            self.assertNotIn(f'{path}:1:', out)

    def test_a_long_divider_is_scanned_in_linear_time(self):
        self.write('scripts/divider.sh', '#!/bin/sh\n# authz_evaluate ' + '-' * 200 + '\necho done\n')
        self.git('add', '-A')
        self.gates('authz-single-path', ok=True)

    def test_go_selector_may_span_blanks_and_comments(self):
        path = 'internal/app/selector.go'
        self.write(path, 'package app\n\n'
                         'func f() { repo.\n\tDecide(ctx, a, t, p) }\n'
                         'func g() { repo. /* the repo */ Decide (ctx, a, t, p) }\n'
                         'func h() { decide := repo.Decide; decide(ctx, a, t, p) }\n')
        self.git('add', '-A')
        for snapshot in ('worktree', 'index'):
            out = self.gates('authz-single-path', ok=False, snapshot=snapshot)
            for line in (3, 5, 6):
                self.assertIn(f'{path}:{line}: calls the authorization evaluator', out)
            self.assertEqual(out.count(f'{path}:'), 3)

    def test_go_string_counts_only_when_written_as_a_call(self):
        """A Go string is read as SQL: one naming an entry point counts only when it is written as a call."""
        path = 'internal/app/diagnostic.go'
        self.write(path, 'package app\n\nvar err = fmt.Errorf("authz_evaluate failed: %w", cause)\n'
                         'var why = fmt.Errorf("authz_evaluate didn\'t return a verdict: %w", cause)\n')
        self.git('add', '-A')
        self.gates('authz-single-path', ok=True)
        self.write(path, 'package app\n\nvar err = fmt.Errorf("authz_evaluate(%s) failed: %w", d, cause)\n')
        self.git('add', '-A')
        self.assertIn(f'{path}:3: calls the authorization evaluator', self.gates('authz-single-path', ok=False))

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

    def test_list_may_only_shrink(self):
        shortcut = 'internal/app/shortcut.go'
        self.write(shortcut, 'package app\n\nfunc f() { repo.Decide(ctx, a, t, p) }\n')
        self.edit(self.LIST, 'integration/', f'{shortcut}\ta shortcut\nintegration/')
        self.git('add', '-A')
        for snapshot in ('worktree', 'index'):
            self.assertIn(f'{self.LIST}: added entry {shortcut}',
                          self.gates('authz-single-path', ok=False, snapshot=snapshot))
        self.edit(self.LIST, f'{shortcut}\ta shortcut\n', '')
        self.edit(self.LIST, f'{self.GUARD}\t', 'internal/app/\t')
        self.git('add', '-A')
        for snapshot in ('worktree', 'index'):
            self.assertIn(f"{self.LIST}: entry 'internal/app/' must name one file",
                          self.gates('authz-single-path', ok=False, snapshot=snapshot))
        (self.root / shortcut).unlink()
        self.write(self.LIST, f'path\treason\n{SCHEMA}\tthe evaluator entry points\n'
                              'integration/authz/native/kernel.c\tthe evaluator\n')
        self.write(self.GUARD, 'package app\n')
        self.git('add', '-A')
        for snapshot in ('worktree', 'index'):
            self.gates('authz-single-path', ok=True, snapshot=snapshot)

    def test_first_list_contains_only_base_callers(self):
        self.git('checkout', '-q', 'develop')
        self.git('rm', '-q', self.LIST)
        self.git('commit', '-q', '-m', 'No list yet')
        self.branch('t1.2-probe')
        self.write(self.LIST, self.ENTRIES)
        self.git('add', '-A')
        self.gates('authz-single-path', ok=True)
        self.write('integration/authz/native/shortcut.c', 'Datum f() { return authz_native_check(a); }\n')
        self.write('internal/app/shortcut.go', 'package app\n\nfunc f() { repo.Decide(ctx, a, t, p) }\n')
        self.edit(self.LIST, 'integration/', 'internal/app/shortcut.go\ta shortcut\nintegration/')
        self.git('add', '-A')
        for snapshot in ('worktree', 'index'):
            out = self.gates('authz-single-path', ok=False, snapshot=snapshot)
            self.assertIn(f'{self.LIST}: internal/app/shortcut.go was not a caller at the merge base', out)
            self.assertIn('integration/authz/native/shortcut.c:1: calls the authorization evaluator', out)

    def test_stale_entry_fails(self):
        self.write(self.GUARD, 'package app\n')
        out = self.gates('authz-single-path', ok=False)
        self.assertIn(f'{self.LIST}: {self.GUARD} no longer calls the evaluator', out)
        (self.root / 'integration/authz/native/kernel.c').unlink()
        self.assertIn('integration/authz/native/kernel.c no longer calls', self.gates('authz-single-path', ok=False))

    def test_entry_without_reason_fails(self):
        self.edit(self.LIST, f'{self.GUARD}\tthe guard\n', f'{self.GUARD}\t\n')
        self.assertIn('without a reason', self.gates('authz-single-path', ok=False))


if __name__ == '__main__':
    unittest.main()
