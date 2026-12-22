# Contribution rules

This file lists the rules a change to this repository must meet. Each rule is enforced by the Makefile, the
scripts under `tools/gates/` and `scripts/`, or the CI workflow in `.github/workflows/ci.yml`.
[docs/development.md](docs/development.md) describes each check in detail.

## Pull requests

CI runs on every pull request and on pushes to `develop` and `main`. It runs these jobs:

| Job | Runs |
|---|---|
| `gate-selftests` | `make check-gate-selftests`: the unit tests of the gate scripts |
| `gates` | `make check-gates`: the source gates |
| `drift` | `make drift-checks`: generated code is current |
| `schema` | `scripts/schema-check.sh`: the schema loads and the guard checks pass |
| `lint` | Full build, `go vet` and golangci-lint over the whole module |
| `test` | The test suite with the race detector, in parallel shards with live services. A pull request into `develop` runs the test packages its change can affect (`tools/gates/select_tests.py`); every test runs on each push to `develop` and nightly |
| `coverage` | The coverage ratchet against `coverage.baseline`, on a run of every test. A pull request whose run was narrowed reports the coverage of the packages it changes, as a run of every test measures them, and is not held to the baseline: the push to `develop` and the nightly run apply it. Until then such a pull request can lower total coverage unseen, through its changed packages, through a removed or changed test that covered a package it only depends on, or through a changed package whose tests now reach less of a package it did not change. A drop below the baseline that a narrowed pull request let through turns `develop` red, and every later run of every test fails on it until it is fixed |
| `vips` | `make vips-check`: the libvips-tagged code |
| `govulncheck` | Vulnerability scan of the builds |
| `ci-ok` | One result for the run: it fails when any job failed or was cancelled |

`lint`, `test` and `vips` start together with `gates`, `schema` and `drift`, not after them. `ci-ok` is green only
when every job passes; once it is a required check, a pull request with a red job cannot merge. Draft pull requests
skip `lint`, `test` and `vips`.
The `sonarqube` and `trivy` jobs are advisory. A pull request that changes `Dockerfile`, `.dockerignore`,
`go.mod` or `go.sum` also builds the images.

A pull request that changes the authorization rules under `db/seed/rules/` or the native extension under
`integration/authz/native/` also needs the maintainer's approval of its head commit: the `authz-approval`
workflow fails until then. Propose such a change as an issue first; see rule 5 in [AGENTS.md](AGENTS.md).

Run the same checks locally before you push:

```sh
make check-gates drift-checks lint
make schema-check
make test
```

## Generated code

Never edit a generated file by hand. Change the source, run the generator and commit both. `make generate` runs
every generator in dependency order. `make drift-checks` fails when a generated file differs from what its
generator produces.

See [Code generators](docs/development.md#code-generators).

## Schema and migrations

- `db/schema.sql` and `db/seed/` describe the resulting schema and declarations. `make gen-migration` refreshes
  their generated seed and bootstrap catalogue.
- Add numbered up migrations for schema and declaration changes. The released-migrations gate protects
  released files. The runner commits each version's SQL, fingerprint and version row together.
- `make schema-check` applies the migration chain to disposable PostgreSQL, compares the result with
  `db/schema.sql` and `db/seed/`, and runs `db/guard-checks.sql`.

See [Database lifecycle](docs/development.md#database-lifecycle).

## Source gates

`make check-gates` runs these checks. None needs a database.

- **Type counts.** The numbers of tables, GraphQL object types and Go domain packages are compared with
  `db/type-counts.json`. A new table needs a section in `db/proofs.md`.
- **UUID types.** Identifier fields and parameters in handwritten code are typed UUIDs, not strings. Exceptions
  are listed with a reason in `scripts/uuid-string-allowlist.txt`.
- **Read bindings.** Handwritten code reaches the database only through the bound query API of the PostgreSQL
  adapter. Request handlers derive their context from the request.
- **Entity inserts.** No SQL query or Go string literal inserts directly into the core entity and authorization
  tables. Such rows are created through the database factory functions.
- **SQL actors.** Calls of the authorization evaluator functions do not pass a caller-supplied identity, outside
  the probes listed in `scripts/sql-actor-probes.json`.
- **Timestamps.** Every sqlc `UPDATE` of a table with an `updated_at` column sets it explicitly.
- **Search facts.** Every write of a column held in the search index is paired, in
  `tools/gates/search-facts.tsv`, with the fact the search consumer reads and a test that proves it.
- **SQL objects.** The number of SQL functions and triggers, and the total function body lines, do not grow
  compared with the merge base.
- **Kernel loops.** Every loop in `integration/authz/native/kernel.c` uses one of the pinned loop macros.
- **SQL plan baseline.** The list of query-plan exceptions does not gain or widen entries compared with the
  merge base. The tree currently has no such list, so no exception can be added.

See [Source gates](docs/development.md#source-gates).

## Lint

`.golangci.yml` is the lint configuration. Among other things it:

- denies `reflect` and `unsafe` in handwritten code under `internal/app/` and `internal/adapter/`;
- limits cyclomatic complexity to 15;
- checks `gofmt` and `goimports` formatting, with `github.com/alkem-io/server-go` as the local import prefix;
- uses no exclusion presets and reports every issue;
- does not require package comments or doc comments on exported names.

`make lint` lints the packages changed since the merge base with `LINT_BASE`. Set `LINT_FULL=1` to lint the
whole module, as CI does.

## Tests and coverage

- `make test` requires `DATABASE_URL`, `NATS_URL` and `REDIS_ADDR` and refuses to run without them. A skipped
  suite is not a pass.
- `make check-coverage` fails when the coverage of handwritten code falls below the number in
  `coverage.baseline`.

See [Quality gates](docs/development.md#quality-gates).

## Licence

The repository is licensed under the EUPL v. 1.2 ([LICENSE](LICENSE)).
