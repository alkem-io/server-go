"""List the Go packages whose tests are proven to use no service the packages of a CI test shard share.

usage: service_free.py <package directory>...   prints the proven ones, space separated, in the order given

scripts/ci/check.sh runs the packages of a shard one at a time because they share one PostgreSQL, NATS, Redis, MinIO,
Elasticsearch and Docker daemon. A package proven here runs beside others instead (scripts/coverage.sh), with the
services' addresses taken out of its environment, so a package this lets through wrongly fails there and does not
disturb another.

A package is proven when all three hold; anything else, a package `go list` cannot describe included, stays serial:
  - neither it nor its tests import one of SERVICE_CLIENTS. Only direct imports count: pgx and database/sql reach
    nearly every package through the types of the module, and a client cannot connect without an address;
  - its test binary is built from none of SERVICE_HELPERS, the test helpers that hold the addresses;
  - none of its own test files names one of MARKERS: a service's address, or a process it starts.
"""
import json
import os
import subprocess
import sys

MODULE = "github.com/alkem-io/server-go"

# Import path prefixes of the clients of the shared services.
SERVICE_CLIENTS = (
    "database/sql", "github.com/jackc/pgx", "github.com/jackc/pgconn", "github.com/lib/pq", "github.com/nats-io/",
    "github.com/redis/", "github.com/minio/", "github.com/aws/", "github.com/elastic/", "github.com/docker/",
    "github.com/testcontainers/", "github.com/golang-migrate/",
)
# Import path prefixes of what opens a service for a test, wherever in the test binary it is.
SERVICE_HELPERS = (MODULE + "/internal/testkit", "github.com/docker/", "github.com/testcontainers/")

# Text in a test file that means it reaches a service or starts a process, whatever it imports.
MARKERS = ("DATABASE_URL", "NATS_URL", "REDIS_ADDR", "FILE_TEST_MINIO", "ELASTICSEARCH_URL", "TRUST_REFMOCK_URL",
           "postgres://", "nats://", ":5432", ":4222", ":6379", ":9200", "exec.Command", "os.StartProcess", "docker")


def own(path):
    """The package of an import path that `go list -test` may have marked as built for a test binary."""
    return path.split(" ")[0]


def proven(packages, read):
    """The import paths of the service-free packages.

    packages: `go list -test -deps -json` entries. read(path) returns the text of a file.
    """
    described = {entry["ImportPath"]: entry for entry in packages}
    free = set()
    for path, entry in described.items():
        if not path.endswith(".test") or not path.startswith(MODULE):
            continue
        name = path[:-len(".test")]
        tested = described.get(name)
        if tested is None or tested.get("Incomplete") or entry.get("Incomplete"):
            continue
        direct = [*(tested.get("Imports") or []), *(tested.get("TestImports") or []),
                  *(tested.get("XTestImports") or [])]
        if any(own(path).startswith(SERVICE_CLIENTS) for path in direct):
            continue
        if any(own(dep).startswith(SERVICE_HELPERS) for dep in entry.get("Deps") or []):
            continue
        files = (tested.get("TestGoFiles") or []) + (tested.get("XTestGoFiles") or [])
        try:
            marked = any(marker in read(os.path.join(tested["Dir"], file)) for file in files for marker in MARKERS)
        except (OSError, UnicodeDecodeError):
            continue
        if not marked:
            free.add(name)
    return free


def load(directories):
    out = subprocess.check_output(
        ["go", "list", "-e", "-test", "-deps", "-json=ImportPath,Deps,Dir,Imports,TestImports,XTestImports,TestGoFiles,XTestGoFiles,Incomplete",
         *directories], text=True)
    decoder, packages, position = json.JSONDecoder(), [], 0
    while position < len(out):
        if out[position].isspace():
            position += 1
            continue
        package, position = decoder.raw_decode(out, position)
        packages.append(package)
    return packages


def read_file(path):
    with open(path, encoding="utf-8") as source:
        return source.read()


def main(directories):
    try:
        free = proven(load(directories), read_file)
    except (OSError, ValueError, subprocess.CalledProcessError) as error:
        print(f"service_free: nothing proven, every package runs serially: {error}", file=sys.stderr)
        return ""
    return " ".join(d for d in directories if MODULE + "/" + d.removeprefix("./") in free)


if __name__ == "__main__":
    print(main(sys.argv[1:]))
