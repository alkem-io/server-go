"""The selection fails closed and follows the import graph and the inputs it does not show."""
import os
import re
import subprocess
import unittest
from unittest import mock

import select_tests
from select_tests import MODULE, Graph, classify, select


def package(name, *deps):
    return {"ImportPath": MODULE + name, "Deps": [MODULE + d for d in deps]}


def test_binary(name, *deps):
    return {"ImportPath": MODULE + name + ".test", "Deps": [f"{MODULE}{d} [{MODULE}{name}.test]" for d in deps]}


GRAPH = Graph([
    package("migrations"), package("internal/testkit", "migrations"), package("internal/leaf"),
    package("internal/adapter/postgres", "migrations"), package("cmd/file", "internal/leaf"),
    package("cmd/core", "internal/adapter/postgres", "migrations"), package("internal/config"),
    package("internal/notests"),
    test_binary("migrations"), test_binary("internal/leaf"), test_binary("internal/config"),
    test_binary("internal/testkit", "migrations"),
    test_binary("internal/adapter/postgres", "migrations", "internal/testkit"),
    test_binary("cmd/core", "internal/adapter/postgres", "migrations", "internal/testkit"),
])
DATABASE = {"migrations", "internal/testkit", "internal/adapter/postgres", "cmd/core"}


