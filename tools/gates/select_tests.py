"""Tell CI which Go test files, and so which tests of which shards, a pull request's change selects.

usage: select_tests.py                        in CI: prints shards= and tests= for $GITHUB_OUTPUT
       select_tests.py <base sha>             prints the selection against that commit as one JSON object
       select_tests.py half                   prints the names of core-1's half of cmd/core, joined for a pattern
       select_tests.py narrow <shard> <tests> rewrites the lines of scripts/ci/test-shard.sh (stdin) for the
                                              selected test files, a JSON list
The reasons go to stderr.

Only a pull request into develop is narrowed, and its change is its diff against the base branch. Every other run
(a push to develop, the nightly run, a pull request into another branch) runs every test.

The rules, per changed path, with the test files they select:
  1. a test file that declares tests: that file;
  2. any other file of a package (a directory with Go files): the test files in that directory and those that
     import the package directly;
  3. a test file that declares no test or declares TestMain, a test file that is gone, a file under testdata/:
     every test file in the directory;
  4. a file tests read by path or build (PATH_READERS): the test files the row names, with those that import
     a package it names;
  5. the files that decide how the tests run or what their database holds (RUN_ALL), a path no rule names, an
     unreadable diff: every test.
Documentation (Markdown outside db/, and docs/) and NO_TESTS select nothing; a row in PATH_READERS wins over both.

Imports are read from the files, one level deep: a test that reaches a package only through another package (a
cmd/core test that calls internal/app over HTTP) is not selected when only that package changes. The push to develop
and the nightly run, which run every test, are what find such a failure and a missing row.
"""
import json
import os
import re
import subprocess
import sys

MODULE = "github.com/alkem-io/server-go/"

# Paths no Go test reads. `.github/` is listed after the CI files in classify(), which wins.
NO_TESTS = (".claude/", ".agents/", ".codex/", ".github/", ".coderabbit.yaml", ".gitignore", ".dockerignore",
            "Dockerfile", "LICENSE", "sonar-project.properties", "renovate.json", "bench/")

# A change to how the tests are run or selected, or to the schema and rows every test database is built from, runs
# all of them. A test file under one of these is still a test file, and a row in PATH_READERS wins.
RUN_ALL = ("go.mod", "go.sum", "Makefile", "coverage.baseline", ".golangci.yml", ".github/workflows/ci.yml",
           ".github/ci/", "scripts/", "tools/gates/", "integration/authz/", "migrations/", "db/schema.sql",
           "db/seed/", "db/guard-checks.sql", "db/type-counts.json", "db/evaluator-pending.tsv")

# The shards of scripts/ci/test-shard.sh. The tests of cmd/core are split by name over core-1 and core-2 (half());
# a directory not named here runs in `rest`.
SHARDS = ("core-1", "core-2", "postgres", "graphql", "rest")
SHARD_OF = {"cmd/core": "core", "internal/adapter/postgres": "postgres", "internal/adapter/graphql": "graphql"}
NOT_RUN = ("cmd/importer/", "cmd/file/trust-gateway/e2e/")  # test files no shard runs
# The integration- and e2e-tagged tests under this directory run in this shard, by `make test-collaboration
# test-collaboration-e2e` (scripts/ci/check.sh). No shard runs any other tagged test file.
COLLABORATION, COLLABORATION_SHARD = "cmd/collaboration/", "graphql"

