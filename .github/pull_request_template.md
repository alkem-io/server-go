## What and why

<!-- What this changes and the reason. One "Closes #N" line per issue this pull request resolves. -->

## How it was checked

<!-- Tick what you ran. Leave a box empty and say why when a check does not apply. -->

- [ ] `make check-gates drift-checks`
- [ ] `make check-gate-selftests` (a file under `tools/gates/` changed)
- [ ] `make lint`
- [ ] `make schema-check` (the schema, the migrations or the rows under `db/seed/` changed)
- [ ] Tests of the packages touched: <!-- the command, for example scripts/dev-test.sh ./internal/app/... -->
- [ ] `make vips-check` (`cmd/file` or the imaging adapter changed)
- [ ] The docs that describe the changed behaviour are updated in this pull request (`AGENTS.md`, `GOVERNANCE.md`, `docs/`, `.agents/skills/`)

## Needs a maintainer's eye

<!-- Delete the lines that do not apply. -->

- Authorization: rule rows under `db/seed/rules/`, evaluator functions or `integration/authz/native/` changed.
  Link the `Authorization change request` issue this was agreed in (AGENTS.md, rule 5)
- A baseline or allowlist moved: `db/type-counts.json`, `coverage.baseline`, `scripts/uuid-string-allowlist.txt`,
  `tools/gates/authz-single-path.tsv`
- A new migration: name its number and what it changes
- A new limit that can stop a flow: link the maintainer's agreement (AGENTS.md, standing design rules)
