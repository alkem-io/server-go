"""Timestamp policy witnesses: real write arms, source spoofing and schema discovery."""
import contextlib
import io
from pathlib import Path
import tempfile
import unittest

import check_timestamps as gate


class TimestampTests(unittest.TestCase):
    def check(self, sql, ok=True, tables=None):
        errors = gate.check_query('-- name: Mutate :exec\n' + sql, tables or {'post', 'profile'}, 'queries/probe.sql')
        if ok:
            self.assertEqual([], errors)
        else:
            self.assertTrue(errors)
        return errors

    def test_missing_assignment_reports_actual_table_query_and_line(self):
        errors = self.check('UPDATE post SET settings = $1;', ok=False)
        self.assertEqual(['queries/probe.sql:2: query Mutate: post UPDATE requires explicit updated_at = now()'], errors)

    def test_real_now_and_target_aliases(self):
        for target in ('post', 'public.post', 'ONLY public.post', 'post p', 'post AS p', 'ONLY public.post AS p',
                       '"public"."post" AS "p"', 'post * AS p'):
            with self.subTest(target=target):
                self.check(f'UPDATE {target} SET settings = $1, updated_at = NOW() WHERE id = $2;')

    def test_function_qualification_and_parentheses(self):
        for rhs in ('now()', 'NOW()', 'pg_catalog.now()', '"pg_catalog"."now"()', '((now()))',
                    'now /* real comment */ ( /* empty args */ )'):
            with self.subTest(rhs=rhs):
                self.check(f'UPDATE post SET updated_at = {rhs};')

    def test_rejects_other_clocks_and_nonliteral_now_expressions(self):
        for rhs in ('updated_at', 'EXCLUDED.updated_at', '$1', 'sqlc.arg(updated_at)', 'statement_timestamp()',
                    'clock_timestamp()', 'CURRENT_TIMESTAMP', 'COALESCE(now(), updated_at)',
                    'CASE WHEN true THEN now() ELSE now() END', "now() + interval '1 second'", 'now()::date',
                    'other.now()', '"NOW"()', 'now(1)', 'DEFAULT'):
            with self.subTest(rhs=rhs):
                self.check(f'UPDATE post SET updated_at = {rhs};', ok=False)

    def test_comments_and_string_literals_cannot_satisfy_assignment(self):
        for sql in ("UPDATE post SET settings = 'updated_at=now()';",
                    'UPDATE post SET settings = $1 /* updated_at=now() */;',
                    'UPDATE post SET settings = $1 -- updated_at=now()\n;',
                    "UPDATE post SET updated_at = 'now()';",
                    'UPDATE post SET updated_at = $$now()$$;',
                    'UPDATE post SET settings = now() WHERE updated_at = now();',
                    'UPDATE post SET settings = now() RETURNING updated_at = now();',
                    'UPDATE post SET "UPDATED_AT" = now();'):
            with self.subTest(sql=sql):
                self.check(sql, ok=False)

    def test_case_and_nested_rhs_do_not_break_assignment_boundaries(self):
        self.check("UPDATE post SET settings = CASE WHEN true THEN jsonb_build_object('a', now(), 'b', 2) "
                   "ELSE '{}'::jsonb END, updated_at = now() FROM profile WHERE post.id = profile.entity_id;")
        self.check('UPDATE post SET settings = (SELECT updated_at FROM profile), updated_at=now();')
        self.check('UPDATE post SET settings = ARRAY[1,2], updated_at=now();')

    def test_duplicate_timestamp_assignment_refuses_even_if_one_is_correct(self):
        self.check('UPDATE post SET updated_at=now(), updated_at=$1;', ok=False)
        self.check('UPDATE post SET updated_at=$1, updated_at=now();', ok=False)

    def test_correct_outer_update_cannot_hide_cte_update(self):
        errors = self.check('WITH bad AS (UPDATE profile SET description=$1 RETURNING entity_id)\n'
                            'UPDATE post SET updated_at=now() WHERE id IN (SELECT entity_id FROM bad);', ok=False)
        self.assertIn('profile UPDATE', errors[0])
        self.assertEqual(1, len(errors))

    def test_ctes_are_checked_at_every_nesting_level(self):
        self.check('WITH a AS (WITH b AS (UPDATE post SET settings=$1 RETURNING id) SELECT id FROM b) '
                   'SELECT * FROM a;', ok=False)
        self.check('WITH a AS (UPDATE post SET updated_at=now() RETURNING id) '
                   'UPDATE profile SET description=$1;', ok=False)
        self.check('WITH a AS (UPDATE post SET updated_at=now() RETURNING id), '
                   'b AS (UPDATE profile SET updated_at=now() RETURNING entity_id) SELECT * FROM a;')

    def test_upsert_arm_needs_its_own_now_assignment(self):
        prefix = 'INSERT INTO post (id,updated_at) VALUES ($1,now()) ON CONFLICT (id) DO UPDATE SET '
        self.check(prefix + 'settings=$2;', ok=False)
        self.check(prefix + 'updated_at=EXCLUDED.updated_at;', ok=False)
        self.check(prefix + 'settings=$2,updated_at=now();')

    def test_bad_upsert_cte_cannot_be_hidden_by_correct_outer_update(self):
        errors = self.check('WITH a AS (INSERT INTO profile(entity_id,updated_at) VALUES ($1,now()) '
                            'ON CONFLICT(entity_id) DO UPDATE SET description=$2 RETURNING entity_id) '
                            'UPDATE post SET updated_at=now();', ok=False)
        self.assertIn('profile UPDATE', errors[0])
        self.assertEqual(1, len(errors))

    def test_each_upsert_uses_its_scoped_insert_target(self):
        self.check('INSERT INTO profile(entity_id) SELECT id FROM '
                   '(WITH a AS (INSERT INTO link(id) VALUES ($1) ON CONFLICT(id) DO UPDATE SET id=$1 RETURNING id) '
                   'SELECT id FROM a) nested ON CONFLICT(entity_id) DO UPDATE SET description=$2;', ok=False)
        self.check('WITH a AS (INSERT INTO profile(entity_id) VALUES ($1) ON CONFLICT(entity_id) '
                   'DO UPDATE SET updated_at=now() RETURNING entity_id) '
                   'INSERT INTO link(id) SELECT entity_id FROM a ON CONFLICT(id) DO UPDATE SET id=$1;')

    def test_row_locks_are_not_update_dml(self):
        for lock in ('FOR UPDATE', 'FOR UPDATE OF p', 'FOR NO KEY UPDATE OF p SKIP LOCKED',
                     'FOR UPDATE OF p NOWAIT', 'FOR KEY SHARE OF p', 'FOR SHARE OF p'):
            with self.subTest(lock=lock):
                self.check(f'SELECT * FROM post p {lock};')
        self.check('WITH a AS (SELECT id FROM post FOR UPDATE) UPDATE profile SET updated_at=now();')
        self.check('WITH a AS (SELECT id FROM post FOR UPDATE) UPDATE profile SET description=$1;', ok=False)

    def test_do_nothing_and_delete_do_not_invent_timestamp_updates(self):
        self.check('INSERT INTO post(id) VALUES ($1) ON CONFLICT(id) DO NOTHING;')
        self.check('DELETE FROM post WHERE id=$1;')
        self.check('UPDATE link SET target_id=$1;')
        self.check("SELECT 'UPDATE post SET settings=1', $$UPDATE post SET settings=1$$;")

    def test_quoted_retained_column_is_the_real_column(self):
        self.check('UPDATE post SET "updated_at"=now();')

    def test_unmodelled_write_forms_fail_closed(self):
        for sql in ('UPDATE ONLY (post) SET updated_at=now();',
                    'UPDATE post SET (settings,updated_at)=($1,now());',
                    'MERGE INTO post USING profile ON true WHEN MATCHED THEN UPDATE SET updated_at=now();',
                    'WITH a AS (SELECT 1) MERGE INTO post USING profile ON true WHEN MATCHED THEN DELETE;',
                    'COPY post FROM STDIN;', 'DO $$ BEGIN UPDATE post SET settings=1; END $$;'):
            with self.subTest(sql=sql):
                self.check(sql, ok=False)

    def test_unclosed_input_is_refused(self):
        for sql in ('UPDATE post SET updated_at=now(', 'UPDATE post SET settings=\'unterminated',
                    'UPDATE post SET updated_at=now() /* unclosed', 'UPDATE post SET updated_at=now());'):
            with self.subTest(sql=sql):
                self.check(sql, ok=False)

    def test_statement_and_query_names_do_not_leak_between_queries(self):
        errors = gate.check_query('-- name: First :exec\nUPDATE post SET updated_at=now();\n'
                                  '-- name: Second :exec\nUPDATE profile SET description=$1;',
                                  {'post', 'profile'}, 'queries/probe.sql')
        self.assertIn('queries/probe.sql:4: query Second: profile UPDATE', errors[0])
        self.assertEqual(1, len(errors))

    def test_schema_discovery_extends_policy_by_column(self):
        tables = gate.timestamp_tables('CREATE TABLE no_clock(id uuid); CREATE TABLE "new_table" '
                                      '(id uuid, "updated_at" timestamptz); '
                                      "CREATE TABLE misleading(note text DEFAULT 'updated_at');")
        self.assertEqual({'new_table'}, tables)
        self.check('UPDATE new_table SET id=$1;', tables=tables, ok=False)
        self.check('UPDATE new_table SET updated_at=now();', tables=tables)
        self.check('UPDATE no_clock SET id=$1;', tables=tables)

    def test_cli_runs_without_git_and_refuses_a_missing_scan_scope(self):
        # Keep even ephemeral fixtures in the private tools/gates directory.
        with tempfile.TemporaryDirectory(dir=Path(__file__).parent) as tmp:
            root = Path(tmp)
            schema = root / gate.SCHEMA
            schema.parent.mkdir(parents=True)
            schema.write_text('CREATE TABLE post(id uuid,updated_at timestamptz);')
            query = root / gate.QUERIES / 'probe.sql'
            query.parent.mkdir(parents=True)
            query.write_text('-- name: Mutate :exec\nUPDATE post SET id=$1;')
            with contextlib.redirect_stderr(io.StringIO()) as err:
                self.assertEqual(1, gate.main(['--root', str(root)]))
            self.assertIn('query Mutate: post UPDATE', err.getvalue())
            query.write_text('UPDATE post SET updated_at=now();')
            with contextlib.redirect_stdout(io.StringIO()) as out:
                self.assertEqual(0, gate.main(['--root', str(root)]))
            self.assertIn('1 timestamp tables; 1 query files', out.getvalue())
            query.unlink()
            with contextlib.redirect_stderr(io.StringIO()) as err:
                self.assertEqual(1, gate.main(['--root', str(root)]))
            self.assertIn('query files missing', err.getvalue())


if __name__ == '__main__':
    unittest.main()
