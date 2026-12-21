"""The selection picks test files by the rules of select_tests.py and fails closed."""
import json
import os
import re
import subprocess
import unittest
from unittest import mock

import select_tests
from select_tests import MODULE, SHARDS, Tree, classify, narrow, select

ROOT = os.path.join(os.path.dirname(os.path.abspath(__file__)), "..", "..")


def go(*imports, tests=(), tag="", main=False):
    """The text of a Go file that imports the module's packages `imports` and declares `tests`."""
    lines = [f"//go:build {tag}"] if tag else []
    lines += ["package x", "import (", '\t"testing"'] + [f'\tp{n} "{MODULE}{i}"' for n, i in enumerate(imports)]
    lines += [")"] + [f"func {name}(t *testing.T) {{}}" for name in tests]
    return "\n".join(lines + (["func TestMain(m *testing.M) {}"] if main else [])) + "\n"


TREE = Tree({
    "internal/app/space.go": go("internal/domain"),
    "internal/app/space_test.go": go(tests=["TestSpace"]),
    "internal/app/sub/sub.go": go(),
    "internal/app/sub/sub_test.go": go(tests=["TestSub"]),
    "internal/domain/actor.go": go(),
    "internal/testkit/budget.go": go("internal/app"),
    "internal/testkit/consumers/consumers.go": go(),
    "internal/testkit/budget_test.go": go(tests=["TestBudget"]),
    "internal/adapter/postgres/store.go": go("internal/domain"),
    "internal/adapter/postgres/store_test.go": go("internal/testkit", tests=["TestStore", "FuzzStore"]),
    "internal/adapter/postgres/fixture_test.go": go("internal/testkit/consumers"),
    "internal/adapter/postgres/main_test.go": go(tests=["TestPlan"], main=True),
    "internal/adapter/graphql/server.go": go("internal/app"),
    "internal/adapter/graphql/space_test.go": go("internal/app", tests=["TestSpaceQuery"]),
    "cmd/core/main.go": go("internal/app", "internal/adapter/postgres"),
    "cmd/core/a_test.go": go("internal/app", tests=["TestA", "TestC"]),
    "cmd/core/b_test.go": go("internal/adapter/postgres", tests=["TestB", "TestD"]),
    "cmd/core/odd_test.go": "package main\nfunc TestOdd(_ *testing.T) {}\n",
    "cmd/core/runtime_startup_test.go": go(tests=["TestStartup"]),
    "cmd/core/access_change_test.go": go(tests=["TestAccess"]),
    "cmd/file/main.go": go(),
    "cmd/file/upload_test.go": go(tests=["TestUpload"]),
    "cmd/file/upload_vips_test.go": go(tests=["TestVips"], tag="vips"),
    "cmd/file/stub_test.go": go(tests=["TestStub"], tag="!vips"),
    "cmd/file/trust-gateway/e2e/flow_test.go": go(tests=["TestFlow"]),
    "cmd/importer/old_test.go": go("internal/app", tests=["TestOld"]),
    "cmd/collaboration/internal/app/app.go": go(),
    "cmd/collaboration/internal/app/app_test.go": go(tests=["TestApp"]),
    "cmd/collaboration/internal/app/app_integration_test.go": go(tests=["TestRoundTrip"], tag="integration"),
    "cmd/collaboration/test/e2e/authz_test.go": go(tests=["TestAuthz"], tag="e2e"),
    "cmd/kratos-capture/main.go": go(),
    "internal/config/config.go": go(),
    "internal/config/config_test.go": go(tests=["TestConfig"]),
    "internal/notests/x.go": go(),
})
CORE = {"cmd/core/a_test.go", "cmd/core/b_test.go", "cmd/core/odd_test.go", "cmd/core/runtime_startup_test.go",
        "cmd/core/access_change_test.go"}
POSTGRES = {"internal/adapter/postgres/store_test.go", "internal/adapter/postgres/fixture_test.go",
            "internal/adapter/postgres/main_test.go"}
TESTKIT_USERS = {"internal/testkit/budget_test.go", "internal/adapter/postgres/store_test.go",
                 "internal/adapter/postgres/fixture_test.go"}


