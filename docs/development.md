# Development and operations

This page describes how to build, run, test and ship the Alkemio Go server (module
`github.com/alkem-io/server-go`). It covers the toolchain, the local stacks, configuration, the Makefile, the
code generators, the database lifecycle, the legacy importer, the quality gates, CI, the container images and
the Go conventions the checks enforce.

One module ships five binaries: Core (`cmd/core`, the API server), File (`cmd/file`), Collaboration
(`cmd/collaboration/cmd/server`), the migrator (`cmd/tools/migrate`) and the Kratos capture installer (`cmd/kratos-capture`).

## Prerequisites and toolchain

| Tool | Version source | Needed for |
|---|---|---|
| Go | the `go` directive in `go.mod` | everything |
| Docker with Compose and buildx | — | local stacks, `make schema-check`, image builds |
| GNU Make, Bash, Python 3, Git | — | Makefile recipes, `scripts/`, `tools/gates/` |
| `psql` (PostgreSQL 18 client) | — | `make migrate-version`, schema checks against an external database |
| sqlc | pinned in `scripts/ci/check.sh` (`sqlc` case) | `make sqlc` |
| gqlgen | pinned in `go.mod`, run through `tools/gqlgen` | `make gqlgen` |
| golangci-lint v2 | pinned in `scripts/ci/check.sh` and `.github/workflows/ci.yml` | `make lint`, `make vips-check` |
| libvips with HEIF, JPEG XL and Poppler support, `pkg-config`, a C compiler | — | building or testing `cmd/file` and `internal/adapter/imaging` with the `vips` build tag |

gqlgen needs no separate installation: `make gqlgen` runs it with `go run`. sqlc and golangci-lint must be on
`PATH`.

Core, Collaboration and the migrator build with `CGO_ENABLED=0`. Code that needs libvips is behind the `vips`
build tag, so `make build` works without libvips installed. To build the tagged code, set `CGO_ENABLED=1`
and pass `-tags vips` (on Alpine also `musl`, as in the `Dockerfile`).

The database is PostgreSQL 18 with a native authorization extension, `authz_v01_native`, whose sources live in
`integration/authz/native/` (`kernel.c`, the extension SQL and a `Dockerfile` that builds PostgreSQL with the
extension). `db/schema.sql` creates the extension, so a stock PostgreSQL image cannot load the schema. The
local stacks build the right image for you.

## Starting a local stack

There are two Compose-based stacks. Both start from an empty database.

### `make dev-up` (`deploy/dev`)

`make dev-up` runs `scripts/dev-up.sh`, which does five things in order:

1. Starts the dependent services from `deploy/dev/compose.yml` and waits for
   them: Traefik (gateway), PostgreSQL with the native extension, NATS, Redis,
   Elasticsearch, Ory Kratos, Ory Hydra, a development mail inbox, Collabora
   and LiveKit with its helper containers.
2. Runs `make migrate-up` against the development database.
3. Builds Core into `bin/alkemio-server` and starts it on the host in the
   foreground.
4. Runs the `dev-accounts` Compose service, which creates verified development
   accounts.
5. Starts the File and Collaboration containers and a mock of the document
   signing provider.

Ctrl-C stops Core; the containers keep running. `make dev-down` (or `make dev-down-containerized`) removes
them.

| Target | Effect |
|---|---|
| `make dev-up` | Services in Docker, Core on the host. |
| `make dev-up-containerized` | Adds `deploy/dev/compose.containerized.yml`: everything in Docker, including Core. |
| `make dev-qa-up`, `make dev-qa-core`, `make dev-qa-down` | Run `deploy/dev/qa-host.sh`, a variant that restores a data snapshot before Core starts. It needs a snapshot bundle that is not part of this repository. |
| `make run` | Runs Core alone from source (`go run ./cmd/core`) with `ALKEMIO_CONFIG_PATH`. |

Settings for this stack are in `deploy/dev/dev.env` (ports, URLs, development credentials) and
`deploy/dev/oidc.env`; `deploy/dev/load-env.sh` loads both. The gateway listens on `DEV_HTTP_PORT` (default
3000), Core on `PORT` (default 8080) and the mail inbox UI on `DEV_MAIL_UI_PORT` (default 8025). The password
of the development accounts is the `DEV_ACCOUNT_PASSWORD` entry in `deploy/dev/dev.env`.

Set `DEV_REUSE_IMAGES=1` to skip rebuilding the locally built images.

### `deploy/local`

`deploy/local` is a self-contained Compose project named `phoenix-local` with its own ports, volumes and
network. It also runs the web client, built from a sibling checkout of `client-web`. `deploy/local/README.md`
is the full guide; in short:

In Docker mode, `docker compose -f deploy/local/compose.yml up -d --build --wait` runs everything in
containers. In host mode, add `-f deploy/local/compose.host.yml` and start Core and the client with
`deploy/local/run-core.sh` and `deploy/local/run-client.sh`.

`deploy/local/update.sh` pulls, migrates and restarts the stack. Elasticsearch is opt-in through the Compose
profile `search`.

