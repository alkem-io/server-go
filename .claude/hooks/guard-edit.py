"""Claude Code PreToolUse hook for Edit and Write (wired in .claude/settings.json).

Refuses a hand edit of generator output (AGENTS.md rule 1), and refuses every edit of the authorization rules and the
native extension (rule 5), telling the agent to file the change as an issue for the maintainer instead. Reads the tool
call as JSON on stdin. Exit 2 refuses and shows stderr to the agent. Anything it cannot read is allowed: the drift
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
AUTHORIZATION = ("db/seed/rules/", "integration/authz/native/")
REQUEST = """{path} is part of the authorization rules or the native extension. Nobody edits these in passing, and you
may not edit it either, by this tool or any other (AGENTS.md rule 5). Do not retry and do not work around it.

File the change as an issue for the maintainer now, before you continue:

  gh issue create --repo alkem-io/server-go --assignee antst \\
    --title "Authorization change request: <what should change>" --body-file <file>

Write the body with these three headings:
  ## What prompted this    the task you were on and what you observed, with file paths and the failing output
  ## Proposed change       the exact rows or code you wanted to change in {path}, as a diff
  ## Why                   why the current rules do not cover the case, and what you ruled out first

The repository is public: no secrets, personal data or production data in the issue. Then tell the person the
issue's URL, and carry on only with work that does not depend on the change."""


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
    if under(path, AUTHORIZATION):
        print(REQUEST.format(path=path), file=sys.stderr)
        return 2
    return 0


if __name__ == "__main__":
    sys.exit(main())
