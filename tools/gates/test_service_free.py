"""A package runs beside others only when nothing shows it reaching a shared service."""
import unittest

import service_free
from service_free import MODULE


def tested(name, imports=(), test_imports=(), deps=(), files=("a_test.go",), incomplete=False):
    path = f"{MODULE}/{name}"
    package = {"ImportPath": path, "Dir": name, "Imports": list(imports), "TestImports": list(test_imports),
               "TestGoFiles": list(files), "Incomplete": incomplete}
    binary = {"ImportPath": path + ".test", "Deps": [f"{dep} [{path}.test]" for dep in deps]}
    return [package, binary]


class ServiceFree(unittest.TestCase):
    def proven(self, packages, sources=None):
        return {path.removeprefix(MODULE + "/") for path in service_free.proven(
            packages, lambda path: (sources or {}).get(path, "func TestA(t *testing.T) {}"))}

    def test_a_package_with_no_sign_of_a_service_is_proven(self):
        # pgx reaches it through the module's types, which is not a use of PostgreSQL
        self.assertEqual(self.proven(tested("pure", imports=["fmt"], deps=["github.com/jackc/pgx/v5/pgtype"])),
                         {"pure"})

    def test_a_direct_import_of_a_client_or_any_use_of_a_test_helper_keeps_it_serial(self):
        for name, package in (
                ("in the package", tested("p", imports=["github.com/jackc/pgx/v5/pgxpool"])),
                ("in its tests", tested("p", test_imports=["github.com/redis/go-redis/v9"])),
                ("database/sql", tested("p", imports=["database/sql"])),
                ("the testkit, anywhere in the binary", tested("p", deps=[MODULE + "/internal/testkit"])),
                ("a Docker client, anywhere in the binary", tested("p", deps=["github.com/docker/docker/client"]))):
            self.assertEqual(self.proven(package), set(), name)

    def test_a_test_file_that_names_an_address_or_starts_a_process_keeps_it_serial(self):
        for text in ('os.Getenv("DATABASE_URL")', 'exec.Command("go", "build")', '"postgres://x@db/y"',
                     '"localhost:6379"', 'os.Getenv("ELASTICSEARCH_URL")', '"docker"'):
            self.assertEqual(self.proven(tested("p"), {"p/a_test.go": text}), set(), text)

    def test_what_cannot_be_described_or_read_stays_serial(self):
        self.assertEqual(self.proven(tested("p", incomplete=True)), set())
        self.assertEqual(self.proven(tested("p")[1:]), set())  # a test binary without its package

        def unreadable(path):
            raise OSError(path)
        self.assertEqual(service_free.proven(tested("p"), unreadable), set())
        self.assertEqual(self.proven(tested("p", files=())), {"p"})  # no test file: nothing to run

    def test_the_command_proves_nothing_when_go_list_fails(self):
        self.assertEqual(service_free.main(["./no/such/package/anywhere"]), "")


if __name__ == "__main__":
    unittest.main()
