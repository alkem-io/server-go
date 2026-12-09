"""Admit only the declared failures while the evaluator and native sync are being built."""
import collections
import csv
import json
from pathlib import Path
import re
import subprocess
import sys

PENDING = "db/evaluator-pending.tsv"
CAPABILITIES = "db/seed/rules/capabilities.tsv"
HEADER = ["kind", "name", "waits_for", "expected_failure", "basis"]
NATIVE_SYNC = "native-sync-snapshot-token"
SIGNATURE = re.compile(r"invalid internal value for enum|\b22P03\b|unsupported authorization input|incomplete model", re.I)
CRASH = re.compile(r"(?m)^\s*(?:panic:|fatal error:|WARNING: DATA RACE|exit status)")


def rows(lines):
    header, *entries = csv.reader(lines, delimiter="\t")
    if header != HEADER or any(len(row) != len(HEADER) for row in entries):
        raise ValueError("expected waiting-list TSV columns: " + ", ".join(HEADER))
    return [tuple(row) for row in entries]


def waiting(kind):
    current = rows(Path(PENDING).read_text().splitlines())
    capabilities = {line.split("\t")[0] for line in Path(CAPABILITIES).read_text().splitlines()[1:]}
    keys = {(k, name) for k, name, _, _, _ in current}
    if len(keys) != len(current):
        raise ValueError("duplicate waiting-list name")
    for k, name, dependency, expected, basis in current:
        invalid = k not in ("go-test", "guard", "sql-function") or not name or not basis or name.startswith("[")
        if invalid or (k == "go-test" and " Test" not in name):
            raise ValueError(f"invalid waiting-list row: {k} {name}")
        if dependency == NATIVE_SYNC:
            if k != "go-test" or not expected.strip():
                raise ValueError(f"native sync waiting row needs an exact Go failure: {name}")
        elif expected or set(dependency.split(",")) - capabilities:
            raise ValueError(f"invalid evaluator dependency: {name}")
    guards = {name for k, name in keys if k == "guard"}
    if any(set(basis.split(",")) - guards for k, _, _, _, basis in current if k == "sql-function"):
        raise ValueError("SQL function basis must name its waiting guards")
    subprocess.run(["git", "rev-parse", "--verify", "origin/develop^{commit}"], check=True, stdout=subprocess.DEVNULL)
    base = subprocess.check_output(["git", "ls-tree", "origin/develop", "--", PENDING], text=True)
    if base:
        prior = subprocess.check_output(["git", "show", f"origin/develop:{PENDING}"], text=True)
        if additions := set(current).difference(rows(prior.splitlines())):
            raise ValueError(f"waiting list may only shrink: {sorted(additions)}")
    return {name: expected for k, name, _, expected, _ in current if k == kind}


def compare(pending, failures):
    rejected = False
    for name, output in sorted(failures.items()):
        expected = pending.get(name)
        matched = any(line.strip() == expected for line in output.splitlines()) if expected else SIGNATURE.search(output)
        admitted = name in pending and matched and not CRASH.search(output)
        status = "waiting" if admitted else "FAILED"
        print(f"waiting list {status}: {name}")
        if not admitted:
            rejected = True
            print(output.rstrip())
    stale = pending.keys() - failures.keys()
    for name in sorted(stale):
        print(f"waiting-list entry did not fail: {name}")
    return rejected or bool(stale)


def go_failures(events, status):
    output, failed, packages, started, ended = collections.defaultdict(list), set(), set(), set(), set()
    for event in events:
        action, package, test = event["Action"], event.get("Package", event.get("ImportPath", "")), event.get("Test")
        name = f"{package} {test}" if test else package
        if action in ("output", "build-output"):
            output[name].append(event["Output"])
        elif action in ("fail", "build-fail"):
            (failed if test else packages).add(name)
        if not test and action == "start":
            started.add(package)
        if not test and action in ("pass", "skip", "fail", "build-fail"):
            ended.add(package)
    diagnostics = {name: "".join(line for line in output[name] if not line.lstrip().startswith(("===", "--- ")))
                   for name in failed | packages}
    # Go reports subtest failures on their enclosing test and package as well.
    parents = {name.rsplit("/", i)[0] for name in failed for i in range(1, name.split(" ", 1)[1].count("/") + 1)}
    failures = {name: diagnostics[name] for name in failed if name not in parents or diagnostics[name].strip()}
    failures.update({p: diagnostics[p] for p in packages if not any(n.startswith(p + " ") for n in failed)
                     or CRASH.search(diagnostics[p])})
    if status != int(bool(failed or packages)) or not ended or started - ended:
        failures["[go test process]"] = f"exit {status}; incomplete packages: {sorted(started - ended)}"
    return failures


