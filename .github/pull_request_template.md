## What and why

<!-- What this changes and the reason. Link the issue or story. -->

## How it was checked

<!-- Tick what you ran. Leave a box empty and say why when a check does not apply. -->

- [ ] `make check-gates drift-checks`
- [ ] `make lint`
- [ ] `make schema-check` (the schema or the rows under `db/seed/` changed)
- [ ] Tests of the packages touched: <!-- the command, for example scripts/dev-test.sh ./internal/app/... -->
- [ ] `make vips-check` (`cmd/file` or the imaging adapter changed)
- [ ] Every commit is signed off (`git commit -s`; see [GOVERNANCE.md](https://github.com/alkem-io/server-go/blob/develop/GOVERNANCE.md#pull-requests))

## Needs a maintainer's eye

<!-- Delete the lines that do not apply. -->

- Authorization: rule rows under `db/seed/rules/`, evaluator functions or `integration/authz/native/` changed.
  Link the `Authorization change request` issue this was agreed in (AGENTS.md, rule 5)
- A baseline or allowlist moved: `db/type-counts.json`, `coverage.baseline`, `scripts/uuid-string-allowlist.txt`
- The schema changed: existing databases have to be recreated
