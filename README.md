# Alkemio Server (Go)

[![CI](https://github.com/alkem-io/server-go/actions/workflows/ci.yml/badge.svg?branch=develop)](https://github.com/alkem-io/server-go/actions/workflows/ci.yml?query=branch%3Adevelop)
[![Nightly API tests](https://github.com/alkem-io/test-suites/actions/workflows/nightly-build-trigger.yml/badge.svg?branch=develop&event=schedule)](https://github.com/alkem-io/test-suites/actions/workflows/nightly-build-trigger.yml?query=branch%3Adevelop+event%3Aschedule)

The backend of the [Alkemio](https://github.com/alkem-io) platform, written in Go.

It is one Go module (`github.com/alkem-io/server-go`) that serves:

- a GraphQL API for domain reads and writes;
- a subset of the Matrix client-server API for messaging;
- an MCP endpoint;
- file upload and download, and WOPI for office documents;
- real-time co-editing of whiteboards and memos.

Authorization is evaluated inside PostgreSQL by SQL functions and a native extension. Reliable side effects go
through a transactional outbox and NATS JetStream consumers.

The module builds three services and two tools:

| Binary | Source | Role |
|---|---|---|
| Core | `cmd/core` | GraphQL, sessions and OIDC, Matrix routes, MCP, notifications, outbox relay |
| File | `cmd/file` | File storage, previews, WOPI, document signing |
| Collaboration | `cmd/collaboration` | Yjs co-editing of whiteboards and memos |
| Migrator | `cmd/tools/migrate` | Applies the embedded, numbered database migrations |
| Kratos capture | `cmd/kratos-capture` | Installs and verifies identity-change capture in the Kratos database |

See [ARCHITECTURE.md](ARCHITECTURE.md) for an overview and [docs/architecture.md](docs/architecture.md) for the
full description.

## Prerequisites

- Go, at the version of the `go` directive in `go.mod`.
- Docker with Compose and buildx.
- GNU Make, Bash, Python 3 and Git.
- For code generation and linting: sqlc and golangci-lint v2 on `PATH`. gqlgen runs through `go run`.
- For building or testing the image-processing code (`vips` build tag): libvips, `pkg-config` and a C compiler.
- For the web client: a checkout of [client-web](https://github.com/alkem-io/client-web) with Node.js and pnpm.

The database is PostgreSQL 18 with the native authorization extension in `integration/authz/native/`. A stock
PostgreSQL image cannot load the schema. The local stacks build the right image.

[docs/development.md](docs/development.md#prerequisites-and-toolchain) lists the tools and where their versions
are pinned.

## Quick start

```sh
git clone https://github.com/alkem-io/server-go.git
cd server-go
make dev-up
```

`make dev-up` starts the dependent services in Docker (Traefik, PostgreSQL, NATS, Redis, Elasticsearch, Kratos,
Hydra, a mail inbox, Collabora and LiveKit), migrates the development database, builds Core and runs it on the
host, creates verified development accounts, and starts the File and Collaboration containers and a mock of the
document-signing provider.

- The gateway serves plain HTTP at `http://localhost:3000`.
- The mail inbox is at `http://localhost:8025`.
- The password of the development accounts is the `DEV_ACCOUNT_PASSWORD` entry in `deploy/dev/dev.env`.

Ctrl-C stops Core. `make dev-down` stops the containers.

To use the web client, run it on the host from a `client-web` checkout:

```sh
pnpm install --frozen-lockfile
VITE_APP_ALKEMIO_DOMAIN=http://localhost:3000 \
VITE_APP_MATRIX_HOMESERVER_URL=http://localhost:3000 \
VITE_APP_LIVEKIT_SERVICE_URL=http://localhost:${DEV_CALLS_PORT:-7843} \
pnpm start --port 3001 --strictPort
```

Other ways to run the system:

| Command | Effect |
|---|---|
| `make dev-up-containerized` | Everything in Docker, including Core and a client built from `../client-web`. Stop with `make dev-down-containerized`. |
| [`deploy/local`](deploy/local/README.md) | A self-contained Compose project with its own ports and volumes, including the web client. Runs all in Docker, or with Core and the client on the host. |
| `make run` | Core alone, from source, with the configuration named by `ALKEMIO_CONFIG_PATH`. |

Use one development mode at a time. Settings for the `make dev-up` stack are in `deploy/dev/dev.env` and
`deploy/dev/oidc.env`. [docs/development.md](docs/development.md#starting-a-local-stack) describes the stacks
in detail.

## Configuration

Core, File and Collaboration read one YAML file named by `ALKEMIO_CONFIG_PATH`. Each service reads the `shared`
section and its own section. Environment variables override the file, and omitted settings use built-in
defaults. The root [alkemio.yml](alkemio.yml) is the development file, and the local stacks use it by default.

See [docs/development.md](docs/development.md#configuration).

## Build, test and check

```sh
make build          # build the active packages
make generate       # all code generators, in dependency order
make lint           # go vet and golangci-lint
make check-gates    # source gates that need no database
make schema-check   # apply the migrations to a throwaway PostgreSQL, compare with db/schema.sql, run the guard checks
make test           # full suite with the race detector
```

`make test` needs live services. Set `DATABASE_URL` (a migrated PostgreSQL with the native extension),
`NATS_URL` (NATS with JetStream) and `REDIS_ADDR`.

A schema change edits `db/schema.sql` or a row file under `db/seed/` and adds the next numbered up migration
in `migrations/`; released migrations never change (the `change-schema` skill walks through it). The migrator
applies each pending version in its own transaction. Core refuses to start on a database that is not migrated
to the latest embedded version.

[docs/development.md](docs/development.md) covers every Makefile target, the generators, the database lifecycle,
the quality gates and CI.

## Repository layout

| Path | Contents |
|---|---|
| `cmd/` | Composition roots of the services and tools; `cmd/tools/` holds the generators and source checks |
| `internal/` | The application: `domain/`, `kind/`, `app/`, `adapter/`, `config/` and supporting packages |
| `db/` | The canonical schema (`db/schema.sql`), seed row files (`db/seed/`) and guard checks |
| `migrations/` | The numbered up migrations and their runner |
| `integration/authz/native/` | The native PostgreSQL authorization extension and its image |
| `deploy/` | Compose stacks for development (`dev/`, `local/`, `poc/`), the Elasticsearch search key and historical importer scripts (`import/`) |
| `scripts/`, `tools/gates/` | Build, lint, CI and source-gate scripts |
| `bench/` | Seed loader and client fixtures for the proof-of-concept stack |
| `docs/` | Documentation |

Parts of `cmd/file` and `cmd/collaboration` are imported from other Alkemio repositories.
[cmd/file/IMPORTED.md](cmd/file/IMPORTED.md) and [cmd/collaboration/IMPORTED.md](cmd/collaboration/IMPORTED.md)
record their origin.

## Documentation

Start at the [documentation index](docs/README.md). It covers the architecture, the data model, authorization,
actors and membership, spaces and content, files and documents, messaging and Matrix, events, notifications and
search, identity and sessions, and development.

The GraphQL schema is in [internal/adapter/graphql/schema](internal/adapter/graphql/schema).

## Contributing

[GOVERNANCE.md](GOVERNANCE.md) lists the checks CI runs and how a pull request is reviewed and merged.
[AGENTS.md](AGENTS.md) holds the design rules reviews enforce, with their reasons; it is written for AI coding
agents and applies to everyone. A pull request that changes behaviour updates the docs that describe it.

## Licence

Licensed under the European Union Public Licence v. 1.2. See [LICENSE](LICENSE).
