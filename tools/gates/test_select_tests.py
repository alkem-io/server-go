"""The selection fails closed and follows the import graph and the inputs it does not show."""
import unittest

import select_tests
from select_tests import MODULE, Graph, classify, read_chunks, select, select_chunks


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
        self.assertEqual(self.selected("deploy/dev/compose.yml"), set())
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

    def test_a_chunk_is_selected_by_its_globs_and_an_unnamed_path_selects_every_chunk(self):
        chunks = read_chunks(["# comment\n", "\n", "wiring\ttests\tcmd/core/startup_test.go\n",
                              "wiring\tinputs\tinternal/leaf/**\n", "wiring\tseconds\t5\n",
                              "posts\ttests\tcmd/core/post_*_test.go\n",
                              "posts\tinputs\tinternal/adapter/postgres/queries/post*.sql\n"])

        def chunked(*paths):
            return select_chunks("cmd/core", paths, GRAPH, chunks)

        self.assertEqual(chunked("cmd/core/post_cards_test.go"), {"posts"})
        self.assertEqual(chunked("internal/adapter/postgres/queries/posts.sql", "internal/leaf/leaf.go"),
                         {"posts", "wiring"})
        self.assertEqual(chunked("docs/a.md", "internal/config/config.go"), set())
        self.assertIsNone(chunked("cmd/core/main.go"))
        self.assertIsNone(chunked("internal/adapter/postgres/queries/space.sql"))
        self.assertIsNone(chunked("db/schema.sql"))
        self.assertIsNone(chunked("go.mod"))
        self.assertIsNone(chunked("cmd/core/post_cards_test.go", "cmd/core/untracked_test.go"))

    def test_anything_but_a_pull_request_with_a_base_runs_everything(self):
        for args in (["push", "0" * 40], ["pull_request", "develop"], ["pull_request"], []):
            self.assertTrue(select_tests.main(args)["all"], args)


if __name__ == "__main__":
    unittest.main()
