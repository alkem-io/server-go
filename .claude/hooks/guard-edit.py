"""Claude Code PreToolUse hook for Edit and Write (wired in .claude/settings.json).

Refuses a hand edit of generator output (AGENTS.md rule 1) and asks the person before an edit of the authorization
rules or the native extension (rule 5). Reads the tool call as JSON on stdin. Exit 2 refuses and shows stderr to the
agent; a JSON "ask" decision on stdout puts the edit to the person. Anything it cannot read is allowed: the drift
check and the gates still judge the result.
"""
import json
import os
import sys

ROOT = os.path.dirname(os.path.dirname(os.path.dirname(os.path.abspath(__file__))))

# Outputs named by rule 1. Existing generated files are also recognised by their DO NOT EDIT line, so this list only
# has to cover a file that does not exist yet.
GENERATED = (
    "internal/adapter/postgres/sqlc/",
    "internal/adapter/graphql/generated/",
    "internal/adapter/graphql/model/models_gen.go",
    "internal/adapter/graphql/schema/connections.gen.graphql",
    "migrations/0001_initial.up.sql",
    "migrations/0001_initial.down.sql",
)
REVIEWED = ("db/seed/rules/", "integration/authz/native/")


def under(path, prefixes):
    return any(path == p or (p.endswith("/") and path.startswith(p)) for p in prefixes)


def marked_generated(absolute):
    try:
        with open(absolute, encoding="utf-8", errors="replace") as handle:
            return any("DO NOT EDIT" in handle.readline() for _ in range(5))
    except OSError:
        return False


def main():
    try:
        target = json.load(sys.stdin)["tool_input"]["file_path"]
    except (ValueError, KeyError, TypeError):
        return 0
    absolute = os.path.abspath(os.path.join(ROOT, target))
    path = os.path.relpath(absolute, ROOT).replace(os.sep, "/")
    if path.startswith("../"):
        return 0
    if under(path, GENERATED) or marked_generated(absolute):
        print(f"{path} is generator output and is never edited by hand. Edit its source and run the generator: "
              "see 'Where a change goes' in AGENTS.md; `make generate` runs all of them in order.", file=sys.stderr)
        return 2
    if under(path, REVIEWED):
        json.dump({"hookSpecificOutput": {
            "hookEventName": "PreToolUse",
            "permissionDecision": "ask",
            "permissionDecisionReason": f"{path} is part of the authorization rules or the native extension. "
                                        "A change here needs explicit maintainer review (AGENTS.md rule 5).",
        }}, sys.stdout)
    return 0


if __name__ == "__main__":
    sys.exit(main())
