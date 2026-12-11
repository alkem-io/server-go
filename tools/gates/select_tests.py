"""Tell CI which Go test packages a pull request can affect.

usage: select_tests.py <event name> <base sha>   (prints one JSON object; the reasons go to stderr)

A package's tests are selected when the change touches a package its test binary is built from (the import graph of
`go list -test`), or an input that graph does not show: a file read by path, a binary a test builds, a file a
generator turns into Go. Each such input is a row in RULES, PATH_READERS or BUILT_IN_TESTS below.

A package may split its tests into chunks in `<package>/chunks.tsv` (rows of chunk, field, value). A changed path
that selects the package and matches a chunk's `tests` or `inputs` glob selects those chunks; a path that selects
the package and matches no glob selects every chunk of it. The globs are declarations: nothing compares them with
what a chunk executes.

Everything fails closed. A path no rule names, a non-PR event, an unreadable diff or a failing `go list` selects
every package. Adding a test that reads a file outside its package, or builds another package, needs a row here.
"""
import fnmatch
import json
import os
import re
import subprocess
import sys

MODULE = "github.com/alkem-io/server-go/"

# Paths no Go test reads. `.github/` is listed after the CI files in classify(), which wins.
NO_TESTS = (".claude/", ".agents/", ".codex/", ".github/", ".coderabbit.yaml", ".gitignore", ".dockerignore",
            "Dockerfile", "LICENSE", "sonar-project.properties", "renovate.json", "bench/")

# A change to how the tests are run or selected runs all of them.
RUN_ALL = ("go.mod", "go.sum", "Makefile", "coverage.baseline", ".golangci.yml", ".github/workflows/ci.yml",
           ".github/ci/", "scripts/", "tools/gates/", "integration/authz/native/")

# Sources of generated Go and of the migration; the generated file sits in the named package.
GENERATED_INTO = (
    (("db/schema.sql", "db/seed/", "db/guard-checks.sql", "db/type-counts.json", "db/evaluator-pending.tsv",
      "integration/authz/"), "migrations"),
)

# Files tests read by path at run time: path prefix -> packages whose tests read it.
PATH_READERS = (
    ("db/schema.sql", ("internal/adapter/postgres", "cmd/tools/gen-migration/seed")),
    ("integration/authz/vocabulary.sql", ("internal/adapter/postgres",)),
    ("db/budgets.tsv", ("internal/testkit",)),
    ("db/notification-catalog.tsv", ("internal/testkit",)),
    ("db/proofs.md", ()),
    ("deploy/dev/traefik.yml", ("cmd/core",)),
    ("deploy/poc/kratos-entrypoint.sh", ("cmd/kratos-capture",)),
    ("deploy/", ()),
    ("alkemio.yml", ("internal/config",)),
    ("internal/adapter/imaging/testdata/", ("cmd/file",)),
    ("cmd/collaboration/internal/domain/service/testdata/", ("cmd/collaboration/test/e2e",)),
    ("cmd/importer/classify/testdata/", ("internal/testkit",)),
    ("cmd/file/replication/db/migrations/", ("cmd/importer/files",)),
    ("cmd/tools/gen-migration/bootcatalog/testdata/", ("cmd/tools/gen-migration/seed",)),
)

# Binaries a test builds with `go build`: main package -> packages whose tests build it. The import graph does not
# show these, so the tests get the binary's packages added to their own.
BUILT_IN_TESTS = {
    "cmd/file": ("cmd/core",),
    "cmd/kratos-capture": ("cmd/core", "cmd/kratos-capture", "internal/adapter/graphql", "internal/adapter/kratos",
                           "internal/adapter/postgres", "internal/config"),
    "cmd/importer/cmd": ("cmd/core", "cmd/importer/actors", "cmd/importer/cmd", "cmd/importer/files"),
    "cmd/tools/gen-migration": ("cmd/tools/gen-migration/seed",),
    "cmd/tools/migrate": ("cmd/tools/migrate",),
}


class Graph:
    """What each package's test binary is built from, and which directories are packages."""

    def __init__(self, packages):
        """packages: `go list -test -json ./...` entries (ImportPath, Deps)."""
        def own(path):  # "p [p.test]" names the variant of p built for a test binary
            return path.split(" ")[0]

        self.packages, plain, self.tests = set(), {}, {}
        for package in packages:
            path = package["ImportPath"]
            deps = {own(d) for d in package.get("Deps") or [] if own(d).startswith(MODULE)}
            deps = {d[len(MODULE):].removesuffix("_test") for d in deps if not d.endswith(".test")}
            if path.endswith(".test"):
                name = path[len(MODULE):-len(".test")]
                self.tests[name] = deps | {name}
            elif " " not in path and path.startswith(MODULE):
                name = path[len(MODULE):]
                self.packages.add(name)
                plain[name] = deps | {name}
        for binary, users in BUILT_IN_TESTS.items():
            for user in users:
                if user in self.tests:
                    self.tests[user] |= plain.get(binary, {binary})

    def built_from(self, package):
        return {test for test, deps in self.tests.items() if package in deps}

    def owner(self, path):
        directory = os.path.dirname(path)
        while directory and directory not in self.packages:
            directory = os.path.dirname(directory)
        return directory or None


