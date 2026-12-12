"""Tell CI which Go test packages, and so which test shards, a change can affect.

usage: select_tests.py              in CI: prints shards=, base_sha= and base_run= for $GITHUB_OUTPUT
       select_tests.py <base sha>   prints the selection against that commit as one JSON object
The reasons go to stderr.

In CI the change is measured from the newest ancestor on develop whose run stored its coverage profiles (the
`base-coverage` artifact). That run passed every test it selected and carried the results of the others forward, so
the tests of a shard nothing has touched since are not run again and its stored profile stands in for them
(scripts/coverage_carry.py). Without such a run, on any event but a pull request into develop or a push to it, and
at night, every shard runs.

A package's tests are selected when the change touches a package its test binary is built from (the import graph of
`go list -test`), or an input that graph does not show: a file read by path, a binary a test builds, a file a
generator turns into Go. Each such input is a row in RULES, PATH_READERS or BUILT_IN_TESTS below.

A package may split its tests into chunks in `<package>/chunks.tsv` (rows of chunk, field, value). A changed path
that selects the package and matches a chunk's `tests` or `inputs` glob selects those chunks; a path that selects
the package and matches no glob selects every chunk of it. The globs are declarations: nothing compares them with
what a chunk executes.

Everything fails closed. A path no rule names, an unreadable diff or a failing `go list` selects every package. Adding a test that reads a file outside its package, or builds another package, needs a row here.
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

# The shards of scripts/ci/test-shard.sh: a package named here runs in these shards, any other package in `rest`.
SHARDS = ("importer-1", "importer-2", "core-1", "core-2", "postgres-graphql", "rest")
SHARD_OF = {
    "cmd/importer/cmd": ("importer-1", "importer-2"),
    "cmd/core": ("core-1", "core-2"),
    "internal/adapter/postgres": ("postgres-graphql",),
    "internal/adapter/graphql": ("postgres-graphql",),
}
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
    ("cmd/file/replication/db/migrations/", ("cmd/importer/files", "cmd/importer/cmd")),
    ("cmd/tools/gen-migration/bootcatalog/testdata/", ("cmd/tools/gen-migration/seed",)),
)

# Binaries a test builds with `go build`: main package -> packages whose tests build it. The import graph does not
# show these, so the tests get the binary's packages added to their own.
BUILT_IN_TESTS = {
    "cmd/file": ("cmd/core", "cmd/collaboration/internal/app"),  # the second by `make test-collaboration`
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
    out = subprocess.check_output(["go", "list", "-test", "-tags=integration,e2e", "-json=ImportPath,Deps", "./..."], text=True)
    decoder, packages, position = json.JSONDecoder(), [], 0
    while position < len(out):
        if out[position].isspace():
            position += 1
            continue
        package, position = decoder.raw_decode(out, position)
        packages.append(package)
    return Graph(packages)


def selection(base):
    """The selection against the commit `base`, as the object this script prints."""
    try:
        graph = load_graph()
        paths = changed_paths(base)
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


def shards(result):
    """The shards that run for a selection. Chunks are reported only: a shard runs whole."""
    if result["all"]:
        return list(SHARDS)
    wanted = {shard for package in result["packages"] for shard in SHARD_OF.get(package, ("rest",))}
    return [shard for shard in SHARDS if shard in wanted]


def find_base(artifacts, is_ancestor):
    """Returns (sha, run id) of the newest stored develop run that is an ancestor of HEAD, or None.

    artifacts: the `base-coverage` entries of the artifacts API. One uploaded by a run of another branch or of a
    fork is ignored, so a pull request cannot supply the results it is compared with.
    """
    for artifact in sorted(artifacts, key=lambda a: a["created_at"], reverse=True):
        run = artifact.get("workflow_run") or {}
        trusted = run.get("head_branch") == "develop" and run.get("head_repository_id") == run.get("repository_id")
        if trusted and not artifact["expired"] and is_ancestor(run["head_sha"]):
            return run["head_sha"], run["id"]
    return None


def ci(env):
    """Returns (shards, base sha, base run id, why) for the CI run described by the GitHub environment."""
    event = env.get("GITHUB_EVENT_NAME")
    into_develop = (event == "pull_request" and env.get("GITHUB_BASE_REF") == "develop") or (
        event == "push" and env.get("GITHUB_REF") == "refs/heads/develop")
    if not into_develop:
        return list(SHARDS), "", "", f"a {event} run that is not a pull request into develop or a push to it"
    try:
        listed = subprocess.check_output(
            ["gh", "api", f"repos/{env['GITHUB_REPOSITORY']}/actions/artifacts?name=base-coverage&per_page=50"])
        base = find_base(json.loads(listed)["artifacts"], lambda sha: subprocess.run(
            ["git", "merge-base", "--is-ancestor", sha, "HEAD"], stderr=subprocess.DEVNULL).returncode == 0)
    except (OSError, ValueError, KeyError, subprocess.CalledProcessError) as error:
        return list(SHARDS), "", "", f"the stored runs could not be read: {error}"
    if base is None:
        return list(SHARDS), "", "", "no run on develop has stored results this change descends from"
    result = selection(base[0])
    if result["all"]:
        return list(SHARDS), "", "", result["why"]
    return shards(result), base[0], str(base[1]), f"{len(result['packages'])} of {result['of']} test packages"


def main(args):
    if not args:
        selected, base, run, why = ci(os.environ)
        print(f"test shards: {' '.join(selected) or 'none'} ({why}{', since ' + base[:9] if base else ''})",
              file=sys.stderr)
        return f"shards={json.dumps(selected)}\nbase_sha={base}\nbase_run={run}"
    if len(args) != 1 or not re.fullmatch(r"[0-9a-fA-F]{40}", args[0]):
        return json.dumps({"all": True, "packages": [], "why": "not one 40-digit base SHA"})
    return json.dumps(selection(args[0]))


if __name__ == "__main__":
    print(main(sys.argv[1:]))
