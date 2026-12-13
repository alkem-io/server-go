# Architecture

This page describes how the Alkemio Go backend (`github.com/alkem-io/server-go`) is put
together: the binaries and container images, the layer layout of the code, the data stores
and brokers, how a request travels from the gateway to a service, and how generated code is
produced. It ends with a map of where to find things.

The backend is one Go module. It serves a GraphQL API for domain reads and writes, a subset
of the Matrix client-server API for messaging, an MCP endpoint, file upload and download,
WOPI for office documents, and real-time co-editing of whiteboards and memos. Authorization
is evaluated inside PostgreSQL.

## Processes and images

The root `Dockerfile` builds six images, one per target. Three are long-running services,
three are run-to-completion tools.

| Target | Binary | Source | Role |
| --- | --- | --- | --- |
| default (last stage) | `alkemio-server` | `cmd/core` | Core: GraphQL, sessions and OIDC, Matrix client-server routes, MCP, notifications, outbox relay and consumers, gateway admission |
| `file` | `alkemio-file` | `cmd/file` | File: blob upload and download, image normalization, previews, PDF rendering, WOPI, the signing trust gateway |
| `collaboration` | `alkemio-collaboration` | `cmd/collaboration/cmd/server` | Collaboration: Yjs co-editing of whiteboards and memos over WebSocket |
| `migration` | `alkemio-migrate` | `cmd/tools/migrate` | Applies the embedded database migrations |
| `importer` | `alkemio-importer` | `cmd/importer/cmd` | Offline, single-use load of data from the previous Alkemio platform |
| `kratos-capture` | `kratos-capture` | `cmd/kratos-capture` | Installs and verifies the identity-change capture in the Kratos database |

Build properties that matter when changing the Dockerfile:

- Core, Collaboration, the migrator and `kratos-capture` are pure Go (`CGO_ENABLED=0`) and
  are cross-compiled on the build host.
- File and the importer are built with CGO and the `vips,musl` build tags because they link
  libvips for image processing. Their runtime image carries the libvips packages. A build
  without the `vips` tag compiles (`internal/adapter/imaging/stub.go`) and stores images as
  received.
- Every runtime image runs as the non-root user `65532`. The migration image is
  `FROM scratch`; the capture image is distroless.

