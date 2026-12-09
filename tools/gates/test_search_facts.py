"""Search-facts gate witnesses: every watched pattern is found, unwatched writes are not, each ledger failure fails."""
import pathlib
import tempfile
import unittest

import check_search_facts as gate

SCHEMA = '''
CREATE FUNCTION create_entity_with_profile(p_type text) RETURNS uuid LANGUAGE sql AS $$ INSERT INTO profile(entity_id) VALUES (gen_random_uuid()) RETURNING entity_id $$;
CREATE FUNCTION create_thing_graph(p text) RETURNS uuid LANGUAGE sql AS $$ SELECT create_entity_with_profile('space') $$;
CREATE FUNCTION trg_moves() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN UPDATE post SET stage_id = NULL WHERE id = NEW.id; RETURN NEW; END $$;
CREATE FUNCTION touch() RETURNS void LANGUAGE sql AS $$ UPDATE post SET updated_at = now() $$;
'''
Q = 'internal/adapter/postgres/queries/probe.sql'


def found(sql='', literal=None, schema=SCHEMA):
    queries = [(Q, '-- name: Probe :exec\n' + sql)] if sql else []
    literals = [('internal/app/probe.go', 'Probe', literal)] if literal else []
    return set(gate.writes(schema, queries, literals))


class PatternTests(unittest.TestCase):
    def test_schema_function_bodies_and_derived_factories(self):
        self.assertEqual({'db/schema.sql:trg_moves:post'}, found())

    def test_row_tables_insert_and_delete(self):
        for sql, table in (('INSERT INTO profile(entity_id) VALUES ($1);', 'profile'),
                           ('DELETE FROM public.profile WHERE entity_id=$1;', 'profile'),
                           ('INSERT INTO label(entity_id,value_id) VALUES ($1,$2) ON CONFLICT DO NOTHING;', 'label'),
                           ('WITH d AS (DELETE FROM ONLY label WHERE entity_id=$1 RETURNING 1) SELECT 1;', 'label')):
            with self.subTest(sql=sql):
                self.assertIn(f'{Q}:Probe:{table}', found(sql))

    def test_each_watched_column(self):
        for table, columns in gate.COLUMNS.items():
            for column in columns:
                with self.subTest(table=table, column=column):
                    self.assertIn(f'{Q}:Probe:{table}', found(f'UPDATE {table} t SET {column} = $2, updated_at = now() WHERE id = $1;'))

    def test_upsert_arm(self):
        self.assertIn(f'{Q}:Probe:post', found('INSERT INTO post(id) VALUES ($1) ON CONFLICT (id) DO UPDATE SET content_kind = $2;'))

    def test_factory_calls_direct_and_wrapped(self):
        self.assertIn(f'{Q}:Probe:entity', found("SELECT create_entity_with_profile('post');"))
        self.assertIn(f'{Q}:Probe:entity', found("SELECT create_thing_graph('x');"))

    def test_unwatched_writes_are_ignored(self):
        for sql in ('UPDATE profile SET updated_at = now() WHERE entity_id = $1;',
                    'UPDATE post SET settings = $2 WHERE id = $1;', 'INSERT INTO choice(value) VALUES ($1);',
                    'SELECT display_name FROM profile;', 'SELECT id FROM post FOR UPDATE;'):
            with self.subTest(sql=sql):
                self.assertEqual(set(), found(sql, schema=''))

    def test_go_literals_including_fragments(self):
        key = 'internal/app/probe.go:Probe:'
        self.assertEqual({key + 'profile'}, found(literal='UPDATE profile SET\n display_name = COALESCE($2, display_name) WHERE entity_id = $1', schema=''))
        self.assertEqual({key + 'label'}, found(literal="INSERT INTO label (entity_id) VALUES ($1) ON CONFLICT (COALESCE(actor_id,'", schema=''))
        self.assertEqual({key + 'entity'}, found(literal='SELECT create_entity_with_profile($1)', schema=''))
        self.assertEqual({key + 'document'}, found(literal='INSERT INTO document(id) VALUES ($1) ON CONFLICT (id) DO UPDATE SET doc_type=$2', schema=''))
        self.assertEqual(set(), found(literal='update failed: %w', schema=''))
        self.assertEqual(set(), found(literal='UPDATE entity SET handle=$2 WHERE id=$1', schema=''))


