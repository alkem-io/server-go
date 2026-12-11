# 0002. Domain packages inside one Core process

- **Status:** proposed
- **Date:** 2026-12-11
- **Decided by:** to be named by the maintainer
- **Retroactive:** no

## Context

The Go toolchain compiles, caches, shards and runs tests in parallel by package. At commit `6af39e6` almost
the whole server sits in four packages.

| Package | Size | Tests |
|---|---|---|
| `internal/app` | 33,100 lines, 230 files, about 40 subjects | 191 |
| `internal/adapter/postgres` | 19,300 lines plus generated code | 308 |
| `internal/adapter/graphql/resolver` | 7,500 lines | 34 |
| `cmd/core` | 2,150 lines of code, 37,000 lines of tests | 311 |

What follows from that:

- A test shard cannot cut inside a package. The tests of `cmd/core`, the GraphQL adapter and the PostgreSQL
  adapter take about 11, 10 and 9 minutes in one CI run. The importer's tests are already split by test name
  as a workaround.
- An edit anywhere in `internal/app` rebuilds that package and every package that imports it, which includes
  every adapter and all three binaries. CI can never run only the tests a change could affect.
- `app.Transaction` hands out 13 repositories, one per subject, behind a single interface. Every subject
  that writes depends on all of them.

Grouping the files of `internal/app` by subject and counting references between the groups gives a rough
map. It matches names, so it overstates some links and misses others.

| Subject | Lines | References to and from the rest |
|---|---|---|
| Files | 3,300 | Few |
| Matrix messaging | 2,700 | Few |
| Identity and sessions | 3,300 | Few |
| Notifications | 650 | Few |
| Search | 600 | Few |
| Posts, templates, documents, spaces, membership, actors | About 17,000 | Many, in both directions |

Among the twelve largest subjects, 34 of 66 pairs reference each other in both directions. Go forbids import
cycles, so those subjects cannot be separated until their shared types move to a common package.

`internal/search` and `internal/reporting` already exist as application packages of their own, so the
layout has a precedent.

## Decision

Split the code into domain packages and keep one Core process.

1. A domain is a vertical slice: its application logic, its PostgreSQL adapter code and its tests share one
   boundary.
2. Start with one loosely coupled subject as a trial and measure before and after. Files is the largest of
   them, and the File binary would stop compiling the rest of the application layer.
3. Continue with the other loosely coupled subjects: Matrix messaging, identity and sessions, notifications,
   search.
4. Treat posts, templates, documents, spaces, membership and actors as one domain for now. Split it later,
   along seams the measurements show, after its shared types have a package of their own.
5. Replace the single transaction interface with one a domain can depend on without depending on every
   other domain's repositories.

The generated query package and the generated GraphQL package may stay shared.

## Alternatives considered

- **Leave the packages as they are and shard by test name.** It needs no code change, and it is what the
  importer does today. It does not shorten the build, does not let CI skip unaffected tests, and leaves the
  boundaries undrawn.
- **Split Core into several services.** It would give hard boundaries, but it adds processes, connections
  and deployment units. That works against the small resource footprint the database-first design was
  chosen for (ADR 0001), and it is not needed to make tests shard.
- **Split by layer only, into more technical sub-packages.** It keeps every subject spread across every
  layer, so a change to one subject still touches all of them.

## Consequences

- Each domain's tests become packages that can be sharded and run in parallel without naming tests.
- A change to one domain no longer rebuilds the others, once the shared package is stable.
- The split is mechanical but large, and has to be done in small steps (constitution, section 4).
- Shared types need an owner. A shared package that grows without limit would recreate the problem.
- The `check-types` gate compares the number of Go domain packages with a baseline. That baseline moves,
  deliberately, each time a domain package is added.
- Rule 3 in `AGENTS.md` names the layer directories. Its wording follows the new layout.

### Effect on the feedback loops

Expected, not yet measured:

- The three packages that take about 11, 10 and 9 minutes can be divided across shards by package.
- Package-level parallelism becomes useful once tests no longer share state (constitution, section 3.1).
- CI can select the packages a change can reach.

The trial extraction in step 2 produces the first measurement. This record is accepted or revised on that
evidence.
