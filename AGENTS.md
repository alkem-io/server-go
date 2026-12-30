# AGENTS.md — Alkemio Server (Go)

This is the operating manual for AI coding agents working in this repository. Codex and other tools read it
directly; Claude Code imports it from `CLAUDE.md`. Put shared guidance here, not in a tool-specific file.

It is a short entry point. The details live in the documents it links:

- [docs/architecture.md](docs/architecture.md): processes, data stores, request flow, code layout, generators.
- [docs/development.md](docs/development.md): toolchain, local stacks, Makefile targets, gates, CI, conventions.
- [docs/authorization.md](docs/authorization.md) and [docs/data-model.md](docs/data-model.md): the two
  subjects to read before changing rules or the schema.
- [GOVERNANCE.md](GOVERNANCE.md): the rules CI enforces on every pull request.

When this file and the code disagree, the code is right: fix this file in the same change.

## What this repository is

The Alkemio collaboration platform backend, written in Go. One module (`github.com/alkem-io/server-go`)
ships five binaries: Core (`cmd/core`: GraphQL, sessions, Matrix client-server routes, MCP, outbox),
File (`cmd/file`), Collaboration (`cmd/collaboration/cmd/server`), the migrator (`cmd/tools/migrate`) and
`cmd/kratos-capture`.

`cmd/collaboration` and the four directories under `cmd/file` are imported code with their own layout. Each
of the two trees has an `AGENTS.md`; read it before working there.

**Stack**: Go (version from `go.mod`), chi, gqlgen (GraphQL), pgx/v5 with sqlc (PostgreSQL 18 plus the native
authorization extension in `integration/authz/native/`), golang-migrate (embedded), NATS JetStream through a
transactional outbox, Redis, Zap, testify, golangci-lint v2.

## Commands

```bash
make build                # build active Go packages
make dev-up               # Compose services, migration, then Core on the host; Ctrl-C stops Core only
make run                  # Core alone from source, using alkemio.yml
make generate             # all generators in dependency order
make drift-checks         # fails when generated code is stale
make check-gates          # source gates, no database needed
make schema-check         # loads db/schema.sql into a throwaway PostgreSQL and runs the guard checks
make lint                 # go vet and golangci-lint on changed packages; LINT_FULL=1 for the whole module
make test                 # go test -race; needs DATABASE_URL, NATS_URL and REDIS_ADDR exported
scripts/dev-test.sh ./internal/app/...   # go test for the named packages; starts and wires the services itself
```

