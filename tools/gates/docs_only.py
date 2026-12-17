"""Tell CI whether a pull request changes only files no job reads, so its jobs can skip their heavy steps.

usage: docs_only.py <event name> <base sha>   (prints heavy=… and gate_selftests=… for $GITHUB_OUTPUT)
A change is light when every changed path is Markdown, under docs/, a workflow other than ci.yml (the others only
ever run from develop) or .coderabbit.yaml, and none is under db/ (the gates read db/proofs.md). Anything the script
cannot decide runs the full CI.
"""
import posixpath
import subprocess
import sys
import re

CI_WORKFLOW = ".github/workflows/ci.yml"


def light(path):
    return (path.lower().endswith(".md") or path.startswith("docs/") or path == ".coderabbit.yaml"
            or (posixpath.dirname(path) == posixpath.dirname(CI_WORKFLOW) and path != CI_WORKFLOW))


def classify(raw):
    try:
        paths = raw.decode("utf-8").split("\0")
    except UnicodeDecodeError:
        return False, "FULL: malformed UTF-8 diff"
    if not raw or paths[-1] or any(not p for p in paths[:-1]):
        return False, "FULL: empty or malformed NUL diff"
    for path in paths[:-1]:
        if path.startswith("/") or path.startswith("db/"):
            return False, "FULL: path read by the gates"
        if not light(path):
            return False, "FULL: path outside documentation, other workflows and the review bot's configuration"
    return True, "FAST: the PR diff contains only documentation, other workflows and the review bot's configuration"


def main(args):
    if len(args) != 2 or args[0] != "pull_request" or not re.fullmatch(r"[0-9a-fA-F]{40}", args[1]):
        return False, "FULL: non-PR event or invalid base SHA"
    try:
        raw = subprocess.check_output(
            ["git", "diff", "--name-only", "-z", "--no-renames", args[1] + "...HEAD"], stderr=subprocess.DEVNULL)
    except (OSError, subprocess.CalledProcessError):
        return False, "FULL: diff unavailable"
    return classify(raw)


if __name__ == "__main__":
    fast, reason = main(sys.argv[1:])
    print(f"heavy={str(not fast).lower()}")
    print(f"gate_selftests={str(not fast).lower()}")
    print(reason, file=sys.stderr)
