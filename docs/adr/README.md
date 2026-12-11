# Architecture decision records

One file per decision about how this server is built: where a rule lives (database or Go), a layer boundary
or an interface between layers, the shape of the data model, a technology or service adopted or dropped, a
contract between processes, the test strategy and the feedback-loop budgets.

Every other choice worth remembering goes to the [decision registry](../decisions/README.md).

**Which one?** If undoing the choice means restructuring code or data, it is an architecture decision. If
undoing it changes what a user gets or how we work, it belongs in the decision registry. If both, write both
and link them.

## Rules

- Name the file `NNNN-short-title.md`, with the next free number.
- Write the record before the change or with it. A record for a choice already in the code is marked
  **retroactive**.
- An accepted record is not edited. To change a decision, write a new record that supersedes the old one,
  and set the old one's status to `superseded by NNNN`.
- An agent may draft a record. A person accepts it.
- A decision that binds other repositories is recorded in the Alkemio workspace's cross-repository registry;
  this directory keeps a pointer to it.

## Template

```markdown
# NNNN. Title

- **Status:** proposed | accepted | superseded by NNNN
- **Date:** YYYY-MM-DD
- **Decided by:** name or role
- **Retroactive:** no | yes, the choice was already in the code on YYYY-MM-DD

## Context

What forced a choice. Facts, with measurements where they exist.

## Decision

What we do, in one or two sentences.

## Alternatives considered

Each alternative and why it was not chosen.

## Consequences

What becomes easier, what becomes harder, what is ruled out.

### Effect on the feedback loops

What this does to test time, determinism and the services a test needs, in numbers where it can be measured.
```

## Records

| Number | Title | Status |
|---|---|---|
| [0001](0001-database-first-core-in-a-hexagonal-shell.md) | Database-first core in a hexagonal shell | Proposed, retroactive |
| [0002](0002-domain-packages-inside-one-core-process.md) | Domain packages inside one Core process | Proposed |
