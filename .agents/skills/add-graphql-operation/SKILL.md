---
name: add-graphql-operation
description: Add or change a GraphQL query, mutation or field in the Alkemio Go server end to end - SQL query, sqlc, application service, SDL, resolver, budget row, tests and gates, in the order the generators need. Use when a task adds an operation or a field to the API, or changes the shape of one.
---

# Add a GraphQL operation

Work from the database outwards. Each step compiles before the next begins, so a mistake shows where it was
made. Find the nearest existing operation first and follow its shape; keep one definition of any logic that
already exists.

## Steps

1. **SQL query.** Add or change a named query in `internal/adapter/postgres/queries/*.sql`. A page read built
   from a template lives in `page_queries/` instead. Files with `.gen.` in the name are generator output.
   - An `UPDATE` of a table that has `updated_at` sets it explicitly (`check-timestamps`).
   - No `INSERT` into the core entity and authorization tables: call the database factory functions
     (`check-entity-inserts`).
   - A write of a column held in the search index needs its row in `tools/gates/search-facts.tsv`
     (`check-search-facts`).
2. **`make sqlc`.** Regenerates `internal/adapter/postgres/sqlc/`. Do not edit that directory.
3. **Port and adapter.** Declare what the application needs as an interface in `internal/app/` and implement
   it in `internal/adapter/postgres/`. Only that adapter imports the generated `sqlc` package.
4. **Application service** in `internal/app/`. Authorization is a verdict the database returns for one
   privilege on a declared target: ask for it and consume it, never compute access in Go. A side effect is an
   `outbox` row committed in the same transaction as the domain change. Read `docs/authorization.md` before an
   operation that needs a privilege or rule that does not exist yet. You do not add it: file the change as an
   issue for the maintainer (root `AGENTS.md`, rule 5) and stop this operation there.
5. **SDL.** Edit `internal/adapter/graphql/schema/*.graphql`. Mutations are imperative (`createSpace`),
   queries descriptive (`spaceById`); an input type ends in `Input` and belongs to one mutation; a result type
   ends in `Result` or carries the entity name.
   - A paginated type is not written by hand: add its name to `cmd/tools/gen-connections/manifest.txt` and run
     `make gen-connections`.
6. **`make gqlgen`.** Regenerates `generated/` and `model/models_gen.go`. The build now fails until the
   resolver exists: `resolver.Resolver` must satisfy the generated `ResolverRoot`.
7. **Resolver** in `internal/adapter/graphql/resolver/`. It decodes input, calls the application service and
   maps the result. Identifiers are `uuid.UUID`; reject a malformed one here.
8. **Budget.** A new root query gets a row in `db/budgets.tsv` (`query`, `max_sql`, `max_ms`, `note`). The
   test helper fails with `no budget declared for root field` without it.
9. **Tests** beside the code, through real services. For a root query, assert the budget with
   `testkit.AssertBudget`. Run them with `scripts/dev-test.sh <packages>`.
10. **Type count.** A new GraphQL object type makes `check-types` fail against `db/type-counts.json`. If the
    type is intended, accept it with `go run ./cmd/tools/check-types -update` and say so in the pull request:
    the baseline change is reviewed.
11. **Gates.** Follow the `pre-pr-check` skill.

## When something refuses

| Message or symptom | Cause |
|---|---|
| The edit hook or the drift check rejects a change | You changed generator output. Change the source and rerun the generator. |
| `go build` fails in `generated/` after `make gqlgen` | The resolver method for the new field is missing or has the old signature. |
| `make sqlc` cannot resolve a column | sqlc reads the schema from `migrations/`. After a schema change run `make generate`, not `make sqlc` alone. |
| `check-uuid-types` fails | An identifier field or parameter is a string. Type it; add a reasoned entry to `scripts/uuid-string-allowlist.txt` only when a string is right. |
