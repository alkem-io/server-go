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

The root `Dockerfile` builds five images, one per target. Three are long-running services,
two are run-to-completion tools.

| Target | Binary | Source | Role |
| --- | --- | --- | --- |
| default (last stage) | `alkemio-server` | `cmd/core` | Core: GraphQL, sessions and OIDC, Matrix client-server routes, MCP, notifications, outbox relay and consumers, gateway admission |
| `file` | `alkemio-file` | `cmd/file` | File: blob upload and download, image normalization, previews, PDF rendering, WOPI, the signing trust gateway |
| `collaboration` | `alkemio-collaboration` | `cmd/collaboration/cmd/server` | Collaboration: Yjs co-editing of whiteboards and memos over WebSocket |
| `migration` | `alkemio-migrate` | `cmd/tools/migrate` | Applies the embedded database migrations |
| `kratos-capture` | `kratos-capture` | `cmd/kratos-capture` | Installs and verifies the identity-change capture in the Kratos database |

Build properties that matter when changing the Dockerfile:

- Core, Collaboration, the migrator and `kratos-capture` are pure Go (`CGO_ENABLED=0`) and
  are cross-compiled on the build host.
- File is built with CGO and the `vips,musl` build tags because it links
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

- a **public listener** (`PORT`, default `8080`) with the browser-facing routes: GraphQL at
  `/api/private/graphql` and `/graphql`, GraphiQL at `/api/private/graphiql` for signed-in
  users, OIDC and session endpoints under `/api/auth/` and `/api/oidc/`, the Kratos login
  proxy that counts failed logins, the MCP endpoint at `/rest/mcp`, the calendar export,
  the Matrix discovery and login routes, and `/healthz`, which checks Redis only (Core checks the
  database at startup and exits when it cannot reach it). An unknown path gets `404 not_found`;
