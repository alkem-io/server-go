---
name: system-map
description: Map of the Alkemio Go server as built - binaries, listeners, calls between processes, data stores, code layers, generators, gates and CI. Use to find where something lives or which command regenerates or checks it, before reading or changing code.
---

# System map

Facts about the code, not rules. The full description is `docs/architecture.md` and `docs/development.md`;
this page is the short index. When the code and this map disagree, the code wins: fix the map.

## Binaries (root `Dockerfile`, one image each)

| Image target | Binary | Built from | Notes |
|---|---|---|---|
| default | `/bin/alkemio-server` | `cmd/core` | Core: GraphQL, sessions and OIDC, Matrix client-server routes, MCP, outbox relay and consumers, startup seed |
| `file` | `/bin/alkemio-file` | `cmd/file` | port 4003; CGO and libvips (`vips` tag); WOPI and the signing trust gateway inside |
| `collaboration` | `/bin/alkemio-collaboration` | `cmd/collaboration/cmd/server` | port 4006; Yjs co-editing of whiteboards and memos |
| `migration` | `/bin/alkemio-migrate` | `cmd/tools/migrate` | the only path that applies migrations; Core only checks them |
| `kratos-capture` | `/bin/kratos-capture` | `cmd/kratos-capture` | installs and verifies the identity-change capture in the Kratos database |

The other `cmd/tools/*` mains are build-time generators and gates run by the Makefile. `cmd/importer`, the retired
one-time loader of legacy data, stays for reference only: `scripts/go-packages.sh` leaves it out of builds, checks and
tests.

## Listeners and calls between processes

- Core serves a public router and an internal router on a separate address. File and Collaboration follow
  the same public/internal split.
- GraphQL has one endpoint under two public paths, `/api/private/graphql` and `/graphql`; how the gateway
  routes them is in the [gateway routing tables](../../../docs/architecture.md#gateway-routing) (router
  `graphql`). Core's public router mounts both too (`cmd/core/main.go`) and refuses `/graphql` when it arrives
  with `X-Forwarded-Prefix: /api/public`.
- Core calls File at `FILE_INTERNAL_URL` and Collaboration at `COLLAB_EDIT_URL`.
- File calls Core at `CORE_INTERNAL_URL`; Collaboration calls Core at `AUTH_SERVICE_URL`. Both ask Core's
  internal listener for verdicts: `POST /internal/authz/file`, `POST /internal/authz/entity` and, for live sessions,
  `POST /internal/authz/live-access`; File's Matrix media routes ask `/internal/matrix/media/*`.
- Browsers read file bytes at `/api/files/{file}`.

## Data stores

- **PostgreSQL 18** with the native extension `authz_v01_native` (`integration/authz/native/`). Numbered
  migrations lead to the state in `db/schema.sql`. Core refuses an unmigrated database and runs with JIT off and
  `plan_cache_mode=force_generic_plan`. When running verdict SQL by hand, prefix `PGOPTIONS='-c jit=off'`.
- **Authorization rules** are rows seeded from `db/seed/rules/` and evaluated in the database. See
  `docs/authorization.md`.
- **NATS JetStream**: one stream, `ALKEMIO`; the outbox relay in Core publishes committed `outbox` rows to it, with
  the request's `traceparent`. Loss-tolerant live signals use plain subjects under `live.`.
- **PostgreSQL `LISTEN`**: one declared channel, `native_stream`, wakes waiting Matrix syncs by room or actor key.
- **Redis**: sessions, login back-off, app sign-in handoff codes, Matrix typing and its room wake channel.
- **Blobs**: `fs` or `s3` storage targets declared as rows; credentials only from the environment.
- **Elasticsearch** (optional): the search index is a rebuildable projection, enabled by `ELASTICSEARCH_URL`; written as `phoenix-entities-v<mapping version>`, read through the alias `phoenix-entities`.

## Configuration

