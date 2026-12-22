"""The selection runs every test package whose binary links or builds a changed package, and fails closed."""
import json
import os
import re
import subprocess
import sys
import tempfile
import unittest
from unittest import mock

import select_tests
from select_tests import SHARDS, Graph, select

ROOT = os.path.abspath(os.path.join(os.path.dirname(os.path.abspath(__file__)), "..", ".."))
MODULE = "github.com/alkem-io/server-go/"


def package(directory, deps=(), files=("a.go",), tests=("a_test.go",), **lists):
    """The `go list -test` entries of a package: the package, and its test binary when it has tests."""
    found = [dict(ImportPath=MODULE + directory, Dir=os.path.join(ROOT, directory), GoFiles=list(files),
                  TestGoFiles=list(tests), Deps=[MODULE + d for d in deps], **lists)]
    if tests:  # the binary links the package's test variant and its dependencies' plain packages
        found.append({"ImportPath": MODULE + directory + ".test",
                      "Deps": [f"{MODULE}{directory} [{MODULE}{directory}.test]"] + [MODULE + d for d in deps]})
    return found


PLAIN = [
    *package("internal/domain", tests=()),
    *package("internal/app", ["internal/domain"], EmbedFiles=["templates/mail.txt"],
             TestEmbedFiles=["golden/out.txt"]),
    *package("internal/testkit", ["internal/app", "internal/domain"]),
    *package("internal/config"),
    *package("internal/adapter/hydra", tests=()),
    *package("internal/adapter/postgres", ["internal/testkit", "internal/app", "internal/domain"]),
    *package("internal/adapter/graphql", ["internal/app", "internal/domain"]),
    *package("cmd/core", ["internal/adapter/postgres", "internal/adapter/graphql", "internal/app", "internal/domain"]),
    *package("cmd/file", ["internal/config"], IgnoredGoFiles=["upload_vips_test.go"]),
    *package("cmd/kratos-capture", tests=()),
    *package("cmd/tools/check-go-literals"),
    *package("cmd/tools/gen-migration", ["cmd/tools/gen-migration/bootcatalog"], tests=()),
    *package("cmd/tools/gen-migration/bootcatalog"),
    *package("cmd/tools/gen-migration/seed"),
    *package("cmd/collaboration/internal/app", IgnoredGoFiles=["app_integration_test.go"]),
    *package("cmd/importer", ["internal/app", "internal/domain"]),
]
TAGGED = [*package("cmd/collaboration/internal/app", tests=("app_test.go", "app_integration_test.go")),
          *package("cmd/collaboration/test/e2e", ["cmd/collaboration/internal/app"], files=(),
                   tests=("authz_test.go",))]
GRAPH = Graph(PLAIN, TAGGED, ROOT)
BINARIES = {"internal/app", "internal/testkit", "internal/config", "internal/adapter/postgres",
            "internal/adapter/graphql", "cmd/core", "cmd/file", "cmd/tools/check-go-literals",
            "cmd/tools/gen-migration/bootcatalog", "cmd/tools/gen-migration/seed", "cmd/collaboration/internal/app",
            "collaboration", "cmd/importer"}


