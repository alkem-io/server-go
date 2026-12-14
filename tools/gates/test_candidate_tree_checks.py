"""Public entry identity checks in real Git fixtures; command fixtures are not native qualification."""
import hashlib
import json
import os
from pathlib import Path
import re
import shutil
import subprocess
import tempfile
import unittest

REPO = Path(__file__).resolve().parents[2]
OUTPUTS = (
    'internal/adapter/graphql/schema/connections.gen.graphql',
    'internal/adapter/postgres/sqlc/fixture.go',
    'internal/adapter/graphql/generated/fixture.go',
    'internal/adapter/graphql/model/fixture.go',
)
COMMAND = r'''#!/usr/bin/env python3
import json
import os
from pathlib import Path
import subprocess
import sys

name = Path(sys.argv[0]).name
args = sys.argv[1:]
control = json.loads(Path(os.environ['FIXTURE_CONTROL']).read_text())
phase = Path(args[1]).name if name == 'go' and len(args) > 1 and args[0] == 'run' else name
with open(os.environ['FIXTURE_CALL_LOG'], 'a') as log:
    log.write(json.dumps({'tool': name, 'args': args, 'phase': phase}) + '\n')
if name == 'go' and args == ['env', 'GOPATH']:
    print(Path.cwd() / 'gopath')
    sys.exit(0)
if phase == 'gen-migration' and '-seed-check' in args:   # schema-check's seed-row step
    print("DO $$ BEGIN RAISE NOTICE 'seed fixture ok'; END $$;")
if control.get('phase') == phase:
    action = control.get('action')
    path = Path(control.get('path', 'payload.txt'))
    if action in ('write', 'stage'):
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_text(control.get('content', 'changed\n'))
    elif action == 'delete':
        path.unlink()
    elif action == 'index_head':
        subprocess.run(['git', 'read-tree', 'HEAD'], check=True)
    if action == 'stage':
        subprocess.run(['git', 'add', '--', str(path)], check=True)
    if control.get('fail'):
        print('fixture validation failure', file=sys.stderr)
        sys.exit(13)
if phase in ('gen-connections', 'sqlc', 'gqlgen'):
    outputs = {
        'gen-connections': ['internal/adapter/graphql/schema/connections.gen.graphql'],
        'sqlc': ['internal/adapter/postgres/sqlc/fixture.go'],
        'gqlgen': ['internal/adapter/graphql/generated/fixture.go', 'internal/adapter/graphql/model/fixture.go'],
    }
    for output in outputs[phase]:
        Path(output).write_text(Path('source.txt').read_text())
if name == 'psql':
    query = args[args.index('-c') + 1] if '-c' in args else sys.stdin.read()
    if 'current_database()' in query:
        print('fixture')
    elif 'link_protocol_role(' in query:
        print('00000000-0000-0000-0000-000000000001|00000000-0000-0000-0000-000000000002|00000000-0000-0000-0000-000000000003')
    elif 'false AND' in query:
        if not control.get('false_guard_passes'):
            print('ERROR: assertion failed: fixture', file=sys.stderr)
            sys.exit(1)
    elif "RAISE NOTICE 'seed " in query:
        print('NOTICE:  seed fixture ok', file=sys.stderr)
    elif 'SET track_functions' in query:
        print('psql:<stdin>:1: NOTICE:  00000: ok fixture\n'
              'psql:<stdin>:2: NOTICE:  00000: ok protected_tables_truncate_rejected', file=sys.stderr)
'''


