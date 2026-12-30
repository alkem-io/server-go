# Contribution rules

This file lists what a change to this repository must meet and how it is reviewed and merged. The checks are
run by the Makefile, the scripts under `tools/gates/` and `scripts/`, and the CI workflow in
`.github/workflows/ci.yml`; [docs/development.md](docs/development.md) describes each one in detail. The
design rules that reviews enforce, each with its reason, are in [AGENTS.md](AGENTS.md).

## Pull requests

- **One branch, one pull request to `develop`.** Branch from current `develop`. Related issues worked on
  together go in one pull request; its body names each with its own `Closes #N` line, follows
  `.github/pull_request_template.md` and says how the change was checked.
- **Docs in the same pull request.** A change in behaviour updates every document that describes it, in the
  same pull request: `AGENTS.md`, this file, the page under `docs/` that owns the subject and the skills under
  `.agents/skills/`. A gap the review finds in the pull request's own scope is fixed in that pull request,
  not filed for later.
- **Signed commits.** `develop` accepts signed commits only.
- **Never rewrite a pushed head.** No force-push and no rebase of pushed commits: a fix is a new commit, and
  bringing `develop` in is a merge commit. Each push should compile, pass the gates and the tests of the
  packages it touches.
- **CodeRabbit.** Request a CodeRabbit review once per head, not per commit. Answer every thread, with a fix
  commit or with the reason the code stays; leave resolving it to whoever opened it. `develop` merges only
  with every review thread resolved.
- **One peer review.** A pull request gets one review by someone other than its author, on the head the
  author declares complete. The reviewer gives a pass or a list of findings with `file:line`. Fixes for the
  findings go in one push. A later merge of `develop`, a renumbered migration, a test-only commit or a small
  fix does not need a second review.
- **Ready to merge** means: CodeRabbit has reviewed the current head, no thread is open, CI is green, the
  branch is up to date with `develop` (the `schema` check requires it), and the peer review passed.
  Pull requests merge with a merge commit.

`develop` also refuses direct pushes, force-pushes and branch deletion. Its required checks are `schema` and
the contributor licence agreement (`license/cla`).

A pull request that changes the authorization rules under `db/seed/rules/` or the native extension under
`integration/authz/native/` also needs the maintainer's approval of its head commit: the `authz-approval`
workflow fails until then. Propose such a change as an issue first; see rule 5 in [AGENTS.md](AGENTS.md).

## CI

CI runs on every pull request, on pushes to `develop` and `main`, and nightly on `develop`. It runs these jobs:

| Job | Runs |
|---|---|
| `gate-selftests` | `make check-gate-selftests`: the unit tests of the gate scripts |
| `gates` | `make check-gates`: the source gates |
| `drift` | `make drift-checks`: generated code is current |
| `schema` | The released-migrations gate, then `scripts/schema-check.sh`: the migrations apply, match `db/schema.sql` and `db/seed/`, and the guard checks pass |
| `lint` | Full build, `go vet` and golangci-lint over the whole module |
| `test` | The test suite with the race detector and live services, in five shards (`core-1`, `core-2`, `postgres`, `graphql`, `rest`) |
| `coverage` | The coverage ratchet against `coverage.baseline`, over the shards' profiles |
| `vips` | `make vips-check`: the libvips-tagged code |
| `govulncheck` | Vulnerability scan of the builds |
| `build-image` | Builds the images when `Dockerfile`, `.dockerignore`, `go.mod` or `go.sum` changed |
| `postgres-image` | On `develop` only: publishes the PostgreSQL image with the native extension that CI uses |
| `ci-ok` | One result for the run: it fails when any job above failed or was cancelled |

`lint`, `test` and `vips` start together with `gates`, `schema` and `drift`, not after them. Draft pull
requests skip `lint`, `test`, `coverage`, `vips` and `build-image`. A pull request that changes only files no
job reads (documentation, the other workflows, the CodeRabbit configuration) still reports every job, with the
heavy steps skipped (`tools/gates/docs_only.py`). The `sonarqube` and `trivy` jobs are advisory. A failed
nightly run opens an issue, or comments on the open one.

Run the same checks locally before you push. The released-migrations gate reads the release tags, so fetch
them first:

```sh
git fetch origin develop --tags
make check-gates drift-checks lint
make schema-check        # when the schema, the migrations or the seed rows changed
scripts/dev-test.sh ./path/to/changed/package/...
```

## Generated code

Never edit a generated file by hand. Change the source, run the generator and commit both. `make generate` runs
every generator in dependency order. `make drift-checks` fails when a generated file differs from what its
generator produces. See [Code generators](docs/development.md#code-generators).

## Schema and migrations

- `db/schema.sql` and `db/seed/` describe the resulting schema and declarations. `make gen-migration` refreshes
  their generated seed and bootstrap catalogue.
- A schema or declaration change adds the next numbered up migration, `migrations/NNNN_name.up.sql`, one above
  `develop`'s latest version. The released-migrations gate refuses a change to a migration that a stable
  release (`vX.Y.Z` tag) already contains, the removal of an up migration, and a number that collides with or
  leaves a gap after `develop`'s latest. The migrator commits each version's SQL, schema fingerprint and
  version row together.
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
- **Single authorization path.** Only the files listed in `tools/gates/authz-single-path.tsv` call the
  evaluator, and the list may only shrink or narrow.
- **Timestamps.** Every sqlc `UPDATE` of a table with an `updated_at` column sets it explicitly.
- **Search facts.** Every write of a column held in the search index is paired, in
  `tools/gates/search-facts.tsv`, with the fact the search consumer reads and a test that proves it.
- **File references.** Every saved file-reference carrier in `internal/fileref/carriers.tsv` has a file
  admission path, and locators are parsed by the one shared parser.
- **SQL objects.** The number of SQL functions and triggers, and the total function body lines, do not grow
  compared with the merge base.
- **Released migrations.** As described under [Schema and migrations](#schema-and-migrations).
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