class LedgerTests(unittest.TestCase):
    HEADER = 'write\tcover\treason\ttest\n'

    def run_gate(self, ledger, writes, declared=('TestEditEnqueues',)):
        rows, errors = gate.ledger(self.HEADER + ledger)
        return errors + gate.check(dict.fromkeys(writes, ''), rows, set(declared))

    def test_go_fragments_detect_quoted_relations(self):
        for sql, table in (
            ('UPDATE "profile" SET display_name=$2 WHERE entity_id=$1', 'profile'),
            ('DELETE FROM ONLY "public"."label" WHERE entity_id=$1', 'label'),
            ('UPDATE "public".post SET stage_id=$1 WHERE id=$2', 'post'),
            ('INSERT INTO "public"."post" (id) VALUES ($1) ON CONFLICT (id) DO UPDATE SET stage_id=$2', 'post'),
        ):
            with self.subTest(sql=sql):
                self.assertEqual(gate.watched_fragment(sql, {gate.ROOT_FACTORY}), {table})

    def test_go_statement_uses_top_level_set_clauses_and_insert_target(self):
        for sql, table in (
            ('UPDATE profile SET updated_at=(SELECT now() FROM entity WHERE id=$1), display_name=$2 WHERE entity_id=$1', 'profile'),
            ('WITH a AS (INSERT INTO file(id) VALUES($1)) INSERT INTO post(id) VALUES($2) '
             'ON CONFLICT(id) DO UPDATE SET content_kind=$3', 'post'),
        ):
            with self.subTest(sql=sql):
                self.assertEqual(gate.watched_fragment(sql, {gate.ROOT_FACTORY}), {table})

    def test_complete_ledger_passes(self):
        self.assertEqual([], self.run_gate('a:Q:profile\tentity.changed.v1\t\tTestEditEnqueues\nb:Q:label\texempt\tseed: start-up\t\n',
                                           ['a:Q:profile', 'b:Q:label']))

    def test_unlisted_write_names_the_statement(self):
        errors = self.run_gate('', ['a:UpdateTagline:profile'])
        self.assertEqual(['a:UpdateTagline:profile: watched write without a tools/gates/search-facts.tsv row'], errors)

    def test_orphan_row_names_the_row(self):
        errors = self.run_gate('gone:Q:profile\tentity.changed.v1\t\tTestEditEnqueues\n', [])
        self.assertEqual(['tools/gates/search-facts.tsv: row gone:Q:profile matches no watched write'], errors)

    def test_unknown_kind_and_reasonless_exemption(self):
        self.assertTrue(any('post.changed.v1' in e for e in self.run_gate('a:Q:post\tpost.changed.v1\t\tTestEditEnqueues\n', ['a:Q:post'])))
        self.assertTrue(any('needs a reason' in e for e in self.run_gate('a:Q:post\texempt\tbecause\t\n', ['a:Q:post'])))
        self.assertTrue(any('needs a reason' in e for e in self.run_gate('a:Q:post\texempt\t\t\n', ['a:Q:post'])))

    def test_a_fact_row_names_an_existing_test(self):
        self.assertEqual(['tools/gates/search-facts.tsv:2: a:Q:post names a fact and needs the test that proves it'],
                         self.run_gate('a:Q:post\tentity.changed.v1\t\t\n', ['a:Q:post']))
        self.assertEqual(['tools/gates/search-facts.tsv: row a:Q:post names TestGone, which no _test.go file declares'],
                         self.run_gate('a:Q:post\tentity.changed.v1\t\tTestGone\n', ['a:Q:post']))

    def test_declared_tests_are_read_from_test_files(self):
        with tempfile.TemporaryDirectory() as root:
            pathlib.Path(root, 'a_test.go').write_text('package a\n\nfunc TestEditEnqueues(t *testing.T) {}\nfunc helper() {}\n')
            pathlib.Path(root, 'a.go').write_text('package a\n\nfunc TestNotATest(t *testing.T) {}\n')
            self.assertEqual({'TestEditEnqueues'}, gate.tests(pathlib.Path(root)))

    def test_malformed_ledger(self):
        self.assertTrue(gate.ledger('write\tcover\treason\n')[1])
        self.assertTrue(gate.ledger(self.HEADER + 'a\tb\tc\n')[1])
        self.assertTrue(gate.ledger(self.HEADER + 'a\tentity.changed.v1\t\tTestX\na\tentity.changed.v1\t\tTestX\n')[1])


if __name__ == '__main__':
    unittest.main()