class SelectTests(unittest.TestCase):
    def selected(self, *paths):
        picked, _ = select(list(paths), GRAPH)
        return picked if picked is None else set(picked)

    def test_a_changed_package_selects_itself_and_every_test_binary_that_links_it_at_any_depth(self):
        self.assertEqual(self.selected("internal/domain/a.go"),
                         {"internal/domain", "internal/app", "internal/testkit", "internal/adapter/postgres",
                          "internal/adapter/graphql", "cmd/core", "cmd/importer"})
        self.assertEqual(select(["internal/domain/a.go", "internal/app/a_test.go"], GRAPH)[1],
                         {"internal/domain"})  # the packages whose code changed, whose coverage the run reports

    def test_a_test_file_or_a_file_only_tests_embed_selects_its_own_package(self):
        self.assertEqual(self.selected("internal/app/a_test.go"), {"internal/app"})
        self.assertEqual(self.selected("internal/app/golden/out.txt"), {"internal/app"})
        self.assertEqual(self.selected("cmd/collaboration/internal/app/app_integration_test.go"),
                         {"cmd/collaboration/internal/app", "collaboration"})
        self.assertEqual(self.selected("cmd/collaboration/test/e2e/helper.go"), {"collaboration"})  # tags only

    def test_an_embedded_file_testdata_or_a_deleted_go_file_is_part_of_its_package(self):
        app = self.selected("internal/app/a.go")
        self.assertEqual(self.selected("internal/app/templates/mail.txt"), app)
        self.assertEqual(self.selected("internal/app/testdata/deep/case.json"), app)
        self.assertEqual(self.selected("internal/app/deleted.go"), app)
        self.assertEqual(self.selected("internal/app/deleted_test.go"), {"internal/app"})
        for path in ("internal/nopackage/testdata/case.json", "internal/gone/gone.go", "internal/app/notes.txt"):
            self.assertIsNone(self.selected(path), path)

    def test_a_binary_a_test_builds_counts_as_linked(self):
        self.assertEqual(self.selected("internal/config/a.go"),
                         {"internal/config", "cmd/file", "cmd/core", "collaboration"})
        self.assertEqual(self.selected("cmd/kratos-capture/a.go"),
                         {"cmd/kratos-capture", "internal/testkit", "internal/adapter/postgres"})
        self.assertIn("cmd/tools/gen-migration/seed", self.selected("cmd/tools/gen-migration/bootcatalog/a.go"))

    def test_a_file_read_by_path_selects_the_tests_of_its_readers(self):
        self.assertEqual(self.selected("internal/adapter/hydra/admin.go"),
                         {"internal/adapter/hydra", "cmd/tools/check-go-literals"})

    def test_the_database_loaders_and_any_path_no_rule_names_run_everything(self):
        for path in ("migrations/0003_x.up.sql", "migrations/embed.go", "cmd/tools/migrate/main.go", "db/schema.sql",
                     "internal/adapter/postgres/queries/spaces.sql", "internal/adapter/graphql/schema/spaces.graphql",
                     "db/seed/rules/r.tsv", "go.mod", "Makefile", "scripts/coverage.sh", "tools/gates/select_tests.py",
                     ".github/workflows/ci.yml", ".github/ci/sidecar.sh", "deploy/dev/traefik.yml", "Dockerfile"):
            self.assertIsNone(self.selected("internal/app/a.go", path), path)

    def test_documentation_and_the_other_workflows_select_nothing(self):
        self.assertEqual(self.selected("docs/ci.md", "README.md", "internal/app/README.md",
                                       ".github/workflows/deploy.yml"), set())

    def test_each_binary_runs_in_its_shard(self):
        def ci(*paths):
            with mock.patch.object(select_tests, "go_list", side_effect=[PLAIN, TAGGED]), \
                    mock.patch.object(select_tests, "changed_paths", lambda base: list(paths)), \
                    mock.patch("sys.stderr"):
                return select_tests.selection("0" * 40, ROOT)
        self.assertEqual(ci("cmd/core/a_test.go")["shards"], ["core-1", "core-2"])
        self.assertEqual(ci("internal/domain/a.go")["shards"], ["core-1", "core-2", "postgres", "graphql", "rest"])
        self.assertEqual(ci("cmd/collaboration/test/e2e/authz_test.go")["shards"], ["graphql"])
        narrowed = ci("internal/config/a_test.go", "cmd/importer/a.go")
        self.assertEqual((narrowed["shards"], narrowed["packages"], narrowed["changed"]),
                         (["rest"], ["internal/config"], []))  # no shard runs cmd/importer
        everything = [f"{d}/a.go" for d in BINARIES - {"collaboration"}] + ["cmd/collaboration/test/e2e/authz_test.go"]
        self.assertTrue(ci(*everything)["all"])
        self.assertTrue(ci("internal/app/a.go", "no/rule.txt")["all"])

    PULL_REQUEST = {"GITHUB_EVENT_NAME": "pull_request", "GITHUB_BASE_REF": "develop", "BASE_SHA": "0" * 40}

    def main(self, env, failing=None):
        with mock.patch.dict(os.environ, env, clear=True), \
                mock.patch.object(select_tests, "go_list", side_effect=failing or [PLAIN, TAGGED]), \
                mock.patch.object(select_tests, "changed_paths", lambda base: ["internal/config/a.go"]), \
                mock.patch("sys.stderr") as stderr:
            out = dict(line.split("=", 1) for line in select_tests.main([]).splitlines())
        return out, "".join(call.args[0] for call in stderr.write.call_args_list)

    def test_a_pull_request_into_develop_runs_the_selected_packages(self):
        out, _ = self.main(self.PULL_REQUEST)
        self.assertEqual(out, {"shards": '["core-1", "core-2", "graphql", "rest"]',
                               "packages": '["cmd/core", "cmd/file", "collaboration", "internal/config"]',
                               "changed": '["internal/config"]'})

    def test_any_other_run_runs_every_test(self):
        for env in ({"GITHUB_EVENT_NAME": "schedule"}, {"GITHUB_EVENT_NAME": "push"}, {},
                    dict(self.PULL_REQUEST, GITHUB_BASE_REF="main")):
            out, log = self.main(env)
            self.assertEqual(out, {"shards": json.dumps(list(SHARDS)), "packages": "", "changed": "[]"}, env)
            self.assertNotIn("::warning", log)

    def test_a_run_that_should_be_narrowed_and_cannot_be_runs_every_test_and_says_so(self):
        for env, failing in ((self.PULL_REQUEST, subprocess.CalledProcessError(1, "go")),
                             (self.PULL_REQUEST, ValueError("bad json")), (dict(self.PULL_REQUEST, BASE_SHA="x"), None)):
            out, log = self.main(env, failing)
            self.assertEqual(out["packages"], "", env)
            self.assertIn("::warning title=Test selection::every test runs", log)

    def test_a_diff_that_is_empty_or_not_NUL_terminated_is_refused(self):
        def changed(raw):
            with mock.patch.object(subprocess, "check_output", lambda *args, **kwargs: raw):
                return select_tests.changed_paths("0" * 40)
        self.assertEqual(changed(b"a.go\0dir/b.go\0"), ["a.go", "dir/b.go"])
        for raw in (b"", b"a.go", b"a.go\0\0b.go\0", b"\0"):
            with self.assertRaises(ValueError, msg=raw):
                changed(raw)

    def test_the_real_tree_has_every_package_and_path_the_rules_name(self):
        graph = Graph(select_tests.go_list("./..."), select_tests.go_list(
            "-tags", select_tests.COLLABORATION[1], *select_tests.COLLABORATION[2]), ROOT)
        packages = set(graph.dirs.values())
        named = {p for pair in select_tests.BUILDS for p in pair} | {r for _, rs in select_tests.READ_BY for r in rs}
        self.assertLessEqual(named - {"collaboration"}, packages)
        self.assertLessEqual(set(select_tests.SHARD_OF) - {"collaboration"}, packages)
        for path in select_tests.RUN_ALL + select_tests.NOT_RUN + tuple(p for p, _ in select_tests.READ_BY):
            self.assertTrue(os.path.exists(os.path.join(ROOT, path)), path)
        self.assertEqual(graph.own["collaboration"], {"cmd/collaboration/internal/app", "cmd/collaboration/test/e2e"})
        self.assertNotIn("internal/adapter/hydra", graph.links["cmd/tools/check-go-literals"])  # why READ_BY has it

    def test_the_workflow_and_the_scripts_name_the_same_shards(self):
        def named(path, pattern):
            with open(os.path.join(ROOT, path), encoding="utf-8") as source:
                return re.findall(r"[a-z0-9-]+", re.search(pattern, source.read()).group(1))
        self.assertEqual(named(".github/workflows/ci.yml", r"shard: \[(.*)\]"), list(SHARDS))
        self.assertEqual(named("scripts/ci/check.sh", r"for shard in (.*); do"), list(SHARDS))
        self.assertEqual(named("scripts/ci/check.sh", r"\$2 == (\w+) .*make test-collaboration"),
                         list(select_tests.SHARD_OF["collaboration"]))

    def test_the_rest_shard_runs_its_selected_packages(self):
        def lines(*args):
            out = subprocess.check_output(["bash", "scripts/ci/test-shard.sh", *args], cwd=ROOT, text=True)
            return dict(line.split("=", 1) for line in out.splitlines())
        self.assertEqual(lines("rest", '["cmd/core", "collaboration", "internal/config", "cmd/tools/check-types"]'),
                         {"COVERAGE_PACKAGES": "./cmd/tools/check-types ./internal/config",
                          "COVERAGE_PARALLEL": "./cmd/tools/check-types"})
        self.assertEqual(lines("rest", '["cmd/tools/check-types"]'),  # coverage.sh needs one to run after the others
                         {"COVERAGE_PACKAGES": "./cmd/tools/check-types"})
        self.assertEqual(lines("core-1", '["internal/config"]'), lines("core-1"))
        with self.assertRaises(subprocess.CalledProcessError):  # a selection with none of its packages fails
            lines("rest", '["cmd/core"]')

    def test_a_narrowed_run_reports_the_changed_packages_without_the_baseline(self):
        sys.path.insert(0, os.path.join(ROOT, "scripts"))
        import coverage_merge  # pylint: disable=import-outside-toplevel
        with tempfile.NamedTemporaryFile("w", suffix=".out") as profile:
            profile.write(f"mode: atomic\n{MODULE}internal/app/a.go:1.1,2.2 3 1\n{MODULE}internal/app/b.go:1.1,2.2 1 0\n"
                          f"{MODULE}internal/domain/d.go:1.1,2.2 5 0\n{MODULE}cmd/core/sqlc/q.go:1.1,2.2 9 0\n")
            profile.flush()
            with mock.patch("sys.stdout") as stdout:
                self.assertEqual(coverage_merge.main([profile.name, "--packages", "[]"]), 0)  # only tests changed
                self.assertEqual(coverage_merge.main([profile.name, "--packages", '["internal/app"]']), 0)
        printed = "".join(call.args[0] for call in stdout.write.call_args_list)
        self.assertIn("coverage: handwritten 75.0% (3/4 statements of the 1 packages this change touches)", printed)
        self.assertNotIn("baseline", printed)


if __name__ == "__main__":
    unittest.main()
