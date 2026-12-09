import re
import unittest
from pathlib import Path

from poc_matrix_routes import add_matrix_routes


TABLE = (Path(__file__).resolve().parent.parent / "deploy/poc/native-matrix-routers.yml").read_text()
BASE = """http:
  services:
    alkemio-server:
      loadBalancer:
        servers: [{url: 'http://host.docker.internal:8080/'}]
    file-service:
      loadBalancer:
        servers: [{url: 'h2c://file-service:4003/'}]
  routers:
    existing:
      rule: 'Path(`/existing`)'
      service: alkemio-server
tcp:
  routers:
    internal:
      service: private
"""


def target(method, path):
    matches = []
    for block in re.split(r"^    native-matrix-[^:]+:\n", TABLE, flags=re.M)[1:]:
        rule = re.search(r"^      rule: '([^']+)'$", block, re.M)[1]
        methods = re.findall(r"Method\(`([^`]+)`\)", rule)
        pattern = re.search(r"PathRegexp\(`([^`]+)`\)", rule)[1]
        if (not methods or method in methods) and re.search(pattern, path):
            priority = int(re.search(r"priority: (\d+)", block)[1])
            service = re.search(r"service: ([^\n]+)", block)[1]
            matches.append((priority, service))
    return max(matches)[1] if matches else None


class MatrixIngress(unittest.TestCase):
    def test_only_pinned_media_paths_reach_files_on_both_authorities(self):
        for prefix in ("", "/api/matrix"):
            for path in (
                "/_matrix/client/v1/media/download/local/id",
                "/_matrix/client/v1/media/download/local/id/name.png",
                "/_matrix/client/v1/media/thumbnail/local/id",
                "/_matrix/client/v1/media/config",
            ):
                for method in ("GET", "OPTIONS"):
                    with self.subTest(prefix=prefix, path=path, method=method):
                        self.assertEqual(target(method, prefix + path), "file-service")
            for method in ("POST", "OPTIONS"):
                self.assertEqual(target(method, prefix + "/_matrix/media/v3/upload"), "file-service")

    def test_other_matrix_paths_cannot_fall_back_to_synapse(self):
        for prefix in ("", "/api/matrix"):
            for path in (
                "/_matrix/client/v3/sync",
                "/_matrix/client/versions",
                "/_matrix/media/v3/download/local/id",
                "/_matrix/media/v3/thumbnail/local/id",
                "/_matrix/client/v1/media/download/local",
                "/_matrix/client/v1/media/download/local/id/name/extra",
                "/_matrix/client/v1/media/configuration",
                "/_matrix/media/v3/uploads",
            ):
                with self.subTest(prefix=prefix, path=path):
                    self.assertEqual(target("GET", prefix + path), "alkemio-server")
            self.assertEqual(target("DELETE", prefix + "/_matrix/client/v1/media/download/local/id"), "alkemio-server")
            self.assertEqual(target("GET", prefix + "/_matrix/media/v3/upload"), "alkemio-server")
        self.assertEqual(target("GET", "/.well-known/matrix/client"), "alkemio-server")
        for path in ("/_matrixx/client", "/api/matrixx", "/.well-known/matrix/client/other", "/graphql"):
            self.assertIsNone(target("GET", path))

    def test_installs_into_http_only_without_changing_inherited_routing(self):
        installed = add_matrix_routes(BASE, TABLE)
        self.assertEqual(installed.replace(TABLE.rstrip("\n") + "\n\n", "", 1), BASE)
        self.assertNotIn("middlewares:", TABLE)
        self.assertEqual(TABLE.count("entryPoints: [web, synapse]"), 3)
        with self.assertRaises(ValueError):
            add_matrix_routes(installed, TABLE)

    def test_missing_services_or_router_table_refuse_generation(self):
        for source in ("tcp:\n  routers:\n", BASE.replace("  routers:\n", "  missing:\n", 1),
                       BASE.replace("    file-service:\n", "    missing:\n", 1),
                       BASE.replace("    alkemio-server:\n", "    missing:\n", 1)):
            with self.subTest(source=source), self.assertRaises(ValueError):
                add_matrix_routes(source, TABLE)


if __name__ == "__main__":
    unittest.main()
