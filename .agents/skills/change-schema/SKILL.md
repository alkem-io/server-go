---
name: change-schema
description: Change the database schema or the declaration rows of the Alkemio Go server - a table, column, type, SQL function, entity type, attribute, licence plan or other seed row - and bring generated code and local databases back in line. Use when a task edits db/schema.sql or a file under db/seed/, or when Core refuses to start on a migration mismatch after a pull.
---

# Change the schema

There is one migration, and it is generated. A schema change rewrites it in place instead of adding a second
one, so every database made from the old schema has to be recreated.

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
   seed section between `-- BEGIN GENERATED SEED` and `-- END GENERATED SEED`, nor the SQL in `migrations/`.
2. **A new table** also needs:
   - a `## <table>` section in `db/proofs.md` (`check-types` fails without it);
   - its row in `db/seed/inventory.tsv`, which lists every table and where its rows come from;
   - the baseline accepted with `go run ./cmd/tools/check-types -update`, named in the pull request.
3. **`make generate`**, not a single generator. The order matters: the migration is rendered first, sqlc reads
   its schema from `migrations/`, and gqlgen reads the generated connection types. Commit the sources and the
   generated files together.
4. **`make schema-check`.** Loads the schema into a throwaway PostgreSQL (needs Docker), compares every seeded
   table with its row file and runs `db/guard-checks.sql`.
5. **Fix the Go code** the regenerated `sqlc` package breaks, then follow `pre-pr-check`.

## Recreate the local databases

Core compares the database's stamp with its embedded migrations and refuses to start on a mismatch. After a
schema change, yours or one you pulled:

| Database | Command | Effect |
|---|---|---|
| Tests | `scripts/dev-test.sh <packages>` | Nothing to do: every run creates and migrates its own database. |
| `deploy/local` | `deploy/local/update.sh --reset` | Only when the new schema refuses the existing database, deletes **all** of the stack's volumes without asking: the databases, the uploaded files and the search index. Then run `deploy/local/seed-test-data.sh` (see `local-test-data`). |
| `make dev-up` | `make dev-down`, `docker volume rm alkemio-go-dev_postgres`, `make dev-up` | Starts from an empty database. |

Recreating a database deletes its data, and on `deploy/local` the files and the search index with it. Tell the
person exactly what will be deleted and get their agreement before you do it to a stack they are using.
