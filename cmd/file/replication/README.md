# Alkemio File Backup Service

Continuous, off-cluster, immutable, integrity-verified **backup** for every
file-service object. It consumes the file-service transactional **outbox**,
fetches each object by its content hash, and fans it out to **N content-addressed
backup targets** (S3 + filesystem). It also does backfill, reconciliation,
audit, and operator restore. It is a worker and a CLI, not a public API.

This directory is a separate Go module (`github.com/alkem-io/file-backup-service`),
imported from [alkem-io/file-backup-service](https://github.com/alkem-io/file-backup-service);
see [`../IMPORTED.md`](../IMPORTED.md). The root module of this repository does
not build it. Build and test it from this directory.

## How it works

1. On each store, file-service writes a row to a transactional **outbox** in the
   Alkemio DB. This service consumes it via Postgres `LISTEN/NOTIFY` + a polling
   floor + `FOR UPDATE SKIP LOCKED` (horizontally safe).
2. For each entry it fetches the plaintext once from file-service, streams it
   through a **SHA3-256 verifier**, and fans it out concurrently to every
   configured target. Each target can apply **zstd** compression.
   Content is addressed by its hash (identity, key, and verifier), so every copy
   is self-verifying and restorable from bytes + a hash alone.
3. An object is "done" only when **every** target has it (symmetric targets). A
   persistently-down target is isolated by a per-chunk **stall-drop** and a
   sliding-window **circuit breaker**, so a single-target outage defers objects
   (re-claimable) rather than dead-lettering the corpus; **reconcile** refills the
   gaps when the target returns.
4. It owns a **ledger** in its own database (what is stored where), never trusts a
   target's own listing, and has **no** delete path to the primary store or to
   a target.

## Subcommands

`file-backup-service <subcommand> [--flags]`

| Subcommand | What it does |
|---|---|
| `serve`     | The worker: drain the outbox continuously, fan out to all targets, run the RPO/coverage samplers + periodic ledger-snapshot manifests, serve `/live` `/health` `/metrics`. |
| `backfill`  | Back up the whole pre-existing corpus (the file-service `file` table), for objects created before this service. Rate-limited with `--rate`. |
| `reconcile` | Repair under-replicated objects target-to-target: fetch from a holder, re-fan-out to the targets missing it (`--rate`). |
| `audit`     | Verify the ledger against reality: sample objects per target and confirm the target still holds them (ledger→target). Also runs the WORM immutability drift-check, and, with `--inventory`, the target→ledger direction (diff each target's manifest against the ledger). Nonzero exit on missing/drift/unverifiable, for cron/CI (`--sample`, `--inventory`). |
| `restore`   | Operator DR. `restore [object] --hash --from [--to]` restores one object. `restore all [--from] [--to] [--concurrency]` restores the whole store; it prints per-target object counts and fails on **0 objects enumerated** (an empty or wrong source). `restore current --file-id --at [--hash] [--from] [--to]` restores a file's current backed-up version, guarded by `--at` (see below). Every restored object is hash-verified. When `--from` is omitted (`restore all`, `restore current`), the first **readable** (non-WORM) target is used. An explicit `--from <worm>` is attempted; it needs a read-capable credential, and a 403 fails with an actionable error. |
| `verify`    | Confirm one stored object decodes + hashes correctly, no write (`--hash`, `--from`). |
| `migrate`   | Apply the embedded ledger migrations to the ledger DB (a one-shot init step / init-container). |
| `drill`     | Restore drill: restore a random sample of the objects stored on a target to a scratch dir, hash-verify each, exit nonzero if any fails. It proves the end-to-end restore procedure, not just byte existence (`--from`, `--sample`, `--concurrency`, `--to`, `--metrics-file`). |

## Configuration

An optional **YAML** base (`config.yaml`; see [`config.example.yaml`](./config.example.yaml))
overlaid by **`FBS_*` environment variables**. Env wins. **Secrets
(DB passwords, S3 keys) should come from env only.** The complete parameter
reference, with every field, env var, default, and constraint, is
**[`docs/configuration.md`](./docs/configuration.md)**. A summary follows.

- `fileServiceBase` / `FBS_FILESERVICEBASE` — base URL for the internal content API.
- `alkemioDB` (host/port/user/password/dbName/sslMode) — the outbox DB, accessed
  via a **scoped SELECT/UPDATE role**. Env: `FBS_ALKEMIODB_HOST`, `FBS_ALKEMIODB_PASSWORD`, …
- `ledgerDB` (same shape) — this service's **own** DB. Env: `FBS_LEDGERDB_*`.
- `targets[]` — the **symmetric** target list; each `{name, type: s3|filesystem,
  endpoint/bucket/region/prefix/path, compression, useSSL, sse, worm}`. The list
  itself can come from `FBS_TARGETS`. Per-target fields and secrets:
  `FBS_TARGET_<NAME>_ACCESSKEY` / `_SECRETKEY` / `_BUCKET` / … (`<NAME>` = the name
  upcased, non-alphanumerics → `_`). S3 requires TLS + server-side encryption
  unless the target is explicitly `insecure` (local dev only).
- Tunables (all `FBS_*`-overridable, defaults applied): `concurrency`,
  `perObjectTimeoutSec`, `staleTTLSec`, `pollEverySec`, `maxAttempts`,
  `maxDeliveries`, `manifestEverySec`, `circuitThreshold`, `circuitCooldownSec`,
  `fanoutStallSec`, `dbTimeoutSec`, `metricsPort` (default 4004), `scratchDir`.

## Operations

- **Health:** `GET /live` (process alive) and `GET /health` (dependencies:
  outbox + ledger reachable; 503 when a probe fails). `GET /metrics` (Prometheus).
- **Key metrics:** per-target object and byte counters, dead-letter and
  per-object-timeout totals, source-gone total, the RPO gauges (backlog depth,
  oldest-pending age, last-success age, targets-circuit-open, under-replicated
  objects, targets-never-verified), `filebackup_immutability_ok{target}` (WORM
  object-lock + versioning drift: 1 ok / 0 drift; emitted only for a WORM target
  the worker can actually **read**, one with an `auditAccessKey`/`auditSecretKey`),
  and `filebackup_immutability_unverifiable{target}` (1 while a **read-capable**
  WORM target failed its read this pass). A WORM target without an audit
  credential (a PutObject-only configuration) emits neither series. Alert on
  `filebackup_under_replicated_objects > 0`, `filebackup_targets_circuit_open > 0`,
  `filebackup_immutability_ok == 0`, `filebackup_immutability_unverifiable == 1`
  sustained, and a climbing last-success age.
- **Restore-drill metrics:** the `drill` subcommand is short-lived, so it exports
  `filebackup_restore_drill_pass` (1/0) + `filebackup_drill_last_success_timestamp_seconds`
  via a Prometheus **textfile** (`--metrics-file` / `FBS_DRILL_METRICS_FILE`, the
  node-exporter textfile-collector convention). Its primary signal is the exit code.
- **Restore by point-in-time (`restore current`):** the live `file` table holds only
  each file's *current* version (no history), so this restores the current backed-up
  version **guarded by `--at`**. It fails rather than guesses: if the current
  version was last modified after `--at`, or `updatedDate` is NULL, recover
  the historical `file.externalID` from a **DB point-in-time restore** and pass it via
  `--hash`. See [`docs/configuration.md`](./docs/configuration.md#subcommand-flags-dr--ops).

## Layout (hexagonal)

- `cmd/file-backup-service` — worker + CLI (the subcommands above).
- `internal/domain` — backup pipeline, `Sink` port, SHA3-256 hash-arbiter
  transform, circuit breaker, reconcile/audit/backfill/restore, samplers.
- `internal/adapter/inbound` — outbox consumer, HTTP health/metrics surface.
- `internal/adapter/outbound` — sink adapters (`s3`, `filesystem`), file-service
  content client, DB adapters (outbox + `file` corpus in the Alkemio DB; the
  ledger in its own DB via sqlc).
- `internal/config` — YAML + environment configuration and its validation.
- `db/` — ledger migrations (single source of truth) + sqlc queries.

## Develop

```sh
make build             # go build -> bin/file-backup-service
make test              # go test -race (prints total coverage)
make test-integration  # the `integration`-tagged suite; needs Docker
make cover-check       # fail if total coverage < 95%; needs Docker
make lint              # golangci-lint (config: .golangci.yml)
make sqlc-generate     # regenerate the ledger query layer from db/queries + db/migrations
make openapi           # apispec -> openapi.yaml
```

Constraints a change must respect:

- Content is addressed by its SHA3-256 hash.
- There is no delete path to the primary store or to a target.
- Ledger SQL is written as sqlc queries in `db/queries`.
- Total statement coverage stays at or above 95% (`make cover-check`).

## License

EUPL-1.2 — see [LICENSE](./LICENSE).