def classify(path, graph):
    """Returns (reason, selected test packages); None in place of the set means every package."""
    if path.startswith("/") or ".." in path.split("/"):
        return "unreadable path", None
    documentation = path.lower().endswith(".md") or path.startswith("docs/")
    if documentation and not path.startswith("db/"):
        return "documentation", set()
    if path.startswith(RUN_ALL):
        return "how the tests run", None
    selected, matched = set(), False
    for sources, package in GENERATED_INTO:
        if path.startswith(sources):
            selected |= graph.built_from(package)
            matched = True
    for prefix, readers in PATH_READERS:
        if path.startswith(prefix):
            for reader in readers:  # read through a testkit helper: every test that uses the testkit
                selected |= graph.built_from(reader) if reader == "internal/testkit" else {reader} & set(graph.tests)
            matched = True
    owner = graph.owner(path)
    if owner is not None:
        if path.endswith("_test.go") or "/testdata/" in path:
            return "test file", selected | ({owner} & set(graph.tests))
        return "package " + owner, selected | graph.built_from(owner)
    if matched:
        return "input read by path or generator", selected
    if path.startswith(NO_TESTS):
        return "no test reads it", set()
    return "unclassified", None


def select(paths, graph):
    """Returns (None or the selected packages, {reason: [paths]})."""
    selected, everything, reasons = set(), False, {}
    for path in paths:
        reason, packages = classify(path, graph)
        reasons.setdefault(reason, []).append(path)
        if packages is None:
            everything = True
        else:
            selected |= packages
    return (None if everything else selected), reasons


def read_chunks(lines):
    """Returns {chunk: [globs of its tests and inputs]} from the rows of a chunks.tsv."""
    chunks = {}
    for line in lines:
        if not line.strip() or line.startswith("#"):
            continue
        chunk, field, value = line.rstrip("\n").split("\t")
        globs = chunks.setdefault(chunk, [])
        if field in ("tests", "inputs"):
            globs.append(value)
    return chunks


def select_chunks(package, paths, graph, chunks):
    """Returns the chunks of `package` the paths select, or None for all of them."""
    selected = set()
    for path in paths:
        packages = classify(path, graph)[1]
        if packages is not None and package not in packages:
            continue
        matching = {chunk for chunk, globs in chunks.items() if any(fnmatch.fnmatchcase(path, g) for g in globs)}
        if packages is None or not matching:
            return None
        selected |= matching
    return selected


def changed_paths(base):
    raw = subprocess.check_output(["git", "diff", "--name-only", "-z", "--no-renames", base + "...HEAD"],
                                  stderr=subprocess.DEVNULL)
    paths = raw.decode("utf-8").split("\0")
    if not raw or paths[-1] or any(not p for p in paths[:-1]):
        raise ValueError("empty or malformed NUL diff")
    return paths[:-1]


def load_graph():
    out = subprocess.check_output(["go", "list", "-test", "-json=ImportPath,Deps", "./..."], text=True)
    decoder, packages, position = json.JSONDecoder(), [], 0
    while position < len(out):
        if out[position].isspace():
            position += 1
            continue
        package, position = decoder.raw_decode(out, position)
        packages.append(package)
    return Graph(packages)


def main(args):
    if len(args) != 2 or args[0] != "pull_request" or not re.fullmatch(r"[0-9a-fA-F]{40}", args[1]):
        return {"all": True, "packages": [], "why": "non-PR event or invalid base SHA"}
    try:
        graph = load_graph()
        paths = changed_paths(args[1])
        selected, reasons = select(paths, graph)
        chunked = {}
        for package in sorted(selected or ()):
            manifest = os.path.join(package, "chunks.tsv")
            if os.path.exists(manifest):
                with open(manifest, encoding="utf-8") as lines:
                    chunks = select_chunks(package, paths, graph, read_chunks(lines))
                chunked[package] = "all" if chunks is None else sorted(chunks)
    except (OSError, ValueError, subprocess.CalledProcessError) as error:
        return {"all": True, "packages": [], "why": f"selection failed: {error}"}
    for reason, paths in sorted(reasons.items()):
        print(f"{reason}: {len(paths)} ({', '.join(paths[:3])}{', ...' if len(paths) > 3 else ''})", file=sys.stderr)
    if selected is None:
        return {"all": True, "packages": [], "why": "a changed path selects every package"}
    return {"all": False, "packages": sorted(selected), "of": len(graph.tests), "chunks": chunked,
            "why": "selected by the changed paths"}


if __name__ == "__main__":
    print(json.dumps(main(sys.argv[1:])))
