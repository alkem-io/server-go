# AGENTS.md — Alkemio Server (Go)

This is the operating manual for AI coding agents working in this repository. Codex and other tools read it
directly; Claude Code imports it from `CLAUDE.md`. Put shared guidance here, not in a tool-specific file.

It is a short entry point. The details live in the documents it links:

- [docs/architecture.md](docs/architecture.md): processes, data stores, request flow, code layout, generators.
- [docs/development.md](docs/development.md): toolchain, local stacks, Makefile targets, gates, CI, conventions.
- [docs/authorization.md](docs/authorization.md) and [docs/data-model.md](docs/data-model.md): the two
  subjects to read before changing rules or the schema.
- [GOVERNANCE.md](GOVERNANCE.md): the checks CI runs and how a pull request is reviewed and merged.
- [docs/README.md](docs/README.md): the index of the subject pages.

This repository is the only home of the project's rules and documentation. When a document and the code
disagree, the code is right. A pull request that changes behaviour updates, in the same pull request, every
document that describes that behaviour: this file, `GOVERNANCE.md`, the page under `docs/` that owns the
subject and the skills under `.agents/skills/`.

## What this repository is

The Alkemio collaboration platform backend, written in Go. One module (`github.com/alkem-io/server-go`)
ships five binaries: Core (`cmd/core`: GraphQL, sessions, OIDC, Matrix client-server routes, MCP, outbox
relay), File (`cmd/file`), Collaboration (`cmd/collaboration/cmd/server`), the migrator (`cmd/tools/migrate`)
and `cmd/kratos-capture`. The one-off legacy importer was removed after the production migration (2026-12-14);
see git history.

`cmd/collaboration` and the four directories under `cmd/file` listed in `cmd/file/IMPORTED.md` are imported
code with their own layout. Each of the two trees has an `AGENTS.md`; read it before working there.

**Stack**: Go (version from `go.mod`), chi, gqlgen (GraphQL), pgx/v5 with sqlc (PostgreSQL 18 plus the native
authorization extension in `integration/authz/native/`), numbered SQL migrations run by `cmd/tools/migrate`,
NATS JetStream through a transactional outbox, Redis, Elasticsearch, Zap, testify, golangci-lint v2.

## Commands

```bash
make build                # build active Go packages
make dev-up               # Compose services, migration, then Core on the host; Ctrl-C stops Core only
make run                  # Core alone from source, using alkemio.yml
make generate             # all generators in dependency order
make drift-checks         # fails when generated code is stale
make check-gates          # source gates, no database needed
make schema-check         # applies the migrations to a throwaway PostgreSQL, compares them with db/schema.sql, runs the guard checks
make lint                 # go vet and golangci-lint on changed packages; LINT_FULL=1 for the whole module
make test                 # go test -race; needs DATABASE_URL, NATS_URL and REDIS_ADDR exported
scripts/dev-test.sh ./internal/app/...   # go test for the named packages; starts and wires the services itself
```

