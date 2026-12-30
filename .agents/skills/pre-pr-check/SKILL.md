---
name: pre-pr-check
description: Run the checks CI runs on the Alkemio Go server before pushing or opening a pull request, in the order that fails fastest, and read their failures. Use when a change is finished, before a commit meant for review, or when a CI job failed and has to be reproduced locally.
---

# Check a change before the pull request

CI runs `gates`, `schema` and `drift` beside `lint`, `test` and `vips`. Run them locally in this order, so the cheap
refusals come first.

## The run

```sh
make check-gates drift-checks          # source gates, then generated code is current
make schema-check                      # when db/schema.sql, db/seed/ or migrations/ changed; Docker, or LEDGER_DB
make lint                              # go vet and golangci-lint on packages changed since origin/develop
scripts/dev-test.sh <packages touched> # for example ./internal/app/... ./internal/adapter/graphql/...
```

`make schema-check` starts a throwaway PostgreSQL in Docker; without Docker, point `LEDGER_DB` at a disposable
PostgreSQL 18 database with the native extension; the check applies the migrations to it.

Add `make vips-check` when the change touches `cmd/file` or `internal/adapter/imaging`; it needs
libvips and CGO. It builds, vets and lints the tagged code, then tests the imaging adapter, the trust gateway
(without its `e2e` package) and a named list of `cmd/file` tests against a freshly built File binary; the
`vips-check` recipe in the `Makefile` has the list. Add `make check-gate-selftests` when the change touches
`tools/gates/`.

`make lint` and the gates compare with `origin/develop`, and the `released-migrations` gate needs the release
tags: run `git fetch origin develop --tags` first. CI lints the whole module (`LINT_FULL=1`), so a
finding in a package you did not touch appears only there.

A pull request that changes only Markdown, files under `docs/`, workflows other than `ci.yml` or `.coderabbit.yaml`,
and nothing under `db/`, skips the heavy steps of the CI jobs (`tools/gates/docs_only.py`); the jobs still report.

## Reading a failure

| Check | It failed because | Do |
|---|---|---|
| `drift-checks` | A generated file differs from its generator's output. | `make generate`, commit the result. Never edit the output. |
| `check-types` | A table, GraphQL object type or domain package was added. | A table needs its section in `db/proofs.md`. Accept an intended count with `go run ./cmd/tools/check-types -update` and name it in the pull request. |
| `check-uuid-types` | An identifier is typed as a string. | Use `uuid.UUID`. |
| `check-read-bindings` | Handwritten code reaches the database outside the adapter's bound query API. | Go through the PostgreSQL adapter. |
| `check-entity-inserts` | SQL or a Go string inserts into a core entity or authorization table. | Call the database factory function. |
| `check-sql-actors` | An evaluator function is called with a caller-supplied identity. | Use the acting actor of the transaction. |
| `check-timestamps` | An `UPDATE` leaves `updated_at` unset. | Set it in the query. |
| `check-search-facts` | A write of an indexed column has no row in `tools/gates/search-facts.tsv`. | Add the fact and the test that proves it. |
| `check-file-references` | A write of a column that can hold a file reference skips file admission, or code outside `internal/fileref` parses file locators. | Admit the files through the existing path, or add a reasoned row to `tools/gates/file-reference-exempt.tsv`. |
| `released-migrations` | A migration in a stable release changed, an up migration was removed, or a new one has the wrong name or number. | Leave released files alone (an unreleased one may be fixed in place, see `change-schema`); name the new file `NNNN_name.up.sql`, one above develop's latest version. |
| `sql-objects` | SQL functions, triggers or function body lines grew against the merge base. | Change an existing object instead. |
| `schema-check` | A seeded table differs from its row file, or a guard assertion failed. | Fix the source and run `make generate`. |

## What does not count as passing

- A skipped test. `go test` and `make test` report a skip as a pass, and without `-v` they do not print it;
  only the coverage run in CI (`scripts/coverage.sh`) fails on one. Run `scripts/dev-test.sh -v <packages>`
  and search the output for `--- SKIP`. `make test` prints package results only; its test events are in
  `.cache/default-test.json`. Give a test the service it asks for instead of accepting the skip.
- A weakened assertion, an allowlist entry or a raised baseline added only to get past a gate. If the gate is
  wrong for this change, say so in the pull request and let a maintainer decide.
- "Tests pass" when only some ran. Report which packages you ran and which checks you did not.
