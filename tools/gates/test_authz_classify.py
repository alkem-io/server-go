"""The authorization check classifier against throwaway Git repositories: `develop` is the base, each test commits
one change on a branch and reads the JSON that authz_classify.py prints for it."""
import json
import os
import subprocess
import sys
import tempfile
import textwrap
import unittest
from pathlib import Path

HERE = Path(__file__).resolve().parent
SCHEMA = 'db/schema.sql'
QUERY = 'internal/adapter/postgres/queries/file.sql'
SERVICE = 'internal/app/space.go'

BASE_FILES = {
    SCHEMA: textwrap.dedent("""\
        CREATE TYPE public.authz_privilege AS ENUM (
          'READ','UPDATE'
        );
        CREATE TABLE entity (id uuid PRIMARY KEY, note text);
        CREATE FUNCTION public.authz_evaluate(p_target uuid) RETURNS boolean LANGUAGE sql STABLE AS $$
          SELECT EXISTS (SELECT FROM entity e WHERE e.id=p_target)
        $$;
        CREATE FUNCTION public.touch(p uuid) RETURNS void LANGUAGE sql AS $$
          UPDATE entity SET note='x' WHERE id=p
        $$;
        """),
    'db/guard-checks.sql': "SELECT assert_ok('first', true);\n",
    'db/seed/rules/grant_rule.tsv': 'privilege\trole\nREAD\tmember\n',
    'integration/authz/native/kernel.c': 'int check(void) { return 0; }\n',
    'internal/adapter/postgres/scope/authorization.go': 'package scope\n\nconst actorSetting = "authz.actor"\n',
    QUERY: textwrap.dedent("""\
        -- name: OwnerReadable :one
        SELECT v.allowed FROM public.authz_evaluate(
          ARRAY[ROW(sqlc.arg(owner)::uuid,'READ'::public.authz_privilege)::public.authz_demand],
          false) v;
        -- name: Verdicts :many
        SELECT v.target FROM verdict v WHERE v.privilege='READ';
        """),
    SERVICE: textwrap.dedent("""\
        package app

        func (s *Service) Rename(ctx context.Context, id uuid.UUID) error {
        \treturn s.repo.Rename(ctx, id)
        }
        """),
    'db/seed/settings.sql': "INSERT INTO setting(name) VALUES ('READ');\n",
}

EMPTY = {'binding': [], 'evaluator_sql': [], 'gated_actions': {}, 'kernel': [], 'other_code': [], 'rule_rows': [],
         'rule_support': []}