# Find statement endings, ignoring semicolons within SQL strings, DO bodies and comments.
TOKEN = re.compile(r"--[^\n]*|/\*.*?\*/|\$(\w*)\$.*?\$\1\$|'(?:''|[^'])*'|\"(?:\"\"|[^\"])*\"|;", re.S)
GUARD = re.compile(r"\b(?:assert_ok\('|RAISE NOTICE 'ok )([^'\n]+)'")
PSQL = re.compile(r"^psql:<stdin>:(\d+): (NOTICE|ERROR|FATAL|PANIC):\s+(\w{5}): (.*)$")


def guard_failures(sql, output, status):
    assertions, offset = {}, 0
    for token in TOKEN.finditer(sql):
        if token[0] == ";":
            assertions[sql.count("\n", 0, token.start()) + 1] = set(GUARD.findall(sql[offset:token.start()]))
            offset = token.end()
    ok, failures = set(), {}
    for line in output.splitlines():
        if match := PSQL.match(line):
            number, level, state, message = match.groups()
            if level == "NOTICE":
                if message.startswith("ok "):
                    ok.add(message[3:])
                continue
            remaining = assertions.get(int(number), set()) - ok
            name = next(iter(remaining)) if len(remaining) == 1 else f"[guard SQL line {number}]"
            failures[name] = f"{state} {message}"
        elif re.search(r"\b(?:ERROR|FATAL|PANIC):|^psql: error:", line):
            failures[f"[guard SQL output: {line}]"] = line
    for missed in set().union(*assertions.values()) - ok - failures.keys():
        failures[missed] = "assertion did not run"
    if status:
        failures["[psql process]"] = f"exit {status}"
    print(f"schema-check: {len(ok)} guard assertions passed")
    return failures


def main(mode, path=None, *command):
    pending = waiting("go-test" if mode == "go" else "guard")
    path = Path(path)
    if mode == "go":
        path.parent.mkdir(parents=True, exist_ok=True)
        err = path.with_suffix(".err")
        with path.open("wb", buffering=0) as events, err.open("wb") as stderr, \
             subprocess.Popen(command, stdout=subprocess.PIPE, stderr=stderr) as test:
            for line in test.stdout:
                events.write(line)
                try:
                    event = json.loads(line)
                except ValueError:
                    continue  # Report malformed JSON when checking the captured events.
                action = event.get("Action")
                package = event.get("Package", event.get("ImportPath"))
                if package and not event.get("Test") and action in ("start", "pass", "fail", "skip", "build-fail"):
                    elapsed = f" ({event['Elapsed']:.2f}s)" if "Elapsed" in event else ""
                    print(f"go test {action} {package}{elapsed}", flush=True)
            status = test.wait()
        print(f"go test events: {path}, stderr: {err}")
        with path.open() as events:
            return compare(pending, go_failures(map(json.loads, events), status))
    sql = path.read_text().removeprefix("\\set ON_ERROR_STOP on")
    result = subprocess.run([*command, "-Xq", "-v", "ON_ERROR_ROLLBACK=on", "-v", "ON_ERROR_STOP=off",
                             "-v", "VERBOSITY=verbose", "-c", "SET track_functions='all'; SELECT pg_stat_reset();",
                             "-f", "-"], input=sql, stdout=subprocess.DEVNULL, stderr=subprocess.PIPE, text=True)
    return compare(pending, guard_failures(sql, result.stderr, result.returncode))


if __name__ == "__main__":
    try:
        sys.exit(main(*sys.argv[1:]))
    except (ValueError, OSError, subprocess.CalledProcessError) as error:
        sys.exit(f"waiting list: {error}")
