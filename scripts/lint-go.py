"""Lint affected packages and report Go findings on changed files."""
import json
import os
from pathlib import Path
import re
import subprocess
import sys


def git(*args):
    return subprocess.check_output(["git", *args], text=True)


def lint_inputs(name, content):
    """The lint commands and pins, independently of other workflow targets."""
    if name == "Makefile":
        return re.findall(r"^lint:[^\n]*\n(?:\t[^\n]*\n)*|^LINT_.*$", content, re.M)
    return re.findall(r"^  lint:\n(?:^(?: {4}[^\n]*)?\n)*|^.*golangci-lint.*$", content, re.M)


def vet_changed(packages, files):
    result = subprocess.run(["go", "vet", "-json", *packages], stdout=subprocess.PIPE, text=True)
    if result.returncode:
        return result.returncode

    decoder = json.JSONDecoder()
    pending = result.stdout.lstrip()
    failed = False
    while pending:
        report, end = decoder.raw_decode(pending)
        pending = pending[end:].lstrip()
        for package in report.values():
            for analysis, findings in package.items():
                if isinstance(findings, dict):
                    print(f"{analysis}: {findings['error']}", file=sys.stderr)
                    failed = True
                    continue
                for issue in findings:
                    position = issue["posn"]
                    if Path(position.rsplit(":", 2)[0]).resolve() in files:
                        print(f"{position}: {issue['message']}", file=sys.stderr)
                        failed = True
    return int(failed)


def lint_full():
    packages = subprocess.check_output(["bash", "scripts/go-packages.sh"], text=True).splitlines()
    subprocess.run(["go", "vet", *packages], check=True)
    return subprocess.call(["golangci-lint", "run", *packages])


def main():
    if os.environ.get("LINT_FULL") == "1":
        return lint_full()
    base = git("merge-base", "HEAD", sys.argv[1]).strip()
    changed = set(git("diff", "--name-only", "-z", "--no-renames", base).split("\0"))
    changed.update(git("ls-files", "-z", "--others", "--exclude-standard").split("\0"))
    inputs = {".golangci.yml", "go.mod", "go.sum", "scripts/lint-go.py", "scripts/go-packages.sh"}
    full = bool(changed & inputs)
    for name in sorted(changed & {"Makefile", ".github/workflows/ci.yml"}):
        previous = subprocess.run(["git", "show", f"{base}:{name}"], stdout=subprocess.PIPE,
                                  stderr=subprocess.DEVNULL, text=True)
        before = previous.stdout
        current = Path(name).read_text() if Path(name).exists() else ""
        full |= lint_inputs(name, before) != lint_inputs(name, current)
    if full:
        print("Go lint inputs changed; checking the full module.", flush=True)
        return lint_full()

    files = {Path(name) for name in changed if name.endswith(".go") and not name.startswith("cmd/importer/")}
    directories = {file.parent for file in files if file.parent.is_dir()}
    # The full target works on the main module. Imported nested modules retain their own tooling.
    paths = sorted(f"./{directory}" for directory in directories
                   if not any((parent / "go.mod").is_file()
                              for parent in (directory, *directory.parents) if parent != Path(".")))
    if not paths:
        return 0
    template = "{{if or .GoFiles .CgoFiles .TestGoFiles .XTestGoFiles}}{{.Dir}}{{end}}"
    listed = subprocess.check_output(["go", "list", "-e", "-f", template, *paths], text=True)
    root = Path.cwd().resolve()
    packages = [f"./{Path(directory).relative_to(root)}" for directory in listed.splitlines() if directory]
    if not packages:
        return 0
    print(f"Go lint: {len(files)} changed files in {len(packages)} packages.", flush=True)
    return vet_changed(packages, {file.resolve() for file in files}) or subprocess.call(
        ["golangci-lint", "run", f"--new-from-merge-base={base}", "--whole-files", *packages])


if __name__ == "__main__":
    sys.exit(main())