`deploy/import` holds the restore of the sealed f155 legacy archive with its replay and curation SQL, and
`deploy/elasticsearch` the API key definition for the search alias and its indices.

## Configuration

All configuration is read at startup by `internal/config`. There are two sources:

1. A YAML file named by `ALKEMIO_CONFIG_PATH`. The repository root holds a
   working example, `alkemio.yml`, which the Makefile and the development
   stacks use by default.
2. Environment variables.

The YAML file is one document with up to four top-level sections: `shared`, `core`, `file` and
`collaboration`. Each service reads `shared` and its own section (`OpenInputs` in
`internal/config/deployment.go`). The importer reads the `core` section.

Rules the loader applies:

- A setting's environment variable is its YAML key in upper case
  (`database_url` and `DATABASE_URL`). When both are set, the environment
  variable wins.
- An omitted setting takes its built-in default.
- An unknown key in a service section fails startup. The accepted keys per
  service are listed in `serviceSettings` in `internal/config/deployment.go`.
- A YAML `null` fails startup, except for a small set of optional fields under
  `core.public` and the bucket of a bootstrap storage target.
- The file must contain exactly one YAML document.

The development values of every variable are in `deploy/dev/dev.env`.

### Tracing and metrics

Tracing is off unless `OTEL_EXPORTER_OTLP_ENDPOINT` is set (`StartTracing` in
`internal/config/tracing.go`). When it is set, Core, File and Collaboration export OpenTelemetry
spans over OTLP/HTTP. The standard `OTEL_*` variables configure the exporter, the sampler and
the resource attributes. The default service names are `phoenix-core`, `phoenix-file` and
`phoenix-collaboration`. A log record written inside a traced request carries its `trace_id`.

Core serves Prometheus metrics at `/metrics` (`cmd/core/metrics.go`): request durations, the Go
runtime, the database pool, and `core_outbox_oldest_pending_seconds`, the age of the oldest
unpublished outbox event.

### Geocoding

Geocoding is off unless `GEOAPIFY_ENABLED` is true. It then requires `GEOAPIFY_API_KEY`.
`GEOAPIFY_GEOCODE_REST_ENDPOINT` overrides the endpoint and must be an absolute HTTPS URL
(`internal/config/geocoding.go`).

## Makefile targets

Run `make <target>` from the repository root.