class CandidateTreeChecks(unittest.TestCase):
    def fixture(self, entry):
        temp = tempfile.TemporaryDirectory(prefix='candidate-entry-')
        self.addCleanup(temp.cleanup)
        self.temp = Path(temp.name)
        self.root = self.temp / 'repo'
        self.root.mkdir()
        self.entry = entry
        self.control = self.temp / 'control.json'
        self.calls = self.temp / 'calls.jsonl'
        self.control.write_text('{}')
        self.env = dict(os.environ, FIXTURE_CONTROL=str(self.control), FIXTURE_CALL_LOG=str(self.calls),
                        GATE_BASE='origin/develop', LEDGER_DB='fixture', PYTHONDONTWRITEBYTECODE='1')
        for key in ('PENDING_BASE', 'GATE_SNAPSHOT', 'GATE_BRANCH', 'GITHUB_HEAD_REF'):
            self.env.pop(key, None)
        for path in ('Makefile', 'scripts/schema-check.sh', 'tools/gates/gatelib.py', 'tools/gates/evaluator_pending.py'):
            dest = self.root / path
            dest.parent.mkdir(parents=True, exist_ok=True)
            shutil.copy2(REPO / path, dest)
        for tool in ('go', 'sqlc', 'psql', 'pg_dump'):
            self.write('bin/' + tool, COMMAND)
            (self.root / 'bin' / tool).chmod(0o755)
        self.env['PATH'] = str(self.root / 'bin') + os.pathsep + self.env['PATH']
        self.write('source.txt', 'before\n')
        self.write('payload.txt', 'payload\n')
        self.write('db/schema.sql', 'SELECT 1;\n')
        self.write('migrations/0001_initial.up.sql', 'SELECT 1;\n')
        self.write('db/guard-checks.sql',
                   "SELECT assert_ok('fixture', true);\nRAISE NOTICE 'ok protected_tables_truncate_rejected';\n")
        self.write('db/evaluator-pending.tsv', 'kind\tname\twaits_for\texpected_failure\tbasis\n')
        self.write('db/seed/rules/capabilities.tsv', 'capability\tbasis\n')
        self.write('integration/authz/native/install-acl.sh', '#!/bin/sh\nexit 0\n')
        for path in OUTPUTS:
            self.write(path, 'before\n')
        self.git('init', '-q', '-b', 'develop')
        for key, value in [('user.name', 'Candidate entry fixture'), ('user.email', 'candidate@example.invalid'),
                           ('commit.gpgsign', 'false')]:
            self.git('config', key, value)
        self.git('add', '.')
        self.git('commit', '-qm', 'fixture base')
        self.git('update-ref', 'refs/remotes/origin/develop', 'HEAD')
        self.write('anchor.txt', 'anchor\n')
        self.git('add', '.')
        self.git('commit', '-qm', 'fixture descendant')

    def write(self, path, text):
        p = self.root / path
        p.parent.mkdir(parents=True, exist_ok=True)
        p.write_text(text)

    def git(self, *args, check=True):
        result = subprocess.run(['git', '--no-optional-locks', *args], cwd=self.root,
                                env=self.env, capture_output=True, check=check)
        return result.stdout

    def candidate(self):
        self.write('candidate.txt', 'candidate\n')
        self.git('add', 'candidate.txt')

    def run_entry(self, **control):
        self.control.write_text(json.dumps(control))
        args = ['bash', 'scripts/schema-check.sh']
        return subprocess.run(args, cwd=self.root, env=self.env, capture_output=True, text=True)

    def identity(self):
        base = self.git('merge-base', 'HEAD', self.env['GATE_BASE']).strip()
        return hashlib.sha256(b'candidate-stage0-v1\0' + base + b'\0' +
                              self.git('ls-files', '--stage', '-z')).hexdigest()

    def evidence(self, result):
        return re.findall(r'candidate snapshot ([0-9a-f]{64}) HEAD ([0-9a-f]{40})', result.stderr)

    def validators(self):
        calls = [json.loads(s) for s in self.calls.read_text().splitlines()] if self.calls.exists() else []
        return [c for c in calls if not (c['tool'] == 'go' and c['args'] == ['env', 'GOPATH'])]

    def test_ordinary_junk_and_unstaged_inputs_preserve_success_and_failure(self):
        for entry in ('schema',):
            for failure in (False, True):
                with self.subTest(entry=entry, failure=failure):
                    self.fixture(entry)
                    self.write('.omc/docs/untracked.md', 'ordinary junk\n')
                    self.write('payload.txt', 'ordinary unstaged\n')
                    result = self.run_entry(phase='gen-migration', fail=failure)
                    self.assertEqual(result.returncode, (2 if entry == 'drift' else 13) if failure else 0,
                                     result.stdout + result.stderr)
                    self.assertEqual(self.evidence(result), [])
                    self.assertTrue(self.validators())

    def test_exact_stage0_identity_covers_bytes_modes_links_paths_and_real_base(self):
        for entry in ('schema',):
            with self.subTest(entry=entry):
                self.fixture(entry)
                self.write('candidate-new.txt', 'new\n')
                (self.root / 'binary').write_bytes(b'\0\xff\x00')
                (self.root / 'binary').chmod(0o755)
                (self.root / 'link').symlink_to('payload.txt')
                (self.root / 'payload.txt').unlink()
                self.git('add', '-A')
                self.git('config', 'core.abbrev', '7')
                self.env['GATE_BASE'] = 'HEAD'
                self.env['PENDING_BASE'] = 'origin/develop'
                expected = self.identity()
                before = self.git('ls-files', '--stage', '-z')
                result = self.run_entry()
                self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
                self.assertEqual(self.evidence(result), [(expected, self.git('rev-parse', 'HEAD').decode().strip())] * 2)
                self.assertEqual(self.git('ls-files', '--stage', '-z'), before)

    def test_staged_fresh_outputs_need_no_candidate_commit(self):
        for entry in ('schema',):
            with self.subTest(entry=entry):
                self.fixture(entry)
                head = self.git('rev-parse', 'HEAD')
                self.write('source.txt', 'after\n')
                for path in OUTPUTS:
                    self.write(path, 'after\n')
                self.git('add', '-A')
                result = self.run_entry()
                self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
                self.assertEqual(len(self.evidence(result)), 2)
                self.assertEqual(self.git('rev-parse', 'HEAD'), head)

    def test_candidate_omitted_input_refusals_run_no_validation(self):
        for entry in ('schema',):
            for kind in ('unstaged', 'untracked', 'deleted', 'mode', 'link-target',
                         'link-to-regular', 'regular-to-link'):
                with self.subTest(entry=entry, kind=kind):
                    self.fixture(entry)
                    self.candidate()
                    if kind == 'unstaged':
                        self.write('payload.txt', 'omitted\n')
                    elif kind == 'untracked':
                        self.write('.omc/docs/omitted.md', 'omitted\n')
                    elif kind == 'deleted':
                        (self.root / 'payload.txt').unlink()
                    elif kind == 'mode':
                        self.git('config', 'core.filemode', 'false')
                        (self.root / 'payload.txt').chmod(0o755)
                    elif kind == 'regular-to-link':
                        (self.root / 'payload.txt').unlink()
                        (self.root / 'payload.txt').symlink_to('source.txt')
                    else:
                        (self.root / 'link').symlink_to('payload.txt')
                        self.git('add', 'link')
                        self.git('config', 'core.symlinks', 'false')
                        (self.root / 'link').unlink()
                        if kind == 'link-target':
                            (self.root / 'link').symlink_to('source.txt')
                        else:
                            self.write('link', 'payload.txt')
                    result = self.run_entry()
                    self.assertNotEqual(result.returncode, 0)
                    self.assertIn('candidate snapshot:', result.stderr)
                    self.assertEqual(self.validators(), [])

    def test_conflict_refuses_even_when_work_bytes_equal_a_stage(self):
        for entry in ('schema',):
            with self.subTest(entry=entry):
                self.fixture(entry)
                self.git('checkout', '-qb', 'side')
                self.write('payload.txt', 'theirs\n')
                self.git('commit', '-qam', 'fixture side')
                self.git('checkout', '-q', 'develop')
                self.write('payload.txt', 'ours\n')
                self.git('commit', '-qam', 'fixture main')
                self.git('merge', 'side', check=False)
                self.write('payload.txt', 'ours\n')
                self.assertTrue(self.git('ls-files', '-u'))
                result = self.run_entry()
                self.assertNotEqual(result.returncode, 0)
                self.assertIn('candidate snapshot:', result.stderr)
                self.assertEqual(self.validators(), [])

    def test_after_checks_new_stale_deleted_outputs_and_original_failure(self):
        for entry in ('schema',):
            for kind in ('current', 'stale', 'new', 'deleted', 'failure'):
                with self.subTest(entry=entry, kind=kind):
                    self.fixture(entry)
                    self.candidate()
                    phase = 'gqlgen' if entry == 'drift' else 'gen-migration'
                    options = dict(phase=phase, action='write', path='payload.txt', content='payload\n')
                    if kind == 'stale':
                        options['content'] = 'changed\n'
                    elif kind == 'new':
                        options['path'] = 'new-generated.txt'
                    elif kind == 'deleted':
                        options['action'] = 'delete'
                    elif kind == 'failure':
                        options['fail'] = True
                    result = self.run_entry(**options)
                    self.assertEqual(result.returncode == 0, kind == 'current', result.stdout + result.stderr)
                    if kind == 'failure':
                        self.assertEqual(result.returncode, 2 if entry == 'drift' else 13)
                        self.assertIn('fixture validation failure', result.stderr)
                        self.assertEqual(len(self.evidence(result)), 2)
                    elif kind != 'current':
                        self.assertIn('candidate snapshot:', result.stderr)

    def test_after_checks_both_index_transitions_and_preserves_failure(self):
        for entry in ('schema',):
            for state in ('to_head', 'from_head', 'other_candidate', 'failure'):
                with self.subTest(entry=entry, state=state):
                    self.fixture(entry)
                    if state != 'from_head':
                        self.candidate()
                    phase = 'gqlgen' if entry == 'drift' else 'gen-migration'
                    options = dict(phase=phase, action='index_head' if state == 'to_head' else 'stage',
                                   path='payload.txt', content='new staged\n', fail=state == 'failure')
                    result = self.run_entry(**options)
                    self.assertNotEqual(result.returncode, 0)
                    self.assertIn('candidate snapshot changed:', result.stderr)
                    if state == 'failure':
                        self.assertEqual(result.returncode, 2 if entry == 'drift' else 13)

    def test_original_false_guard_runner_enforcement_stays_active(self):
        self.fixture('schema')
        self.candidate()
        result = self.run_entry(false_guard_passes=True)
        self.assertNotEqual(result.returncode, 0)
        self.assertIn('SELF-TEST FAILED', result.stdout)
        self.assertEqual(len(self.evidence(result)), 2)

    def test_index_flags_do_not_hide_working_bytes(self):
        for entry in ('schema',):
            for flag in ('--assume-unchanged', '--skip-worktree'):
                for changed in (False, True):
                    with self.subTest(entry=entry, flag=flag, changed=changed):
                        self.fixture(entry)
                        self.candidate()
                        path = self.root / 'payload.txt'
                        before = path.stat()
                        self.git('update-index', flag, 'payload.txt')
                        if changed:
                            self.write('payload.txt', 'PAYLOAD\n')
                            os.utime(path, ns=(before.st_atime_ns, before.st_mtime_ns))
                        self.assertEqual(path.stat().st_size, before.st_size)
                        self.assertEqual(path.stat().st_mtime_ns, before.st_mtime_ns)
                        self.assertEqual(self.git('show', ':payload.txt') != path.read_bytes(), changed)
                        result = self.run_entry()
                        self.assertEqual(result.returncode == 0, not changed, result.stdout + result.stderr)
                        self.assertEqual(bool(self.validators()), not changed)

    def test_raw_bytes_refuse_eol_and_clean_filter_normalization(self):
        for entry in ('schema',):
            for kind in ('crlf', 'clean'):
                with self.subTest(entry=entry, kind=kind):
                    self.fixture(entry)
                    self.candidate()
                    if kind == 'crlf':
                        self.write('.gitattributes', 'payload.txt text eol=lf\n')
                        raw = b'payload\r\n'
                    else:
                        self.write('.gitattributes', 'payload.txt filter=fixture\n')
                        self.git('config', 'filter.fixture.clean',
                                 'python3 -c "import sys; sys.stdout.buffer.write(sys.stdin.buffer.read().lower())"')
                        self.git('config', 'filter.fixture.required', 'true')
                        raw = b'PAYLOAD\n'
                    self.git('add', '.gitattributes')
                    (self.root / 'payload.txt').write_bytes(raw)
                    self.assertNotEqual(self.git('show', ':payload.txt'), raw)
                    self.assertEqual(self.git('diff', '--name-only', '-z', '--', 'payload.txt'), b'')
                    result = self.run_entry()
                    self.assertNotEqual(result.returncode, 0, result.stdout + result.stderr)
                    self.assertEqual(self.validators(), [])

    def test_untracked_input_refuses_with_cache_and_fsmonitor_enabled(self):
        for entry in ('schema',):
            with self.subTest(entry=entry):
                self.fixture(entry)
                self.write('.omc/docs/anchor.txt', 'tracked directory\n')
                self.git('add', '.omc/docs/anchor.txt')
                self.git('commit', '-qm', 'fixture directory')
                self.candidate()
                hook = self.root / '.git/hooks/candidate-fsmonitor'
                hook.write_text('#!/usr/bin/env python3\nimport sys\nsys.stdout.buffer.write(b"candidate-token" + bytes([0]))\n')
                hook.chmod(0o755)
                self.git('config', 'core.untrackedCache', 'true')
                self.git('config', 'core.fsmonitor', str(hook))
                self.git('config', 'core.fsmonitorHookVersion', '2')
                subprocess.run(['git', 'status', '--porcelain'], cwd=self.root, env=self.env,
                               capture_output=True, check=True)
                self.write('.omc/docs/omitted.md', 'omitted\n')
                result = self.run_entry()
                self.assertNotEqual(result.returncode, 0, result.stdout + result.stderr)
                self.assertEqual(self.validators(), [])

    def test_git_error_is_not_ordinary_index_equality(self):
        for entry in ('schema',):
            with self.subTest(entry=entry):
                self.fixture(entry)
                (self.root / '.git/index').write_bytes(b'invalid index')
                result = self.run_entry()
                self.assertNotEqual(result.returncode, 0)
                self.assertIn('index', result.stderr)
                self.assertEqual(self.evidence(result), [])
                self.assertEqual(self.validators(), [])

    def test_internal_recipe_is_not_candidate_evidence(self):
        self.fixture('drift')
        self.candidate()
        result = subprocess.run(['make', '--no-print-directory', 'drift-checks'], cwd=self.root,
                                env=self.env, capture_output=True, text=True)
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertEqual(self.evidence(result), [])


if __name__ == '__main__':
    unittest.main()
