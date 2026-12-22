"""Tell CI which Go test packages, and so which test shards, a pull request's change can affect.

usage: select_tests.py              in CI: prints shards=, packages= and changed= for $GITHUB_OUTPUT
       select_tests.py <base sha>   prints the selection against that commit as one JSON object
The reasons go to stderr.

Only a pull request into develop is narrowed, to its diff against the base branch. Every other run (a push to
develop, the nightly run, a pull request into another branch) runs every test.

`go list -test` gives the packages each test binary links and the files each package embeds. A changed path:
  1. under RUN_ALL runs every test;
  2. a test file of package P, or a file only P's tests embed, runs P's tests;
  3. any other Go file in P's directory (a deleted one too), a file P embeds or one under P's testdata/ runs P and
     every test binary that links P or runs a binary built from it (BUILDS);
  4. a path READ_BY names also runs every test binary that links a package its row names;
  5. any other path runs nothing when it is documentation or a workflow no test reads (docs_only.light), and every
     test otherwise. A failed `go list` or diff runs every test too.
"""
import json
import os
import re
import subprocess
import sys

from docs_only import light

# CI loads every test's database with these before the tests start, whatever the tests link.
RUN_ALL = ("migrations/", "cmd/tools/migrate/")
# (package, main package): a test binary that is or links the first runs `go build` of the second and runs it.
BUILDS = (("cmd/core", "cmd/file"), ("internal/testkit", "cmd/kratos-capture"),
          ("cmd/tools/gen-migration/seed", "cmd/tools/gen-migration"), ("collaboration", "cmd/file"))
# Files of a package a test reads by path without linking it: path prefix -> the packages whose tests read it.
READ_BY = (("internal/adapter/hydra/admin.go", ("cmd/tools/check-go-literals",)),)
# `make test-collaboration test-collaboration-e2e` (scripts/ci/check.sh, graphql shard): these packages, these tags.
COLLABORATION = ("collaboration", "integration,e2e", ("./cmd/collaboration/internal/app", "./cmd/collaboration/test/e2e"))
SHARDS = ("core-1", "core-2", "postgres", "graphql", "rest")
SHARD_OF = {"cmd/core": ("core-1", "core-2"), "internal/adapter/postgres": ("postgres",),
            "internal/adapter/graphql": ("graphql",), "collaboration": ("graphql",)}  # any other package: rest
NOT_RUN = ("cmd/importer", "cmd/file/trust-gateway/e2e")  # scripts/go-packages.sh and scripts/ci/test-shard.sh
EMBEDS = {"EmbedFiles": False, "TestEmbedFiles": True, "XTestEmbedFiles": True}  # field: embedded by tests only


def go_list(*args):
    out = subprocess.check_output(["go", "list", "-test", "-json=ImportPath,Dir,Deps," + ",".join(EMBEDS), *args],
                                  text=True)
    space, decode, found, at = re.compile(r"\s*"), json.JSONDecoder().raw_decode, [], 0
    while (at := space.match(out, at).end()) < len(out):
        item, at = decode(out, at)
        found.append(item)
    return found


class Graph:
    """The test binaries with the package directories each links, and the embedded files of each package."""

    def __init__(self, plain, tagged, root):
        """plain, tagged: `go list -test` of the module and of COLLABORATION's packages with its tags."""
        self.dirs, self.embedded, deps = {}, {}, {}
        for package in plain + tagged:
            if " " in package["ImportPath"] or package["ImportPath"].endswith(".test"):
                continue  # a package built for a test, or a test binary
            directory = os.path.relpath(package["Dir"], root)
            self.dirs[package["ImportPath"]] = directory
            deps[directory] = package.get("Deps", ())
            for field, test in EMBEDS.items():
                for name in package.get(field, ()):
                    self.embedded[os.path.relpath(os.path.join(package["Dir"], name), root)] = directory, test
        self.packages = set(self.dirs.values())
        self.plain = {self.dirs[p["ImportPath"]] for p in plain if p["ImportPath"] in self.dirs}  # default build
        binaries = lambda listed: [p for p in listed if p["ImportPath"].endswith(".test")]
        self.links = {self.dirs[p["ImportPath"][:-5]]: self.within(p["Deps"]) for p in binaries(plain)}
        self.own = {binary: {binary} for binary in self.links}
        self.links[COLLABORATION[0]] = set().union(*(self.within(p["Deps"]) for p in binaries(tagged)))
        self.own[COLLABORATION[0]] = {self.dirs[p["ImportPath"][:-5]] for p in binaries(tagged)}
        for package, built in BUILDS:
            for binary, linked in self.links.items():
                if package in linked or package == binary:
                    linked |= self.within(deps[built]) | {built}

    def within(self, imports):
        """The module's package directories among import paths, a test's variant ` [p.test]` dropped."""
        return {self.dirs[path] for path in (i.split(" ")[0] for i in imports) if path in self.dirs}

    def package_of(self, path):
        """(directory, test only) of the package whose testdata/ holds the path, whose directory holds it as a Go
        file (one the change deleted too) or that embeds it; or None."""
        head, directory = path.partition("/testdata/")[0], os.path.dirname(path)
        if head != path and head in self.packages:
            return head, False
        if path.endswith(".go") and directory in self.packages:
            return directory, path.endswith("_test.go")
        return self.embedded.get(path)

    def linking(self, package):
        return {binary for binary, linked in self.links.items() if package in linked}