# Files tests read by path at run time, and main packages tests build with `go build`: path prefix -> readers.
# A reader is a test file, a directory of test files, or a package whose importing test files read the path.
PATH_READERS = (
    ("db/budgets.tsv", ("internal/testkit/",)),
    ("db/notification-catalog.tsv", ("internal/testkit/",)),
    ("db/proofs.md", ()),
    ("scripts/uuid-string-allowlist.txt", ()),  # read by the gate; its test writes a list of its own
    ("deploy/dev/traefik.yml", ("cmd/core/runtime_startup_test.go",)),
    ("deploy/dev/kratos/", ("internal/testkit/",)),  # the Kratos fixture reads the schema, hooks and templates
    ("deploy/poc/kratos-entrypoint.sh", ("cmd/kratos-capture/",)),
    ("alkemio.yml", ("internal/config/",)),
    ("internal/adapter/imaging/testdata/", ("cmd/file/",)),
    ("internal/adapter/postgres/queries/", ("cmd/core/access_change_test.go",)),
    ("internal/adapter/graphql/schema/", ("internal/testkit/",)),  # the budget of an operation
    ("cmd/collaboration/internal/domain/service/testdata/", ("cmd/collaboration/test/e2e/",)),
    ("cmd/tools/gen-migration/bootcatalog/testdata/", ("cmd/tools/gen-migration/seed/",)),
    ("cmd/file/", ("cmd/core/runtime_startup_test.go", "cmd/collaboration/internal/app/app_integration_test.go")),
    ("cmd/kratos-capture/", ("internal/testkit/",)),
    ("cmd/tools/gen-migration/", ("cmd/tools/gen-migration/seed/",)),
)

LONGEST = 100_000  # of a -run pattern and of the list of selected files: Linux refuses an argument over 128 KiB

IMPORT = re.compile(r'(?m)^\s*(?:import\s+)?(?:[\w.]+\s+)?"' + re.escape(MODULE) + r'([^"]+)"')
DECLARATION = re.compile(r"(?m)^(?:func|type|var|const)\b")
TEST = re.compile(r"(?m)^func ((?:Test|Fuzz)\w*)\(\w+ \*testing\.[TF]\)")
HALVED = re.compile(r"(?m)^func (Test[A-Za-z0-9_]+)\(t \*testing\.T\)")  # the tests half() splits by name


class Tree:
    """The Go files of the module: what each imports directly, and the tests each test file declares."""

    def __init__(self, sources):
        """sources: {repository path: text} of every Go file of the module."""
        self.imports, self.tests, self.tagged, self.helpers, self.halved = {}, {}, set(), set(), []
        self.directories = {os.path.dirname(path) for path in sources}
        for path, text in sources.items():
            head = DECLARATION.split(text, maxsplit=1)[0]
            self.imports[path] = set(IMPORT.findall(head))
            if not path.endswith("_test.go"):
                continue
            self.tests[path] = TEST.findall(text)
            tag = re.search(r"(?m)^//go:build (.+)$", head)
            if tag and not re.fullmatch(r"!\w+", tag.group(1)):  # `!vips` is part of the default build
                self.tagged.add(path)
            elif os.path.dirname(path) == "cmd/core":
                self.halved += HALVED.findall(text)
            if not self.tests[path] or re.search(r"(?m)^func TestMain\(", text):
                self.helpers.add(path)
        self.first = set(self.half())

    def owner(self, path):
        """The nearest directory above `path` that holds Go files, or None."""
        directory = os.path.dirname(path)
        while directory and directory not in self.directories:
            directory = os.path.dirname(directory)
        return directory or None

    def within(self, directory):
        return {path for path in self.tests if os.path.dirname(path) == directory}

    def importers(self, package):
        return {path for path in self.tests if package in self.imports[path]}

    def readers(self, reader):
        """The test files under `reader`, and those that import the package it names or one below it."""
        package = reader.rstrip("/")
        return {path for path in self.tests if path.startswith(reader)
                or any((i + "/").startswith(package + "/") for i in self.imports[path])}

    def half(self):
        """core-1's tests of cmd/core: every other name. core-2 runs every test of cmd/core but these."""
        return sorted(self.halved)[::2]

    def shard(self, path, name):
        """The shard that runs the test `name` of the test file `path`, or None."""
        if path.startswith(NOT_RUN):
            return None
        if path in self.tagged:
            return COLLABORATION_SHARD if path.startswith(COLLABORATION) else None
        shard = SHARD_OF.get(os.path.dirname(path), "rest")
        if shard == "core":
            return "core-1" if name in self.first else "core-2"
        return shard

    def placed(self, files):
        """{shard: [(test file, test name)]} for the test files `files`. A test no shard runs is left out."""
        placed = {shard: [] for shard in SHARDS}
        for path in sorted(files):
            for name in self.tests.get(path, ()):
                shard = self.shard(path, name)
                if shard:
                    placed[shard].append((path, name))
        return placed


