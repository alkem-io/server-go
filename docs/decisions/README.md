# Decision registry

One file per decision that is worth remembering and is not about how the server is built: what the product
does, a policy, a scope cut, a way of working. Decisions about how the server is built go to the
[architecture decision records](../adr/README.md).

**Which one?** If undoing the choice means restructuring code or data, it is an architecture decision. If
undoing it changes what a user gets or how we work, it belongs here. If both, write both and link them.

## Rules

- Name the file `NNNN-short-title.md`, with the next free number. The numbering is separate from the
  architecture decision records.
- Write the entry when the decision is made. An entry for a decision already in effect is marked
  **retroactive**.
- An accepted entry is not edited. A new entry supersedes it and says so.
- An agent may draft an entry. A person decides.
- A decision that also changes how the server is built gets an architecture decision record as well, and
  the two link to each other.

## Template

```markdown
# NNNN. Title

- **Status:** proposed | accepted | superseded by NNNN
- **Date:** YYYY-MM-DD
- **Decided by:** name or role
- **Kind:** product | policy | scope | process
- **Retroactive:** no | yes, in effect since YYYY-MM-DD

## Question

What had to be decided, and what prompted it.

## Decision

What we do.

## Why

The reasons, and the alternatives that were turned down.

## What it rules out

What we will not do as a result.

## What would reopen it

The evidence or event that should make us decide again.
```

## Entries

| Number | Title | Kind | Status |
|---|---|---|---|
| | No entries yet | | |