PostgreSQL itself is a separate image, built from `integration/authz/native/Dockerfile`:
the official PostgreSQL 18 image plus the native authorization extension described under
[Authorization](#authorization).

### Core (`cmd/core`)

Core listens on two ports:

- a **public listener** (`PORT`, default `8080`) with the browser-facing routes: OIDC and
  session endpoints under `/api/auth/` and `/api/oidc/`, the MCP endpoint at `/rest/mcp`,
  the calendar export, Matrix discovery and login routes, GraphQL, and `/healthz`;
- an **internal listener** (`CORE_INTERNAL_ADDRESS`, default `:8443`) that speaks HTTP/1.1
  and cleartext HTTP/2. It carries the gateway admission endpoints, the forwarded GraphQL
  and Matrix routes, and the verdict endpoints the other services call. The public router
  answers `404` for every `/internal/*` path.

Both listeners answer `503` until startup has finished building the application and
registering its consumers.

At startup Core, in order: checks that the database carries the schema fingerprint of the
migrations embedded in the binary (it never applies migrations itself), connects to NATS,
loads the kind registry from the database, connects to Redis, provisions its OIDC clients
in Hydra, runs the idempotent Go seed in `internal/bootstrap` (each item is created only
when absent), and then serves. Alongside the HTTP servers it runs the outbox relay, the
JetStream consumers, the notification delivery worker, the search maintenance loop and the
retention and draft sweepers.

### File (`cmd/file`)

File listens on a public port (`FILE_PORT`, default `4003`) and an internal address
(`FILE_INTERNAL_ADDRESS`, default `:8443`).

- Public: `GET /api/files/{id}` downloads, `PUT /api/storage/{bucket}/files` uploads,
  Matrix media routes, `/wopi/*` for the office editor, document PDF downloads and the
  signing provider's callback.
- Internal: routes used by Core and Collaboration to store, rename, delete and render
  files and documents.

File holds no authorization state. For every download it asks Core's internal listener for
a verdict on the file id (`POST /internal/authz/file`). An upload carries a token that Core
signed and File verifies locally with Core's public keys.

File reads the `storage_target` rows from the database, opens one adapter per enabled
target (`fs` or `s3`) and proves each one writable before serving. Uploads are staged on a
local directory, images are normalized through libvips, and a background loop replicates
blobs to every target. A bounded local cache serves repeated reads and image variants.

The WOPI service (`cmd/file/wopi-service`) and the trust gateway used for document signing
(`cmd/file/trust-gateway`) run inside this binary as libraries. `cmd/file/file-service` and
`cmd/file/replication` are separate Go modules with their own `go.mod`; the root module
does not import them and the root `Dockerfile` does not build them. `cmd/file/IMPORTED.md`
records the origin of the imported code.

### Collaboration (`cmd/collaboration`)

Collaboration serves one WebSocket per document at `/collab/{documentId}` (port `4006` in
the image) using the Yjs sync and awareness protocols. A memo is a `Y.XmlFragment`; a
whiteboard is an id-keyed `Y.Map` scene. It also has a private HTTP listener
(`MEMO_MARKDOWN_ADDR`) that renders a memo or whiteboard for other services.

It is the one stateful service: document rooms live in memory while clients are connected.
Its adapters are selected by configuration:

| Setting | Integrated value | Meaning |
| --- | --- | --- |
| `METADATA_STORE` | `postgres` | Room metadata in the Core database |
| `CHECKPOINT_STORE` | `file-service` | Durable document content stored through File |
| `AUTH_MODE` | `header` | The actor comes from the `X-Alkemio-Actor-Id` header set by gateway admission |
| `AUTHZ_MODE` | `authzeval` | The document privilege verdict comes from Core's internal listener |
| `HUB_MODE` | `inmemory` | Fan-out inside the process |

Collaboration has its own ports-and-adapters tree under `cmd/collaboration/internal/` but
no `go.mod`; it is part of the root module.

### Migrator, importer and capture

- **Migrator.** `cmd/tools/migrate` is the only component that applies migrations. It takes
  a database URL and a required timeout and runs the runner in `migrations/`.
- **Importer.** `cmd/importer` reads a restored copy of the previous platform's database and
  writes final rows. It runs the migrator on an empty target first and is never imported by
  Core.
- **Capture.** `kratos-capture install|verify` installs triggers in the Kratos database
  that record identity changes (`internal/adapter/kratoscapture/*.sql`). Core polls those
  records to keep its actors in step with Kratos identities.

## External components

Core, File and Collaboration depend on software the project runs but does not implement.
`deploy/dev/compose.yml` shows one complete set.

| Component | Used for |
| --- | --- |
| Traefik | Public gateway: routing and ForwardAuth admission |
| PostgreSQL 18 | The system of record, with the native authorization extension |
| NATS with JetStream | Durable event stream and live signals |
| Redis | Sessions and short-lived shared state |
| Ory Kratos | Identities, login, registration and recovery flows |
| Ory Hydra | OAuth2 and OIDC token issuing |
| Elasticsearch | Search index and contribution reporting (optional) |
| Collabora Online | Office document editor, reached through WOPI |
| LiveKit | Audio and video calls (optional) |
| SMTP server, Web Push, APNs, FCM | Notification delivery channels |

## Data stores and brokers

### PostgreSQL

All domain state lives in one PostgreSQL database. `db/schema.sql` is the hand-written
design file; the migration applied to a database is a generated copy of it (see
[Code generation](#code-generation)).

The central table is `entity`: every space, post, room, document, actor and so on is one
row there, and `entity.parent_id` forms a single tree. Other tables hang off it by foreign
key or through `entity_reference` rows. Kind-specific behaviour is declared in rows
(`entity_type_config`, `post_kind`, `attribute_type`, `lifecycle_state`, ...) and loaded
into a registry at startup.

Connections are configured in `internal/config/config.go`: JIT is off, plans are generic
(`plan_cache_mode=force_generic_plan`), and `DB_TRANSACTION_TIMEOUT` is a required setting
that PostgreSQL enforces on every transaction (`transaction_timeout`).

Core also uses `LISTEN`/`NOTIFY` on a declared set of channels
(`internal/adapter/postgres/scope/listen.go`) to wake waiting Matrix sync requests when a
new message position is assigned.

### NATS JetStream

Reliable side effects use a transactional outbox. A write commits an `outbox` row in the
same transaction as the domain change. Core's relay polls unpublished rows and publishes
each to the JetStream stream `ALKEMIO` on subject `alkemio.<kind>.<aggregate id>`, with the
outbox id as the deduplication key (`internal/adapter/nats/jetstream.go`).

Consumers are durable JetStream consumers grouped by capability. The registry binds each
event kind to a capability and a handler; Core runs the consumers whose owner is `core`
(`cmd/core/outbox.go`). They cover activity, notifications, invitation claims, actor
lifecycle, the search projection, reindexing and contribution reporting. Failed deliveries
retry on the configured backoff (`core.capability_consumer_backoff`) and are then
dead-lettered.

Two lighter uses share the same connection:

- **Live signals.** Loss-tolerant signals are published on plain NATS subjects under
  `live.` and are not stored in the stream. GraphQL subscriptions follow them, so an event
  reaches only the pods with a subscriber (`internal/adapter/nats/live.go`).
- **Document deletions.** Collaboration consumes `document.deleted.v1` events to close the
  room of a deleted document (`internal/adapter/nats/collaboration.go`).

### Redis

Redis holds state that is shared between Core replicas and may expire
(`internal/adapter/redis/`):

- browser and guest sessions, including tombstones for terminated sessions;
- the per-session list of admitted Matrix client instances;
- login backoff counters;
- one-time codes for the mobile app sign-in handoff;
- Matrix typing indicators and the wake-up channel for them.

Messages themselves are rows in PostgreSQL.

### Blob storage

File bytes are stored in storage targets, declared as rows of the `storage_target` table.
Two kinds exist: `fs` (an absolute directory) and `s3` (endpoint and bucket, with
credentials supplied through the environment). The tables `blob`, `blob_replica` and `file`
record content hashes, which target holds which blob, and the logical file that points at a
blob. Adapters are in `internal/adapter/storage/`.

### Elasticsearch

Elasticsearch is optional and has two independent uses:

- **Search.** Setting `ELASTICSEARCH_URL` enables it. Core writes the index
  `phoenix-entities-v<mapping version>` as a projection of the database and reads it through
  the alias `phoenix-entities`: outbox facts mark entities and chat messages as changed and the
  search consumer re-reads them from PostgreSQL, fetches document bodies from Collaboration and
  File, and writes the current state (`internal/search/`, `internal/adapter/search/`). The
  GraphQL `search` query, the MCP search tools and Matrix message search read only through
  this alias. Core starts and serves when Elasticsearch is unreachable.
- **Contribution reporting.** Setting `ELASTIC_INDEX_ACTIVITY_NAME` enables a consumer that
  writes contribution events to that index (`internal/reporting/`).

## Request flow

A browser request passes through three stages: admission at the gateway, the operation in
the owning service, and authorization in the database.

### 1. Gateway admission

`deploy/dev/traefik.yml` is a working example of the routing. For each admitted route the
gateway first clears any client-supplied identity header, then calls a ForwardAuth endpoint
on Core's internal listener:

| Endpoint | Used for | Result header |
| --- | --- | --- |
| `/internal/forward-auth/app` | GraphQL | `X-Alkemio-Request-Context` (the full actor context) |
| `/internal/forward-auth/matrix` | Matrix client-server routes | `X-Alkemio-Request-Context`, `X-Alkemio-Matrix-Identity` |
| `/internal/forward-auth` | File downloads, WOPI token routes, Collaboration | `X-Alkemio-Actor-Id` |

Admission (`internal/adapter/http/middleware/`) resolves the caller in this order: session
cookie, Hydra bearer token, development token when enabled, otherwise anonymous. It
resolves the actor behind the credential and returns the result as a response header that
the gateway copies onto the forwarded request. A request is admitted once; downstream
handlers use the forwarded identity and do not validate the session again.

The gateway then rewrites GraphQL requests to `/internal/app/graphql` on Core's internal
listener. Routes that manage sessions themselves (OIDC, the MCP endpoint, Matrix login and
discovery) go to Core's public listener without ForwardAuth.

### 2. The operation

- **GraphQL.** The gqlgen handler (`internal/adapter/graphql/`) calls hand-written
  resolvers in `resolver/`, which delegate to application services in `internal/app/`. The
  services call ports implemented by the PostgreSQL adapter. Reads are shaped around whole
  pages: `subtree`, `walk`, `node`, `resolve`, `viewer` and `config` return a page's data
  in few round trips, and list fields are Relay connections. Subscriptions run over the
  same endpoint.
- **Matrix.** `internal/adapter/matrixclient/` implements the client-server routes (sync,
  sliding sync, send, room state, read markers, typing, devices, calls) on top of the same
  application services and the same message rows. There is no separate homeserver.
- **Files.** File receives the actor id from admission, asks Core for the file verdict and
  then streams the blob from its cache or a storage target.
- **Co-editing.** Collaboration takes the actor id from the admission header, asks Core for
  the document privilege and then joins the client to the document room.

Service-to-service calls are HTTP on the internal listeners. They pass the acting actor
explicitly and are not reachable through the public gateway.

### 3. Authorization

See the next section. Every operation that touches domain data runs inside a database
transaction bound to the acting actor, and the verdict is computed there.

## Authorization

Authorization is evaluated inside PostgreSQL. Application code asks for verdicts and
consumes them; it does not compute access on its own.

- **Rules are rows.** Grants and their conditions are stored in tables such as
  `grant_rule`, `criterion`, `criterion_requirement`, `predicate`, `condition_group`,
  `inheritance`, `implication`, `eligibility_rule` and `authz_path_step`. What an actor
  holds is stored in `credential`. The initial rows come from `db/seed/rules/`.
- **Evaluation is SQL plus a native extension.** The `authz_*` functions in `db/schema.sql`
  evaluate demands (a target and a privilege) for a subject. Part of the evaluator is the C
  extension `authz_v01_native` (`integration/authz/native/`), which the schema installs
  with `CREATE EXTENSION`. This is why the database needs the project's PostgreSQL image.
- **Transactions are bound to an actor.** Before a transaction does any work, the
  PostgreSQL adapter sets the acting and requesting actor as transaction-local settings
  (`app.actor`, `app.requester`) in `internal/adapter/postgres/scope/`. A transaction
  cannot be re-bound to a different actor.
- **Go consumes verdicts.** `app.Guard` (`internal/app/guard.go`) returns one boolean per
  target and privilege for the bound subject. Read queries in
  `internal/adapter/postgres/queries/` call the same evaluator inside the SQL statement.
- **Other services ask Core.** File and Collaboration call `POST /internal/authz/file` and
  `POST /internal/authz/entity` on Core's internal listener, naming the actor.
- **Inspection.** The GraphQL mutation `inspectAccess` returns the privileges an actor has
  on a target together with the grants that produced them.

## Code layout

The root module follows a ports-and-adapters layout. Application code declares the
interfaces it needs; adapters implement them; the `cmd/` packages wire them together.

| Path | Layer | Contents |
| --- | --- | --- |
| `cmd/core`, `cmd/file`, `cmd/collaboration/cmd/server` | Composition roots | Startup, wiring, listeners, lifecycle |
| `internal/domain/` | Domain | Domain types and sentinel errors (`domain.ErrNotFound`, `domain.ErrForbidden`); subpackages `entity`, `credential`, `audit`, `profile`, `user`, `whiteboard` |
| `internal/kind/` | Domain | Per-kind handlers (post kinds, documents, rooms, notifications, ...) and the generated registry mirror `registry.gen.go` |
| `internal/app/` | Application | Services that orchestrate one intent or read each, and the port interfaces they call |
| `internal/identity/`, `internal/session/` | Application | Identity provider and session store ports and types |
| `internal/adapter/graphql/` | Inbound adapter | SDL in `schema/`, hand-written resolvers in `resolver/`, generated code in `generated/` and `model/` |
| `internal/adapter/http/` | Inbound adapter | OIDC and session handlers, MCP tools, file and verdict endpoints, `middleware/` |
| `internal/adapter/matrixclient/` | Inbound adapter | Matrix client-server routes |
| `internal/adapter/postgres/` | Outbound adapter | Repository implementations; SQL in `queries/`, generated code in `sqlc/`, actor scoping in `scope/` |
| `internal/adapter/nats/`, `redis/`, `storage/`, `search/` | Outbound adapters | JetStream and live signals, Redis stores, blob targets, Elasticsearch client |
| `internal/adapter/kratos/`, `hydra/`, `smtp/`, `push/`, `imaging/`, `collab/`, `trust/` | Outbound adapters | Identity and OAuth admin APIs, mail, push providers, libvips, calls to Collaboration and the trust gateway |
| `internal/search/`, `internal/reporting/` | Application | Search reconciliation and contribution reporting consumers |
| `internal/bootstrap/` | Application | The idempotent seed Core runs at startup |
| `internal/config/` | Cross-cutting | Configuration loading; the only package that reads the environment |
| `internal/logging/`, `internal/secretbox/`, `internal/devtoken/` | Cross-cutting | Structured logging, authenticated encryption, development tokens |
| `internal/testkit/` | Tests | Shared fixtures for tests that need real services |

Rules the layout enforces:

- Handwritten code in `internal/app/` does not import an adapter. `internal/kind/` and
  `internal/domain/` import neither adapters nor `internal/app/`.
- The generated `sqlc` package is imported only inside `internal/adapter/postgres/`.
- Kind-specific behaviour lives in `internal/kind/`. A registry row names a handler, the
  application service looks it up, and a row naming an unregistered handler fails startup.
- `reflect` and `unsafe` are denied in handwritten application and adapter code by the
  linter configuration in `.golangci.yml`.

### Configuration

Each service loads one YAML file named by `ALKEMIO_CONFIG_PATH`. The file has four
sections, `shared`, `core`, `file` and `collaboration`; a service reads its own section and
`shared`. Supported environment variables override YAML values, and omitted fields use
built-in defaults. An ordinary setting has the same name in both places: the environment
variable `PORT` is the YAML key `core.port`. The repository root `alkemio.yml` is the
development file.

## Code generation

Six generators produce committed code. `make generate` runs them in dependency order and
`make drift-checks` fails when a committed output is stale.

| Step | Command | Input | Output |
| --- | --- | --- | --- |
| 1 | `make gen-migration` | `db/schema.sql` and the row files under `db/seed/` | The seed section of `db/schema.sql`; `migrations/0001_initial.up.sql` and `.down.sql` |
| 2 | `make gen-registry` | The same row files | `internal/kind/registry.gen.go` |
| 3 | `make gen-privileges` | The `authz_privilege` enum in `db/schema.sql` | `internal/domain/credential/privilege.gen.go` |
| 4 | `make gen-connections` | `cmd/tools/gen-connections/manifest.txt` | `internal/adapter/graphql/schema/connections.gen.graphql` |
| 5 | `make sqlc` | `migrations/` (schema) and `internal/adapter/postgres/queries/*.sql` | `internal/adapter/postgres/sqlc/` |
| 6 | `make gqlgen` | `internal/adapter/graphql/schema/*.graphql` and `gqlgen.yml` | `internal/adapter/graphql/generated/generated.go`, `model/models_gen.go` |

How the steps connect:

- **Schema to migration.** `db/schema.sql` is the source. `gen-migration` renders the
  declaration rows from the TSV files in `db/seed/` into a marked section of that file,
  then writes the whole file out as the single initial migration. The migration therefore
  contains the schema, the authorization rules and the other declaration rows. Do not edit
  `migrations/0001_initial.up.sql` by hand.
- **Migration to database.** The `migrations` package embeds the SQL files and stamps the
  database with a fingerprint that digests every migration body. The migrator applies
  missing versions; Core compares the stamp with its embedded fingerprint and refuses to
  start on a mismatch. `make migrate-down` and `make migrate-create` are refused.
- **Migration to sqlc.** `sqlc.yaml` parses the schema from `migrations/`, so the queries
  are type-checked against exactly what a database contains. `make sqlc` first expands the
  page-read templates in `internal/adapter/postgres/page_queries/` into `queries/`
  (`cmd/tools/gen-page-reads`), then runs `sqlc generate`.
- **SDL to gqlgen.** The Relay `*Connection` and `*Edge` types are generated from the
  manifest, never written by hand. `make gqlgen` runs the pinned generator through
  `tools/gqlgen`. Resolvers are hand-written: `resolver.Resolver` must satisfy the
  generated `ResolverRoot` interface, so a schema change without a resolver is a compile
  error.
- **Enum to privileges.** `gen-privileges` writes one accessor function per label of the
  `authz_privilege` enum (`credential.PrivilegeRead()` returns `READ`). The `credential.Privilege`
  type's field is unexported, so the guard (`Guard.CheckPrivilege`, `CheckPrivileges`,
  `checkVisibleAction`) accepts only a value from an accessor, or a label decoded by
  `credential.ParsePrivilege`; a privilege the schema does not declare does not compile, and
  because the accessors are functions rather than variables no caller can reassign one.

To change the schema: edit `db/schema.sql` or a row file under `db/seed/`, run
`make generate`, and recreate the development database, because the initial migration is
regenerated rather than extended. `make check-gates`, `make schema-check` and `make test`
(which needs `DATABASE_URL`, `NATS_URL` and `REDIS_ADDR`) verify the result.

## Where to find things

| Looking for | Path |
| --- | --- |
| Database design, tables and authorization functions | `db/schema.sql` |
| Declaration rows: entity types, rules, attributes, platform rows | `db/seed/` |
| Applied migration and the migration runner | `migrations/` |
| Native authorization extension and the PostgreSQL image | `integration/authz/native/` |
| GraphQL schema | `internal/adapter/graphql/schema/` |
| GraphQL resolvers | `internal/adapter/graphql/resolver/` |
| Application services | `internal/app/` |
| SQL queries | `internal/adapter/postgres/queries/`, `page_queries/` |
| Per-kind behaviour | `internal/kind/` |
| Admission, session and bearer middleware | `internal/adapter/http/middleware/` |
| OIDC, MCP and verdict HTTP handlers | `internal/adapter/http/` |
| Matrix client-server implementation | `internal/adapter/matrixclient/` |
| Outbox relay wiring and consumers | `cmd/core/outbox.go`, `internal/adapter/nats/` |
| Search projection | `internal/search/`, `internal/adapter/search/` |
| Startup seed | `internal/bootstrap/` |
| Configuration structs and loaders | `internal/config/`, `alkemio.yml` |
| File service routes and storage wiring | `cmd/file/`, `internal/adapter/storage/` |
| Collaboration service | `cmd/collaboration/` |
| Generators and source checks | `cmd/tools/`, `tools/gates/`, `scripts/` |
| Development stacks and gateway routing | `deploy/dev/`, `deploy/local/` |