- an **internal listener** (`CORE_INTERNAL_ADDRESS`, default `:8443`) that speaks HTTP/1.1
  and cleartext HTTP/2. It carries the gateway admission endpoints, the forwarded GraphQL
  and Matrix routes, the internal Matrix media routes File calls (`/internal/matrix/media/read`, `admit`,
  `complete` and `config`), the verdict endpoints the other services call
  (`/internal/authz/file`, `/internal/authz/entity`, `/internal/authz/live-access`), the
  Kratos login hook, the other services' calls and `/metrics`. The public router answers `404`
  for every `/internal/*` path. [Identity and sessions](identity-and-sessions.md#cores-two-listeners)
  lists every route on both listeners.

Both listeners answer `503` until startup has finished building the application and
registering its consumers.

At startup Core, in order: checks that the database carries the schema fingerprint of the
migrations embedded in the binary and the required connection settings (it never applies
migrations itself), opens the Kratos capture source, connects to NATS, loads the kind
registry from the database, connects to Redis, creates any of its declared OIDC clients
missing in Hydra, runs the idempotent Go seed in `internal/bootstrap` (each item is created
only when absent), catches the identity capture up, and then serves. Alongside the HTTP
servers it runs the outbox relay, the JetStream consumers, the notification delivery worker,
the identity capture poller, the search maintenance loop and the retention and draft
sweepers.

### File (`cmd/file`)

File listens on a public port (`FILE_PORT`, default `4003`) and an internal address
(`FILE_INTERNAL_ADDRESS`, default `:8443`).

- Public: `GET /api/files/{id}` downloads, `PUT /api/storage/{bucket}/files` uploads,
  `/wopi/*` for the office editor, document PDF downloads
  (`/api/private/rest/document/{id}/pdf`) and the signing provider's callback.
- Internal: routes used by Core and Collaboration to store, copy, delete and read files and
  blobs, issue WOPI tokens, and sign and verify documents.

File serves the public Matrix media routes (`/_matrix/client/v1/media/…` and the media upload paths). It asks
Core's internal Matrix media routes for each one: `read` gives a download or thumbnail its verdict, `admit` and
`complete` bracket an upload, and `config` answers the upload size limit, which moves no bytes. File serves the
bytes itself.

File holds no authorization state. A download under `/api/files/` gets its verdict from Core's
internal listener on the file id (`POST /internal/authz/file`); a Matrix media download gets it
from `/internal/matrix/media/read`. An upload carries a token that Core signed and File verifies
locally with Core's public keys.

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

### Migrator and capture

- **Migrator.** `cmd/tools/migrate` is the only component that applies migrations. It takes
  a database URL and a required timeout and runs the runner in `migrations/`.
- **Capture.** `kratos-capture install|verify` installs triggers in the Kratos database
  that record identity changes (`internal/adapter/kratoscapture/*.sql`). Core reads those
  records, woken by a `NOTIFY` on the capture channel and polling as a fallback, to keep its
  actors in step with Kratos identities
  ([Identity and sessions](identity-and-sessions.md)). The no-new-trigger rule covers the
  Alkemio database only; these triggers live in Kratos's database.

The one-off legacy importer was removed after the production migration (2026-12-14); see git history.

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
| Geoapify | Geocoding of entered locations into map coordinates (optional) |
| SMTP server, Web Push, APNs, FCM | Notification delivery channels |

## Data stores and brokers

### PostgreSQL

All domain state lives in one PostgreSQL database. `db/schema.sql` is the hand-written
design file and describes the current state. A database reaches it through the numbered
migrations in `migrations/`: the frozen initial migration and one up migration per later
change (see [Code generation](#code-generation)).

The central table is `entity`: every space, post, room, document, actor and so on is one
row there, and `entity.parent_id` forms a single tree. Other tables hang off it by foreign
key or through `entity_reference` rows. Kinds are declared in rows (`entity_type_config`,
`post_kind`, `attribute_type`, `lifecycle_state`, ...) loaded into a registry at startup;
where a kind behaves differently, a Go handler registered under its name in
`internal/kind/` does the work, and the rows choose which one applies.

Connections are configured in `internal/config/config.go`: JIT is off, plans are generic
(`plan_cache_mode=force_generic_plan`), and `DB_TRANSACTION_TIMEOUT` is a required setting
that PostgreSQL enforces on every transaction (`transaction_timeout`). Core refuses to start
when the server does not apply these settings (`cmd/core/boot.go`). Each new connection is
prepared before it serves requests: Core plans the hot read statements and starts ICU for the
collation that orders post contributors by name, so no request pays those first uses
(`internal/adapter/postgres/scope/authorization.go`).

In the Alkemio database Core uses `LISTEN`/`NOTIFY` on one declared channel, `native_stream`
(`internal/adapter/postgres/scope/listen.go`). A notification names a room or an actor, and
each process holds one listening connection and wakes only the waiting Matrix syncs that
key concerns ([Messaging and Matrix](messaging-and-matrix.md)).

### NATS JetStream

Reliable side effects use a transactional outbox. A write commits an `outbox` row in the
same transaction as the domain change. Core's relay polls unpublished rows and publishes
each to the JetStream stream `ALKEMIO` on subject `alkemio.<kind>.<aggregate id>`, with the
outbox id and its redelivery count as the deduplication key
(`internal/adapter/nats/jetstream.go`). The message also carries the correlation id and the
W3C `traceparent` of the request that wrote the row, so a consumer's span joins that
request's trace ([Events, notifications and search](events-notifications-search.md)).

Core runs a durable JetStream consumer for each capability registered with owner `core`
(`cmd/core/outbox.go`). They cover activity, notifications, invitation claims, actor
lifecycle, the search projection, reindexing and contribution reporting. Failed deliveries
retry on the configured backoff (`core.capability_consumer_backoff`) and are then
dead-lettered.

- **Live signals.** GraphQL subscriptions follow transient signals on plain NATS subjects
  under `live.`. Signals reach only pods with a subscriber (`internal/adapter/nats/live.go`).
- **Document lifecycle.** Each Collaboration instance consumes `document.deleted.v1` and
  `access.changed.v1` from JetStream to close deleted rooms and recheck live sessions
  (`internal/adapter/nats/collaboration.go`). File replicas share one durable
  `access.changed.v1` consumer to recheck WOPI tokens.

### Redis

Redis holds state that is shared between Core replicas and may expire
(`internal/adapter/redis/`):

- browser and guest sessions, including tombstones for terminated sessions and a per-person
  index used to end every session of an erased identity;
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

### 1. Gateway admission

#### Gateway routing

The tables below are copied from `deploy/dev/traefik.yml`, the development gateway; a pull request that changes
that file updates them. Read them with Traefik's rules: of the routers whose rule matches, the one with the higher
priority wins, and without a priority the longer rule wins; middlewares run in the order listed; a custom request
header set to `''` is removed; a ForwardAuth middleware copies the listed `authResponseHeaders` from its answer onto
the forwarded request. The service `core` is Core's public listener (`PORT`) and `core-private` its internal
listener (`CORE_INTERNAL_ADDRESS`).

| Router | Rule | Priority | Middlewares, in order | Service |
|---|---|---|---|---|
| `graphql` | `` Path(`/api/private/graphql`) \|\| Path(`/graphql`) `` | — | `clear-correlation`, `graphql-clear-context`, `graphql-identity`, `graphql-upstream-path` | `core-private` |
| `core` | `` (PathPrefix(`/api/private/`) \|\| PathPrefix(`/api/public/`) \|\| PathPrefix(`/api/auth/`) \|\| PathPrefix(`/api/oidc/`) \|\| Path(`/healthz`)) && !Path(`/api/private/graphql`) && !Path(`/api/oidc/hook`) && !Path(`/api/private/rest/storage/file/by-reference`) && !PathPrefix(`/api/private/rest/storage/document/`) && !PathPrefix(`/api/private/rest/document/`) `` | — | `clear-correlation` | `core` |
| `oidc-end-session` | `` Method(`GET`) && (Path(`/oidc/end_session`) \|\| Path(`/v1/oidc/end_session`)) `` | — | `clear-correlation` | `core` |
| `mcp` | `` Path(`/rest/mcp`) `` | — | `clear-correlation` | `core` |
| `matrix-discovery` | `` Path(`/.well-known/matrix/client`) \|\| Path(`/.well-known/matrix/server`) \|\| Path(`/_matrix/client/versions`) \|\| Path(`/_matrix/client/v3/register`) \|\| Path(`/_matrix/client/v1/auth_metadata`) \|\| Path(`/_matrix/client/unstable/org.matrix.msc2965/auth_metadata`) \|\| PathRegexp(`^/_matrix/client/(r0\|v3)/login(/sso/(redirect\|callback))?$`) `` | 300 | `clear-correlation`, `matrix-wire-version` | `core` |
| `matrix-openid` | `` Path(`/_matrix/federation/v1/openid/userinfo`) `` | 300 | `clear-correlation` | `core` |
| `cleverbase-callback` | `` Method(`GET`) && Path(`/oauth/cleverbase/callback`) `` | — | `clear-correlation`, `file-clear-actor` | `file` |
| `calendar-ics` | `` Method(`GET`) && PathRegexp(`^/calendar/event/[0-9A-Fa-f]{8}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{4}-[0-9A-Fa-f]{12}/ics$`) `` | — | `clear-correlation` | `core` |
| `matrix` | `` Path(`/_matrix/client`) \|\| PathPrefix(`/_matrix/client/`) `` | 100 | `clear-correlation`, `matrix-clear-context`, `matrix-wire-version`, `matrix-identity`, `matrix-strip-cookie` | `core-private` |
| `matrix-stream` | `` Path(`/_matrix/client/unstable/io.alkemio.sync_stream`) \|\| PathPrefix(`/_matrix/client/unstable/io.alkemio.sync_stream/`) `` | 150 | `clear-correlation`, `matrix-clear-context`, `matrix-wire-version`, `matrix-identity`, `matrix-strip-cookie` | `core-private` |
| `matrix-options` | `` Method(`OPTIONS`) && (PathPrefix(`/_matrix/client/`) \|\| Path(`/_matrix/media/v3/upload`) \|\| Path(`/_matrix/media/r0/upload`)) `` | 210 | `clear-correlation`, `file-clear-actor`, `matrix-clear-context`, `matrix-wire-version`, `file-strip-credentials` | `core-private` |
| `matrix-media` | `` PathPrefix(`/_matrix/client/v1/media/`) \|\| Path(`/_matrix/media/v3/upload`) \|\| Path(`/_matrix/media/r0/upload`) `` | 200 | `clear-correlation`, `file-clear-actor`, `matrix-clear-context`, `matrix-wire-version`, `matrix-identity`, `file-strip-credentials` | `file` |
| `kratos-login` | `` Method(`POST`) && Path(`/ory/kratos/public/self-service/login`) `` | — | `clear-correlation` | `core` |
| `kratos` | `` PathPrefix(`/ory/kratos/public/`) `` | — | `kratos-prefix` | `kratos` |
| `hydra-revocation` | `` Method(`POST`) && Path(`/hydra/oauth2/revoke`) `` | 300 | `clear-correlation`, `hydra-revocation-path` | `core` |
| `hydra` | `` PathPrefix(`/hydra/`) `` | — | `hydra-prefix` | `hydra` |
| `collaboration` | `` PathPrefix(`/collab/`) `` | — | `clear-correlation`, `collaboration-clear-actor`, `collaboration-identity` | `collaboration` |
| `collabora` | `` PathPrefix(`/browser/`) \|\| PathPrefix(`/cool/`) \|\| Path(`/hosting/discovery`) \|\| Path(`/hosting/capabilities`) `` | — | — | `collabora` |
| `file` | `` PathPrefix(`/api/files/`) \|\| PathPrefix(`/api/storage/`) \|\| Path(`/api/private/rest/storage/file/by-reference`) `` | — | `clear-correlation`, `file-clear-actor`, `file-strip-cookie` | `file` |
| `file-download` | `` (Method(`GET`) \|\| Method(`HEAD`)) && (PathPrefix(`/api/files/`) \|\| Path(`/api/private/rest/storage/file/by-reference`)) `` | 200 | `clear-correlation`, `file-clear-actor`, `file-identity`, `file-strip-credentials` | `file` |
| `document-pdf` | `` Method(`GET`) && PathRegexp(`^/api/private/rest/document/[0-9A-Fa-f-]{36}/pdf$`) `` | — | `clear-correlation`, `file-clear-actor`, `file-identity`, `file-strip-credentials` | `file` |
| `wopi` | `` PathPrefix(`/wopi/`) `` | — | `clear-correlation`, `file-clear-actor`, `file-strip-cookie` | `file` |
| `wopi-actor` | `` Path(`/wopi/token`) \|\| PathRegexp(`^/wopi/files/[^/]+/lock-status$`) `` | 100 | `clear-correlation`, `file-clear-actor`, `file-identity`, `file-strip-cookie` | `file` |
| `file-legacy-document` | `` PathRegexp(`^/api/private/rest/storage/document/[0-9A-Fa-f-]{36}$`) `` | — | `clear-correlation`, `file-legacy-document` | `file` |
| `client` | `` PathPrefix(`/`) && !PathPrefix(`/rest/internal/`) && !PathPrefix(`/internal/`) && !PathPrefix(`/collab/`) && !PathPrefix(`/_matrix/federation/`) `` | 1 | — | `client` |

The `matrix-stream` router also sets `respondingTimeouts.readTimeout: 0s`, so the entry point's default 60-second read
timeout does not cut a [live sync stream](messaging-and-matrix.md#live-sync-stream); every other router keeps it.

| Middleware | Configuration |
|---|---|
| `clear-correlation` | headers: customRequestHeaders `X-Correlation-ID: ''` |
| `matrix-wire-version` | replacePathRegex: regex `^/_matrix/(client\|media)/r0/(.*)$`, replacement `/_matrix/${1}/v3/${2}` |
| `matrix-clear-context` | headers: customRequestHeaders `X-Alkemio-Request-Context: ''`, `X-Alkemio-Matrix-Identity: ''` |
| `matrix-identity` | forwardAuth: address `{{ env "DEV_CORE_PRIVATE_UPSTREAM" }}/internal/forward-auth/matrix`, trustForwardHeader `false`, preserveRequestMethod `false`, authResponseHeaders `X-Request-ID`, `X-Alkemio-Request-Context`, `X-Alkemio-Matrix-Identity`, addAuthCookiesToResponse `{{ env "OIDC_SESSION_COOKIE_NAME" }}` |
| `file-strip-credentials` | headers: customRequestHeaders `Cookie: ''`, `Authorization: ''`, `X-Alkemio-Matrix-Identity: ''` |
| `file-strip-cookie` | headers: customRequestHeaders `Cookie: ''` |
| `matrix-strip-cookie` | headers: customRequestHeaders `Cookie: ''` |
| `graphql-clear-context` | headers: customRequestHeaders `X-Alkemio-Request-Context: ''` |
| `graphql-identity` | forwardAuth: address `{{ env "DEV_CORE_PRIVATE_UPSTREAM" }}/internal/forward-auth/app`, trustForwardHeader `false`, preserveRequestMethod `false`, authResponseHeaders `X-Request-ID`, `X-Alkemio-Request-Context`, addAuthCookiesToResponse `{{ env "OIDC_SESSION_COOKIE_NAME" }}` |
| `graphql-upstream-path` | replacePath: path `/internal/app/graphql` |
| `file-legacy-document` | redirectRegex: regex `^(https?://[^/]+)/api/private/rest/storage/document/([0-9A-Fa-f-]{36})$`, replacement `${1}/api/files/${2}`, permanent `true` |
| `kratos-prefix` | stripPrefix: prefixes `/ory/kratos/public` |
| `hydra-revocation-path` | replacePath: path `/api/oidc/revoke` |
| `hydra-prefix` | stripPrefix: prefixes `/hydra` |
| `file-clear-actor` | headers: customRequestHeaders `X-Alkemio-Actor-Id: ''` |
| `file-identity` | forwardAuth: address `{{ env "DEV_CORE_PRIVATE_UPSTREAM" }}/internal/forward-auth`, trustForwardHeader `false`, authResponseHeaders `X-Request-ID`, `X-Alkemio-Actor-Id`, addAuthCookiesToResponse `{{ env "OIDC_SESSION_COOKIE_NAME" }}` |
| `collaboration-clear-actor` | headers: customRequestHeaders `X-Alkemio-Actor-Id: ''` |
| `collaboration-identity` | forwardAuth: address `{{ env "DEV_CORE_PRIVATE_UPSTREAM" }}/internal/forward-auth`, trustForwardHeader `false`, authResponseHeaders `X-Request-ID`, `X-Alkemio-Actor-Id`, addAuthCookiesToResponse `{{ env "OIDC_SESSION_COOKIE_NAME" }}` |

| Service | URL |
|---|---|
| `core` | `{{ env "DEV_CORE_UPSTREAM" }}` |
| `core-private` | `{{ env "DEV_CORE_PRIVATE_UPSTREAM" }}` |
| `client` | `{{ env "DEV_CLIENT_UPSTREAM" }}` |
| `kratos` | `http://kratos:4433` |
| `hydra` | `http://hydra:4444` |
| `collaboration` | `http://collaboration:4006` |
| `collabora` | `http://collabora:9980` |
| `file` | `http://file:4003` |

### 2. The operation

- **GraphQL.** The gqlgen handler (`internal/adapter/graphql/`) calls hand-written
  resolvers in `resolver/`, which delegate to application services in `internal/app/`. The
  services call ports implemented by the PostgreSQL adapter. Reads are shaped around whole
  pages: `subtree`, `walk`, `node` and `resolve` return a page's data in few round trips.
  List fields are Relay connections paged by keyset ([Spaces and content](spaces-and-content.md#connections)
  has the rules and each list's bound). Subscriptions run over the same endpoint.
- **Matrix.** `internal/adapter/matrixclient/` implements the client-server routes (sync,
  sliding sync, send, room state, read markers, typing, presence, devices, calls; media is File's) on
  top of the same application services and the same message rows. There is no separate
  homeserver ([Messaging and Matrix](messaging-and-matrix.md)).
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

Authorization is evaluated inside PostgreSQL; [Authorization](authorization.md) describes the
rules, the evaluator and how a verdict is reached. The parts that shape the architecture:

- **Rules are rows** under `db/seed/rules/`; the evaluator is the `authz_*` SQL in
  `db/schema.sql` plus the C extension `authz_v01_native` (`integration/authz/native/`), which
  is why the database needs the project's PostgreSQL image.
- **Transactions are bound to an actor.** Before a transaction does any work, the
  PostgreSQL adapter sets the acting and requesting actor as transaction-local settings
  (`app.actor`, `app.requester`) in `internal/adapter/postgres/scope/`. A transaction
  cannot be re-bound to a different actor.
- **Go consumes verdicts.** The guard (`internal/app/guard.go`) returns one boolean per
  target and privilege for the bound subject. Only the paths listed in
  `tools/gates/authz-single-path.tsv` (the sqlc queries and page-query templates, the
  guard, the schema and its checks) call the evaluator; a source gate refuses any other
  caller.
- **Other services ask Core.** File and Collaboration call `POST /internal/authz/file` and
  `POST /internal/authz/entity` on Core's internal listener, naming the actor; File's Matrix
  media routes ask `/internal/matrix/media/*` instead.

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
| `internal/adapter/kratos/`, `kratoscapture/`, `hydra/`, `smtp/`, `push/`, `imaging/`, `collab/`, `trust/`, `geoapify/` | Outbound adapters | Identity and OAuth admin APIs, the Kratos capture source, mail, push providers, libvips, calls to Collaboration and the signing routes, geocoding |
| `internal/search/`, `internal/reporting/` | Application | Search reconciliation and contribution reporting consumers |
| `internal/bootstrap/` | Application | The idempotent seed Core runs at startup |
| `internal/fileref/` | Application | Finding and rewriting managed file locators in saved content |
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
| 1 | `make gen-migration` | `db/schema.sql` and the row files under `db/seed/` | The seed section of `db/schema.sql` and the bootstrap catalogue |
| 2 | `make gen-registry` | The same row files | `internal/kind/registry.gen.go` |
| 3 | `make gen-privileges` | The `authz_privilege` enum in `db/schema.sql` | `internal/domain/credential/privilege.gen.go` |
| 4 | `make gen-connections` | `cmd/tools/gen-connections/manifest.txt` | `internal/adapter/graphql/schema/connections.gen.graphql` |
| 5 | `make sqlc` | `migrations/` (schema) and `internal/adapter/postgres/queries/*.sql` | `internal/adapter/postgres/sqlc/` |
| 6 | `make gqlgen` | `internal/adapter/graphql/schema/*.graphql` and `gqlgen.yml` | `internal/adapter/graphql/generated/generated.go`, `model/models_gen.go` |

How the steps connect:

- **Schema to migration.** `db/schema.sql` is the source. `gen-migration` renders the
  declaration rows from the TSV files in `db/seed/` into a marked section of that file.
  The next numbered up migration (`migrations/NNNN_name.up.sql`) carries each schema or
  declaration change to existing databases; released migrations are never edited, and
  `make schema-check` proves that the chain produces what `db/schema.sql` and `db/seed/`
  describe ([Development](development.md)).
- **Migration to database.** The `migrations` package embeds the SQL files and stamps the
  database with a fingerprint that digests every migration body. The migrator applies
  missing versions in order, committing each body, fingerprint and version row together.
  Core compares the stamp with its embedded fingerprint and refuses to start on a mismatch.
- **Migration to sqlc.** `sqlc.yaml` parses the schema from `migrations/`, so the queries
  are type-checked against exactly what a database contains. `make sqlc` first expands the
  page-read templates in `internal/adapter/postgres/page_queries/` into `queries/`
  (`cmd/tools/gen-page-reads`), then runs `sqlc generate`.
- **SDL to gqlgen.** The Relay `*Connection` and `*Edge` types are generated from the
  manifest, never written by hand. `make gqlgen` runs the pinned generator through
  `tools/gqlgen`, which patches the pinned templates by exact, counted string edits. One of
  them builds an object's `@defer` group only when one of its fields is deferred; the pinned
  release builds it for every object of every list (#54). Resolvers are hand-written:
  `resolver.Resolver` must satisfy the generated `ResolverRoot` interface, so a schema change
  without a resolver is a compile error.
- **Enum to privileges.** `gen-privileges` writes one accessor function per label of the
  `authz_privilege` enum (`credential.PrivilegeRead()` returns `READ`). The `credential.Privilege`
  type's field is unexported, so the guard (`Guard.CheckPrivilege`, `CheckPrivileges`,
  `checkVisibleAction`) accepts only a value from an accessor, or a label decoded by
  `credential.ParsePrivilege`; a privilege the schema does not declare does not compile, and
  because the accessors are functions rather than variables no caller can reassign one.

To change the schema, edit `db/schema.sql` or a row file under `db/seed/`, add the next
migration, run `make generate`, and apply it to the development database with
`make migrate-up MIGRATE_TIMEOUT=30s`. `make check-gates`, `make schema-check` and `make test`
(which needs `DATABASE_URL`, `NATS_URL` and `REDIS_ADDR`) verify the result; the
`change-schema` skill walks through it.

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