class SelectTests(unittest.TestCase):
    def selected(self, path):
        return classify(path, GRAPH)[1]

    def test_documentation_selects_nothing_but_db_markdown_is_not_documentation(self):
        self.assertEqual(self.selected("docs/architecture.md"), set())
        self.assertEqual(self.selected("cmd/core/README.md"), set())
        self.assertEqual(self.selected("db/proofs.md"), set())
        self.assertIsNone(self.selected("db/unknown.md"))

    def test_a_package_selects_every_test_binary_built_from_it(self):
        self.assertEqual(self.selected("migrations/0001_initial.up.sql"), DATABASE)
        self.assertEqual(self.selected("internal/adapter/postgres/queries/space.sql"),
                         {"internal/adapter/postgres", "cmd/core"})
        self.assertEqual(self.selected("internal/notests/x.go"), set())

    def test_a_test_file_selects_its_own_package_only(self):
        self.assertEqual(self.selected("internal/testkit/budget_test.go"), {"internal/testkit"})
        self.assertEqual(self.selected("internal/adapter/postgres/testdata/x.json"), {"internal/adapter/postgres"})

    def test_a_binary_built_in_a_test_selects_that_test(self):
        self.assertEqual(self.selected("internal/leaf/leaf.go"), {"internal/leaf", "cmd/core"})

    def test_the_schema_selects_what_is_built_from_the_migration(self):
        self.assertEqual(self.selected("db/schema.sql"), DATABASE)
        self.assertEqual(self.selected("db/seed/rules/capabilities.tsv"), DATABASE)

    def test_files_read_by_path_select_their_readers(self):
        self.assertEqual(self.selected("db/budgets.tsv"), {"internal/testkit", "internal/adapter/postgres", "cmd/core"})
        self.assertEqual(self.selected("deploy/dev/traefik.yml"), {"cmd/core"})
        self.assertEqual(self.selected("deploy/dev/kratos/hooks.json"),
                         {"internal/testkit", "internal/adapter/postgres", "cmd/core"})
        self.assertIsNone(self.selected("deploy/dev/compose.yml"))  # no row: not known to be unread
        self.assertEqual(self.selected("alkemio.yml"), {"internal/config"})

    def test_the_test_machinery_and_unknown_paths_select_everything(self):
        for path in ("go.mod", "go.sum", "Makefile", ".github/workflows/ci.yml", "scripts/coverage.sh",
                     "tools/gates/select_tests.py", "integration/authz/native/kernel.c", "db/new-input.tsv",
                     "newdir/file.txt", "/etc/passwd", "a/../go.mod"):
            self.assertIsNone(self.selected(path), path)

    def test_paths_no_test_reads_select_nothing(self):
        for path in (".claude/settings.json", ".github/workflows/build-push-deploy.yml", "Dockerfile"):
            self.assertEqual(self.selected(path), set(), path)

    def test_one_unknown_path_makes_the_whole_change_run_everything(self):
        self.assertEqual(select(["docs/a.md", "internal/leaf/leaf.go"], GRAPH)[0], {"internal/leaf", "cmd/core"})
        self.assertIsNone(select(["docs/a.md", "newdir/file.txt"], GRAPH)[0])

    def test_a_package_runs_in_its_shards_and_any_other_in_rest(self):
        def shards(*packages):
            return select_tests.shards({"all": False, "packages": list(packages)})
        self.assertEqual(shards(), [])
        self.assertEqual(shards("internal/config"), ["rest"])
        self.assertEqual(shards("cmd/core", "internal/adapter/graphql"), ["core-1", "core-2", "graphql"])
        self.assertEqual(shards("internal/adapter/postgres"), ["postgres"])
        self.assertEqual(shards("cmd/file"), ["rest"])
        self.assertEqual(shards("cmd/collaboration/internal/app"), ["graphql", "rest"])
        self.assertEqual(shards("cmd/collaboration/test/e2e"), ["graphql"])
        self.assertEqual(select_tests.shards({"all": True, "packages": []}), list(select_tests.SHARDS))

    def test_the_workflow_and_the_scripts_name_the_same_shards(self):
        root = os.path.join(os.path.dirname(os.path.abspath(__file__)), "..", "..")

        def named(path, pattern):
            with open(os.path.join(root, path), encoding="utf-8") as source:
                return re.findall(r"[a-z0-9-]+", re.search(pattern, source.read()).group(1))
        self.assertEqual(named(".github/workflows/ci.yml", r"shard: \[(.*)\]"), list(select_tests.SHARDS))
        self.assertEqual(named("scripts/ci/check.sh", r"for shard in (.*); do"), list(select_tests.SHARDS))
        # The Collaboration make targets run in the shard the selection rules send their two packages to.
        runs_in = named("scripts/ci/check.sh", r"\$2 == (\w+) \]\]; then .*make test-collaboration test-collaboration-e2e")
        self.assertEqual(runs_in, list(select_tests.SHARD_OF["cmd/collaboration/test/e2e"]))
        self.assertIn(runs_in[0], select_tests.SHARD_OF["cmd/collaboration/internal/app"])
        with open(os.path.join(root, "scripts/ci/test-shard.sh"), encoding="utf-8") as source:
            self.assertEqual(re.findall(r"(?m)^    ([a-z0-9-]+)\)", source.read()), list(select_tests.SHARDS))

    def test_the_base_is_the_newest_stored_develop_run_the_change_descends_from(self):
        def artifact(sha, created, branch="develop", repository=1, expired=False):
            return {"created_at": created, "expired": expired, "workflow_run": {
                "id": int(created[-2:]), "head_sha": sha, "head_branch": branch, "head_repository_id": repository,
                "repository_id": 1}}
        stored = [artifact("old", "2026-01-01"), artifact("new", "2026-01-03"), artifact("aside", "2026-01-04"),
                  artifact("branch", "2026-01-05", branch="feature"), artifact("fork", "2026-01-06", repository=2),
                  artifact("gone", "2026-01-07", expired=True)]
        self.assertEqual(select_tests.find_base(stored, lambda sha: sha != "aside"), ("new", 3))
        self.assertIsNone(select_tests.find_base(stored, lambda sha: False))
        self.assertIsNone(select_tests.find_base([{"created_at": "2026-01-01", "expired": False}], lambda sha: True))

    def ci(self, env, result=None, artifacts=None, whole=False):
        """select_tests.ci with a stored develop run at commit "base" (run 7) and `result` as the selection."""
        stored = [{"created_at": "2026-01-01", "expired": False, "workflow_run": {
            "id": 7, "head_sha": "base", "head_branch": "develop", "head_repository_id": 1, "repository_id": 1}}]
        narrowed = {"all": False, "packages": ["internal/config"], "of": 9, "why": "selected by the changed paths"}
        with mock.patch.object(select_tests, "stored_artifacts", artifacts or (lambda repository: stored)), \
                mock.patch.object(select_tests, "is_ancestor", lambda sha: True), \
                mock.patch.object(select_tests, "selection", lambda base: result or narrowed) as _:
            return select_tests.ci(env)[:3] if not whole else select_tests.ci(env)

    PULL_REQUEST = {"GITHUB_EVENT_NAME": "pull_request", "GITHUB_BASE_REF": "develop", "GITHUB_REPOSITORY": "o/r"}
    PUSH = {"GITHUB_EVENT_NAME": "push", "GITHUB_REF": "refs/heads/develop", "GITHUB_REPOSITORY": "o/r"}
    EVERYTHING = (list(select_tests.SHARDS), "", "")

    def test_a_pull_request_into_develop_and_a_push_to_it_run_the_selected_shards_from_the_stored_run(self):
        for env in (self.PULL_REQUEST, self.PUSH):
            self.assertEqual(self.ci(env), (["rest"], "base", "7"), env)
        nothing = {"all": False, "packages": [], "of": 9, "why": "selected by the changed paths"}
        self.assertEqual(self.ci(self.PULL_REQUEST, nothing), ([], "base", "7"))

    def test_any_other_run_takes_every_shard_though_a_stored_run_and_a_narrow_selection_exist(self):
        for env in ({"GITHUB_EVENT_NAME": "schedule", "GITHUB_REF": "refs/heads/develop"},
                    {"GITHUB_EVENT_NAME": "push", "GITHUB_REF": "refs/heads/main"},
                    {"GITHUB_EVENT_NAME": "pull_request", "GITHUB_BASE_REF": "main"},
                    {"GITHUB_EVENT_NAME": "workflow_dispatch", "GITHUB_REF": "refs/heads/develop"}, {}):
            self.assertEqual(self.ci(dict(env, GITHUB_REPOSITORY="o/r")), self.EVERYTHING, env)

    def test_a_selection_of_everything_carries_nothing_from_the_stored_run(self):
        everything = {"all": True, "packages": [], "why": "a changed path selects every package"}
        self.assertEqual(self.ci(self.PULL_REQUEST, everything), self.EVERYTHING)

    def test_stored_runs_that_cannot_be_read_run_every_shard(self):
        def fails(error):
            def stored_artifacts(repository):
                raise error
            return stored_artifacts
        for error in (OSError("no gh"), ValueError("not JSON"), KeyError("artifacts"),
                      subprocess.CalledProcessError(1, "gh")):
            self.assertEqual(self.ci(self.PULL_REQUEST, artifacts=fails(error)), self.EVERYTHING, error)
        self.assertEqual(self.ci(self.PULL_REQUEST, artifacts=lambda repository: []), self.EVERYTHING)
        no_repository = {"GITHUB_EVENT_NAME": "pull_request", "GITHUB_BASE_REF": "develop"}
        self.assertEqual(self.ci(no_repository), self.EVERYTHING)

    def test_a_run_that_should_be_narrowed_and_is_not_says_so(self):
        def fell_back(env, **given):
            return self.ci(env, whole=True, **given)[4]
        failed = {"all": True, "packages": [], "failed": True, "why": "selection failed: no go"}
        everything = {"all": True, "packages": [], "why": "a changed path selects every package"}
        self.assertTrue(fell_back(self.PULL_REQUEST, artifacts=lambda repository: []))
        self.assertTrue(fell_back(self.PULL_REQUEST, artifacts=mock.Mock(side_effect=OSError("no gh"))))
        self.assertTrue(fell_back(self.PULL_REQUEST, result=failed))
        self.assertFalse(fell_back(self.PULL_REQUEST, result=everything))  # go.mod changed: nothing to narrow
        self.assertFalse(fell_back(self.PULL_REQUEST))
        self.assertFalse(fell_back({"GITHUB_EVENT_NAME": "schedule", "GITHUB_REPOSITORY": "o/r"}))
        with mock.patch.object(select_tests, "ci", lambda env: (["rest"], "", "", "why", True)), \
                mock.patch("sys.stderr") as stderr:
            self.assertEqual(select_tests.main([]), 'shards=["rest"]\nbase_sha=\nbase_run=')
        self.assertIn("::warning title=Test selection::every test shard runs: why",
                      "".join(call.args[0] for call in stderr.write.call_args_list))

    def test_a_selection_that_fails_selects_every_package(self):
        for failing in ("load_graph", "changed_paths"):
            for error in (OSError("no go"), ValueError("malformed"), subprocess.CalledProcessError(1, "go")):
                with mock.patch.object(select_tests, "load_graph", lambda: GRAPH), \
                        mock.patch.object(select_tests, "changed_paths", lambda base: ["internal/leaf/leaf.go"]), \
                        mock.patch.object(select_tests, failing, mock.Mock(side_effect=error)):
                    result = select_tests.selection("0" * 40)
                self.assertEqual((result["all"], result["packages"], result["failed"]), (True, [], True),
                                 (failing, error))
                self.assertEqual(select_tests.shards(result), list(select_tests.SHARDS))

    def test_a_selection_names_the_packages_and_an_unknown_path_selects_all(self):
        def selection(*paths):
            with mock.patch.object(select_tests, "load_graph", lambda: GRAPH), \
                    mock.patch.object(select_tests, "changed_paths", lambda base: list(paths)):
                return select_tests.selection("0" * 40)
        self.assertEqual(selection("internal/leaf/leaf.go")["packages"], ["cmd/core", "internal/leaf"])
        self.assertFalse(selection("internal/leaf/leaf.go")["all"])
        self.assertEqual(select_tests.shards(selection("internal/leaf/leaf.go")), ["core-1", "core-2", "rest"])
        self.assertTrue(selection("internal/leaf/leaf.go", "newdir/file.txt")["all"])

    def test_a_diff_that_is_empty_or_not_NUL_terminated_is_refused(self):
        def changed(raw):
            with mock.patch.object(subprocess, "check_output", lambda *args, **kwargs: raw):
                return select_tests.changed_paths("0" * 40)
        self.assertEqual(changed(b"a.go\0dir/b.go\0"), ["a.go", "dir/b.go"])
        for raw in (b"", b"a.go", b"a.go\0b.go", b"a.go\0\0b.go\0", b"\0"):
            with self.assertRaises(ValueError, msg=raw):
                changed(raw)

    def test_a_base_that_is_not_a_commit_id_runs_everything(self):
        for args in (["develop"], ["pull_request", "0" * 40]):
            self.assertIn('"all": true', select_tests.main(args), args)


if __name__ == "__main__":
    unittest.main()
