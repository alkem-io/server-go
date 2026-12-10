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

# Git's repository-location variables (set for a hook) would point the fixture's commands at the enclosing checkout,
# and the gate base variables would override --base.
DROPPED = {*subprocess.run(['git', 'rev-parse', '--local-env-vars'], text=True, capture_output=True,
                           check=True).stdout.split(), 'GATE_BASE', 'PENDING_BASE', 'GATE_SNAPSHOT'}
ENV = {k: v for k, v in os.environ.items() if k not in DROPPED}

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
        return subprocess.run(['git', '-C', str(self.root), *args], text=True, capture_output=True, check=True,
                              env=ENV)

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
        run = subprocess.run([sys.executable, '-B', 'tools/gates/authz_classify.py', '--base', 'develop'],
                             cwd=self.root, text=True, capture_output=True, env=ENV)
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

    def test_go_has_privilege_argument_edit(self):
        self.rebase(SERVICE, textwrap.dedent("""\
            package app

            func (s *Service) Move(ctx context.Context, tx Tx, id, parent uuid.UUID, edge Edge) error {
            \tallowed, err := tx.Credentials().HasPrivilege(ctx,
            \t\tVerdictActor(ctx), id, edge.Privilege)
            \treturn check(allowed, err)
            }
            """))
        self.edit(SERVICE, 'VerdictActor(ctx), id,', 'VerdictActor(ctx), parent,')
        self.assertOnly(self.classify(), gated_actions={SERVICE: {
            'removed': [{'line': 5, 'text': '\t\tVerdictActor(ctx), id, edge.Privilege)'}],
            'added': [{'line': 5, 'text': '\t\tVerdictActor(ctx), parent, edge.Privilege)'}]}})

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
        self.rebase(QUERY, "SELECT v.target FROM verdict v WHERE v.privilege='READ';\n")
        self.edit(QUERY, "v.privilege='READ'", "v.privilege='UPDATE'")
        # outside the query directories a literal counts only in a file that calls an entry point
        self.edit('db/seed/settings.sql', "('READ')", "('UPDATE')")
        self.assertOnly(self.classify(), other_code=['db/seed/settings.sql'], gated_actions={QUERY: {
            'removed': [{'line': 1, 'text': "SELECT v.target FROM verdict v WHERE v.privilege='READ';"}],
            'added': [{'line': 1, 'text': "SELECT v.target FROM verdict v WHERE v.privilege='UPDATE';"}]}})

    def rebase(self, path, text):
        """Commit `path` as part of the base, so the test's change is an edit of it."""
        self.write(path, text)
        self.commit('base: ' + path)
        self.git('branch', '-f', 'develop')

    def test_go_embedded_call_across_concatenation(self):
        self.rebase(SERVICE, textwrap.dedent("""\
            package app

            func holders(tx Tx, privileges, classes string) {
            \ttx.Query(ctx, "SELECT actor FROM public.authz_holders(ARRAY[$1::uuid],\\n"+privileges+`,`+classes+
            \t\t`::public.authz_subject_match[],$2)`, target, of)
            \ttx.Query(ctx, "SELECT authz_evaluate(ARRAY[ROW($1,'" + priv + "')]," +
            \t\t"false)", target)
            }
            """))
        self.edit(SERVICE, '$2)`', '$3)`')
        self.edit(SERVICE, '"false)"', '"true)"')
        added = [x['line'] for x in self.classify()['gated_actions'][SERVICE]['added']]
        self.assertEqual(added, [5, 7])

    def test_go_escaped_newline_ends_sql_line_comment(self):
        self.rebase(SERVICE, textwrap.dedent("""\
            package app

            func media(tx Tx) {
            \ttx.Query(ctx, "-- media lookup\\nSELECT matrix_media_access(bound_actor(), $1)", uri)
            \ttx.Query(ctx, "-- by octal\\012SELECT authz_holders(\\x0a$1)", target)
            }
            """))
        self.edit(SERVICE, '$1)", uri)', '$2)", uri)')
        self.edit(SERVICE, '$1)", target)', '$2)", target)')
        added = [x['line'] for x in self.classify()['gated_actions'][SERVICE]['added']]
        self.assertEqual(added, [4, 5])

    def test_go_entry_point_name_escaped_or_split(self):
        self.rebase(SERVICE, textwrap.dedent("""\
            package app

            func names(tx Tx) {
            \ttx.Query(ctx, "SELECT \\x61uthz_evaluate(\\n  demands, false)", a)
            \ttx.Query(ctx, "SELECT authz_" + "evaluate(\\n" +
            \t\t"  demands, false)", b)
            }
            """))
        self.edit(SERVICE, 'false)", a)', 'true)", a)')
        self.edit(SERVICE, 'false)", b)', 'true)", b)')
        added = [x['line'] for x in self.classify()['gated_actions'][SERVICE]['added']]
        self.assertEqual(added, [4, 6])

    def test_go_quoted_entry_point_raw_and_interpreted(self):
        self.rebase(SERVICE, textwrap.dedent("""\
            package app

            func quoted(tx Tx) {
            \ttx.Query(ctx, `SELECT public."authz_evaluate"(
            \t  demands, false)`, a)
            \ttx.Query(ctx, "SELECT public.\\"authz_evaluate\\"(\\n" +
            \t\t"  demands, false)", b)
            \tlog(ctx, "queried")
            }
            """))
        self.edit(SERVICE, 'false)`, a)', 'true)`, a)')
        self.edit(SERVICE, 'false)", b)', 'true)", b)')
        # a changed line after the calls is no check: both calls end where their Go source ends
        self.edit(SERVICE, '"queried"', '"checked"')
        self.assertOnly(self.classify(), other_code=[SERVICE], gated_actions={SERVICE: {
            'removed': [{'line': 5, 'text': '\t  demands, false)`, a)'},
                        {'line': 7, 'text': '\t\t"  demands, false)", b)'}],
            'added': [{'line': 5, 'text': '\t  demands, true)`, a)'},
                      {'line': 7, 'text': '\t\t"  demands, true)", b)'}]}})

    def test_file_set_wrapper_call_argument_edit(self):
        self.rebase(QUERY, textwrap.dedent("""\
            -- name: FileReadable :one
            SELECT r.can_read FROM public.file_read_set(bound_actor(),
              ARRAY[sqlc.arg(file)::uuid]) AS r(id,can_read);
            -- name: FileAdmin :one
            SELECT v.can_admin FROM file_access_set(bound_actor(),
              ARRAY[sqlc.arg(file)::uuid]) AS v(id,can_read,can_read_upload_metadata,can_admin);
            """))
        self.edit(QUERY, 'ARRAY[sqlc.arg(file)::uuid]) AS r', 'ARRAY[sqlc.arg(asset)::uuid]) AS r')
        self.edit(QUERY, 'ARRAY[sqlc.arg(file)::uuid]) AS v', 'ARRAY[sqlc.arg(asset)::uuid]) AS v')
        self.assertOnly(self.classify(), gated_actions={QUERY: {
            'removed': [{'line': 3, 'text': '  ARRAY[sqlc.arg(file)::uuid]) AS r(id,can_read);'},
                        {'line': 6, 'text': '  ARRAY[sqlc.arg(file)::uuid]) AS v(id,can_read,can_read_upload_metadata,can_admin);'}],
            'added': [{'line': 3, 'text': '  ARRAY[sqlc.arg(asset)::uuid]) AS r(id,can_read);'},
                      {'line': 6, 'text': '  ARRAY[sqlc.arg(asset)::uuid]) AS v(id,can_read,can_read_upload_metadata,can_admin);'}]}})

    def test_sql_parenthesis_in_string_before_changed_argument(self):
        media = 'internal/adapter/postgres/queries/media.sql'
        self.rebase(media, "SELECT matrix_media_access(bound_actor(), 'mxc://x)' ||\n  sqlc.arg(uri)::text);\n")
        self.edit(media, 'sqlc.arg(uri)', 'sqlc.arg(path)')
        self.assertOnly(self.classify(), gated_actions={media: {
            'removed': [{'line': 2, 'text': '  sqlc.arg(uri)::text);'}],
            'added': [{'line': 2, 'text': '  sqlc.arg(path)::text);'}]}})

    def test_sql_quoted_entry_point(self):
        self.rebase('db/seed/check.sql', 'SELECT public."authz_evaluate"(\n  demands(), false);\n')
        self.edit('db/seed/check.sql', 'false', 'true')
        self.assertOnly(self.classify(), gated_actions={'db/seed/check.sql': {
            'removed': [{'line': 2, 'text': '  demands(), false);'}],
            'added': [{'line': 2, 'text': '  demands(), true);'}]}})

    def test_query_dollar_quoted_literal(self):
        self.rebase(QUERY, 'SELECT $p$READ$p$::public.authz_privilege;\n')
        self.edit(QUERY, '$p$READ$p$', '$p$UPDATE$p$')
        self.assertOnly(self.classify(), gated_actions={QUERY: {
            'removed': [{'line': 1, 'text': 'SELECT $p$READ$p$::public.authz_privilege;'}],
            'added': [{'line': 1, 'text': 'SELECT $p$UPDATE$p$::public.authz_privilege;'}]}})

    def test_wrapper_body_argument_edit(self):
        # a non-authz function whose body calls an entry point, as file_read_set calls authz_file_access
        self.rebase(SCHEMA, BASE_FILES[SCHEMA] + textwrap.dedent("""\
            CREATE FUNCTION public.file_read_set(p_files uuid[]) RETURNS SETOF uuid LANGUAGE plpgsql AS $$
            BEGIN
              RETURN QUERY SELECT a.id FROM public.authz_file_access(p_files,
                false) a;
            END $$;
            """))
        self.edit(SCHEMA, '    false) a;', '    true) a;')
        self.assertOnly(self.classify(), gated_actions={SCHEMA: {
            'removed': [{'line': 14, 'text': '    false) a;'}], 'added': [{'line': 14, 'text': '    true) a;'}]}})

    def test_inter_hunk_context_setting(self):
        # two separate check edits must keep their own line numbers whatever the user's diff settings
        self.git('config', 'diff.interHunkContext', '20')
        self.edit(QUERY, "ROW(sqlc.arg(owner)::uuid,'READ'::", "ROW(sqlc.arg(owner)::uuid,'UPDATE'::")
        self.edit(QUERY, "v.privilege='READ'", "v.privilege='UPDATE'")
        sides = self.classify()['gated_actions'][QUERY]
        self.assertEqual([x['line'] for x in sides['removed']], [3, 6])
        self.assertEqual([x['line'] for x in sides['added']], [3, 6])

    def test_dollar_quoted_enum_label(self):
        self.rebase(SCHEMA, BASE_FILES[SCHEMA].replace("'READ','UPDATE'", "'READ',$e$UPDATE$e$"))
        self.rebase(QUERY, "SELECT v.target FROM verdict v WHERE v.privilege='READ';\n")
        self.edit(QUERY, "'READ'", "'UPDATE'")
        self.assertOnly(self.classify(), gated_actions={QUERY: {
            'removed': [{'line': 1, 'text': "SELECT v.target FROM verdict v WHERE v.privilege='READ';"}],
            'added': [{'line': 1, 'text': "SELECT v.target FROM verdict v WHERE v.privilege='UPDATE';"}]}})

    def test_label_replaced(self):
        # the removed label is known only at base, the added one only at HEAD
        self.rebase(QUERY, "SELECT v.target FROM verdict v WHERE v.privilege='UPDATE';\n")
        self.edit(SCHEMA, "'READ','UPDATE'", "'READ','MOVE'")
        self.edit(QUERY, "'UPDATE'", "'MOVE'")
        result = self.classify()
        self.assertEqual(result['gated_actions'], {QUERY: {
            'removed': [{'line': 1, 'text': "SELECT v.target FROM verdict v WHERE v.privilege='UPDATE';"}],
            'added': [{'line': 1, 'text': "SELECT v.target FROM verdict v WHERE v.privilege='MOVE';"}]}})
        self.assertEqual([h['path'] for h in result['rule_support']], [SCHEMA])

    def test_source_marked_binary(self):
        self.write('.gitattributes', '*.go binary\n')
        self.edit(SERVICE, '\treturn s.repo', '\ts.Guard.CheckPrivilege(ctx, id, privilegeUpdate)\n\treturn s.repo')
        self.assertOnly(self.classify(), gated_actions={SERVICE: {'removed': [], 'added': [
            {'line': 4, 'text': '\ts.Guard.CheckPrivilege(ctx, id, privilegeUpdate)'}]}})

    def test_blank_line_only(self):
        self.edit(SERVICE, 'package app\n', 'package app\n\n')
        self.assertOnly(self.classify(), other_code=[SERVICE])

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