class SelectTests(unittest.TestCase):
    def selected(self, path):
        return classify(path, TREE)[1]

    def test_rule_1_a_changed_test_file_selects_itself(self):
        self.assertEqual(self.selected("cmd/core/a_test.go"), {"cmd/core/a_test.go"})
        self.assertEqual(self.selected("internal/testkit/budget_test.go"), {"internal/testkit/budget_test.go"})
        self.assertEqual(self.selected("cmd/file/upload_vips_test.go"), {"cmd/file/upload_vips_test.go"})

    def test_rule_2_a_package_selects_its_own_test_files_and_those_that_import_it_directly(self):
        self.assertEqual(self.selected("internal/app/space.go"), {
            "internal/app/space_test.go", "internal/adapter/graphql/space_test.go", "cmd/core/a_test.go",
            "cmd/importer/old_test.go"})
        # internal/app imports internal/domain, and no test file does: imports are followed one level only.
        self.assertEqual(self.selected("internal/domain/actor.go"), set())
        self.assertEqual(self.selected("internal/adapter/postgres/store.go"), POSTGRES | {"cmd/core/b_test.go"})
        self.assertEqual(self.selected("internal/adapter/postgres/embedded.sql"), POSTGRES | {"cmd/core/b_test.go"})
        self.assertEqual(self.selected("internal/app/sub/sub.go"), {"internal/app/sub/sub_test.go"})
        self.assertEqual(self.selected("internal/notests/x.go"), set())
        self.assertEqual(self.selected("cmd/core/main.go"), CORE)

    def test_rule_3_a_test_helper_selects_every_test_file_in_its_directory(self):
        self.assertEqual(self.selected("internal/adapter/postgres/fixture_test.go"), POSTGRES)  # declares no test
        self.assertEqual(self.selected("internal/adapter/postgres/main_test.go"), POSTGRES)  # declares TestMain
        self.assertEqual(self.selected("cmd/core/gone_test.go"), CORE)  # deleted
        self.assertEqual(self.selected("internal/config/testdata/x.json"), {"internal/config/config_test.go"})

    def test_rule_3_the_testkit_selects_the_test_files_that_import_it(self):
        self.assertEqual(self.selected("internal/testkit/budget.go"),
                         {"internal/testkit/budget_test.go", "internal/adapter/postgres/store_test.go"})
        self.assertEqual(self.selected("internal/testkit/consumers/consumers.go"),
                         {"internal/adapter/postgres/fixture_test.go"})

    def test_rule_4_files_read_by_path_or_built_select_their_readers(self):
        self.assertEqual(self.selected("db/budgets.tsv"), TESTKIT_USERS)
        self.assertEqual(self.selected("deploy/dev/kratos/hooks.json"), TESTKIT_USERS)
        self.assertEqual(self.selected("cmd/kratos-capture/main.go"), TESTKIT_USERS)
        self.assertEqual(self.selected("deploy/dev/traefik.yml"), {"cmd/core/runtime_startup_test.go"})
        self.assertEqual(self.selected("alkemio.yml"), {"internal/config/config_test.go"})
        self.assertEqual(self.selected("db/proofs.md"), set())
        self.assertEqual(self.selected("scripts/uuid-string-allowlist.txt"), set())  # a row wins over scripts/
        self.assertEqual(self.selected("internal/adapter/postgres/queries/space.sql"),
                         POSTGRES | {"cmd/core/b_test.go", "cmd/core/access_change_test.go"})
        self.assertEqual(self.selected("cmd/file/main.go"), {
            "cmd/file/upload_test.go", "cmd/file/upload_vips_test.go", "cmd/file/stub_test.go",
            "cmd/core/runtime_startup_test.go", "cmd/collaboration/internal/app/app_integration_test.go"})

    def test_every_reader_a_row_names_exists(self):
        tree = select_tests.load_tree(ROOT)
        for prefix, readers in select_tests.PATH_READERS:
            for reader in readers:
                self.assertTrue(tree.readers(reader), f"{prefix}: no test file is under or imports {reader}")

    def test_rule_5_the_test_machinery_the_schema_and_unknown_paths_select_everything(self):
        for path in ("go.mod", "go.sum", "Makefile", ".github/workflows/ci.yml", "scripts/coverage.sh",
                     "tools/gates/select_tests.py", "integration/authz/native/kernel.c", "db/new-input.tsv",
                     "db/schema.sql", "db/seed/rules/capabilities.tsv", "migrations/0001_initial.up.sql",
                     "integration/authz/vocabulary.sql", "db/unknown.md", "deploy/dev/compose.yml",
                     "newdir/file.txt", "/etc/passwd", "a/../go.mod"):
            self.assertIsNone(self.selected(path), path)

    def test_documentation_and_paths_no_test_reads_select_nothing(self):
        for path in ("docs/architecture.md", "cmd/core/README.md", ".claude/settings.json",
                     ".github/workflows/build-push-deploy.yml", "Dockerfile"):
            self.assertEqual(self.selected(path), set(), path)

    def test_one_unknown_path_makes_the_whole_change_run_everything(self):
        selected, rules = select(["docs/a.md", "internal/config/config.go", "internal/config/config_test.go"], TREE)
        self.assertEqual(selected, {"internal/config/config_test.go": "package internal/config "
                                                                      "(internal/config/config.go)"})
        self.assertEqual(sorted(rules), ["changed test file", "documentation", "package internal/config"])
        self.assertIsNone(select(["docs/a.md", "newdir/file.txt"], TREE)[0])

    def test_a_test_runs_in_the_shard_of_its_directory_and_cmd_core_is_split_by_name(self):
        self.assertEqual(TREE.half(), ["TestA", "TestB", "TestD"])  # every other name, sorted
        placed = TREE.placed(TREE.tests)
        self.assertEqual({name for _, name in placed["core-1"]}, {"TestA", "TestB", "TestD"})
        # TestOdd is not written as the split reads tests, so it is in the half that runs all but core-1's names.
        self.assertEqual({name for _, name in placed["core-2"]}, {"TestAccess", "TestC", "TestStartup", "TestOdd"})
        self.assertEqual({name for _, name in placed["postgres"]}, {"TestStore", "FuzzStore", "TestPlan"})
        self.assertEqual({name for _, name in placed["graphql"]}, {"TestSpaceQuery", "TestRoundTrip", "TestAuthz"})
        self.assertEqual({name for _, name in placed["rest"]}, {
            "TestSpace", "TestSub", "TestBudget", "TestUpload", "TestStub", "TestApp", "TestConfig"})

    def test_the_tree_is_read_as_go_reads_it(self):
        tree = select_tests.load_tree(ROOT)
        self.assertIn("cmd/core/main_test.go", tree.helpers)
        self.assertIn("internal/app", tree.imports["cmd/core/main.go"])
        self.assertFalse([path for path in tree.tests if "/testdata/" in path or path.startswith(
            ("cmd/file/file-service/", "cmd/file/replication/"))])  # nested modules: `go list ./...` has none
        self.assertGreater(len(tree.half()), 100)

    def test_the_workflow_and_the_scripts_name_the_same_shards(self):
        def named(path, pattern):
            with open(os.path.join(ROOT, path), encoding="utf-8") as source:
                return re.findall(r"[a-z0-9-]+", re.search(pattern, source.read()).group(1))
        self.assertEqual(named(".github/workflows/ci.yml", r"shard: \[(.*)\]"), list(SHARDS))
        self.assertEqual(named("scripts/ci/check.sh", r"for shard in (.*); do"), list(SHARDS))
        runs_in = named("scripts/ci/check.sh", r"\$2 == (\w+) && .*make test-collaboration test-collaboration-e2e")
        self.assertEqual(runs_in, [select_tests.COLLABORATION_SHARD])
        with open(os.path.join(ROOT, "scripts/ci/test-shard.sh"), encoding="utf-8") as source:
            cases = re.findall(r"(?m)^    ([a-z0-9|-]+)\)", source.read())  # one case may name several shards
            self.assertEqual("|".join(cases).split("|"), list(SHARDS))

    PULL_REQUEST = {"GITHUB_EVENT_NAME": "pull_request", "GITHUB_BASE_REF": "develop", "BASE_SHA": "0" * 40}

    def ci(self, env, *paths, failing=None):
        with mock.patch.object(select_tests, "load_tree", lambda: TREE), \
                mock.patch.object(select_tests, "changed_paths", lambda base: list(paths)), \
                mock.patch.object(select_tests, failing or "is_unused", mock.Mock(side_effect=OSError), create=True), \
                mock.patch("sys.stderr"):
            return select_tests.ci(env)

    def test_a_pull_request_into_develop_runs_the_selected_tests(self):
        shards, tests, why, fell_back = self.ci(self.PULL_REQUEST, "internal/config/config.go", "cmd/core/b_test.go")
        self.assertEqual((shards, tests, fell_back),
                         (["core-1", "rest"], ["cmd/core/b_test.go", "internal/config/config_test.go"], False))
        self.assertEqual(why, "3 of 20 tests")
        self.assertEqual(self.ci(self.PULL_REQUEST, "Dockerfile")[:2], ([], []))

    def test_any_other_run_runs_every_test(self):
        for env in ({"GITHUB_EVENT_NAME": "schedule"}, {"GITHUB_EVENT_NAME": "push", "GITHUB_REF": "refs/heads/develop"},
                    {"GITHUB_EVENT_NAME": "pull_request", "GITHUB_BASE_REF": "main", "BASE_SHA": "0" * 40},
                    {"GITHUB_EVENT_NAME": "workflow_dispatch"}, {}):
            self.assertEqual(self.ci(env, "internal/config/config.go"), (list(SHARDS), None, mock.ANY, False), env)

    def test_a_change_that_selects_every_test_is_a_run_of_every_test(self):
        everything = ["cmd/core/main.go", "internal/app/space.go", "internal/app/sub/sub.go",
                      "internal/adapter/postgres/store.go", "internal/adapter/graphql/server.go",
                      "internal/testkit/budget.go", "cmd/file/main.go", "internal/config/config.go",
                      "cmd/collaboration/internal/app/app.go", "cmd/collaboration/test/e2e/authz_test.go"]
        self.assertEqual(self.ci(self.PULL_REQUEST, *everything), (list(SHARDS), None, mock.ANY, False))
        self.assertIsNotNone(self.ci(self.PULL_REQUEST, *everything[1:])[1])

    def test_a_run_that_should_be_narrowed_and_cannot_be_runs_every_test_and_says_so(self):
        everything = (list(SHARDS), None, mock.ANY, True)
        for failing in ("load_tree", "changed_paths"):
            self.assertEqual(self.ci(self.PULL_REQUEST, "internal/config/config.go", failing=failing), everything)
        self.assertEqual(self.ci(dict(self.PULL_REQUEST, BASE_SHA="develop"), "internal/config/config.go"), everything)
        self.assertEqual(self.ci(self.PULL_REQUEST, "newdir/file.txt"), (list(SHARDS), None, mock.ANY, False))
        with mock.patch.object(select_tests, "LONGEST", 10):
            self.assertEqual(self.ci(self.PULL_REQUEST, "internal/config/config.go")[:2], (list(SHARDS), None))
        with mock.patch.object(select_tests, "ci", lambda env: (["rest"], None, "why", True)), \
                mock.patch("sys.stderr") as stderr:
            self.assertEqual(select_tests.main([]), 'shards=["rest"]\ntests=')
        self.assertIn("::warning title=Test selection::every test runs: why",
                      "".join(call.args[0] for call in stderr.write.call_args_list))

    def test_the_log_gives_the_count_per_shard_and_the_rule_for_each_file(self):
        with mock.patch.object(select_tests, "load_tree", lambda: TREE), \
                mock.patch.object(select_tests, "changed_paths", lambda base: ["internal/config/config.go"]), \
                mock.patch("sys.stderr") as stderr:
            select_tests.selection("0" * 40)
        log = "".join(call.args[0] for call in stderr.write.call_args_list)
        self.assertIn("rest: 1 of 7 tests", log)
        self.assertIn("core-1: 0 of 3 tests", log)
        self.assertIn("internal/config/config_test.go [rest]: package internal/config (internal/config/config.go)", log)

    def narrowed(self, shard, files, lines=()):
        with mock.patch("sys.stderr"):
            return narrow(shard, files, list(lines), TREE)

    def test_a_shard_runs_only_the_tests_of_its_selected_files(self):
        files = ["cmd/core/a_test.go", "cmd/core/b_test.go", "internal/adapter/postgres/store_test.go",
                 "internal/config/config_test.go", "cmd/file/upload_vips_test.go"]
        whole = ["COVERAGE_PACKAGES=./cmd/core", "COVERAGE_RUN=^(TestA|TestB|TestD)$"]
        self.assertEqual(self.narrowed("core-1", files, whole),
                         {"COVERAGE_PACKAGES": "./cmd/core", "COVERAGE_RUN": "^(TestA|TestB|TestD)$"})
        self.assertEqual(self.narrowed("core-2", files, ["COVERAGE_PACKAGES=./cmd/core", "COVERAGE_SKIP=^(TestA)$"]),
                         {"COVERAGE_PACKAGES": "./cmd/core", "COVERAGE_RUN": "^(TestC)$"})
        self.assertEqual(self.narrowed("postgres", files), {
            "COVERAGE_PACKAGES": "./internal/adapter/postgres", "COVERAGE_RUN": "^(FuzzStore|TestStore)$"})
        self.assertEqual(self.narrowed("rest", files, ["COVERAGE_PARALLEL=./internal/config ./internal/app"]),
                         {"COVERAGE_PACKAGES": "./internal/config", "COVERAGE_RUN": "^(TestConfig)$"})
        with self.assertRaises(ValueError):  # the workflow starts a shard only when it has a selected test
            self.narrowed("graphql", files)

    def test_the_packages_that_run_beside_each_other_stay_so_while_one_is_left_to_run_after_them(self):
        files = ["internal/config/config_test.go", "internal/app/space_test.go"]
        self.assertEqual(self.narrowed("rest", files, ["COVERAGE_PARALLEL=./internal/config ./cmd/file"]), {
            "COVERAGE_PACKAGES": "./internal/app ./internal/config", "COVERAGE_RUN": "^(TestConfig|TestSpace)$",
            "COVERAGE_PARALLEL": "./internal/config"})

    def test_the_collaboration_targets_run_when_their_tagged_files_are_selected(self):
        tagged = "cmd/collaboration/test/e2e/authz_test.go"
        self.assertEqual(self.narrowed("graphql", [tagged]), {"SHARD_COLLABORATION": "1", "COVERAGE_PACKAGES": "none"})
        self.assertEqual(self.narrowed("graphql", [tagged, "internal/adapter/graphql/space_test.go"]), {
            "SHARD_COLLABORATION": "1", "COVERAGE_PACKAGES": "./internal/adapter/graphql",
            "COVERAGE_RUN": "^(TestSpaceQuery)$"})
        self.assertEqual(self.narrowed("graphql", ["internal/adapter/graphql/space_test.go"])["SHARD_COLLABORATION"],
                         "0")

    def test_a_pattern_too_long_to_pass_on_runs_the_whole_shard(self):
        whole = ["COVERAGE_PACKAGES=./internal/adapter/postgres"]
        with mock.patch.object(select_tests, "LONGEST", 10):
            self.assertEqual(self.narrowed("postgres", ["internal/adapter/postgres/store_test.go"], whole),
                             {"COVERAGE_PACKAGES": "./internal/adapter/postgres"})

    def test_the_shard_script_narrows_the_real_tree(self):
        def lines(*args):
            out = subprocess.check_output(["bash", "scripts/ci/test-shard.sh", *args], cwd=ROOT, text=True,
                                          stderr=subprocess.DEVNULL)
            return dict(line.split("=", 1) for line in out.splitlines())
        tree = select_tests.load_tree(ROOT)
        whole = lines("core-1")
        self.assertEqual(whole["COVERAGE_RUN"], "^(" + "|".join(tree.half()) + ")$")
        file = "cmd/core/runtime_startup_test.go"
        narrowed = lines("core-1", json.dumps([file]))
        self.assertEqual(narrowed["COVERAGE_PACKAGES"], "./cmd/core")
        named = re.findall(r"\w+", narrowed["COVERAGE_RUN"])
        self.assertTrue(named)
        self.assertEqual(named, sorted(set(tree.tests[file]) & tree.first))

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