| Target | What it does |
|---|---|
| `build` | `go build ./...`. |
| `run` | Runs Core from source with `ALKEMIO_CONFIG_PATH`. |
| `test` | The full test suite with the race detector, then the Python tests under `bench/etl`. Requires live services (see [Tests](#tests)). |
| `test-coverage`, `check-coverage` | The suite with a coverage profile; `check-coverage` also applies the ratchet. |
| `test-collaboration` | Builds the File binary and runs the Collaboration round-trip integration test against it. |
| `test-collaboration-e2e` | Installs the JavaScript client's packages and runs the `e2e`-tagged Collaboration tests; fails when one is skipped. Needs Node. |
| `lint` | `go vet` and golangci-lint through `scripts/lint-go.py`. |
| `generate` | All generators in dependency order: `gen-migration`, `gen-registry`, `gen-privileges`, `gen-connections`, `sqlc`, `gqlgen`. |
| `drift-checks` | Fails when any generated file differs from what its generator produces. |
| `check-gates` | All source gates that need no database. |
| `check-gate-selftests` | Unit tests of the gate scripts in `tools/gates`. |
| `schema-check` | Compares the applied migrations with the schema and seed rows in a disposable database, then runs the guards. |
| `vips-check` | Builds, vets, lints and tests the `vips`-tagged code with CGO. |
| `migrate-up` | Applies pending embedded migrations. Requires `MIGRATE_TIMEOUT` (for example `30s`) and uses `DATABASE_URL`. |
| `migrate-version` | Prints the version and dirty flag from `schema_migrations`. |
| `migrate-down`, `migrate-down-all`, `migrate-create` | Refused. Write the next numbered up SQL file by hand. |
| `docker`, `docker-collaboration`, `build-collaboration` | Build the Core image, the Collaboration image and the Collaboration binary. |
| `dev-up`, `dev-down` and variants | The development stack, described above. |
| `poc-seed`, `poc-fixtures` | Load the proof-of-concept seed and client fixtures from `bench/etl` and `bench/fixtures`. |

## Code generators

Generated files are never edited by hand. Change the source, run the generator, and commit both.

| Generator | Source of truth | Output |
|---|---|---|
| `make gen-migration` (`cmd/tools/gen-migration`) | `db/schema.sql`, the TSV row files under `db/seed/`, `db/seed/platform/bootstrap/` | the seed section inside `db/schema.sql` and `internal/bootstrap/catalog.gen.go` |
| `make gen-registry` (`cmd/tools/gen-registry`) | row files under `db/seed/` (post kinds, attribute types, entity types) | `internal/kind/registry.gen.go` |
| `make gen-privileges` (`cmd/tools/gen-privileges`) | the `authz_privilege` enum in `db/schema.sql` | `internal/domain/credential/privilege.gen.go` (one `credential.Privilege` accessor function per label) |
| `make gen-connections` (`cmd/tools/gen-connections`) | `cmd/tools/gen-connections/manifest.txt`, one paginated type name per line | `internal/adapter/graphql/schema/connections.gen.graphql` (Relay connection and edge types) |
| `make sqlc` | `internal/adapter/postgres/page_queries/*.sql.in` and `*.sql.tmpl` (rendered first by `cmd/tools/gen-page-reads` into `queries/`), `internal/adapter/postgres/queries/*.sql`, the schema in `migrations/` | `internal/adapter/postgres/sqlc/` |
| `make gqlgen` (`tools/gqlgen`, configured by `gqlgen.yml`) | `internal/adapter/graphql/schema/*.graphql` | `internal/adapter/graphql/generated/generated.go`, `internal/adapter/graphql/model/models_gen.go` |

Add the migration SQL before running `make generate`. sqlc reads the migration files and gqlgen reads the
generated connection types.

### Drift check

`make drift-checks` proves that generated code is current. It runs `gen-migration -check` and `gen-privileges -check`,
regenerates the connection schema, the sqlc output and the gqlgen output, and fails on any `git diff` in the generated paths.
CI runs the same target.

## Database lifecycle

### Append-only migrations

`db/schema.sql` is the canonical schema. It holds the DDL (tables, types, functions, triggers, the native
extension) and a generated seed section between the markers `-- BEGIN GENERATED SEED` and `-- END GENERATED
SEED`.

`make gen-migration` renders the seed section from the row files in `db/seed/` and refreshes the bootstrap
catalogue. For a structural or declaration change, update those sources and add the next numbered
`migrations/NNNN_description.up.sql` file. Keep released migrations byte-for-byte unchanged. Put a new enum
label and the first SQL that uses it in two successive migrations so PostgreSQL can commit the label first.

### Seed tables in `db/seed`

The row files are tab-separated, one file per table or vocabulary:

| Directory | Contents |
|---|---|
| `db/seed/types` | Entity types, their configuration and allowed hierarchy, post kinds, template kinds. |
| `db/seed/attributes` | Attribute types, fact types, lifecycle states and transitions, choice sets. |
| `db/seed/platform` | The platform's root rows: entities, profiles, agents, credentials, licence plans, reserved handles, retention policies. |
| `db/seed/rules`, `db/seed/rules-vocab` | The authorization rule set (grant rules, criteria, predicates, condition groups, inheritance, implications, eligibility rules, path steps) and its vocabularies. |
| `db/seed/platform/bootstrap` | Inputs of the Go seed that Core runs at start. |

`db/seed/inventory.tsv` lists every table and says whether its rows come from the migration (`migrate`), are
created at run time (`instance`) or both.

### Applying the migration

```sh
make migrate-up DATABASE_URL='postgres://…' MIGRATE_TIMEOUT=30s
```

This runs `cmd/tools/migrate`, which applies the migrations embedded in the `migrations` package through
golang-migrate. The same binary is shipped as the `migration` image.

Each version commits its SQL, clean version row and cumulative SHA-256 fingerprint in one transaction
(`migrations/runner.go`). A failed version leaves the last committed version intact so the migrator can be
retried. Run migrations before starting the new Core. Core verifies the fingerprint in the `public` schema
comment against its embedded chain and refuses to start on a mismatch.

### The Go seed in Core

The migration holds the schema and the declaration rows. Initial data is created by Go code in
`internal/bootstrap`, which Core runs at every start before it serves. The steps run in a fixed order, and
each creates its item only when it is absent: storage targets from the configuration, the platform assistant,
the platform's default templates, the host organization, the classification pack, the guidance virtual
contributor, bootstrap users and their platform roles, the administrator's roles on the host organization, the
licence plan catalogue, the platform application form and a default space.

A failing step stops startup. Extra bootstrap users can be listed in the configuration
(`bootstrap.extra_users` in the `core` section, or a file named by `BOOTSTRAP_EXTRA_USERS_CONFIG`); Core
rejects that list in production mode.

## Legacy data importer

The legacy importer (`cmd/importer`) was retired after the production migration and is kept for historical reference.

The source is a PostgreSQL copy of a legacy Core database at 144 or more TypeORM migrations. It can be a restore of
a capture or of a distilled capture; the dev and acceptance imports use a distilled one, whose dropped rows never
reach the receipt. The import writes to its source (the space preparation, the whiteboard and memo preparation and
the migration map), so give each run a copy of its own. `importer import` takes an empty target database and runs
its migration. Flags name files holding the source and target connection strings, storage configuration and
encryption keys (see `cmd/importer/actors/command.go`).

The scripts in `deploy/import` fit one source only. `restore-f155.sh` restores the sealed acceptance archive and
brings it from 140 to 144 migrations with `f155-replay.sql`. `post-details-source-preparation.sql` then curates
that archive's phase names: it checks that archive's exact counts and stops on any other source. Do not run it on
another capture; the importer's classification refuses a flow-state tag that names no state of its flow
(`classify/rules/tagset.sql`).

Virtual contributors can carry encrypted settings: an assistant id or an API key. When any does, pass
`--legacy-encryption-key-file` with mode `0600`. The file holds the 32 raw bytes obtained by base64-decoding
legacy's `ENCRYPTION_KEY` or the default `security.encryption_key` from its `alkemio.yml`. The importer reseals
API keys with those same bytes. Set Core's `ENCRYPTION_KEY` to the same base64 value that legacy used.

Pass `--kratos-database` or set `KRATOS_DATABASE_URL` to the migrated Kratos database the environment will serve.
If the run restores a Kratos archive, restore and run Kratos migrations before `importer import`. The importer keeps
imported authentication-ID bindings, otherwise links the newest matching identity by lowercased email, and deletes the
remaining identities. Production uses the same invocation and points it at that migration's Kratos database.

The import runs as an ordered list of families defined in `cmd/importer/cmd/registry.go`: actors, spaces,
catalogues, templates, accounts, membership, credentials, posts, rooms, audit entries, profiles, files, room
history, notifications, API keys and final content rewrites. Each family has its own package under
`cmd/importer/`. The run writes a private report (`--out`) with counts and the identifiers of skipped or altered
rows, and prints each area's counts and refusal counts, without identifiers, to standard output for the job log.

Before the families, `importer import` runs the whiteboard and memo preparation when the source has no
`import_preparation.document_rewrite` table: it runs `node` on `cmd/importer/offline/wb-rehome/rehome.cjs`, which
reads every whiteboard and memo body under its legacy key and records the embedded images each document uses.
Without that record, every embedded image would be dropped as unused. The preparer also removes each reference to a
file that can never exist: one whose legacy file record is absent, or whose object the complete volume and replica
inventories (or the pre-migrated mapping's `missing` status) prove absent. The import gives the preparer the list of
those keys; an incomplete inventory or a read error fails the import as before. A whiteboard keeps the image element,
which Excalidraw draws as its missing-image placeholder; a memo image becomes its alt text; external URLs are kept.
`FIL03/<kind>_removed_image_refs` counts the removed references by reason, and the private receipt names the documents.

`--document-preparer` names the script; the default is `/opt/wb-rehome/rehome.cjs`, where the importer image carries
it with Node. To run from a checkout, run `npm ci` in that directory and pass
`--document-preparer cmd/importer/offline/wb-rehome/rehome.cjs`. If Node or the script is missing or the preparer
fails, the import stops before it touches the target. A preparation table that already exists is used as it is.

Chats are imported as far as they are valid (`cmd/importer/rooms/`). A group chat is kept while it has at
least one member and a non-empty title; a title that is too long is shortened and reported. When the legacy
data holds several direct-message rooms for the same pair of users, they become one conversation: the oldest
room is kept, every source room maps to it, and their histories are merged in time order, with a reply, edit
or redaction never placed before the message it refers to. Merged rooms are listed in the report.

The importer normalizes images the same way the File service does, so it is built with the `vips` tag.

### Import using pre-migrated storage

Use `--pre-migrated-storage-config` in place of `--legacy-storage-file`. Supply the native targets through
`--file-storage-config` in either mode. The operator config has `manifest_file`, `mapping_dsn_file`, `capture_id`,
and optional `legacy_origins` for resolving links. Set `capture_id` to the final legacy Core capture's exact name,
such as `acceptance-20260101T000000Z`. Relative manifest and DSN file paths are resolved from the operator config.
The auxiliary database grants the importer read access to `file_migration.name_map`.

The manifest is JSON with `version: 1`, `capture_id`, `mapping_sha256`, the `ready` and `missing` row counts,
and `targets` in the same format as the existing target list. Copy the bulk data ahead of cutover, then reconcile
the final delta against the legacy database capture being imported. Publish the manifest once every target is
complete. Keep the seal and the prepared objects immutable across import retries. The importer compares the
destination names, adapter kinds, roots/endpoints and buckets with the manifest. Reads use the configured target order.

`file_migration.name_map` has the following columns.

| Column | Meaning |
| --- | --- |
| `legacy_key text PRIMARY KEY` | Exact legacy SHA3-256 name or CIDv0 key. Include legacy objects covered by the current import inventory, even without a file row, and explicitly account for final capture file keys with no bytes. |
| `status text NOT NULL` | `ready` after every target is verified. `missing` after complete legacy inventories establish absence. |
| `sha256 bytea` | The 32-byte digest of the stored bytes. The object lives at `aa/bb/<sha256-hex>` on each target. |
| `size_bytes bigint` | Byte count of the stored data. |
| `is_svg boolean` | Apply the importer's existing SVG sniff to the first 3072 bytes of the data stored on the target. |
| `legacy_sha3_matches boolean` | For SHA3 names, record whether the old name matched the data. A mismatch is admissible for a volume object. Use null for CIDv0 objects. |

Copy volume objects as stored and use verified plaintext from legacy replicas. For `missing`, leave the digest,
size, SVG result and SHA3 observation null. The manifest hash is the lowercase SHA-256 of exactly this PostgreSQL
COPY text stream, which encodes the binary digest as lowercase hex for transport.

```sql
COPY (
  SELECT legacy_key,status,encode(sha256,'hex'),size_bytes,is_svg,legacy_sha3_matches
  FROM file_migration.name_map ORDER BY legacy_key COLLATE "C"
) TO STDOUT WITH (FORMAT text);
```

The importer registers the ready blobs and marks their replicas present in the file import transaction. The bulk
path uses the mapping without downloading, hashing or copying ready objects. Confirmed missing objects follow
the existing missing-bytes disposition. A missing map entry for a SHA3 or CIDv0 key used in the import, a seal
mismatch, or an invalid ready row fails the run. The report counts prepared keys in the existing legacy inventory
categories and counts distinct reused blobs under `EXT02/pre_migrated_unique_blobs`.

With prepared storage, the import first stages the document bodies from the prepared replicas into a private
temporary directory for the preparer. The import is one command:

```sh
importer import --source-dsn-file source.dsn --target-dsn-file target.dsn \
  --kratos-database "$KRATOS_DATABASE_URL" \
  --file-storage-config targets.json --pre-migrated-storage-config prepared.json --out receipt.json
```

The separate steps remain valid as a manual alternative: `importer stage-document-snapshots` with the same source DSN,
storage targets and prepared config and `--out-dir snapshot-bodies`, then `node rehome.cjs source.dsn source.dsn
snapshot-bodies prepared.json`, then the import above. Run by hand without the key list, the preparer removes
only references to files with no legacy record.

Pass the usual capture-specific Synapse and encryption inputs when needed. A ready snapshot that cannot be
read or verified stops staging. The importer still writes any new bytes it generates, including rewritten bodies.
A retry takes fresh database restores and a new staging directory and can reuse the same sealed handoff.

## Quality gates

### Lint

`make lint` runs `scripts/lint-go.py`. By default it lints the packages that contain files changed since the
merge base with `LINT_BASE` and reports findings on those files. It lints the whole module when `LINT_FULL=1`
or when a lint input changed (`.golangci.yml`, `go.mod`, `go.sum`, the lint script, or the lint sections of
the Makefile and the CI workflow). CI always runs the full lint.

### Tests

`make test` runs `go test -race -count=1` over the module. It requires `DATABASE_URL` (a migrated PostgreSQL
with the native extension), `NATS_URL` (NATS with JetStream) and `REDIS_ADDR`, and refuses to start without
them. The CI coverage run (`scripts/coverage.sh`) counts a skipped test as a failure. Some packages also use
Elasticsearch (`ELASTICSEARCH_URL`) and an S3-compatible object store.

Most integration tests take a private database from `testkit.RegistryDatabase`. It is a copy of one migrated
template named after the migration fingerprint, which the first fixture on a PostgreSQL server builds; no test
runs the migration itself. The build sessions disable change counting to keep the seed rows below the
autoanalyze threshold, and close the database to connections before publishing its name. Setting `track_counts`
needs a superuser, so the role in `DATABASE_URL` must be one (the development stack's and CI's are). Nothing drops a
template: on a long-lived server, list the `registry_template_*` databases of earlier migrations and any
`registry_build_*` an interrupted build left
(`SELECT datname FROM pg_database WHERE datname ~ '^registry_(template|build)_'`) and drop each by hand with
`DROP DATABASE "<name>"` while no test run uses them.

`scripts/dev-test.sh <go test arguments>` runs chosen packages without that setup, for example
`scripts/dev-test.sh -run '^TestInvite' ./internal/app`. It starts the `postgres` and `nats` services of
`deploy/dev/compose.yml` when they are not running, creates and migrates a database for this run on that
PostgreSQL (`alkemio_test_<time>_<pid>`), starts a Redis container for this run, and runs
`go test -race -count=1` with the three variables set. The database and the Redis are removed when the run
ends, also when it is interrupted. Each run gets its own because several tests write rows straight into the
database `DATABASE_URL` names and some assert on fixed Redis keys, so two runs at once, or a run beside a
running Core, would otherwise disturb each other; the development database `alkemio` and the stack's Redis are
not touched. NATS is shared with a running Core.

The script starts neither Elasticsearch nor an object store. A package that requires one fails without it:
`cmd/core` needs Elasticsearch. Start the service and pass its address, both taken from
`deploy/dev/dev.env`:

```sh
(source deploy/dev/load-env.sh && docker compose --env-file "$env_file" -f deploy/dev/compose.yml up -d --wait elasticsearch)
ELASTICSEARCH_URL=http://127.0.0.1:<DEV_ELASTICSEARCH_PORT> scripts/dev-test.sh ./cmd/core/...
```

### Coverage ratchet

`scripts/coverage.sh` runs the suite with a coverage profile over `./internal/...`, `./cmd/...` and
`./migrations/...`. `scripts/coverage_merge.py` then computes the share of covered statements in handwritten
code; generated code is excluded. With `--check` (`make check-coverage`) the run fails when that figure is
below the number in `coverage.baseline`. The baseline is raised as coverage improves; the stated target is
95%.

### Source gates

`make check-gates` runs the gates below. None needs a database.

| Gate | Implementation | What it enforces |
|---|---|---|
| `check-types` | `cmd/tools/check-types` | Counts tables, GraphQL object types and Go domain packages against `db/type-counts.json`. A new table needs a `## <table>` section in `db/proofs.md`. Shrinking always passes; `-update` accepts the current counts. |
| `check-uuid-types` | `cmd/tools/check-uuid-types` | Handwritten fields and parameters with identifier-like names must be typed UUIDs, not strings. Exceptions are listed with a reason in `scripts/uuid-string-allowlist.txt`. |
| `check-read-bindings` | `cmd/tools/check-read-bindings` | A type-aware check that handwritten code reaches the database only through the bound query API of the PostgreSQL adapter, and that request handlers derive their context from the request. |
| `check-entity-inserts` | `scripts/check-entity-inserts.py` | Scans SQL queries and Go string literals for direct `INSERT`, `MERGE` or `COPY` into the core entity and authorization tables; such rows are created through the database factory functions. |
| `check-sql-actors` | `scripts/check-sql-actors.py` | Rejects calls of the authorization evaluator functions that pass a caller-supplied identity, outside the reviewed probes in `scripts/sql-actor-probes.json`. Runs its own self-test first. |
| `check-timestamps` | `tools/gates/check_timestamps.py` | Every sqlc `UPDATE` of a table that has an `updated_at` column sets it explicitly. |
| `check-search-facts` | `tools/gates/check_search_facts.py` | Every write of a column held in the search index is paired, in `tools/gates/search-facts.tsv`, with the fact the search consumer reads and a named test that proves it. |
| `sql-objects` | `tools/gates/gates.py` | The number of SQL functions and triggers and the total function body lines may not grow compared with the merge base. |
| `kernel-loops` | `tools/gates/gates.py` | Every loop in `integration/authz/native/kernel.c` uses one of the pinned loop macros, so data-dependent loops check for query cancellation on each iteration. |
| `sql-plan-baseline` | `tools/gates/gates.py` | `internal/adapter/postgres/sql-plan-baseline.tsv`, an optional list of query-plan exceptions, may not gain or widen entries compared with the merge base. The file does not exist today, so there are no exceptions. |
| `authz-single-path` | `tools/gates/gates.py` | Only the files in `tools/gates/authz-single-path.tsv` (a path or a directory ending in `/`, each with a reason) may call the authorization evaluator directly: in any file type through one of its SQL entry points `authz_evaluate`, `authz_evaluate_bound`, `authz_subtree_batch`, `authz_holders`, `authz_file_access`, `matrix_media_access` or `authz_native_check`, and in Go code through `.Decide(`. SQL names are matched case-insensitively and a call may span lines; comments never count, and Go string contents count only for the SQL entry points, which sqlc output and the scope package hold in strings. Tracked files only, test files and Markdown aside. A listed file or prefix that no longer has a call fails, and the list can only shrink or narrow against the merge base. |

The `gates.py` gates compare the working tree with `merge-base(HEAD, GATE_BASE)`.

`python3 tools/gates/authz_classify.py [--base <ref>]` is not a gate: it prints, as JSON, which authorization
changes the committed diff from the merge base to `HEAD` carries — privilege checks (lines inside a call of a named
evaluator entry point, or holding an `authz_privilege` value in a file under the two query directories or in a file
that calls an entry point), rule rows, enum and guard lines, kernel files, evaluator functions in `db/schema.sql`, the
actor binding, and other changed code. The `.go`, `.sql`, `.in` and `.tmpl` extension filter applies to ordinary code.
Rule rows under `db/seed/rules/` and files under `integration/authz/native/` are classified by path, including rule
TSVs and `kernel.c`. Generated files (sqlc and gqlgen output, `*.gen.*`, `migrations/`) are excluded from every list.
The report deliberately over-reports to support future checks and route changes to the evaluator's code owner.
SQL, including SQL in Go strings and in dollar-quoted function bodies, is read with the gates' lexer (`sqlstmt`).
A changed `.sql`, `.in` or `.tmpl` source it cannot read fails the run, and so does a `db/schema.sql` it cannot read;
`db/guard-checks.sql` is listed by hunk without being read. A Go string or dollar-quoted body it cannot read does
not: it is skipped, unless it names an entry point, in which case its lines are reported as checks (a Go string's
through the end of the file).

### Schema check

`make schema-check` (`scripts/schema-check.sh`) uses Docker or a disposable PostgreSQL database URL supplied
in `LEDGER_DB`. It recreates the `public` schema during the comparison.

1. verifies generated declarations are current with `gen-migration -check`;
2. compares schema dumps from `db/schema.sql` and from applying the full embedded migration chain;
3. checks that every seeded table equals its row file and every instance table
   is empty, then runs the assertions in `db/guard-checks.sql`;
4. reruns the guard file with one assertion flipped to false and requires that
   run to fail, which proves the runner detects failures.

### libvips check

`make vips-check` builds, vets and lints the module with `CGO_ENABLED=1` and the `vips` tag, then runs the
imaging adapter tests, the signing gateway tests and a set of File service tests against a freshly built File
binary.

## CI workflows

Workflows are in `.github/workflows`; shared job commands are in `scripts/ci/check.sh`.

### `ci.yml`

Runs on pull requests and on pushes to `develop` and `main`.

| Job | What it runs |
|---|---|
| `gate-selftests` | `make check-gate-selftests`. |
| `gates` | `make check-gates`, after the self-tests pass. |
| `drift` | `make drift-checks`. |
| `schema` | `scripts/schema-check.sh` against a PostgreSQL built with the native extension. |
| `lint` | Full build, `go vet` and golangci-lint. |
| `select` | Decides which test packages the run needs (`tools/gates/select_tests.py`) and prints each selected package with the changed path that selected it. |
| `test` | The suite in five parallel shards (`core-1`, `core-2`, `postgres`, `graphql`, `rest`), each with its own PostgreSQL, NATS, Redis and object store. `scripts/ci/test-shard.sh` selects the packages; on a narrowed run `rest` keeps only the selected ones. A shard with no selected package does nothing. In `rest`, the packages `tools/gates/service_free.py` proves to use no shared service run beside each other; all others run one at a time. The `graphql` shard, the shortest, also runs `make test-collaboration test-collaboration-e2e`. Each shard uploads the time of every test (`test-times-<shard>`). |
| `coverage` | Merges the shard profiles and applies the `coverage.baseline` ratchet, on a run of every test. A narrowed run reports the coverage of the packages its change touches and applies no baseline. |
| `sonarqube` | Static analysis scan using `sonar-project.properties`. Advisory. |
| `vips` | Checks that the File image's Alpine release (the base of the Dockerfile's `file` stage) is the job's, then runs `make vips-check`. |
| `govulncheck` | Scans the CGO-free build and the libvips build of `cmd/file`. |
| `trivy` | Scans the tree for dependency, secret and configuration findings. Advisory. |
| `build-image` | Builds the `core`, `file` and `migration` images without pushing, when a pull request changes `Dockerfile`, `.dockerignore`, `go.mod` or `go.sum`. |
| `ci-ok` | Fails when any job above, the advisory `sonarqube` and `trivy` aside, failed or was cancelled. The one check to require in branch protection. |
| `nightly-issue` | After a failed nightly run, opens the issue "The nightly CI run on develop failed" or comments on it while it is open. |

`lint`, `test` and `vips` start together with `gates`, `schema` and `drift`; `build-image` waits for the last three.
Draft pull requests skip `lint`, `test` and `vips`. The Go version comes from `go.mod` in every job.

Every pull request starts CI, so the required checks always report. `tools/gates/docs_only.py` keeps the heavy steps
off for a pull request that changes only Markdown, files under `docs/`, workflows other than `ci.yml`, or
`.coderabbit.yaml`, with nothing under `db/`: the jobs start, skip those steps and pass. A push, the nightly run and
anything the script cannot decide run everything.

Each job restores the newest Go build and module cache of its kind, and a push to `develop` or `main` saves a new one
under the commit's SHA only when the job passed: a failed or cancelled run saves nothing. Go itself drops entries
unused for five days. `cache-prune` and `cache-prune-early` keep the newest cache of each kind and delete the older
ones. In `test`, `core-2` restores the cache `core-1` saves; every other shard saves its own. Pull requests only restore.

A pull request into `develop` runs only the test packages its change can affect; every other run, the push to
`develop` and the nightly run among them, runs every test. `tools/gates/select_tests.py` asks the Go toolchain
(`go list -test`) which packages each test binary links and which files each package embeds. A changed file of a
package, embedded or under its `testdata/` included, runs that package and every test binary that links it at any
depth; a changed test file runs its own package's tests. A test that runs `go build` of a main package counts as
linking it, and a few files tests read by path from packages they do not link name their readers (`BUILDS` and
`READ_BY` in the script). The migrations and the migrator, which load every test's database, and any path no rule
names (the schema and seed rows, `go.mod`, CI files and scripts among them) run every test. Documentation and the
other workflows run nothing.

A narrowed run measures the coverage of the packages its change touches: every test that can run their code links
them, so it ran, and the figure is the one a run of every test gives. It applies no baseline, since the ratchet is
over the whole tree. The push to `develop` and the nightly run apply it, so a pull request whose run was narrowed can
lower total coverage unseen until then: through its changed packages, through a removed or changed test that covered
a package it only depends on, or through a changed package whose tests now reach less of a package it did not
change. A drop below the baseline that a narrowed pull request let through turns `develop` red, and every later run
of every test fails on it until it is fixed.

The push to `develop` and the nightly run are also the check on the rules: a failure there that no pull request
showed is a test that reads a file by path, or builds a binary, that `BUILDS` and `READ_BY` do not name, or a flaky
test. A newer push cancels the run of an older one on a pull request; every commit pushed to `develop` or `main`
gets a full run. When a run that should be narrowed runs every test because the selection could not be worked out,
the `select` job puts a warning on the run's page.
Every job has a time limit.

### Other workflows

| Workflow | Trigger | Effect |
|---|---|---|
| `build-push-deploy.yml` | push to `develop`, or manual | Pushes five images tagged with the commit SHA to the Scaleway registry and rolls out Core, File and Collaboration. Manual runs select dev, test or sandbox. |
| `build-push-postgres.yml` | push to `develop` that changes `integration/authz/native/**`, or manual | Builds and pushes PostgreSQL with the native extension to the Scaleway registry. |
| `authz-approval.yml` | a pull request opened or updated, or a review submitted or dismissed | Fails a pull request that changes `db/seed/rules/` or `integration/authz/native/` until the maintainer has approved its current head commit. A pull request the maintainer opened passes. Runs the workflow file as it is in the pull request and checks out no code. |
| `build-release-docker-hub.yml` | a published GitHub release | Builds and pushes the release images to Docker Hub as `alkemio/server-go-<image>` (core, file, migration, collaboration, kratos-capture). |
| `build-release-postgres-docker-hub.yml` | manual, with a tag such as `18.6-1` | Builds PostgreSQL with the native extension from the chosen branch or tag and pushes it to Docker Hub as `alkemio/server-go-postgres:<tag>`. Refuses a tag that exists. |

## Container images and releases

The root `Dockerfile` is a multi-stage build with one target per image. All runtime images run as the non-root
user `65532`.

| Target | Binary | Notes |
|---|---|---|
| default | `/bin/alkemio-server` (Core) | Alpine runtime, CGO-free, port 8080. Migrations are embedded in the binary. |
| `file` | `/bin/alkemio-file` | Linked dynamically against libvips, which the runtime layer carries. Port 4003. |
| `collaboration` | `/bin/alkemio-collaboration` | CGO-free. Port 4006. |
| `migration` | `/bin/alkemio-migrate` | Built `FROM scratch` with CA certificates. |
| `kratos-capture` | `/bin/kratos-capture` | Distroless static runtime. |

The CGO-free binaries are cross-compiled on the build platform. The File binary is
cross-linked against a target sysroot when host and target architecture differ, so no emulation is needed.

PostgreSQL with the native extension is a separate image, built from `integration/authz/native/Dockerfile`.

Release flow:

1. Every merge to `develop` publishes images named `alkemio-phoenix-<image>`
   to the Scaleway registry, tagged with the commit SHA, and deploys them to
   the development environment. These are temporary build images.
2. Publishing a GitHub release with a tag of the form `vX.Y.Z` builds the
   `core`, `file`, `migration`, `collaboration` and `kratos-capture`
   images for `linux/amd64`,
   pushes them to the public Docker Hub as `alkemio/server-go-<image>` and
   tags them `vX.Y.Z`, `vX.Y`, `vX` and `latest`. A pre-release
   (`vX.Y.Z-suffix`) gets only its full tag. A tag that is not semver fails
   the workflow. Releases do not deploy.
3. PostgreSQL with the native extension is not part of a release: a new tag of it restarts the database of
   whoever takes it. Run `build-release-postgres-docker-hub.yml` by hand with a tag such as `18.6-1` when
   `integration/authz/native/` changed since the last one; it pushes `alkemio/server-go-postgres:<tag>` and no
   `latest`.

## Go conventions

**Lint configuration.** `.golangci.yml` (golangci-lint v2) enables errcheck, errorlint, govet, ineffassign,
staticcheck (all checks except `ST1000`), unused, bodyclose, containedctx, depguard, gocyclo, misspell,
unconvert, unparam, revive, gocritic, gosec, prealloc and whitespace. There are no exclusion presets and no
cap on reported issues. Formatting is gofmt and goimports with the local prefix
`github.com/alkem-io/server-go`. Cyclomatic complexity above 15 is a finding. depguard forbids `reflect` and
`unsafe` in handwritten code under `internal/app` and `internal/adapter`; tests, generated code and one named
file at the database edge are exempt.

**Typed UUIDs.** Identifiers are `uuid.UUID` values in Go, never strings. sqlc maps the `uuid` column type
accordingly, and `check-uuid-types` rejects string-typed identifier fields outside its allowlist.

**Configuration in one package.** Under `internal/`, only `internal/config` reads environment variables and
the deployment file; other packages receive typed configuration structs. Collaboration and the File
sub-services keep their own `config` packages under `cmd/`.

**Generated code is never edited.** Files under `internal/adapter/postgres/sqlc/`,
`internal/adapter/graphql/generated/`, `internal/adapter/graphql/model/models_gen.go`, `*.gen.go`,
`connections.gen.graphql` are generator output. The drift check fails any
change that does not come from their sources.