`make test` refuses to run without the three variables. It does not fail on a skipped test, and neither does
`go test`: only the coverage run in CI does, so look for skips yourself (`pre-pr-check` says how). To test the
packages you touched, use `scripts/dev-test.sh`: it starts PostgreSQL and NATS from the development stack when
they are not running, gives the run a database and a Redis of its own and passes its arguments to
`go test -race -count=1`. It does not start Elasticsearch or the object store: a package that needs them,
`cmd/core` among them, fails until you start the service and export `ELASTICSEARCH_URL` or `FILE_TEST_MINIO_*`
([Tests](docs/development.md#tests)). Code behind the `vips` build tag (`cmd/file`, `internal/adapter/imaging`)
needs libvips, CGO and `make vips-check`; everything else builds without it.

Before you push, fetch `develop` with its tags (`git fetch origin develop --tags`; the migration gate reads the
release tags) and run what CI runs: `make check-gates drift-checks lint`, `make schema-check` when the schema,
the migrations or the seed rows changed, and the tests of the packages you touched.

## Where a change goes

The code follows a ports-and-adapters layout. Application code declares the interfaces it needs, adapters
implement them, and the `cmd/` packages wire them together.

| To change | Edit | Then run |
|---|---|---|
| The GraphQL API | `internal/adapter/graphql/schema/*.graphql`, resolvers in `resolver/` | `make gqlgen` |
| A paginated type | add its name to `cmd/tools/gen-connections/manifest.txt` | `make gen-connections` |
| A database query | `internal/adapter/postgres/queries/*.sql` (or `page_queries/`) | `make sqlc` |
| The schema or declaration rows | `db/schema.sql`, row files under `db/seed/`, and the next numbered file in `migrations/` | `make generate`, `make schema-check` |
| Business logic | `internal/app/`; per-kind behaviour in `internal/kind/` | |
| Configuration | `internal/config/` and `alkemio.yml` | |

The usual order for a new operation is: SQL query, `make sqlc`, application service, resolver or handler,
tests. A new root query also gets a row in `db/budgets.tsv`; tests assert it with `testkit.AssertBudget`.
The `change-schema` and `add-graphql-operation` skills walk through both.

## Rules the gates enforce

Follow these from the start instead of meeting the gate.

1. **Never edit generated files.** That covers `internal/adapter/postgres/sqlc/`,
   `internal/adapter/graphql/generated/`, `model/models_gen.go`, `*.gen.go` and `connections.gen.graphql`.
   Change the source and run the generator. The drift job regenerates and fails on any difference.
2. **Released migrations are frozen.** A schema or declaration change updates `db/schema.sql` or the row
   files in `db/seed/` and adds the next numbered up migration, `migrations/NNNN_name.up.sql`, one above
   develop's latest version, with no gap. The released-migrations gate refuses a change to any migration up to
   the last version of the newest stable release tag (`vX.Y.Z`), and the removal of an existing up migration.
   A merged migration not yet in a release may be fixed in place; a database already past it then needs a
   fresh start, or the statements that bring it in line and a one-off re-stamp, which by itself records only the
   new fingerprint ([Append-only migrations](docs/development.md#append-only-migrations)).
   The migrator commits each version's SQL, schema fingerprint and version row in one transaction, so a failed
   run leaves the previous version intact; `make migrate-down` and `migrate-down-all` are refused. A new enum
   label and its first use go in two consecutive migrations, because PostgreSQL must commit the label first.
3. **Layer boundaries.** `internal/app/` imports no adapter. `internal/domain/` and `internal/kind/` import
   neither adapters nor `internal/app/`. The generated `sqlc` package is imported only inside
   `internal/adapter/postgres/`.
4. **Identifiers are typed.** A UUID is a `uuid.UUID` in fields, parameters, DTOs, claims and map keys, never
   a string. Decode and reject a malformed value at the edge. Reason: a string id loses the type check at every
   call and lets a malformed value reach SQL. Exceptions need a reason in `scripts/uuid-string-allowlist.txt`.
5. **Authorization is evaluated in PostgreSQL.** Go asks for a verdict and consumes it; it does not compute
   access itself. Only the files in `tools/gates/authz-single-path.tsv` call the evaluator; everything else
   asks the guard. Every action is gated by exactly one privilege on its declared target, so one rule row
   answers "who may do this" and two privileges never have to be kept in step. Rules are rows under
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
   domain change, so an event exists exactly when its change commits.
8. **No new SQL function or trigger.** The number of SQL functions and triggers, and the total function body
   lines, may not grow against the merge base. A feature adds declaration rows, not SQL code. Every `UPDATE` of
   a table with `updated_at` sets it explicitly, in the statement, not by a trigger.
9. **Only `internal/config` reads the environment** (Collaboration and the File sub-services keep their own
   `config` packages under `cmd/`).
10. **No `reflect` or `unsafe`** in handwritten code under `internal/app` and `internal/adapter`; cyclomatic
    complexity stays at or below 15.
11. **Tests prove behaviour through real services.** Integration tests use a real PostgreSQL, NATS and Redis.
    Do not pad coverage, do not skip a suite, and do not weaken an assertion to make a change pass. Coverage of
    handwritten code may not fall below `coverage.baseline`.

## Standing design rules

Reviews enforce these. Each comes with its reason; a change that breaks one needs the maintainer's agreement
first.

- **Lists page, and the database reads only the page.** Every paginated list has its own named maximum of 500 per
  request (one constant per list, never shared). A larger request is served as a full page of 500 with `hasNextPage`
  and a cursor (Matrix lists: the continuation token), never refused; a size below one is invalid. Clamp the size
  before any `int32` conversion or `+1`. A request for 50 reads about 50 rows: put the keyset in the first read and
  decide access for a span of `first+1` candidates, then twice as many, until the page is full (`DirectoryActors` is
  the model); compute a total only when the request selects it. The public cursor is the last row actually served: scan
  progress stays inside the round (`app.CollectPage`, `app.CollectPages` for lists read together and `app.SpanRead` for
  the round of a one-row-per-candidate statement are the one rule), so a rejected, hidden or unserved row never anchors
  a page and a tail of rejected rows ends the list. A list that reads all its candidates to return one page puts the
  shared database on its knees.
- **A limit needs a named harm and a measured number.** Do not add a limit, timeout, deadline, budget, cap or
  allowlist unless it names the concrete harm it prevents under real behaviour and its number comes from a
  measurement (the pod's memory limit, the caller's own timeout, a measured cost or a protocol maximum); prefer the
  caller's own context or deadline over a private one. A limit that stays says which limit fired, its configured
  value and the measured value, and one message never covers several causes. A limit that can stop a flow from
  completing needs the maintainer's consent first. An unmeasured number fails real content later, and fails it for
  users while protecting nothing.
- **No new lock or trigger in the Alkemio database.** No advisory lock, `LOCK TABLE`, `SERIALIZABLE`
  transaction or `SELECT … FOR UPDATE/SHARE` used as a fence, and no new trigger. Locks serialize requests and
  cost throughput on the shared database. When two independent user actions may run in either order, each
  keeps its own check and its own transaction. Ask only whether a race causes an error, lost work or wrong
  data: if it does not, say so in a code comment; if it does, fix it at its cause, without a lock. The
  change-capture triggers that `cmd/kratos-capture` installs in the Kratos database are outside this rule.
- **Product behaviour runs in Go.** Read queries return rows as stored; Go groups, filters, sorts and builds
  the response. Building JSON in a statement is judged per site, by its measured cost on the shared database
  and by where the logic belongs. It stays in SQL when moving it to Go would be slower, add a statement or ship
  more rows; when it edits a stored `jsonb` value, which in Go would need a read-modify-write; and when it builds
  the operand of a filter that a `jsonb` index answers. It moves to Go otherwise
  ([Data model](docs/data-model.md#structural-guards)).
- **A read fetches its keys as a set, once.** A product statement reads the requested keys or range in one
  set read and reuses the result: no per-row lookup, no whole-table read, no repeated scan. With the request
  held fixed, unrelated data must not make it read more rows. Check each changed read with `EXPLAIN`.
- **Every walk up the entity tree stops at the platform.** `entity.parent_id` is NOT NULL; the platform is its
  own parent (`parent_id = id`, checked by `entity_platform_self_parent`) and every other entity has a real,
  different parent. Every upward walk, in SQL or Go, stops where `parent_id = id`, and has a test that runs it
  from the platform and from a deep entity. Reason: a walk without that stop never ends.
- **No authentication between our own services.** Core, File and Collaboration call each other over plain
  HTTP on their internal listeners, and NATS and Redis use their plain protocols: no TLS between services, no
  service keys, shared secrets or service tokens. The internal listeners are not reachable through the public
  gateway, and the cluster is the trust boundary: a caller already inside it has what such a check would guard.
  Calls pass the acting actor explicitly; the platform's own work runs as one system actor.
- **No limit that can stop a flow without the product owner's consent.** A new limit, timeout, cap, quota or
  allowlist that can stop a user's flow from completing needs the maintainer's recorded agreement, a real harm
  it prevents and a measured number. Work that does not depend on it goes ahead.
- **Lines are cost.** Find the root cause first, and try deleting or simplifying before adding. Every added
  mechanism, guard or condition needs one sentence naming the concrete need under actual system behaviour;
  "safety" alone is not one. Aim for about 50 lines per mechanism; no wrapper, helper, interface or option
  with a single caller, and no branch for a state you have not shown to be reachable.
- **Flows are written once over actors.** Users, organizations, virtual contributors and spaces are actor
  kinds. Add a per-kind branch only where the behaviour really differs, and declare the difference as data.
- **Fail closed.** No silent fallback, and no empty success in place of an error.
- **No production data.** Never put production data, secrets or personal data into code, tests, fixtures,
  logs, issues or commits. This repository is public.

GraphQL naming: mutations are imperative (`createSpace`), queries descriptive (`spaceById`), input types end
in `Input` and are unique per mutation, result types end in `Result` or carry the entity name.

## Skills and delivery

Skills for agents live in `.agents/skills/`; Claude Code reads them through the `.claude/skills` link.
`system-map` and `local-test-data` are reference pages. `add-graphql-operation`, `change-schema`,
`pre-pr-check`, `deliver-change` and `review-change` are procedures: follow the one that matches the task.
`deliver-change` covers branching, commits, the pull request, CodeRabbit and merging; `review-change` covers
the one peer review a pull request gets. [GOVERNANCE.md](GOVERNANCE.md) states the same rules for people.
