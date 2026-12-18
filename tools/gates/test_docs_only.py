"""docs_only.py keeps the heavy CI steps off for a change to nothing but files no job reads."""
import unittest

import docs_only


def fast(*paths):
    return docs_only.classify(b"".join(path.encode() + b"\0" for path in paths))[0]


class DocsOnly(unittest.TestCase):
    def test_documentation_other_workflows_and_the_bot_configuration_are_light_all_else_runs_everything(self):
        for paths in (("README.md",), ("docs/development.md", "docs/img.png"), (".coderabbit.yaml",),
                      (".github/workflows/build-push-deploy.yml",),
                      (".github/workflows/authz-approval.yml", ".coderabbit.yaml", "GOVERNANCE.md")):
            self.assertTrue(fast(*paths), paths)
        for paths in ((".github/workflows/ci.yml",), (".github/workflows/ci.yml", "docs/development.md"),
                      (".github/workflows/authz-approval.yml", "main.go"), (".github/workflows/sub/other.yml",),
                      (".github/ci/sidecar.sh",), ("db/proofs.md",), ("sub/.coderabbit.yaml",), ("/etc/passwd.md",)):
            self.assertFalse(fast(*paths), paths)
        self.assertFalse(docs_only.classify(b"")[0])


if __name__ == "__main__":
    unittest.main()