`make test` refuses to run without the three variables. It does not fail on a skipped test, and neither does
`go test`: only the coverage run in CI does, so look for skips yourself (`pre-pr-check` says how). To test the
packages you touched, use `scripts/dev-test.sh`: it starts PostgreSQL and NATS from the development stack when
they are not running, gives the run a database and a Redis of its own and passes its arguments to
`go test -race -count=1`. It does not start Elasticsearch: a package that needs it, `cmd/core` among them,
fails until you start that service and export `ELASTICSEARCH_URL` ([Tests](docs/development.md#tests)). Code behind the `vips` build tag (`cmd/file`,
`internal/adapter/imaging`) needs libvips, CGO and `make vips-check`; everything else builds without it.

Before you call a change done, run what CI runs: `make check-gates drift-checks lint`, `make schema-check`
when the schema or seed rows changed, and the tests of the packages you touched.

## Where a change goes

The code follows a ports-and-adapters layout. Application code declares the interfaces it needs, adapters
implement them, and the `cmd/` packages wire them together.

| To change | Edit | Then run |
|---|---|---|
| The GraphQL API | `internal/adapter/graphql/schema/*.graphql`, resolvers in `resolver/` | `make gqlgen` |
| A paginated type | add its name to `cmd/tools/gen-connections/manifest.txt` | `make gen-connections` |
| A database query | `internal/adapter/postgres/queries/*.sql` (or `page_queries/`) | `make sqlc` |
| The schema or declaration rows | `db/schema.sql`, row files under `db/seed/` | `make generate`, then recreate the dev database |
| Business logic | `internal/app/`; per-kind behaviour in `internal/kind/` | |
| Configuration | `internal/config/` and `alkemio.yml` | |

The usual order for a new operation is: SQL query, `make sqlc`, application service, resolver or handler,
tests. A new root query also gets a row in `db/budgets.tsv`; tests assert it with `testkit.AssertBudget`.

## Rules

Most of these are enforced by a gate or the linter. Follow them from the start instead of meeting the gate.

1. **Never edit generated files.** That covers `internal/adapter/postgres/sqlc/`,
   `internal/adapter/graphql/generated/`, `model/models_gen.go`, `*.gen.go` and `connections.gen.graphql`.
   Change the source and run the generator.
2. **Append-only migrations.** Update `db/schema.sql` or the row files in `db/seed/` and add a numbered
   up migration for each schema or declaration change. Released files are immutable. Each version commits its
   SQL, fingerprint and version row in one transaction. `make migrate-down` and `migrate-down-all` are refused.
3. **Layer boundaries.** `internal/app/` imports no adapter. `internal/domain/` and `internal/kind/` import
   neither adapters nor `internal/app/`. The generated `sqlc` package is imported only inside
   `internal/adapter/postgres/`.
4. **Identifiers are typed.** A UUID is a `uuid.UUID` in fields, parameters, DTOs and claims, never a string.
   Decode and reject a malformed value at the edge.
5. **Authorization is evaluated in PostgreSQL.** Go asks for a verdict and consumes it; it does not compute
   access itself. Every action is gated by one privilege on a declared target. Rules are rows under
   `db/seed/rules/`, not code. Read [docs/authorization.md](docs/authorization.md) to understand them.
   **Do not edit the rule rows, the evaluator functions or `integration/authz/native/`**, whoever asks and
   however small the change. When a task seems to need such a change, stop and file it for the maintainer:
   `gh issue create --repo alkem-io/server-go --assignee antst`, titled `Authorization change request: …`,
   with three sections: what prompted it (the task, what you observed, paths and output), the proposed change
   (the exact rows or code, as a diff) and why (why the current rules do not cover the case, and what you
   ruled out first). Report the issue's URL and carry on only with work that does not depend on it. The
   `authz-approval` workflow backs this up for the two directories only: it fails a pull request that changes
   a file under them until `antst` has approved its head commit, and passes one `antst` opened. It does not
   see a change to an evaluator function in `db/schema.sql`; this rule covers those all the same.
6. **Entity rows come from the database factory functions.** No query or Go string inserts directly into the
   core entity and authorization tables.
7. **Side effects go through the outbox.** A write commits its `outbox` row in the same transaction as the
   domain change.
8. **Flows are written once over actors.** Users, organizations, virtual contributors and spaces are actor
   kinds. Add a per-kind branch only where the behaviour really differs, and declare the difference as data.
9. **Only `internal/config` reads the environment** (Collaboration and the File sub-services keep their own
   `config` packages under `cmd/`).
10. **SQL objects do not grow.** The number of SQL functions and triggers may not increase against the merge
    base, and every `UPDATE` of a table with `updated_at` sets it explicitly.
11. **No `reflect` or `unsafe`** in handwritten code under `internal/app` and `internal/adapter`; cyclomatic
    complexity stays at or below 15.
12. **Tests prove behaviour through real services.** Integration tests use a real PostgreSQL, NATS and Redis.
    Do not pad coverage, do not skip a suite, and do not weaken an assertion to make a change pass.
13. **Lists page, and the database reads only the page.** Every paginated list has its own named maximum of 500 per
    request (one constant per list, never shared). A larger request is served as a full page of 500 with
    `hasNextPage` and a cursor (Matrix lists: the continuation token), never refused; a size below one is invalid.
    Clamp the size before any `int32` conversion or `+1`. A request for 50 reads about 50 rows: put the keyset in the
    first read and decide access for a span of `first+1` candidates, then twice as many, until the page is full
    (`DirectoryActors` is the model); compute a total only when the request selects it.
14. **A limit needs a named harm and a measured number.** Do not add a limit, timeout, deadline, budget, cap or
    allowlist unless it names the concrete harm it prevents under real behaviour and its number comes from a
    measurement (the pod's memory limit, the caller's own timeout, a measured cost or a protocol maximum); prefer
    the caller's own context or deadline over a private one. A limit that stays says which limit fired, its
    configured value and the measured value, and one message never covers several causes. A limit that can stop
    a flow from completing needs the maintainer's consent first.

GraphQL naming: mutations are imperative (`createSpace`), queries descriptive (`spaceById`), input types end
in `Input` and are unique per mutation, result types end in `Result` or carry the entity name.

## Working practice

- Find the root cause with evidence before changing code. Do not add a guard for a state you have not shown
  to be reachable.
- Before adding logic, search for the existing implementation and keep one definition.
- Prefer the smallest change. No wrapper, helper, interface or option with a single caller.
- Fail closed: no silent fallback, and no empty success in place of an error.
- Never put production data, secrets or personal data into code, tests, fixtures or commits.
- Skills for agents live in `.agents/skills/`; Claude Code reads them through the `.claude/skills` link.
  `system-map` and `local-test-data` are reference pages. `add-graphql-operation`, `change-schema` and
  `pre-pr-check` are procedures: follow the one that matches the task.
