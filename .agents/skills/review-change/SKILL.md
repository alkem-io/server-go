---
name: review-change
description: Give the one peer review an Alkemio Go server pull request gets, on the head its author declares complete - checking the change against the issue, the code, the design rules and the docs, and returning a pass or numbered findings with file:line. Use when asked to review a pull request or a branch of this repository.
---

# Review a change

A pull request gets one peer review, on the head its author declares complete. Review that exact head; name
its commit in the verdict.

## Read first

- The issue and its comments, and every issue the body closes: they say what the change must do.
- The pull request body and the diff against its merge base: `git diff $(git merge-base origin/develop HEAD)`.
- The page under `docs/` that owns the subject, and the design rules in `AGENTS.md`.
- The CI result for the head and CodeRabbit's threads, so you do not repeat what they already said.

## Check

1. **Does it do what the issues ask?** Each behaviour the issues describe is built, and has a test that
   fails without it, through a public entry point against real services. Run the tests of the changed
   packages when the head's CI has not run them (`scripts/dev-test.sh`).
2. **Is it the simplest change that does it?** For each added mechanism, guard or option there is one
   concrete need under actual system behaviour. Prefer a finding that deletes code to one that adds it.
   Do not ask for machinery the issue does not need.
3. **Design rules.** No new lock or trigger in the Alkemio database; no new SQL function; reads fetch their
   keys as a set, once; walks up the entity tree stop at the platform; one privilege per action; typed UUIDs;
   side effects through the outbox; no new limit that can stop a flow without the maintainer's agreement.
   For a race between two user actions, ask only whether it causes an error, lost work or wrong data.
4. **Authorization.** A change under `db/seed/rules/`, to an evaluator function or under
   `integration/authz/native/` needs the maintainer's approved request issue (`AGENTS.md` rule 5). Without one,
   that is a blocking finding.
5. **Migrations.** A schema or declaration change has the next numbered up migration and leaves released ones
   untouched; `db/schema.sql` and `db/seed/` match it.
6. **Docs.** Every document that describes the changed behaviour states the new behaviour, and no sentence the
   change makes untrue is left behind. Search the docs and skills for the subject yourself; do not rely on the
   author's list.
7. **Public material.** No production data, personal data, secrets or internal host names in code, tests,
   fixtures, docs or the pull request.

## Verdict

Reply with `PASS <commit>` or `FAIL <commit>` and numbered findings. Each finding gives `file:line`, what is
wrong, and what would fix it, and says whether it blocks the merge. A finding that changes no answer on real
data and breaks no test is not a blocker, except under checks 4 (authorization) and 7 (public material): every
violation of those two blocks, an unapproved authorization change and any production data, personal data, secret
or internal host name in the change alike. A security weakness at a trust boundary also blocks: handling of
external input, browser-carried tokens, or connections to services outside the cluster (disabled TLS certificate
verification, for example). Plain, unauthenticated traffic between our own services, NATS and Redis inside the
cluster is the design (`AGENTS.md`, no authentication between our own services) and never a finding.

Do not fix the code yourself. Do not ask for a second round on a later `develop` merge, a renumbered
migration, a test-only commit or a small fix; a new review is due only when the author changes the substance
of the change.
