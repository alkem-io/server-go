---
name: change-schema
description: Change the database schema or the declaration rows of the Alkemio Go server - a table, column, type, SQL function, entity type, attribute, licence plan or other seed row - and bring generated code and local databases back in line. Use when a task edits db/schema.sql or a file under db/seed/, or when Core refuses to start on a migration mismatch after a pull.
---

# Change the schema

Released migrations are immutable. Add a numbered up migration for each schema or declaration change,
and keep the resulting state in `db/schema.sql` and `db/seed/`.

## Before you edit

- Read `docs/data-model.md`. The model is an entity tree with typed kinds: check whether a row in `db/seed/`
  meets the need before adding a table.
- **Authorization is separate.** Rule rows under `db/seed/rules/`, the evaluator functions and
  `integration/authz/native/` are not edited. File the change as an issue for the maintainer instead (root
  `AGENTS.md`, rule 5).
- The number of SQL functions and triggers, and their total body lines, may not grow against the merge base
  (`sql-objects`). Change an existing function instead of adding one.

## Steps

1. **Edit the source**: `db/schema.sql` for DDL, or a tab-separated row file under `db/seed/`. Never edit the
   seed section between `-- BEGIN GENERATED SEED` and `-- END GENERATED SEED`. Add the next numbered
   up migration, `migrations/NNNN_name.up.sql`, one above the latest version on `origin/develop` and with no
   gap. Introduce a new enum label in one version and first use it in a later version. The
   `released-migrations` gate refuses any change to a migration up to the newest release tag. A merged but
   unreleased one may be fixed in place when it is wrong (for example, when it fails on real data): every
   database already past it is then refused until it is re-stamped once or recreated, so the pull request gives
   the re-stamp statement. A re-stamp records only the new fingerprint and applies none of the changed SQL: when
   the fix changes the schema or repairs rows, the pull request also gives the statements that bring an existing
   database in line, or says that such databases must be recreated. If another pull request takes your number first, the gate names the
   number to rename yours to. A migration that changes what the rules grant in direct or group rooms also marks
   the rooms it affects (`UPDATE room SET change_tx=pg_current_xact_id()`), so a continuing sync reads them again.
2. **A new table** also needs:
   - a `## <table>` section in `db/proofs.md` (`check-types` fails without it);
   - its row in `db/seed/inventory.tsv`, which lists every table and where its rows come from;
   - the baseline accepted with `go run ./cmd/tools/check-types -update`, named in the pull request.
3. **`make generate`**. sqlc reads its schema from `migrations/` and gqlgen reads the generated connection
   types. Commit the sources and the
   generated files together.
4. **`make schema-check`.** Applies the migration chain, compares the resulting schema and declarations
   with their sources, and runs `db/guard-checks.sql` on a disposable database.
5. **Fix the Go code** the regenerated `sqlc` package breaks, then follow `pre-pr-check`.

## Upgrade local databases

Run `make migrate-up DATABASE_URL=... MIGRATE_TIMEOUT=30s` before restarting Core (`deploy/local/update.sh`
does it for the local stack). The runner applies only pending versions and commits each version separately.
Core verifies the resulting fingerprint at startup. A database built from a migration you have since changed
or renumbered has a fingerprint outside the chain and is refused. Re-stamp it once with the statements the
fixing pull request gives (a re-stamp alone changes no schema or rows), or recreate it. `make dev-down` keeps the stack's volumes, so it does not help on its
own. To recreate the `make dev-up` stack, remove its volumes, which deletes **all** of its data (database, NATS,
Elasticsearch, stored files):

```sh
docker compose --env-file deploy/dev/dev.env -f deploy/dev/compose.yml --profile '*' down --volumes --remove-orphans
make dev-up
```

For the `deploy/local` stack, `deploy/local/update.sh --reset` acts only when the migrator refuses the database,
and then removes **every** volume of the stack (the databases, stored files, NATS and the search index) before
starting a fresh, seeded one.
