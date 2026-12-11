# Constitution — Alkemio Server (Go)

**Version 0.1.0, draft.** Proposed 2026-12-11. Not ratified.

This file states what this server is built for, what its architecture is today, and the direction every
change must move it in. [AGENTS.md](AGENTS.md) holds the working rules and [GOVERNANCE.md](GOVERNANCE.md)
the checks; both serve this file.

The code shows the present; this file states the intent. Where they differ, the difference is either fixed
or listed under [Known gaps](#6-known-gaps). It is never left unstated.

## 1. Purpose: AI-native delivery

1. **Agents deliver, people decide.** Agents write, test and review most changes to this repository. People
   decide principles, architecture and exceptions.
2. **Fast, deterministic feedback is a mandatory goal.** An agent is only as good as the verdict it works
   against. A slow verdict slows every change; a verdict that changes without a code change teaches the
   wrong thing. Feedback speed and determinism therefore rank with correctness. They are not an
   optimisation to do later.
3. **A rule a machine can check is checked by a machine.** A rule that only a person can check is named as
   such in `GOVERNANCE.md`.

## 2. The architecture we have

Two statements describe it, and both are true.

### 2.1 Hexagonal in shape

- `internal/domain/`, `internal/kind/` and `internal/app/` import no adapter and no database, messaging or
  web-framework library.
- The application layer declares the interfaces it needs. Adapters implement them.
- Inbound adapters (GraphQL, HTTP, Matrix) reach the database only through the application layer.
- The `cmd/` packages wire the parts together and hold no logic of their own.
- Every service other than PostgreSQL is a replaceable detail behind a port: NATS, Redis, Elasticsearch,
  object storage, the identity provider, mail and push.

### 2.2 Database-first in substance

PostgreSQL is part of the core. It is not a detail behind it.

- **Authorization** is evaluated in PostgreSQL. The rules are rows, the evaluator is SQL functions and a
  native extension, and Go asks for a verdict and consumes it.
- **Entity rows** are created by database factory functions.
- **Invariants that must hold for every writer** are constraints and triggers.
- **Read queries** call the evaluator inside the statement.

We built it this way for three reasons: a verdict is always correct because it is computed from the rows as
they are; it is never stale because no copy of the rules exists outside the database; and it is as fast as
possible at run time with a small resource footprint, because a read filters by access inside the statement
that fetches the rows. [ADR 0001](docs/adr/0001-database-first-core-in-a-hexagonal-shell.md) records the
choice.

The interfaces between the application layer and the PostgreSQL adapter therefore divide two halves of the
core. They are not a seam for replacing the database.

### 2.3 The price we accept

Those reasons are about the running system. The price is paid at delivery time.

1. PostgreSQL cannot be swapped for another store.
2. Behaviour that depends on a database rule can be proven only against a real PostgreSQL. A stand-in at
   the interface proves the Go orchestration and nothing else.
3. Proof against a real database costs time. We pay that cost down by making the database cheap to test
   against (section 3.4). We do not pay it down by pretending the database is absent.

### 2.4 Where new logic goes

- **In the database:** authorization, entity creation, and invariants that must hold whoever writes. The
  number of SQL functions and triggers does not grow (rule 10 in `AGENTS.md`).
- **In Go, in the domain and application layers:** everything else, written so that it runs with no service
  at all.
- Moving a rule from one side to the other is an architecture decision (section 5.1).

### 2.5 Modules follow domains

The package is the unit the toolchain compiles, caches, shards and runs in parallel. Package boundaries are
therefore part of the feedback loop, not only a matter of tidiness.

- **A domain is a vertical slice.** Its application logic, its PostgreSQL adapter code and its tests share
  one boundary. Its tests form their own packages and start only the services that domain needs.
- **Domains do not depend on each other.** They depend on a small shared package of common types. Where one
  domain needs another, it declares the interface it needs. There are no cycles.
- **A package has a size budget**, set by the time its tests take (section 3.2). A package over budget is
  split, or its tests are made cheaper.
- **Over-budget packages do not gain subjects.** A new subject gets its own package.
- **A module boundary is not a process boundary.** Core stays one process, which the small-footprint goal
  asks for. Splitting a process is a separate architecture decision.

[ADR 0002](docs/adr/0002-domain-packages-inside-one-core-process.md) proposes the first split.

## 3. Feedback loops

### 3.1 Deterministic

- A test's result depends only on the code under test.
- A test that can fail with no change to the code is a defect. It is fixed before the next change to that
  area merges. Running it again until it passes is not a fix, and neither is skipping it.
- Tests share no mutable state: no shared database, no environment variable set by a test, no fixed name on
  a shared service. Every test can run in parallel with every other.

### 3.2 Fast

Each loop has a budget.

| Loop | Budget | Measured 2026-12-11 |
|---|---|---|
| Tests that need no service, whole module, on a developer machine | 60 seconds | Not yet measured as one run; the application layer's own tests take under 1 second |
| Verdict on a pull request, median | 10 minutes | 31 minutes |
| Verdict on a pull request, nine runs in ten | 15 minutes | 42 minutes |
| Tests of any one package, run alone in CI | 2 minutes | About 11, 10 and 9 minutes for the three slowest |
| Tests known to fail without a code change | 0 | 4 suspected, none confirmed |

- A loop over its budget is a defect in the pipeline and is handled like a failing test.
- **Feedback time does not grow.** A change that pushes a loop past its budget, or adds a service to a
  loop, needs an architecture decision record first.
- A budget changes only through an architecture decision record.

### 3.3 Proof goes where the rule lives

| What is being proven | Where | Needs |
|---|---|---|
| Go logic: orchestration, validation, composition | At the application layer's interfaces | No service |
| A database rule: a verdict, a factory, an invariant, a query | At the PostgreSQL adapter, next to the rule | PostgreSQL only |
| Another service's behaviour | At that service's adapter | That service only |
| Wiring and a small number of end-to-end journeys | At the composition root | The full stack |

A test runs at the lowest of these levels that can prove its claim.

### 3.4 A test starts only what its claim depends on

- A test needs a migrated database, not a migration. Test databases are cloned from one prepared template.
- A service is started for the tests about that service, not for every test in the job.

### 3.5 The same checks everywhere

The commands CI runs are the commands a developer or an agent runs locally. A CI result can be reproduced
locally with one command.

### 3.6 The verdict gates the merge

No change merges into `develop` without a passing verdict on its head commit. This principle depends on the
ones above: a verdict that is slow or unreliable will be bypassed.

## 4. Direction

1. Every change moves the repository toward sections 2 and 3, or leaves it where it is. None moves it away.
2. New behaviour arrives with proof at the lowest level that can give it (section 3.3).
3. A change that touches a test fixture leaves it safe to run in parallel (section 3.1).
4. Gaps close through ordinary small changes, each with its own measurement. There is no rewrite.

## 5. Decisions

A choice between real alternatives is written down, so that a later reader, human or agent, does not have
to guess why. There are two registries, and they are separate.

### 5.1 Architecture decision records: `docs/adr/`

For choices about how the system is built: where a rule lives (database or Go), a layer boundary or an
interface between layers, the shape of the data model, a technology or service adopted or dropped, a
contract between processes, the test strategy and the loop budgets.

Each record states the context, the decision, the alternatives considered and the consequences. The
consequences always include the effect on the feedback loops, in numbers where it can be measured.

### 5.2 Decision registry: `docs/decisions/`

For every other choice worth remembering: what the product does, a policy, a scope cut, a way of working.
It does not need to be about architecture.

Each entry states the question, the decision, who decided and when, why, what it rules out and what would
reopen it.

### 5.3 Rules for both

- **Which registry?** If undoing the choice means restructuring code or data, it is an architecture
  decision. If undoing it changes what a user gets or how we work, it belongs in the decision registry. If
  both, write both and link them.
- **Written with the change, not after.** A choice already in the code without a record gets a retroactive
  record, marked as retroactive. The database-first design is the first: see
  [ADR 0001](docs/adr/0001-database-first-core-in-a-hexagonal-shell.md).
- **Accepted records are not edited.** A new record supersedes an old one and says so.
- **People decide.** An agent may draft a record and propose it. Only a person accepts it.
- **Beyond this repository.** A decision that binds other repositories is recorded in the Alkemio
  workspace's cross-repository registry; this repository keeps a pointer to it.

## 6. Known gaps

Baseline of 2026-12-11 at commit `6af39e6`. A gap leaves this list when a measurement shows it closed.

| Gap | Measured | Section |
|---|---|---|
| Most behaviour is proven at the outermost layer | Run with no service, the application layer's tests cover 25.8% of it; 95 of its 204 files get no coverage that way | 3.3 |
| The pull-request verdict is slow | Median 31 minutes, nine in ten within 42 | 3.2 |
| A passing verdict is not required to merge | Only the licence-agreement check is required | 3.6 |
| Every test creates and migrates its own database | About 0.7 seconds each, about 300 times in each of the two heaviest packages; a clone takes about 0.08 seconds | 3.4 |
| Packages are compiled and tested one at a time | The serial build takes 2.6 times as long as a parallel one | 3.2 |
| Shared fixtures in `cmd/core` set environment variables | None of its 311 tests can run in parallel | 3.1 |
| Elasticsearch starts in two test jobs | About a dozen tests use it; one of the two jobs appears to have none | 3.4 |
| Tests in the PostgreSQL adapter suite fail on unrelated changes | 4 suspected, none confirmed | 3.1 |
| Four packages hold most of the server | `internal/app` is one package of 33,100 lines covering about 40 subjects; the tests of the three slowest packages take about 30 minutes of serial time | 2.5 |
| Subjects in the application layer reference each other in both directions | 34 of the 66 pairs among the twelve largest subjects, by a name-based estimate | 2.5 |
| One transaction interface exposes every subject's repositories | 13 repositories behind `app.Transaction` | 2.5 |
| Each database operation is written four times: the query, generated Go, a hand-off function in the adapter, and an interface method | 664 queries; 36,500 generated lines; 19,300 adapter lines in about 1,000 functions, roughly 29 per query; 583 interface methods in the application layer | 2.3 |
| Nothing automated enforces the import boundary | It holds today | 1 |
| Two boundary exceptions | `internal/search` imports two adapters; the HTTP and Matrix adapters import each other | 2.1 |
| The database-first design had no decision record | ADR 0001 is retroactive and not yet accepted | 5.3 |

The database and build timings were measured on a workstation at an earlier commit; read them as ratios.
The pull-request timings come from the CI runs of 9 to 11 December 2026.

## 7. Amending this file

- An amendment is a pull request that names the section it changes and says why. A person accepts it.
- The version is `major.minor.patch`: major when a principle is removed or redefined, minor when one is
  added, patch for a clarification.
- `AGENTS.md`, `GOVERNANCE.md` and the pages under `docs/` follow this file. A conflict between them and
  this file is fixed in the same change that finds it.