def classify(path, tree):
    """Returns (rule, selected test files); None in place of the set means every test."""
    if path.startswith("/") or ".." in path.split("/"):
        return "unreadable path", None
    test_file = path.endswith("_test.go")  # no row is about a test file: the binary a test builds holds none
    rows = [readers for prefix, readers in PATH_READERS if path.startswith(prefix) and not test_file]
    selected = {reader for readers in rows for named in readers for reader in tree.readers(named)}
    documentation = path.lower().endswith(".md") or path.startswith("docs/")
    if documentation and not rows and not path.startswith("db/"):
        return "documentation", set()
    if path.startswith(RUN_ALL) and not test_file and not rows:
        return "how the tests run or what their database holds", None
    owner = tree.owner(path)
    if owner is not None:
        if test_file and path in tree.tests and path not in tree.helpers:
            return "changed test file", selected | {path}
        if test_file or "/testdata/" in path:
            return "test helper of " + owner, selected | tree.within(owner)
        return "package " + owner, selected | tree.within(owner) | tree.importers(owner)
    if rows:
        return "input read by path", selected
    if path.startswith(NO_TESTS):
        return "no test reads it", set()
    return "unclassified", None


def select(paths, tree):
    """Returns (None or {selected test file: why}, {rule: [paths]})."""
    selected, everything, rules = {}, False, {}
    for path in paths:
        rule, files = classify(path, tree)
        rules.setdefault(rule, []).append(path)
        if files is None:
            everything = True
        else:
            for file in files:
                selected.setdefault(file, f"{rule} ({path})")
    return (None if everything else selected), rules


def changed_paths(base):
    raw = subprocess.check_output(["git", "diff", "--name-only", "-z", "--no-renames", base + "...HEAD"],
                                  stderr=subprocess.DEVNULL)
    paths = raw.decode("utf-8").split("\0")
    if not raw or paths[-1] or any(not p for p in paths[:-1]):
        raise ValueError("empty or malformed NUL diff")
    return paths[:-1]


def load_tree(root="."):
    """The Go files of the module under `root`, as Go sees them: none of a nested module or a testdata directory."""
    found, nested = [], []
    for directory, names, files in os.walk(root):
        names[:] = [n for n in names if n not in ("testdata", "vendor", "node_modules") and n[0] not in "._"]
        if "go.mod" in files and directory != root:
            nested.append(directory + os.sep)
        found += [os.path.join(directory, name) for name in files if name.endswith(".go")]
    sources = {}
    for path in found:
        if not path.startswith(tuple(nested)):
            with open(path, encoding="utf-8") as source:
                sources[os.path.relpath(path, root).replace(os.sep, "/")] = source.read()
    return Tree(sources)


def selection(base):
    """The selection against the commit `base`, as the object this script prints."""
    try:
        tree = load_tree()
        selected, rules = select(changed_paths(base), tree)
    except (OSError, ValueError, subprocess.CalledProcessError) as error:
        return {"all": True, "tests": [], "failed": True, "why": f"selection failed: {error}"}
    for rule, paths in sorted(rules.items()):
        print(f"{rule}: {len(paths)} ({', '.join(paths[:3])}{', ...' if len(paths) > 3 else ''})", file=sys.stderr)
    if selected is None:
        return {"all": True, "tests": [], "why": "a changed path selects every test"}
    total, placed = tree.placed(tree.tests), tree.placed(selected)
    for shard in SHARDS:
        print(f"{shard}: {len(placed[shard])} of {len(total[shard])} tests", file=sys.stderr)
    for file, why in sorted(selected.items()):
        runs = sorted({shard for shard in SHARDS for path, _ in placed[shard] if path == file})
        print(f"  {file} [{' '.join(runs) or 'no shard runs it'}]: {why}", file=sys.stderr)
    shards = [shard for shard in SHARDS if placed[shard]]
    if placed == total:
        return {"all": True, "tests": [], "why": "the change selects every test"}
    if len(json.dumps(sorted(selected))) > LONGEST:
        return {"all": True, "tests": [], "why": "the list of selected test files is too long to pass on"}
    return {"all": False, "tests": sorted(selected), "shards": shards,
            "why": f"{sum(map(len, placed.values()))} of {sum(map(len, total.values()))} tests"}