def select(paths, graph):
    """({selected package or binary: the path that selected it}, {package whose code changed}), or (None, why)."""
    selected, changed = {}, set()
    for path in paths:
        if path.startswith(RUN_ALL):
            return None, f"{path} loads every test's database"
        found = graph.package_of(path)
        readers = [reader for prefix, named in READ_BY if path.startswith(prefix) for reader in named]
        if found is None and not readers:
            if light(path):
                continue
            return None, f"no rule names {path}"
        hit = set().union(*(graph.linking(reader) for reader in readers))
        if found and found[1]:
            hit |= {binary for binary, own in graph.own.items() if found[0] in own}
        elif found:
            changed.add(found[0])  # it runs itself unless only COLLABORATION's tags build it, which links it
            hit |= ({found[0]} & graph.plain) | graph.linking(found[0])
        for package in hit:
            selected.setdefault(package, path)
    return selected, changed


def changed_paths(base):
    raw = subprocess.check_output(["git", "diff", "--name-only", "-z", "--no-renames", base + "...HEAD"],
                                  stderr=subprocess.DEVNULL)
    paths = raw.decode("utf-8").split("\0")
    if not raw or paths[-1] or any(not p for p in paths[:-1]):
        raise ValueError("empty or malformed NUL diff")
    return paths[:-1]


def selection(base, root="."):
    """The selection against the commit `base`, as the object this script prints."""
    try:
        root = os.path.abspath(root)
        graph = Graph(go_list("./..."), go_list("-tags", COLLABORATION[1], *COLLABORATION[2]), root)
        selected, changed = select(changed_paths(base), graph)
    except (OSError, ValueError, KeyError, subprocess.CalledProcessError) as error:
        return {"all": True, "failed": True, "why": f"selection failed: {error}"}
    if selected is None:
        return {"all": True, "why": changed}
    run = lambda packages: {p for p in packages if not p.startswith(NOT_RUN)}
    selected = {p: why for p, why in selected.items() if p in run(selected)}
    if run(graph.links) <= set(selected):
        return {"all": True, "why": "the change selects every test binary"}
    for package, why in sorted(selected.items()):
        print(f"  {package}: {why}", file=sys.stderr)
    shards = [s for s in SHARDS if any(s in SHARD_OF.get(p, ("rest",)) for p in selected)]
    return {"all": False, "shards": shards, "packages": sorted(selected), "changed": sorted(run(changed)),
            "why": f"{len(selected)} of {len(run(graph.links))} test binaries"}


def ci(env):
    """(the selection, fell back) for the run GitHub describes. It fell back when the run should have been
    narrowed and every test runs because the selection could not be worked out."""
    event = env.get("GITHUB_EVENT_NAME")
    if event != "pull_request" or env.get("GITHUB_BASE_REF") != "develop":
        return {"all": True, "why": f"a {event} run that is not a pull request into develop"}, False
    base = env.get("BASE_SHA", "")
    if not re.fullmatch(r"[0-9a-fA-F]{40}", base):
        return {"all": True, "why": "the pull request's base is not a commit id"}, True
    result = selection(base)
    return result, result.get("failed", False)


def main(args):
    if args:
        if len(args) != 1 or not re.fullmatch(r"[0-9a-fA-F]{40}", args[0]):
            return json.dumps({"all": True, "why": "not one 40-digit base SHA"})
        return json.dumps(selection(args[0]))
    result, fell_back = ci(os.environ)
    if fell_back:  # a workflow command: GitHub shows it on the run's page
        print(f"::warning title=Test selection::every test runs: {result['why']}", file=sys.stderr)
    shards = list(SHARDS) if result["all"] else result["shards"]
    print(f"test shards: {' '.join(shards) or 'none'} ({result['why']})", file=sys.stderr)
    packages = "" if result["all"] else json.dumps(result["packages"])
    return f"shards={json.dumps(shards)}\npackages={packages}\nchanged={json.dumps(result.get('changed', []))}"


if __name__ == "__main__":
    print(main(sys.argv[1:]))
