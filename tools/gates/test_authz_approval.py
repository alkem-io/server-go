"""Runs the authz-approval workflow's own decision script against a stubbed gh, so a change to the paths it guards or to
how it reads the maintainer's verdict is tested as the workflow will run it."""

import json
import os
from pathlib import Path
import re
import shutil
import stat
import subprocess
import sys
import tempfile
import textwrap
import unittest

ROOT = Path(__file__).resolve().parents[2]
WORKFLOW = ROOT / ".github" / "workflows" / "authz-approval.yml"
MAINTAINER = "antst"
HEAD = "b" * 40
OLDER = "a" * 40

# Answers the gh calls the script makes from a fixture, applying the --jq filter each call uses. The reviews filter is
# read from the script, so the stub keeps only the reviews the script itself selects.
GH_STUB = r'''
import json, os, re, sys
fixture = json.load(open(os.environ["GH_FIXTURE"]))
args = sys.argv[1:]
jq = args[args.index("--jq") + 1]
path = next(a for a in args if a.startswith("repos/"))
if path.endswith("/files"):
    for name, previous in fixture["files"]:
        print(f"{name}\t{previous}")
elif path.endswith("/reviews"):
    user, commit = re.search(r'\.user\.login == "([^"]*)" and \.commit_id == "([^"]*)"', jq).groups()
    for review in fixture["reviews"]:
        if review["user"] == user and review["commit_id"] == commit and review["state"] != "COMMENTED":
            print(review["state"])
elif jq == ".changed_files":
    print(len(fixture["files"]))
elif jq == ".user.login":
    print(fixture["author"])
elif jq == ".head.sha":
    print(fixture["head"])
else:
    sys.exit(f"unexpected gh call: {args}")
'''


def decision_script():
    lines = WORKFLOW.read_text().splitlines()
    start = next(i for i, line in enumerate(lines) if "- name: Require the maintainer's approval" in line)
    run = next(i for i in range(start, len(lines)) if lines[i].strip() == "run: |")
    indent = len(lines[run]) - len(lines[run].lstrip()) + 2
    body = []
    for line in lines[run + 1:]:
        if line.strip() and len(line) - len(line.lstrip()) < indent:
            break
        body.append(line)
    return textwrap.dedent("\n".join(body))


class AuthzApprovalTest(unittest.TestCase):
    def setUp(self):
        self.tmp = Path(tempfile.mkdtemp())
        self.addCleanup(shutil.rmtree, self.tmp)
        gh = self.tmp / "gh"
        gh.write_text(f"#!{sys.executable}\n{GH_STUB}")
        gh.chmod(gh.stat().st_mode | stat.S_IXUSR)
        self.script = self.tmp / "decide.sh"
        self.script.write_text(decision_script())

    def decide(self, files, reviews=(), author="someone"):
        fixture = self.tmp / "fixture.json"
        fixture.write_text(json.dumps({"files": [[f, ""] for f in files], "reviews": list(reviews), "author": author,
                                       "head": HEAD}))
        env = dict(os.environ, PATH=f"{self.tmp}{os.pathsep}{os.environ['PATH']}", GH_FIXTURE=str(fixture),
                   REPO="alkem-io/server-go", PR="1", MAINTAINER=MAINTAINER)
        result = subprocess.run(["bash", str(self.script)], env=env, capture_output=True, text=True)
        return result.returncode, result.stdout

    def review(self, commit, state="APPROVED", user=MAINTAINER):
        return {"user": user, "commit_id": commit, "state": state}

    def test_fact_default_change_needs_the_maintainers_approval_of_the_head(self):
        facts = ["db/seed/attributes/fact_type.tsv", "db/schema.sql"]
        code, out = self.decide(facts)
        self.assertEqual(code, 1, out)
        self.assertIn("db/seed/attributes/fact_type.tsv", out)
        self.assertEqual(self.decide(facts, [self.review(OLDER)])[0], 1)
        self.assertEqual(self.decide(facts, [self.review(HEAD, user="someone-else")])[0], 1)
        self.assertEqual(self.decide(facts, [self.review(HEAD), self.review(HEAD, "CHANGES_REQUESTED")])[0], 1)
        self.assertEqual(self.decide(facts, [self.review(HEAD), self.review(HEAD, "COMMENTED")])[0], 0)
        self.assertEqual(self.decide(facts, author=MAINTAINER)[0], 0)

    def test_rules_and_native_paths_stay_guarded(self):
        for path in ("db/seed/rules/implication.tsv", "integration/authz/native/kernel.c"):
            self.assertEqual(self.decide([path])[0], 1, path)
            self.assertEqual(self.decide([path], [self.review(HEAD)])[0], 0, path)

    def test_other_seed_files_need_no_approval(self):
        code, out = self.decide(["db/seed/attributes/choice.tsv", "db/seed/attributes/fact_type.tsv.bak",
                                 "internal/app/document_create.go"])
        self.assertEqual(code, 0, out)
        self.assertIn("No authorization path changed.", out)


if __name__ == "__main__":
    unittest.main()
