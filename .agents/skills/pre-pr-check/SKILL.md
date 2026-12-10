---
name: pre-pr-check
description: Run the checks CI runs on the Alkemio Go server before pushing or opening a pull request, in the order that fails fastest, and read their failures. Use when a change is finished, before a commit meant for review, or when a CI job failed and has to be reproduced locally.
---

# Check a change before the pull request

CI starts `lint`, `test` and `vips` only after `gates`, `schema` and `drift` pass. Run them locally in the same
order, so the cheap refusals come first.

## The run

```sh
make check-gates drift-checks          # source gates, then generated code is current
make schema-check                      # only when db/schema.sql or db/seed/ changed; needs Docker
make lint                              # go vet and golangci-lint on packages changed since origin/develop
scripts/dev-test.sh <packages touched> # for example ./internal/app/... ./internal/adapter/graphql/...
```

Add `make vips-check` when the change touches `cmd/file`, `internal/adapter/imaging` or the importer; it needs
libvips and CGO. It builds, vets and lints the tagged code, then tests the imaging adapter, the trust gateway
(without its `e2e` package) and a named list of `cmd/file` tests against a freshly built File binary; the
`vips-check` recipe in the `Makefile` has the list. It runs no importer test, and an untagged run leaves the
importer's tagged tests out too, so for an importer change also run
`CGO_ENABLED=1 scripts/dev-test.sh -tags vips ./cmd/importer/cmd`. Add `make check-gate-selftests` when it touches `tools/gates/`.

`make lint` compares with `origin/develop`: fetch first. CI lints the whole module (`LINT_FULL=1`), so a
finding in a package you did not touch appears only there.

A pull request that changes only Markdown or files under `docs/`, and nothing under `db/`, skips the heavy
jobs in CI (`tools/gates/docs_only.py`).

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