class Classifier(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.root = Path(tmp.name)
        self.git('init', '-q', '-b', 'develop')
        for k, v in (('user.email', 'gate@example.invalid'), ('user.name', 'Gate Probe'), ('commit.gpgsign', 'false'),
                     ('core.hooksPath', '/dev/null')):
            self.git('config', k, v)
        for name in ('gatelib.py', 'sqlstmt.py', 'authz_classify.py'):
            self.write(f'tools/gates/{name}', (HERE / name).read_text())
        for path, text in BASE_FILES.items():
            self.write(path, text)
        self.commit('base')
        self.git('checkout', '-q', '-b', 'change')

    def git(self, *args):
        return subprocess.run(['git', '-C', str(self.root), *args], text=True, capture_output=True, check=True)

    def write(self, path, text):
        p = self.root / path
        p.parent.mkdir(parents=True, exist_ok=True)
        p.write_text(text)

    def edit(self, path, old, new):
        text = (self.root / path).read_text()
        self.assertIn(old, text)
        self.write(path, text.replace(old, new, 1))

    def commit(self, message):
        self.git('add', '-A')
        self.git('commit', '-q', '-m', message)

    def classify(self):
        self.commit('change')
        # an uncommitted edit is not part of the committed diff the classifier reads
        self.write('internal/app/uncommitted.go', 'package app\n')
        env = {k: v for k, v in os.environ.items() if k not in ('GATE_BASE', 'PENDING_BASE', 'GATE_SNAPSHOT')}
        run = subprocess.run([sys.executable, '-B', 'tools/gates/authz_classify.py', '--base', 'develop'],
                             cwd=self.root, text=True, capture_output=True, env=env)
        self.assertEqual(run.returncode, 0, run.stderr)
        result = json.loads(run.stdout)
        self.assertEqual(run.stdout, json.dumps(result, indent=2, sort_keys=True) + '\n')
        return result

    def assertOnly(self, result, **expected):
        self.assertEqual(result, {**EMPTY, **expected})

    def test_no_authorization_change(self):
        self.edit(SERVICE, 's.repo.Rename(ctx, id)', 's.repo.Rename(ctx, id, true)')
        self.write('docs/note.md', 'CheckPrivilege( in prose\n')
        self.assertOnly(self.classify(), other_code=[SERVICE])

    def test_go_guard_call_added(self):
        self.edit(SERVICE, '\treturn s.repo', (
            '\t// CheckPrivilege(ctx, id) in a comment is no call\n'
            '\tif ok, err := s.Guard.CheckPrivilege(ctx,\n'
            '\t\tid, "UPDATE"); err != nil || !ok {\n'
            '\t\treturn errors.New("CheckPrivilege(")\n'
            '\t}\n'
            '\tif _, err := checkVisibleAction(ctx, s.Guard, id, privilegeUpdate); err != nil {\n'
            '\t\treturn err\n'
            '\t}\n'
            '\treturn s.repo'))
        result = self.classify()
        self.assertOnly(result, other_code=[SERVICE], gated_actions={SERVICE: {'removed': [], 'added': [
            {'line': 5, 'text': '\tif ok, err := s.Guard.CheckPrivilege(ctx,'},
            {'line': 6, 'text': '\t\tid, "UPDATE"); err != nil || !ok {'},
            {'line': 9, 'text': '\tif _, err := checkVisibleAction(ctx, s.Guard, id, privilegeUpdate); err != nil {'},
        ]}})

    def test_go_decide_and_embedded_sql(self):
        self.edit(SERVICE, '\treturn s.repo.Rename(ctx, id)', (
            "\tconst q = `SELECT allowed FROM authz_evaluate(\n"
            "\t  ARRAY[ROW($1,'READ')::authz_demand], false)`\n"
            '\tallowed, err := s.Access.Decide(ctx, actor, targets, privileges)\n'
            '\treturn s.repo.Rename(ctx, id)'))
        lines = [x['line'] for x in self.classify()['gated_actions'][SERVICE]['added']]
        self.assertEqual(lines, [4, 5, 6])

    def test_query_entry_point_demand_changed(self):
        self.edit(QUERY, "ROW(sqlc.arg(owner)::uuid,'READ'::", "ROW(sqlc.arg(owner)::uuid,'UPDATE'::")
        self.assertOnly(self.classify(), gated_actions={QUERY: {
            'removed': [{'line': 3, 'text': "  ARRAY[ROW(sqlc.arg(owner)::uuid,'READ'::public.authz_privilege)::public.authz_demand],"}],
            'added': [{'line': 3, 'text': "  ARRAY[ROW(sqlc.arg(owner)::uuid,'UPDATE'::public.authz_privilege)::public.authz_demand],"}]}})

    def test_query_literal_without_entry_point(self):
        self.write(QUERY, "SELECT v.target FROM verdict v WHERE v.privilege='READ';\n")
        self.commit('a query file that calls no entry point')
        self.git('branch', '-f', 'develop')
        self.edit(QUERY, "v.privilege='READ'", "v.privilege='UPDATE'")
        # outside the query directories a literal counts only in a file that calls an entry point
        self.edit('db/seed/settings.sql', "('READ')", "('UPDATE')")
        self.assertOnly(self.classify(), other_code=['db/seed/settings.sql'], gated_actions={QUERY: {
            'removed': [{'line': 1, 'text': "SELECT v.target FROM verdict v WHERE v.privilege='READ';"}],
            'added': [{'line': 1, 'text': "SELECT v.target FROM verdict v WHERE v.privilege='UPDATE';"}]}})

    def test_rule_row_file(self):
        self.edit('db/seed/rules/grant_rule.tsv', 'READ\tmember\n', 'READ\tmember\nUPDATE\tadmin\n')
        self.write('db/seed/rules/new_rule.tsv', 'x\n')
        self.assertOnly(self.classify(), rule_rows=['db/seed/rules/grant_rule.tsv', 'db/seed/rules/new_rule.tsv'])

    def test_enum_value_added(self):
        self.edit(SCHEMA, "'READ','UPDATE'\n", "'READ','UPDATE',\n  'MOVE'\n")
        support = self.classify()
        self.assertOnly(support, rule_support=[{
            'path': SCHEMA, 'id': support['rule_support'][0]['id'], 'old_start': 2, 'old_lines': 1, 'new_start': 2,
            'new_lines': 2, 'removed': ["  'READ','UPDATE'"], 'added': ["  'READ','UPDATE',", "  'MOVE'"]}])

    def test_guard_checks_line(self):
        self.edit('db/guard-checks.sql', "('first', true);\n", "('first', true);\nSELECT assert_ok('second', true);\n")
        result = self.classify()
        self.assertEqual([(h['path'], h['added']) for h in result['rule_support']],
                         [('db/guard-checks.sql', ["SELECT assert_ok('second', true);"])])
        self.assertOnly(result, rule_support=result['rule_support'])

    def test_kernel_file(self):
        self.edit('integration/authz/native/kernel.c', 'return 0', 'return 1')
        self.assertOnly(self.classify(), kernel=['integration/authz/native/kernel.c'])

    def test_evaluator_function_edit(self):
        self.edit(SCHEMA, 'WHERE e.id=p_target)', 'WHERE e.id=p_target AND e.note IS NULL)')
        result = self.classify()
        self.assertEqual([(h['path'], h['added']) for h in result['evaluator_sql']],
                         [(SCHEMA, ['  SELECT EXISTS (SELECT FROM entity e WHERE e.id=p_target AND e.note IS NULL)'])])
        self.assertOnly(result, evaluator_sql=result['evaluator_sql'])

    def test_other_schema_function_edit(self):
        self.edit(SCHEMA, "SET note='x'", "SET note='y'")
        self.assertOnly(self.classify(), other_code=[SCHEMA])

    def test_binding_file(self):
        self.edit('internal/adapter/postgres/scope/authorization.go', '"authz.actor"', '"authz.subject"')
        self.assertOnly(self.classify(), binding=['internal/adapter/postgres/scope/authorization.go'])

    def test_generated_files_ignored(self):
        call = 'package x\n\nfunc f() { g.CheckPrivilege(ctx, id, "READ") }\n'
        for path in ('internal/adapter/postgres/sqlc/file.sql.go', 'internal/adapter/graphql/generated/root.go',
                     'internal/adapter/graphql/model/models_gen.go', 'internal/app/access.gen.go',
                     'internal/adapter/postgres/page_queries/forum.gen.sql.in'):
            self.write(path, call)
        self.write('migrations/0001_initial.up.sql', "SELECT authz_evaluate(ARRAY[ROW(x,'READ')]);\n")
        self.assertOnly(self.classify())


if __name__ == '__main__':
    unittest.main()
