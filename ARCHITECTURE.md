# Alkemio backend architecture

This is a short overview. [docs/architecture.md](docs/architecture.md) is the full description, and the other
pages in [docs/](docs/README.md) cover each area in depth.

## Services

The repository is one Go module that builds three long-running services and two tools.

- **Core** (`cmd/core`) owns domain intents, GraphQL, identity and session orchestration, the Matrix
  client-server routes, the MCP endpoint, notifications, and the outbox relay and its consumers.
- **File** (`cmd/file`) owns blob upload and download, image normalization, previews, PDF rendering and WOPI. The
  WOPI service and the document-signing trust gateway run inside this binary as libraries.
- **Collaboration** (`cmd/collaboration`) owns the Yjs document runtime for whiteboards and memos.
- The **migrator** (`cmd/tools/migrate`) and **Kratos capture** (`cmd/kratos-capture`) are
  run-to-completion tools. The retired one-time importer (`cmd/importer`) stays in the tree for
  reference and is not built.

The project runs, but does not implement, Traefik, PostgreSQL, NATS JetStream, Redis, Ory Kratos, Ory Hydra,
Collabora Online and, optionally, Elasticsearch, LiveKit and a geocoding service. There is no separate Matrix homeserver: Core serves
the client-server subset itself, from the same message rows that the rest of the application uses.

See [Processes and images](docs/architecture.md#processes-and-images) and
[External components](docs/architecture.md#external-components).

## State

Core and File keep no durable state of their own. They coordinate through PostgreSQL and Redis. PostgreSQL is
the system of record. Redis holds shared state that may expire, such as sessions. Messages are rows in
PostgreSQL. Collaboration is the one stateful service: document rooms live in memory while clients are connected.

File bytes live in storage targets, declared as rows of the `storage_target` table.

See [Data stores and brokers](docs/architecture.md#data-stores-and-brokers).

## Request flow

1. **Admission.** For each identity-bearing route the gateway calls a ForwardAuth endpoint on Core's internal
   listener once per request ([gateway routing](docs/architecture.md#gateway-routing)). Core
   resolves the caller and returns the identity as a header on the forwarded request. Downstream handlers use
   that identity and do not validate the session again.
2. **Operation.** GraphQL resolvers delegate to application services in `internal/app/`, which call ports
   implemented by the PostgreSQL adapter. The Matrix routes use the same services. File and Collaboration take
   the actor from the admission header and ask Core for a verdict.
3. **Authorization.** Every operation on domain data runs in a database transaction bound to the acting actor.
   The verdict is computed there.

Core's internal endpoints are not reachable through the public gateway.

See [Request flow](docs/architecture.md#request-flow).

## Authorization

Authorization is evaluated inside PostgreSQL. Rules are rows; the initial rows come from `db/seed/rules/`. The
evaluator is SQL in `db/schema.sql` plus the native extension in `integration/authz/native/`. Application code
asks for verdicts and consumes them. It does not compute access on its own. File and Collaboration hold no
authorization state and ask Core.

See [docs/authorization.md](docs/authorization.md).

## Data model

Every entity is a row in one entity tree. Entity types, kinds and attributes are declared as rows under
`db/seed/`, and per-kind behaviour lives in Go handlers under `internal/kind/`.

See [docs/data-model.md](docs/data-model.md).

## Events

An intent commits its outbox rows in the same transaction as its domain state. Core relays them to NATS
JetStream, where consumers handle activity, notifications, search indexing and contribution reporting.

See [docs/events-notifications-search.md](docs/events-notifications-search.md).

## Code layout

The root module follows a ports-and-adapters layout:

| Path | Layer |
|---|---|
| `cmd/` | Composition roots: startup, wiring, listeners |
| `internal/domain/`, `internal/kind/` | Domain types and per-kind handlers |
| `internal/app/` | Application services and the ports they call |
| `internal/adapter/` | Inbound adapters (GraphQL, HTTP, Matrix) and outbound adapters (PostgreSQL, NATS, Redis, storage and others) |
| `internal/config/` | Configuration loading |

Handwritten code in `internal/app/` does not import an adapter. `internal/domain/` and `internal/kind/` import
neither adapters nor `internal/app/`.

See [Code layout](docs/architecture.md#code-layout) and [Code generation](docs/architecture.md#code-generation).