def ci(env):
    """Returns (shards, selected test files or None for every test, why, fell back) for the run GitHub describes.

    It fell back when the run should have been narrowed and every test runs because that could not be worked out.
    """
    event = env.get("GITHUB_EVENT_NAME")
    if event != "pull_request" or env.get("GITHUB_BASE_REF") != "develop":
        return list(SHARDS), None, f"a {event} run that is not a pull request into develop", False
    base = env.get("BASE_SHA", "")
    if not re.fullmatch(r"[0-9a-fA-F]{40}", base):
        return list(SHARDS), None, "the pull request's base is not a commit id", True
    result = selection(base)
    if result["all"]:
        return list(SHARDS), None, result["why"], result.get("failed", False)
    return result["shards"], result["tests"], result["why"], False


def narrow(shard, files, lines, tree):
    """The lines of test-shard.sh for `shard`, rewritten to run only the tests of the selected test files."""
    given = dict(line.split("=", 1) for line in lines if "=" in line)
    mine = tree.placed(files)[shard]
    plain = [(path, name) for path, name in mine if path not in tree.tagged]
    total = len(tree.placed(tree.tests)[shard])
    print(f"{shard}: {len(mine)} of {total} tests, of {len({path for path, _ in mine})} selected files",
          file=sys.stderr)
    out = {}
    if shard == COLLABORATION_SHARD:
        out["SHARD_COLLABORATION"] = "1" if len(plain) < len(mine) else "0"
    if not mine:
        raise ValueError(f"no selected test runs in {shard}")
    if not plain:
        return dict(out, COVERAGE_PACKAGES="none")
    packages = sorted({"./" + os.path.dirname(path) for path, _ in plain})
    pattern = "^(" + "|".join(sorted({name for _, name in plain})) + ")$"
    if len(pattern) > LONGEST:  # the shard as it runs without a selection, and the Collaboration targets with it
        print(f"{shard}: the pattern of the selected tests is too long, so every test of the shard runs",
              file=sys.stderr)
        return given
    out.update(COVERAGE_PACKAGES=" ".join(packages), COVERAGE_RUN=pattern)
    parallel = [package for package in given.get("COVERAGE_PARALLEL", "").split() if package in packages]
    if parallel and len(parallel) < len(packages):  # coverage.sh needs a package left to run after these
        out["COVERAGE_PARALLEL"] = " ".join(parallel)
    return out


def main(args):
    if not args:
        shards, tests, why, fell_back = ci(os.environ)
        if fell_back:  # a workflow command: GitHub shows it on the run's page
            print(f"::warning title=Test selection::every test runs: {why}", file=sys.stderr)
        print(f"test shards: {' '.join(shards) or 'none'} ({why})", file=sys.stderr)
        return f"shards={json.dumps(shards)}\ntests={'' if tests is None else json.dumps(tests)}"
    if args == ["half"]:
        return "|".join(load_tree().half())
    if len(args) == 3 and args[0] == "narrow":
        out = narrow(args[1], json.loads(args[2]), sys.stdin.read().splitlines(), load_tree())
        return "\n".join(f"{key}={value}" for key, value in out.items())
    if len(args) != 1 or not re.fullmatch(r"[0-9a-fA-F]{40}", args[0]):
        return json.dumps({"all": True, "tests": [], "why": "not one 40-digit base SHA"})
    return json.dumps(selection(args[0]))


if __name__ == "__main__":
    print(main(sys.argv[1:]))