One YAML file named by `ALKEMIO_CONFIG_PATH`, with sections `shared`, `core`, `file` and `collaboration`;
environment variables override it. The development file is the repository's `alkemio.yml`. Under `internal/`,
only `internal/config` reads the environment.

## Code layers

| Layer | Path |
|---|---|
| GraphQL schema (hand-written) | `internal/adapter/graphql/schema/*.graphql` |
| gqlgen output (generated, committed) | `internal/adapter/graphql/generated/`, `internal/adapter/graphql/model/models_gen.go` |
| Resolvers (hand-written) | `internal/adapter/graphql/resolver/` |
| Application services and ports | `internal/app/` |
| Per-kind handlers and the registry mirror | `internal/kind/` (`registry.gen.go` is generated) |
| SQL queries and generated sqlc | `internal/adapter/postgres/queries/`, `page_queries/` → `internal/adapter/postgres/sqlc/` |
| Actor scoping of transactions | `internal/adapter/postgres/scope/` |
| HTTP: OIDC, sessions, MCP, file and verdict endpoints | `internal/adapter/http/`, `middleware/` |
| Matrix client-server routes | `internal/adapter/matrixclient/` |
| Other outbound adapters | `internal/adapter/{collab,geoapify,hydra,imaging,kratos,kratoscapture,nats,push,redis,search,smtp,storage,trust}` |
| Search projection, contribution reporting | `internal/search/`, `internal/reporting/` |
| Startup seed | `internal/bootstrap/` |
| Schema, declaration rows, budgets | `db/schema.sql`, `db/seed/`, `db/budgets.tsv` |
| Shared test fixtures | `internal/testkit/` |

## Generate, gate, test

- `make generate` runs `gen-migration`, `gen-registry`, `gen-privileges`, `gen-connections`, `sqlc`, `gqlgen` in that
  order.
  The order matters: sqlc reads its schema from `migrations/`, gqlgen reads the generated connection types.
- `make drift-checks` regenerates and fails on any diff in generated paths.
- `make openapi` regenerates the root `openapi.yaml`, Core's REST surface, with go-apispec (a `go.mod` tool). It is
  not part of `generate` or `drift-checks`, and the file is never edited by hand; go-apispec does not yet find every
  route.
- `make check-gates` runs the source gates under `cmd/tools/check-*`, `scripts/check-*.py` and
  `tools/gates/`. `make check-gate-selftests` tests the gate scripts themselves.
- `make schema-check` applies the migration chain to a throwaway PostgreSQL, compares the result with `db/schema.sql`
  and `db/seed/`, and runs `db/guard-checks.sql`.
- `make test` needs `DATABASE_URL`, `NATS_URL` and `REDIS_ADDR` exported; the Makefile's default database URL
  does not satisfy it. `make dev-up` starts the services and runs Core on the host.
- `scripts/dev-test.sh <go test arguments>` tests chosen packages: it starts PostgreSQL and NATS from the
  development stack if needed and gives each run a database and a Redis of its own.
- `make check-coverage` applies the ratchet in `coverage.baseline` to handwritten code.

## CI and delivery

`.github/workflows/ci.yml` runs on pull requests and on pushes to `develop` and `main`: gate self-tests,
gates, drift, schema, lint, tests in five shards, coverage, the libvips check and vulnerability scans; `ci-ok` is
the one result. `authz-approval.yml` holds a change to the rule rows or the native extension for the maintainer.
`build-push-deploy.yml` pushes the five service images to the project's registry on a push to `develop` and moves
the development services to that commit; `build-release-docker-hub.yml` publishes them to Docker Hub for a
published GitHub release. The PostgreSQL image has its own two workflows (`build-push-postgres.yml`,
`build-release-postgres-docker-hub.yml`). Shared job commands are in `scripts/ci/check.sh`.

## Where to read more

`docs/README.md` indexes the topic pages: actors and membership, spaces and content, files and documents,
messaging and Matrix, identity and sessions, events, notifications and search.
