---
name: deliver-change
description: Build a change to the Alkemio Go server and take it from branch to merge - scope, design rules, commits, docs, the pull request, CodeRabbit, the peer review and the merge. Use when starting work on an issue, when opening or updating a pull request, or when asked whether a pull request is ready to merge.
---

# Deliver a change

The rules behind each step are in `AGENTS.md` (design rules, with their reasons) and `GOVERNANCE.md` (review and
merge). This is the order to apply them in.

## 1. Before the first edit

- Read the issue, its comments and the linked issues: decisions are often made in the comments. Read the page
  under `docs/` that owns the subject.
- Find the root cause, or the existing code the feature extends, with evidence: a failing test, a query plan,
  a log line. Search for an existing implementation before writing one.
- For each mechanism you plan to add, write the one sentence that names the need it serves. If you cannot,
  leave it out. Check the plan against the standing design rules in `AGENTS.md`: no new lock or trigger, no new
  SQL function, set reads, walks that stop at the platform, no flow-stopping limit without the maintainer's
  agreement.
- A change to the authorization rules, the evaluator or the native extension is not yours to make: file the
  request as `AGENTS.md` rule 5 says, and build only what does not depend on it.

## 2. Branch and build

```sh
git fetch origin
git switch -c <topic> origin/develop
```

Related issues worked on together share one branch and one pull request. Follow the procedure skill that
matches the work (`change-schema`, `add-graphql-operation`). Each behaviour gets a test that fails without it,
driven through a public entry point (GraphQL, HTTP or an event consumer) against real services.

Commit signed (`git commit -S`, or `commit.gpgsign` set); `develop` refuses unsigned commits.

## 3. Docs in the same change

Update every document that describes the changed behaviour: the owning page under `docs/`, `AGENTS.md`,
`GOVERNANCE.md` and the skills. State a decision once, in plain words, in the page that owns its subject, and
link to it from the others. Remove what the change makes untrue; do not leave an old sentence beside a new one.

## 4. Check, then push

Run `pre-pr-check`. At minimum:

```sh
git fetch origin develop --tags            # the migration gate reads the release tags
make check-gates drift-checks lint
make schema-check                          # schema, migrations or seed rows changed
scripts/dev-test.sh <packages touched>
```

Push with `git push -u origin <topic>`. From now on the head is shared: never force-push and never rebase
pushed commits. A fix is a new commit; to take in `develop`, merge it (`git merge origin/develop`).

## 5. Open the pull request

One pull request to `develop`, body from `.github/pull_request_template.md`:

- what changed and why, with one `Closes #N` line per issue it resolves;
- the commands you ran, and why a box stays empty;
- what needs the maintainer's eye (authorization, a moved baseline, a new migration, a new limit).

Request a CodeRabbit review once for the head (`@coderabbitai review` in a comment), not after every commit.

## 6. Review

- Answer every CodeRabbit thread: with a fix commit, or with the reason the code stays. Leave resolving the
  thread to whoever opened it. Ask CodeRabbit again only once a new head carries the fixes.
- Tell the peer reviewer when the head is complete. The review is one round on that head (`review-change`);
  put all fixes for its findings in one push.
- A finding inside the pull request's scope is fixed in the pull request, not filed as a follow-up.

## 7. Ready to merge

All of these hold on the current head:

- CodeRabbit has reviewed it and no thread is open;
- CI is green (`ci-ok`), and the branch is up to date with `develop`;
- the peer review passed.

Then merge with a merge commit and delete the branch. A later `develop` merge, a renumbered migration, a
test-only commit or a small fix needs no second review.
